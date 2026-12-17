package compute

import (
	"bytes"
	"encoding/base64"
	"testing"
)

// TestInstanceEncryptionKeyOfIssue2568: an instance's
// instanceEncryptionKey, Cloud KMS or customer-supplied: its checks at
// insert, what the instance answers, and suspend and resume refused while
// the key can't be used.
func TestInstanceEncryptionKeyOfIssue2568(t *testing.T) {
	s, err := New(Options{VMs: newDataVMs()})
	if err != nil {
		t.Fatal(err)
	}
	const k1 = "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k1"
	const eu = "projects/p/locations/europe-west1/keyRings/r/cryptoKeys/eu"
	z := "zones/us-central1-a/"
	vm := func(name string, key obj) obj {
		b := obj{"name": name, "machineType": z + "machineTypes/n2-standard-2",
			"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
			"networkInterfaces": []any{obj{"network": "global/networks/default"}}}
		if key != nil {
			b["instanceEncryptionKey"] = key
		}
		return b
	}
	status := func(name string) string { return str(mustCall(t, s, "GET", z+"instances/"+name, nil), "status") }

	wantStatus(t, s, 400, "Cloud KMS error when using key", "POST", z+"instances", vm("a", obj{"kmsKeyName": k1}))
	f := &fakeKMS{primary: map[string]int{k1: 1, eu: 1}, disabled: map[string]bool{}}
	s.UseKMS(f)
	raw := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	other := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{8}, 32))
	for _, c := range []struct {
		key  obj
		want string
	}{
		{obj{"kmsKeyName": eu}, "same region"},
		{obj{"kmsKeyName": k1 + "/cryptoKeyVersions/1"}, "keyRings/{key_ring}"},
		{obj{"kmsKeyName": k1, "rawKey": raw}, "at most one of"},
		{obj{"rawKey": "c2hvcnQ="}, "256-bit"},
		{obj{"sha256": "x"}, "give kmsKeyName, rawKey or rsaEncryptedKey"},
	} {
		wantStatus(t, s, 400, c.want, "POST", z+"instances", vm("bad", c.key))
	}
	// A refused insert makes no instance.
	wantStatus(t, s, 404, "", "GET", z+"instances/bad", nil)

	// Cloud KMS: the version that wrapped the data key is answered, the
	// wrapped key never.
	mustCall(t, s, "POST", z+"instances", vm("cmek", obj{"kmsKeyName": k1, "kmsKeyServiceAccount": "sa@p.iam.gserviceaccount.com"}))
	o := mustCall(t, s, "GET", z+"instances/cmek", nil)
	ek, _ := o["instanceEncryptionKey"].(map[string]any)
	if str(ek, "kmsKeyName") != k1+"/cryptoKeyVersions/1" || str(ek, "kmsKeyServiceAccount") != "sa@p.iam.gserviceaccount.com" {
		t.Errorf("instanceEncryptionKey = %v", ek)
	}
	if _, ok := o[instanceWrappedKey]; ok {
		t.Error("the wrapped key is returned")
	}
	f.disabled[k1+"/cryptoKeyVersions/1"] = true
	wantStatus(t, s, 400, "DISABLED", "POST", z+"instances/cmek/suspend", nil)
	delete(f.disabled, k1+"/cryptoKeyVersions/1")
	mustCall(t, s, "POST", z+"instances/cmek/suspend", nil)
	if st := status("cmek"); st != stSuspended {
		t.Fatalf("suspend: %s", st)
	}
	f.disabled[k1+"/cryptoKeyVersions/1"] = true
	wantStatus(t, s, 400, "DISABLED", "POST", z+"instances/cmek/resume", nil)
	delete(f.disabled, k1+"/cryptoKeyVersions/1")
	mustCall(t, s, "POST", z+"instances/cmek/resume", nil)
	if st := status("cmek"); st != stRunning {
		t.Fatalf("resume: %s", st)
	}

	// Customer-supplied: only sha256 is answered; resume needs the key.
	mustCall(t, s, "POST", z+"instances", vm("csek", obj{"rawKey": raw}))
	o = mustCall(t, s, "GET", z+"instances/csek", nil)
	ek, _ = o["instanceEncryptionKey"].(map[string]any)
	if str(ek, "sha256") != csekSHA256(bytes.Repeat([]byte{7}, 32)) || str(ek, "rawKey") != "" || len(ek) != 1 {
		t.Errorf("instanceEncryptionKey = %v", ek)
	}
	mustCall(t, s, "POST", z+"instances/csek/suspend", nil)
	wantStatus(t, s, 400, "but none was provided", "POST", z+"instances/csek/resume", nil)
	wantStatus(t, s, 400, "is incorrect", "POST", z+"instances/csek/resume", obj{"instanceEncryptionKey": obj{"rawKey": other}})
	mustCall(t, s, "POST", z+"instances/csek/resume", obj{"instanceEncryptionKey": obj{"rawKey": raw}})
	if st := status("csek"); st != stRunning {
		t.Fatalf("resume: %s", st)
	}

	// Without a key, nothing changes.
	mustCall(t, s, "POST", z+"instances", vm("plain", obj{"kmsKeyName": ""}))
	if o := mustCall(t, s, "GET", z+"instances/plain", nil); o["instanceEncryptionKey"] != nil {
		t.Errorf("instanceEncryptionKey = %v", o["instanceEncryptionKey"])
	}
	mustCall(t, s, "POST", z+"instances/plain/suspend", nil)
	mustCall(t, s, "POST", z+"instances/plain/resume", nil)
}
