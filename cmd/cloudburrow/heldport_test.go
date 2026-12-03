package main

import (
	"context"
	"net"
	"strconv"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestPinLocalAIPortHoldsThePortUntilTheEndpointServes: the port chosen
// before anything starts stays bound, so nothing else can take it before
// the local AI endpoint does (main run 45023269046: "bind local AI address
// 127.0.0.1:41367: bind: address already in use"), and the endpoint then
// serves that very listener.
func TestPinLocalAIPortHoldsThePortUntilTheEndpointServes(t *testing.T) {
	cfg := config.Config{BindAddress: "127.0.0.1"}
	if err := pinLocalAIPort(&cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoints.LocalAI == 0 {
		t.Fatal("no port chosen")
	}
	addr := net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.LocalAI))
	if l, err := net.Listen("tcp", addr); err == nil {
		_ = l.Close()
		t.Fatalf("%s was free for another process to bind before the endpoint started", addr)
	}
	srv := newLocalAIServer(addr, nil)
	if err := srv.Start(context.Background()); err != nil {
		t.Fatalf("Start on the held port: %v", err)
	}
	defer func() { _ = srv.Stop(context.Background()) }()
	if srv.Addr() != addr {
		t.Errorf("serving %s, want %s", srv.Addr(), addr)
	}
	if takeHeldPort(addr) != nil {
		t.Error("the held listener was handed out twice")
	}
}

// TestPinKMSPortHoldsThePort: Cloud KMS's early port is held the same way.
func TestPinKMSPortHoldsThePort(t *testing.T) {
	cfg := config.Config{BindAddress: "127.0.0.1"}
	if err := pinKMSPort(&cfg); err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.KMS))
	if l, err := net.Listen("tcp", addr); err == nil {
		_ = l.Close()
		t.Fatalf("%s was free for another process to bind before Cloud KMS started", addr)
	}
	l := takeHeldPort(addr)
	if l == nil {
		t.Fatal("no listener held")
	}
	_ = l.Close()
}

// TestPinEarlyPortsGivesResourceManagerAPort is #2399: with
// --port-resourcemanager 0, `up` wrote the fronts' --resourcemanager and
// --iam-check and their NetworkPolicies' egress port from the configured
// 0 (cloudburrow-host:0, "spec.egress[4].ports[0].port: Invalid value: 0"),
// because Resource Manager bound its port only later. pinEarlyPorts
// chooses it, and every other endpoint the components name before it
// binds, from the range now, holds it, and Resource Manager and the
// metadata server then serve those very listeners.
func TestPinEarlyPortsGivesResourceManagerAPort(t *testing.T) {
	// Every service, every endpoint OS-assigned (0).
	cfg := config.Config{BindAddress: "127.0.0.1"}
	if err := pinEarlyPorts(&cfg); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, p := range earlyPorts(&cfg) {
			if l := takeHeldPort(heldAddr(cfg, *p.port)); l != nil {
				_ = l.Close()
			}
		}
	})
	for _, p := range earlyPorts(&cfg) {
		if !p.on {
			continue
		}
		if *p.port <= 0 {
			t.Errorf("%s: port %d after pinEarlyPorts; the components would be told %s:%d", p.what, *p.port, ClusterHostService, *p.port)
			continue
		}
		if l, err := net.Listen("tcp", heldAddr(cfg, *p.port)); err == nil {
			_ = l.Close()
			t.Errorf("%s: %d was free for another process to bind before its server started", p.what, *p.port)
		}
	}
	if cfg.Endpoints.ResourceManager <= 0 || cfg.Endpoints.Metadata <= 0 {
		t.Fatalf("Resource Manager's port %d, the metadata server's %d: not chosen before the components are configured",
			cfg.Endpoints.ResourceManager, cfg.Endpoints.Metadata)
	}

	rmAddr := heldAddr(cfg, cfg.Endpoints.ResourceManager)
	rm := resourcemanager.NewServer(rmAddr, resourcemanager.New(store.NewMemory()))
	rm.UseListener(takeHeldPort(rmAddr))
	if err := rm.Start(context.Background()); err != nil {
		t.Fatalf("Resource Manager on its held port: %v", err)
	}
	defer func() { _ = rm.Stop(context.Background()) }()
	if rm.Addr() != rmAddr {
		t.Errorf("Resource Manager serves %s, want the pinned %s", rm.Addr(), rmAddr)
	}

	creds, err := metadata.LoadOrCreate(t.TempDir(), "pin-proj", tokenURI(cfg))
	if err != nil {
		t.Fatal(err)
	}
	mdAddr := heldAddr(cfg, cfg.Endpoints.Metadata)
	md := metadata.NewServer(creds, "pin-proj", cfg.BindAddress, cfg.Endpoints.Metadata)
	md.UseListener(takeHeldPort(mdAddr))
	if err := md.Start(context.Background()); err != nil {
		t.Fatalf("metadata server on its held port: %v", err)
	}
	defer func() { _ = md.Stop(context.Background()) }()
	if md.Addr() != mdAddr {
		t.Errorf("metadata server serves %s, want the pinned %s", md.Addr(), mdAddr)
	}
}

// TestPinEarlyPortsKeepsFixedAndDisabledPorts: a fixed port is the
// user's, and a disabled endpoint (-1, or a service not served) gets none.
func TestPinEarlyPortsKeepsFixedAndDisabledPorts(t *testing.T) {
	cfg := config.Config{BindAddress: "127.0.0.1", Services: []config.Service{config.ServiceStorage}}
	cfg.Endpoints.ResourceManager = 9007
	cfg.Endpoints.ONNX, cfg.Endpoints.TFConvert, cfg.Endpoints.Spark = -1, -1, -1
	if err := pinEarlyPorts(&cfg); err != nil {
		t.Fatal(err)
	}
	if l := takeHeldPort(heldAddr(cfg, cfg.Endpoints.Metadata)); l != nil {
		_ = l.Close()
	} else {
		t.Error("the OS-assigned metadata port was not held")
	}
	e := cfg.Endpoints
	if e.ResourceManager != 9007 || e.KMS != 0 || e.ONNX != -1 || e.TFConvert != -1 || e.Spark != -1 {
		t.Errorf("pinEarlyPorts changed a fixed or unserved port: rm %d kms %d onnx %d tfconvert %d spark %d",
			e.ResourceManager, e.KMS, e.ONNX, e.TFConvert, e.Spark)
	}
}

// TestLiveLoopbackPrefersTheBoundPort: Workbench's notebooks find an
// OS-assigned endpoint by the port its server bound.
func TestLiveLoopbackPrefersTheBoundPort(t *testing.T) {
	live := func() map[string]string { return map[string]string{"serviceusage": "0.0.0.0:23456"} }
	if got := liveLoopback(live, "serviceusage", 0); got != "127.0.0.1:23456" {
		t.Errorf("bound: got %q", got)
	}
	if got := liveLoopback(live, "compute", 0); got != "" {
		t.Errorf("unbound, OS-assigned: got %q, want none", got)
	}
	if got := liveLoopback(nil, "compute", 9010); got != "127.0.0.1:9010" {
		t.Errorf("configured: got %q", got)
	}
}
