package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// A cluster's ip-masq-agent ConfigMap (#2444, internal/service/gke/
// ipmasq.go): its nodes keep the pods' addresses to the destinations it
// lists, read as the agent reads it. The ConfigMap counts when the
// ip-masq-agent DaemonSet runs in kube-system (the user's, or GKE's in a
// cluster it deploys it in, NodeNetwork.MasqAgentAuto); otherwise, and
// with no ConfigMap or no config key, the default destinations apply. It
// is read again every resyncInterval (60 s by default), as each agent
// reads it; a config the agent refuses keeps the configuration it had.

// kubeGetter is a GET of a cluster's Kubernetes API (cluster.GKE's).
type kubeGetter interface {
	Get(ctx context.Context, kind, path string) ([]byte, error)
}

// gkeMasq is one cluster's configuration as last read.
type gkeMasq struct {
	cfg    gke.MasqConfig
	custom bool
	at     time.Time
}

// ipMasqPaths are the DaemonSet's and the ConfigMap's API paths.
const (
	ipMasqDaemonSetPath = "/apis/apps/v1/namespaces/" + gke.IPMasqAgentNamespace + "/daemonsets/" + gke.IPMasqAgentName
	ipMasqConfigMapPath = "/api/v1/namespaces/" + gke.IPMasqAgentNamespace + "/configmaps/" + gke.IPMasqAgentName
)

// masqOf is the cluster's non-masquerade IPv4 destinations and whether
// they are its ConfigMap's (custom) rather than the defaults, from prev
// (the last read, nil for none) or a new read when prev's
// resyncInterval has passed; next is what to keep.
func masqOf(ctx context.Context, k kubeGetter, nn gke.NodeNetwork, prev *gkeMasq, now time.Time) (next *gkeMasq) {
	if prev != nil && now.Sub(prev.at) < prev.cfg.Resync() {
		return prev
	}
	keep := func() *gkeMasq {
		if prev == nil {
			return &gkeMasq{cfg: gke.DefaultMasqConfig(), at: now}
		}
		p := *prev
		p.at = now
		return &p
	}
	deployed := nn.MasqAgentAuto
	if !deployed {
		_, err := k.Get(ctx, nn.Kind, ipMasqDaemonSetPath)
		switch {
		case err == nil:
			deployed = true
		case !eventNotFound(err):
			return keep() // the API is not answering
		}
	}
	if !deployed {
		// GKE's default SNAT, whatever a ConfigMap says.
		return &gkeMasq{cfg: gke.DefaultMasqConfig(), at: now}
	}
	raw, err := k.Get(ctx, nn.Kind, ipMasqConfigMapPath)
	if err != nil {
		if eventNotFound(err) {
			return &gkeMasq{cfg: gke.DefaultMasqConfig(), at: now}
		}
		return keep()
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(raw, &cm); err != nil {
		return keep()
	}
	data, ok := cm.Data[gke.IPMasqAgentKey]
	if !ok {
		// The agent's config file is absent: the defaults.
		return &gkeMasq{cfg: gke.DefaultMasqConfig(), at: now}
	}
	cfg, err := gke.ParseMasqConfig(data)
	if err != nil {
		return keep()
	}
	return &gkeMasq{cfg: cfg, custom: true, at: now}
}

// destinations are m's destinations for compute.GKENode.
func (m *gkeMasq) destinations() ([]string, bool) {
	if m == nil || !m.custom {
		return nil, false
	}
	return m.cfg.IPv4Destinations(), true
}
