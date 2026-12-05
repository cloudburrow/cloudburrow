package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
)

// fakeValkeyNodes6 is fakeValkeyNodes whose tunnels also listen on [::1]
// (#2513).
type fakeValkeyNodes6 struct{ *fakeValkeyNodes }

func (fakeValkeyNodes6) ServesLoopback6() bool { return true }

// TestConsoleValkeyIPv6Endpoints2513 (#2513): Create instance's IP version
// (IPv4 or IPv6) is the PSC auto connection's ip_version, and the
// instance's page shows it, with the primary endpoint on [::1].
func TestConsoleValkeyIPv6Endpoints2513(t *testing.T) {
	srv := redisadmin.NewServer(redisadmin.Instance{Project: "p", Host: "127.0.0.1", Port: 9016, Created: time.Unix(100, 0)}, valkeyNoBackend{})
	srv.EnableCreate(context.Background(), valkeyNoProv{}, func(string, string, string) redisadmin.DataPlane { return nil }, nil, nil)
	nodes := &fakeValkeyNodes{running: map[string]string{}}
	srv.EnableValkey(context.Background(), fakeValkeyNodes6{nodes}, func(addr, _, _ string) redisadmin.ClusterNode { return fakeValkeyNode{nodes, addr} }, nil)
	p := valkeyProvider{server: func() *redisadmin.Server { return srv }}
	ctx := context.Background()

	_, fields := p.CreateForm()
	var f *console.Field
	for i := range fields {
		if fields[i].Name == "ipVersion" {
			f = &fields[i]
		}
	}
	if f == nil || f.Default != "IPV4" || strings.Join(f.Options, ",") != "IPV4,IPV6" {
		t.Fatalf("Create instance's IP version field = %+v", f)
	}
	for _, tc := range []struct{ id, version, shown, host string }{
		{"vk-v4", "IPV4", "IPv4", "127.0.0.1:"},
		{"vk-v6", "IPV6", "IPv6", "[::1]:"},
	} {
		if _, err := p.Create(ctx, "p", map[string]string{"id": tc.id, "region": redisadmin.Region, "mode": "CLUSTER_DISABLED", "shardCount": "1",
			"replicaCount": "0", "nodeType": "SHARED_CORE_NANO", "network": "projects/p/global/networks/default", "ipVersion": tc.version}); err != nil {
			t.Fatalf("Create %s: %v", tc.id, err)
		}
		d, err := p.Detail(ctx, "p", []string{tc.id})
		if err != nil || d.Unavailable != "" {
			t.Fatalf("Detail %s = %+v, %v", tc.id, d, err)
		}
		props := map[string]string{}
		for _, pr := range memorystoreAllProps(d) {
			props[pr.Label] = pr.Value
		}
		if props["IP version"] != tc.shown || !strings.HasPrefix(props["Primary endpoint"], tc.host) {
			t.Errorf("%s's page shows IP version %q, primary endpoint %q; want %s on %s", tc.id, props["IP version"], props["Primary endpoint"], tc.shown, tc.host)
		}
		if err := p.Delete(ctx, "p", tc.id); err != nil {
			t.Fatalf("Delete %s: %v", tc.id, err)
		}
	}
}
