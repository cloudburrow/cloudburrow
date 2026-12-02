package main

import (
	"io"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
)

// checkedBackends are the names of the backends of services whose pod (the
// server or its front) is given the host's evaluator by up's own wiring
// (useHostCallers), for cfg.
func checkedBackends(t *testing.T, cfg config.Config) map[string]bool {
	t.Helper()
	comps := components.NewLifecycleComponent("kc", cfg, io.Discard)
	comps.SetBuiltinStorageImage("img")
	useHostCallers(comps, cfg, "k3y")
	out := map[string]bool{}
	for _, b := range comps.Backends() {
		args := b.Args
		if b.Front != nil {
			args = append(append([]string{}, args...), b.Front.Args...)
		}
		if strings.Contains(strings.Join(args, " "), "--iam-check http://"+hostResourceManager(cfg)) {
			out[b.Name] = true
		}
	}
	return out
}

func enforcedConfig(services ...config.Service) config.Config {
	cfg := config.Default()
	cfg.Services = services
	cfg.IAMEnforcement = config.IAMEnforcementOn
	return cfg
}

// With --iam-enforcement=on each service's pod asks the host's evaluator
// whatever else is enabled (#2393): before, Spanner's, Bigtable's,
// Firestore's and Datastore's fronts were checked only when BigQuery,
// Cloud Storage or Pub/Sub was also enabled. Every known service is
// compared alone with itself beside Cloud Storage, so a service added
// later with the same dependency fails here too.
func TestIAMEnforcementWiredForEachServiceAlone(t *testing.T) {
	for _, s := range config.KnownServices() {
		if s == config.ServiceStorage {
			continue
		}
		with := checkedBackends(t, enforcedConfig(s, config.ServiceStorage))
		delete(with, string(config.ServiceStorage))
		alone := checkedBackends(t, enforcedConfig(s))
		for name := range with {
			if !alone[name] {
				t.Errorf("%s alone: %s is not given --iam-check, though it is beside storage", s, name)
			}
		}
		if len(with) > 0 && !clusterAsksHost(enforcedConfig(s)) {
			t.Errorf("%s alone: the host's Resource Manager is not published to the cluster", s)
		}
	}
	// The services whose pods check calls, by name, alone.
	for _, s := range []config.Service{config.ServiceSpanner, config.ServiceBigtable, config.ServiceFirestore,
		config.ServiceDatastore, config.ServicePubSub, config.ServiceStorage} {
		if !checkedBackends(t, enforcedConfig(s))[string(s)] {
			t.Errorf("%s alone: not checked", s)
		}
	}
	// Cloud Run alone: Kourier asks the host (run.routes.invoke).
	if !clusterAsksHost(enforcedConfig(config.ServiceRun)) {
		t.Error("run alone: the host is not asked")
	}
}

// With enforcement off nothing is checked, but the fronts still ask the
// host for organization policies (#1890), alone too.
func TestHostCallersWithoutEnforcement(t *testing.T) {
	for _, s := range []config.Service{config.ServiceSpanner, config.ServiceBigtable, config.ServiceFirestore, config.ServiceDatastore} {
		cfg := enforcedConfig(s)
		cfg.IAMEnforcement = config.IAMEnforcementOff
		if got := checkedBackends(t, cfg); len(got) > 0 {
			t.Errorf("%s, enforcement off: checked %v", s, got)
		}
		comps := components.NewLifecycleComponent("kc", cfg, io.Discard)
		comps.SetBuiltinStorageImage("img")
		useHostCallers(comps, cfg, "")
		found := false
		for _, b := range comps.Backends() {
			if b.Name == string(s) && b.Front != nil && strings.Contains(strings.Join(b.Front.Args, " "), "--resourcemanager http://"+hostResourceManager(cfg)) {
				found = true
			}
		}
		if !found {
			t.Errorf("%s alone: front not given --resourcemanager", s)
		}
	}
	// A service no pod of which asks the host publishes nothing for it.
	if clusterAsksHost(enforcedConfig(config.ServiceSecrets)) {
		t.Error("secrets alone asks the host")
	}
}
