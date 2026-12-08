package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// An encrypted disk whose key is not at hand (#2572: a Cloud KMS version
// disabled, a customer-supplied key not given again) is used only while
// it is still open on its node, and a VM's pod mounts it through the
// node's mount of its decrypted device, never its claim of ciphertext.
func TestComputeCryptWithoutKey2572(t *testing.T) {
	var cfg config.Config
	cfg.Name = "w2572"
	b := &computeVMs{cfg: cfg, cryptNodes: map[string]string{"disk-1": "node-a"}}
	answer := "open\n"
	var calls [][]string
	old := computeCryptSh
	t.Cleanup(func() { computeCryptSh = old })
	computeCryptSh = func(_ context.Context, node string, _ io.Reader, script string, args ...string) (string, error) {
		if script != cryptIsOpenSh {
			t.Errorf("script %q", script)
		}
		calls = append(calls, append([]string{node}, args...))
		return answer, nil
	}
	d := compute.DiskSpec{Key: "disk-1", Crypt: true}
	if err := b.UnsealDisk(context.Background(), d); err != nil {
		t.Errorf("an open disk without its key: %v", err)
	}
	if len(calls) != 1 || calls[0][0] != "node-a" || calls[0][1] != b.cryptName("disk-1") || calls[0][2] != b.cryptMount("disk-1") {
		t.Errorf("the open check ran %q", calls)
	}
	answer = "closed\n"
	if err := b.UnsealDisk(context.Background(), d); err == nil || !strings.Contains(err.Error(), "not at hand") {
		t.Errorf("a closed disk without its key: %v", err)
	}
	// A disk with no key at all is no business of the dm-crypt scripts.
	calls = nil
	if err := b.UnsealDisk(context.Background(), compute.DiskSpec{Key: "disk-2"}); err != nil || len(calls) != 0 {
		t.Errorf("a plain disk: %v %q", err, calls)
	}

	vm := compute.VMSpec{Key: "vm-1", Name: "vm", Project: "p", Zone: "us-central1-a",
		BootDisk: compute.DiskSpec{Key: "disk-0"},
		Disks:    []compute.AttachedDisk{{Disk: d, DeviceName: "data"}}}
	m := b.podManifest(vm, "img")
	var pod struct {
		Spec struct {
			NodeSelector map[string]string `json:"nodeSelector"`
			Volumes      []map[string]any  `json:"volumes"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(strings.SplitN(m, "\n---\n", 2)[0]), &pod); err != nil {
		t.Fatal(err)
	}
	var disk0 map[string]any
	for _, v := range pod.Spec.Volumes {
		if v["name"] == "disk0" {
			disk0 = v
		}
	}
	hp, _ := disk0["hostPath"].(map[string]any)
	if hp == nil || hp["path"] != b.cryptMount("disk-1") || disk0["persistentVolumeClaim"] != nil {
		t.Errorf("the keyless encrypted disk's volume: %v", disk0)
	}
	if pod.Spec.NodeSelector["kubernetes.io/hostname"] != "node-a" {
		t.Errorf("the VM is not on its open disk's node: %v", pod.Spec.NodeSelector)
	}
}
