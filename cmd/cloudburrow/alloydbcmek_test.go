package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/kms/apiv1/kmspb"

	"github.com/cloudburrow/cloudburrow/internal/cmek"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/kms"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestAlloyDBSealedEntries (#2313): a dump written through sealedEntries
// is ciphertext on disk, file by file, and reads back whole; a wrong key
// does not open it.
func TestAlloyDBSealedEntries(t *testing.T) {
	dek := make([]byte, 32)
	_, _ = rand.Read(dek)
	dir := t.TempDir()
	w := sealedEntries{dirEntries(dir), dek}
	secret := []byte(strings.Repeat("INSERT INTO cards VALUES ('4111 1111 1111 1111');\n", 4000))
	if err := w.Add("postgres/orders.dump", int64(len(secret)), bytes.NewReader(secret)); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "postgres", "orders.dump"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("4111")) || !bytes.HasPrefix(raw, alloydb.SealMagic) {
		t.Fatal("the dump file on disk is not sealed")
	}
	if got := w.List("postgres/"); len(got) != 1 || got[0] != "postgres/orders.dump" {
		t.Fatalf("List = %v", got)
	}
	r, err := w.Open("postgres/orders.dump")
	if err != nil {
		t.Fatal(err)
	}
	back, err := io.ReadAll(r)
	r.Close()
	if err != nil || !bytes.Equal(back, secret) {
		t.Fatalf("read back %d bytes, %v", len(back), err)
	}
	other := make([]byte, 32)
	_, _ = rand.Read(other)
	if r, err := (sealedEntries{dirEntries(dir), other}).Open("postgres/orders.dump"); err == nil {
		if _, err := io.ReadAll(r); err == nil {
			t.Error("another key opened the dump")
		}
	}
}

// TestAlloyDBEncryptedServerManifest (#2313): an encrypted server's
// Deployment mounts its node directory, the decrypted volume, and declares
// no claim; a server without a key keeps its claim.
func TestAlloyDBEncryptedServerManifest(t *testing.T) {
	e := newAlloyDBEngine(config.Config{Name: "dev"}, nil)
	spec := alloydb.ServerSpec{Server: "alloydb-0123456789ab", Version: "POSTGRES_16", Flags: map[string]string{}}
	plain := e.backend(spec).Manifest("ns", "dev")
	if !strings.Contains(plain, "persistentVolumeClaim") || strings.Contains(plain, "hostPath") {
		t.Fatalf("the plain server's manifest has no claim:\n%s", plain)
	}
	b := e.backend(spec)
	_, _, img, mnt := e.cryptPaths(spec.Server)
	b.HostDataPath = mnt
	m := b.Manifest("ns", "dev")
	if strings.Contains(m, "kind: PersistentVolumeClaim") || strings.Contains(m, "persistentVolumeClaim:") ||
		!strings.Contains(m, "hostPath:\n            path: "+mnt+"\n            type: Directory") {
		t.Fatalf("the encrypted server's manifest:\n%s", m)
	}
	if !strings.HasPrefix(img, alloyDBCryptStore+"/cloudburrow-dev-adb-") || !strings.HasPrefix(mnt, cryptRoot+"/cloudburrow-dev-adb-") ||
		len(e.cryptName(spec.Server)) > 127 {
		t.Errorf("paths %s, %s", img, mnt)
	}
	if other := newAlloyDBEngine(config.Config{Name: "other"}, nil); other.cryptName(spec.Server) == e.cryptName(spec.Server) {
		t.Error("two CloudBurrow instances share a device-mapper name")
	}
	if _, err := e.openVolume(context.Background(), alloydb.ServerSpec{Server: spec.Server, Encrypted: true}); err == nil {
		t.Error("an encrypted server without its key was opened")
	}
}

// TestConsoleAlloyDBEncryption (#2313): Create cluster's Advanced
// encryption options make a cluster with the key, whose Overview names the
// key and the version in use; Create backup's make a backup with it, which
// the Backups list's Encryption column says.
func TestConsoleAlloyDBEncryption(t *testing.T) {
	ctx := context.Background()
	ks := kms.NewServer(store.NewMemory())
	ring, err := ks.CreateKeyRing(ctx, &kmspb.CreateKeyRingRequest{Parent: "projects/key-project/locations/us-central1", KeyRingId: "r"})
	if err != nil {
		t.Fatal(err)
	}
	key, err := ks.CreateCryptoKey(ctx, &kmspb.CreateCryptoKeyRequest{Parent: ring.GetName(), CryptoKeyId: "k",
		CryptoKey: &kmspb.CryptoKey{Purpose: kmspb.CryptoKey_ENCRYPT_DECRYPT}})
	if err != nil {
		t.Fatal(err)
	}
	api, err := alloydb.NewServer("", "", alloydb.Options{ConnectorHost: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	api.SetKeys(&cmek.Keys{KMS: func() cmek.KMS { return cmek.InProcess(ks) }})
	p := alloyDBProvider{svc: &alloyDBService{api: api, engine: newAlloyDBEngine(config.Config{}, nil)}}
	_, fields := p.CreateForm()
	var enc, kmsKey bool
	for _, f := range fields {
		switch f.Name {
		case "encryption":
			enc = f.Section == "Advanced encryption options" && f.Default == "GOOGLE" &&
				f.OptionLabels["CMEK"] == "Customer-managed encryption key (CMEK)" && f.OptionLabels["GOOGLE"] == "Google-managed encryption key"
		case "kmsKey":
			kmsKey = f.ShowWhen == "encryption=CMEK" && f.Label == "Select a customer-managed key"
		}
	}
	if !enc || !kmsKey {
		t.Fatalf("Create cluster's encryption fields: %+v", fields)
	}
	// The primary needs an engine, which this test has not: the cluster
	// is made first.
	_, _ = p.Create(ctx, "p1", map[string]string{"clusterId": "c1", "password": "pw", "version": "POSTGRES_16", "region": "us-central1",
		"network": "default", "instanceId": "primary", "cpu": "2", "encryption": "CMEK", "kmsKey": key.GetName()})
	name := "projects/p1/locations/us-central1/clusters/c1"
	c, err := api.GetCluster(ctx, &alloydbpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if c.GetEncryptionConfig().GetKmsKeyName() != key.GetName() {
		t.Fatalf("the console's cluster has encryption %v", c.GetEncryptionConfig())
	}
	d, err := p.Detail(ctx, "p1", []string{name})
	if err != nil {
		t.Fatal(err)
	}
	props := map[string]string{}
	for _, tab := range d.Sections {
		if tab.ID != "overview" {
			continue
		}
		for _, g := range tab.Groups {
			for _, pr := range g.Properties {
				props[pr.Label] = pr.Value
			}
		}
	}
	if props["Encryption"] != "Customer-managed encryption key (CMEK)" || props["Encryption key"] != key.GetName() ||
		props["Key versions in use"] != key.GetName()+"/cryptoKeyVersions/1" {
		t.Errorf("Overview's encryption: %q, %q, %q", props["Encryption"], props["Encryption key"], props["Key versions in use"])
	}
	if _, err := p.Create(ctx, "p1", map[string]string{"clusterId": "c2", "password": "pw", "region": "us-central1", "network": "default",
		"instanceId": "primary", "encryption": "CMEK"}); err == nil || !strings.Contains(err.Error(), "customer-managed key") {
		t.Errorf("CMEK without a key = %v", err)
	}
	l, err := alloyDBBackupsProvider{svc: p.svc}.List(ctx, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(l.Columns, "|"), "|Encryption|") {
		t.Errorf("the Backups list's columns are %v", l.Columns)
	}
	for _, a := range l.Items {
		for _, act := range a.Actions {
			if act.ID == "restore" {
				var has bool
				for _, f := range act.Fields {
					has = has || f.Name == "kmsKey"
				}
				if !has {
					t.Error("Restore has no encryption key")
				}
			}
		}
	}
}

// TestAlloyDBVolumeGrowth (#2313): an encrypted volume starts at 10 GiB, or
// the instance's --alloydb-volume-initial-mib, and doubles once less than
// 20% of it, or 256 MiB, is free, up to Google's 16 TiB quota.
func TestAlloyDBVolumeGrowth(t *testing.T) {
	if got := newAlloyDBEngine(config.Config{Name: "dev"}, nil).volumeInitial(); got != 10<<30 {
		t.Errorf("the default first size = %d", got)
	}
	cfg := config.Config{Name: "dev"}
	cfg.AlloyDB.VolumeInitialMiB = 256
	if got := newAlloyDBEngine(cfg, nil).volumeInitial(); got != 256<<20 {
		t.Errorf("the first size of --alloydb-volume-initial-mib 256 = %d", got)
	}
	for _, c := range []struct{ size, used, want int64 }{
		{1 << 30, 500 << 20, 0},
		{1 << 30, 900 << 20, 2 << 30},
		{512 << 20, 300 << 20, 1 << 30},
		{10 << 30, 7 << 30, 0},
		{10 << 30, 9 << 30, 20 << 30},
		{10 << 40, 9 << 40, alloyDBVolumeMax},
		{alloyDBVolumeMax, alloyDBVolumeMax - 1, 0},
	} {
		if got := alloyDBGrowTo(c.size, c.used); got != c.want {
			t.Errorf("alloyDBGrowTo(%d, %d) = %d, want %d", c.size, c.used, got, c.want)
		}
	}
}
