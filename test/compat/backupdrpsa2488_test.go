//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	backupdr "google.golang.org/api/backupdr/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// backupDRComputeAddr is Compute Engine's endpoint beside Backup and DR,
// "" when this instance does not serve it (the management server then
// checks no network).
func backupDRComputeAddr(h *Harness) string {
	if os.Getenv(envSQLCompute) == "" && os.Getenv(EnvCompute) == "" {
		return ""
	}
	return sqlComputeEndpoint(h)
}

// backupDRConnectDefault gives project's default network a private
// services access connection where Compute Engine is served: a
// VPC_PEERING range, connected to Service Networking, through the
// official clients, both gone when t ends. A management server peered by
// PRIVATE_SERVICE_ACCESS needs it (#2488), as on Google.
func backupDRConnectDefault(t *testing.T, h *Harness, project string) {
	t.Helper()
	addr := backupDRComputeAddr(h)
	if addr == "" {
		return
	}
	h.requireLocal(addr)
	ctx := context.Background()
	gaddrs, err := computeapi.NewGlobalAddressesRESTClient(ctx, option.WithEndpoint("http://"+addr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	rng := fmt.Sprintf("bdr-psa-%d", time.Now().UnixNano()%1e6)
	op, err := gaddrs.Insert(ctx, &computepb.InsertGlobalAddressRequest{Project: project, AddressResource: &computepb.Address{
		Name: proto.String(rng), AddressType: proto.String("INTERNAL"), Purpose: proto.String("VPC_PEERING"),
		PrefixLength: proto.Int32(24), Network: proto.String("projects/" + project + "/global/networks/default")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = gaddrs.Delete(context.Background(), &computepb.DeleteGlobalAddressRequest{Project: project, Address: rng})
	})
	psaConnect(t, addr, project, "default", rng)
}

// TestBackupDRManagementServerNeedsTheConnection2488, with the official
// backupdr/v1 client beside Compute Engine: a management server whose
// network is peered by PRIVATE_SERVICE_ACCESS is refused
// (FAILED_PRECONDITION, HTTP 400) while the network's range has no
// Service Networking connection, as Google's management console needs
// private services access, and is created once
// `services.connections.create` connects the range. The refusal's wording
// is UNVERIFIED (re-read 2026-12-03: Google's pages quote no error).
func TestBackupDRManagementServerNeedsTheConnection2488(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvBackupDR) == "" {
		t.Skip("needs --services backupdr")
	}
	addr := backupDRComputeAddr(h)
	if addr == "" {
		t.Skip("no Compute Engine beside Backup and DR: no network to check")
	}
	h.requireLocal(addr)
	bdr := backupDRService(t, h)
	wait := backupDRWaiter(t, bdr)
	project := h.Project()
	suffix := time.Now().UnixNano() % 1e6
	network, rng := fmt.Sprintf("bdr-psa-%d", suffix), fmt.Sprintf("bdr-psa-r-%d", suffix)
	unconnectedRange(t, addr, project, network, rng, "10.234.0.0")
	l := bdr.Projects.Locations
	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("ms-psa-%d", suffix)
	ms := &backupdr.ManagementServer{Type: "BACKUP_RESTORE", Networks: []*backupdr.NetworkConfig{{
		Network: "projects/" + project + "/global/networks/" + network, PeeringMode: "PRIVATE_SERVICE_ACCESS"}}}
	_, err := l.ManagementServers.Create(loc, ms).ManagementServerId(id).Do()
	wantBackupDRCode(t, "PRIVATE_SERVICE_ACCESS on a network with no connection", err, http.StatusBadRequest, "private services access connection")
	psaConnect(t, addr, project, network, rng)
	name := loc + "/managementServers/" + id
	op := wait(l.ManagementServers.Create(loc, ms).ManagementServerId(id).Do())
	t.Cleanup(func() {
		if _, err := l.ManagementServers.Get(name).Do(); err == nil {
			wait(l.ManagementServers.Delete(name).Do())
		}
	})
	if op.Error != nil {
		t.Fatalf("create once connected: %+v", op.Error)
	}
	if got, err := l.ManagementServers.Get(name).Do(); err != nil || got.State != "READY" {
		t.Errorf("get: %+v %v", got, err)
	}
}
