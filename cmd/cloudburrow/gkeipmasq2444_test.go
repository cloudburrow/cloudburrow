package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// masqKube answers GETs from a map; a missing path is kubectl's NotFound,
// and down answers every GET with another error.
type masqKube struct {
	objs map[string]string
	down bool
	gets int
}

func (f *masqKube) Get(_ context.Context, _, path string) ([]byte, error) {
	f.gets++
	if f.down {
		return nil, errors.New("Unable to connect to the server: dial tcp: connection refused")
	}
	if o, ok := f.objs[path]; ok {
		return []byte(o), nil
	}
	return nil, errors.New(`Error from server (NotFound): the server could not find the requested resource`)
}

// TestMasqOfReadsTheConfigMap2444: the ConfigMap counts only with the
// agent's DaemonSet (or in a cluster GKE deploys it in), is read again
// after its resyncInterval, keeps the last configuration when it is bad
// or the API is down, and gives the defaults without it.
func TestMasqOfReadsTheConfigMap2444(t *testing.T) {
	ctx := context.Background()
	cmData := func(config string) string {
		return `{"data":{"config":` + strings.ReplaceAll(`"`+strings.ReplaceAll(config, "\n", `\n`)+`"`, "\t", "") + `}}`
	}
	k := &masqKube{objs: map[string]string{ipMasqConfigMapPath: cmData("nonMasqueradeCIDRs: [10.4.0.0/14]\nresyncInterval: 5s\n")}}
	nn := gke.NodeNetwork{Kind: "k", Cluster: "c"}
	t0 := time.Unix(1000, 0)
	// No DaemonSet: the defaults whatever the ConfigMap says.
	m := masqOf(ctx, k, nn, nil, t0)
	if d, custom := m.destinations(); custom || d != nil {
		t.Errorf("without the DaemonSet: %v %v", d, custom)
	}
	// GKE's own DaemonSet (network policy without Dataplane V2).
	nn.MasqAgentAuto = true
	m = masqOf(ctx, k, nn, nil, t0)
	if d, custom := m.destinations(); !custom || strings.Join(d, ",") != "10.4.0.0/14,169.254.0.0/16" {
		t.Errorf("GKE's agent: %v %v", d, custom)
	}
	// The user's DaemonSet.
	nn.MasqAgentAuto = false
	k.objs[ipMasqDaemonSetPath] = `{}`
	m = masqOf(ctx, k, nn, nil, t0)
	if d, custom := m.destinations(); !custom || d[0] != "10.4.0.0/14" {
		t.Errorf("the user's agent: %v %v", d, custom)
	}
	// Not read again before resyncInterval (5 s), read again after it.
	k.objs[ipMasqConfigMapPath] = cmData("nonMasqueradeCIDRs: [10.4.0.0/14, 10.67.0.0/24]\n")
	gets := k.gets
	if m2 := masqOf(ctx, k, nn, m, t0.Add(4*time.Second)); m2 != m || k.gets != gets {
		t.Errorf("read before the resync interval")
	}
	m = masqOf(ctx, k, nn, m, t0.Add(5*time.Second))
	if d, _ := m.destinations(); strings.Join(d, ",") != "10.4.0.0/14,10.67.0.0/24,169.254.0.0/16" || m.cfg.Resync() != time.Minute {
		t.Errorf("after the resync interval: %v (resync %v)", d, m.cfg.Resync())
	}
	// A bad config keeps the last one; so does an API that is down.
	k.objs[ipMasqConfigMapPath] = cmData("nonMasqueradeCIDRs: [10.4.0.1/14]\n")
	m = masqOf(ctx, k, nn, m, t0.Add(2*time.Minute))
	if d, _ := m.destinations(); len(d) != 3 {
		t.Errorf("a bad config: %v", d)
	}
	k.down = true
	m = masqOf(ctx, k, nn, m, t0.Add(4*time.Minute))
	if d, _ := m.destinations(); len(d) != 3 {
		t.Errorf("the API down: %v", d)
	}
	k.down = false
	// No config key, then no ConfigMap: the defaults.
	k.objs[ipMasqConfigMapPath] = `{"data":{"other":"x"}}`
	m = masqOf(ctx, k, nn, m, t0.Add(6*time.Minute))
	if _, custom := m.destinations(); custom {
		t.Error("a ConfigMap without config is not the defaults")
	}
	delete(k.objs, ipMasqConfigMapPath)
	m = masqOf(ctx, k, nn, m, t0.Add(8*time.Minute))
	if _, custom := m.destinations(); custom {
		t.Error("no ConfigMap is not the defaults")
	}
}
