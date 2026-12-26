//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/proto"
)

// covers: compute.instances.insert
//
// TestComputeVMGuestCurlsGoogleAPIsByName2689 (#2689): in a Compute Engine
// guest (debian-12), plain curl with no CA option and no endpoint reads an
// object this test wrote, at https://storage.googleapis.com by name. The
// guest's DNS answers the name with the shared Google API relay, which
// serves this instance's Cloud Storage under its own CA, and curl trusts it
// only because the guest's own system store holds the CA: the seed step
// puts it in the distribution's anchors and bundle at each boot
// (internal/workloadca). The certificate the guest sees is the relay's.
func TestComputeVMGuestCurlsGoogleAPIsByName2689(t *testing.T) {
	h := New(t)
	// The computevms shard serves Cloud Storage as VM_STORAGE.
	shardEndpoint(h, "CLOUDBURROW_TEST_VM_STORAGE", EnvStorage)
	opts := computeOpts(t, h)
	addr := h.Endpoint(EnvCompute)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	sc := storageClient(t, h)
	bkt := bucket(t, h, sc).BucketName()
	const object, content = "relay-vm.txt", "curl-by-name-from-a-vm-2689"
	w := sc.Bucket(bkt).Object(object).NewWriter(ctx)
	_, _ = io.WriteString(w, content)
	if err := w.Close(); err != nil {
		t.Fatalf("write %s: %v", object, err)
	}
	t.Cleanup(func() { _ = sc.Bucket(bkt).Object(object).Delete(context.Background()) })

	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = insts.Close() })
	p, zone := h.Project(), "us-central1-a"
	vm := fmt.Sprintf("relay-vm-%d", time.Now().UnixNano()%1e6)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	sshPub, _ := ssh.NewPublicKey(pub)
	signer, _ := ssh.NewSignerFromKey(priv)
	keyLine := "tester:" + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " tester"
	op, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
		// Whose token the metadata server gives the guest, as gcloud's and
		// the console's instances have by default.
		ServiceAccounts: []*computepb.ServiceAccount{{Email: proto.String("default"),
			Scopes: []string{"https://www.googleapis.com/auth/cloud-platform"}}},
		Metadata: &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(keyLine)}}},
	}})
	if err != nil {
		t.Fatalf("insert %s: %v", vm, err)
	}
	t.Cleanup(func() {
		if op, err := insts.Delete(context.Background(), &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if err := op.Wait(ctx); err != nil {
		t.Fatalf("insert %s: %v", vm, err)
	}
	run := func(cmd string) (string, error) {
		var out string
		var err error
		for deadline := time.Now().Add(3 * time.Minute); ; time.Sleep(2 * time.Second) {
			var sshAddr string
			if sshAddr, err = lookupVMSSHAddress(addr, p, zone, vm); err == nil {
				var c *ssh.Client
				if c, err = ssh.Dial("tcp", sshAddr, &ssh.ClientConfig{User: "tester", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
					HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}); err == nil {
					var s *ssh.Session
					if s, err = c.NewSession(); err == nil {
						var b []byte
						b, err = s.CombinedOutput(cmd)
						out = string(b)
						c.Close()
						return out, err
					}
					c.Close()
				}
			}
			if time.Now().After(deadline) {
				return out, err
			}
		}
	}
	url := "https://storage.googleapis.com/storage/v1/b/" + bkt + "/o/" + object + "?alt=media"
	// Without a credential the relay's Cloud Storage refuses the read, as
	// Google's does (#3413).
	out, err := run("curl -sS --max-time 60 -o /dev/null -w '%{http_code}' '" + url + "'")
	if err != nil || strings.TrimSpace(out) != "401" {
		t.Errorf("curl in the guest with no credential: %v %q, want 401", err, out)
	}
	// With the VM's own, from its metadata server
	// (https://docs.cloud.google.com/compute/docs/access/authenticate-workloads).
	out, err = run(`tok=$(curl -sS --max-time 60 -H 'Metadata-Flavor: Google' ` +
		`http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token | ` +
		`sed -n 's/.*"access_token": *"\([^"]*\)".*/\1/p'); curl -sS --max-time 60 -H "Authorization: Bearer $tok" '` + url + `'`)
	t.Logf("guest curl: %v %s", err, out)
	if err != nil || strings.TrimSpace(out) != content {
		t.Errorf("curl in the guest did not read gs://%s/%s by name through the relay: %v %q", bkt, object, err, out)
	}
	out, err = run("echo | openssl s_client -connect storage.googleapis.com:443 -servername storage.googleapis.com 2>/dev/null | openssl x509 -noout -issuer")
	t.Logf("guest issuer: %v %s", err, out)
	if !strings.Contains(out, "CloudBurrow Google API relay CA") {
		t.Errorf("storage.googleapis.com in the guest is not the relay's certificate: %v %q", err, out)
	}
}
