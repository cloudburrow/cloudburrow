//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// covers: compute.images.getFromFamily, compute.instances.insert, compute.instances.getSerialPortOutput, compute.instances.delete
//
// TestComputeVMFromEachPublicImage2759 boots a VM from each public image
// family served (debian-12, ubuntu-2404-lts, rocky-linux-9) and reads its
// startup-script's line, and the guest's os-release, from the serial port.
// Under `up --offline` the VMs' images come from the offline cache
// (prefetch's compute group): a boot builds and pulls nothing (#2759).
func TestComputeVMFromEachPublicImage2759(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel)
	images, err := computeapi.NewImagesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	p := h.Project()
	const zone = "us-central1-a"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	for _, tc := range []struct{ project, family, osID string }{
		{"debian-cloud", "debian-12", "ID=debian"},
		{"ubuntu-os-cloud", "ubuntu-2404-lts", "ID=ubuntu"},
		{"rocky-linux-cloud", "rocky-linux-9", `ID="rocky"`},
	} {
		t.Run(tc.family, func(t *testing.T) {
			img, err := images.GetFromFamily(ctx, &computepb.GetFromFamilyImageRequest{Project: tc.project, Family: tc.family})
			if err != nil {
				t.Fatal(err)
			}
			if img.GetStatus() != "READY" {
				t.Fatalf("%s image: %v", tc.family, img)
			}
			vm := "pi-" + strings.SplitN(tc.family, "-", 2)[0] + "-" + sfx
			t.Cleanup(func() {
				c := context.Background()
				if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: vm}); err == nil {
					_ = op.Wait(c)
				}
			})
			script := "#!/bin/bash\necho PUBLIC-IMAGE-MARK-$(hostname)\ngrep -E '^ID=' /etc/os-release | sed 's/^/OS-RELEASE-/'\n"
			op, err := insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
				Name:        proto.String(vm),
				MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
				Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
					InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/" + tc.project + "/global/images/family/" + tc.family)}}},
				NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
				Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("startup-script"), Value: proto.String(script)}}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := op.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(5 * time.Minute)
			for {
				out, err := insts.GetSerialPortOutput(ctx, &computepb.GetSerialPortOutputInstanceRequest{Project: p, Zone: zone, Instance: vm})
				s := out.GetContents()
				if err == nil && strings.Contains(s, "PUBLIC-IMAGE-MARK-"+vm) && strings.Contains(s, "OS-RELEASE-"+tc.osID) {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("serial port output of the %s VM never had its startup-script's lines (%v): %.3000s", tc.family, err, s)
				}
				time.Sleep(2 * time.Second)
			}
		})
	}
}
