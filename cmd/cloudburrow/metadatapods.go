package main

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/images"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
)

// metadataPods is the metadata server's PodResolver (#3388): the account
// of the pod at an address of the instance's own cluster, when the pod is
// a workload the instance gave an account of its own. Such a pod's
// containers name it in GCE_METADATA_HOST, as an account host the
// instance issued (a Cloud Run revision's, #1388; a Managed Kafka Connect
// worker's), so a workload that dials metadata.google.internal or
// 169.254.169.254 itself, whatever its GCE_METADATA_HOST, is told its own
// account, as on Cloud Run. A Cloud Storage FUSE mounter (#3413), whose
// GCE_METADATA_HOST is its project's host, names its account's host in
// runadapter.GCSFuseAccountHostEnv instead, and is told that account, as
// GKE's Workload Identity tells a pod its own. Any other pod, and every pod of a Kubernetes
// Engine cluster, is answered as the project's Compute Engine default
// service account.
type metadataPods struct {
	cfg config.Config
	// docker runs cluster.PodsWithIP.
	docker dockerRunner
	// label is the account an account host's first label stands for
	// (metadata.Server.LabelAccount).
	label func(label string) (string, bool)

	// lists are recent pod lists by address: resolve and service read
	// the same one, so a token request asks the cluster once (#3413).
	mu    sync.Mutex
	lists map[string]cachedPodList
}

type cachedPodList struct {
	out string
	at  time.Time
}

// podListTTL is how long a pod list is reused; well under the metadata
// server's own cache (podCacheTTL), which decides how soon a reused
// address is seen.
const podListTTL = 2 * time.Second

// podsWithIP is cluster.PodsWithIP, the answer reused for podListTTL.
func (p *metadataPods) podsWithIP(ctx context.Context, ip string) (string, error) {
	p.mu.Lock()
	if l, ok := p.lists[ip]; ok && time.Since(l.at) < podListTTL {
		p.mu.Unlock()
		return l.out, nil
	}
	p.mu.Unlock()
	out, err := cluster.PodsWithIP(ctx, p.docker, p.cfg.KubeconfigPath(), ip)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	if p.lists == nil {
		p.lists = map[string]cachedPodList{}
	}
	for k, l := range p.lists {
		if time.Since(l.at) >= podListTTL {
			delete(p.lists, k)
		}
	}
	p.lists[ip] = cachedPodList{out: out, at: time.Now()}
	p.mu.Unlock()
	return out, nil
}

func (p *metadataPods) resolve(ctx context.Context, clusterName string, ip netip.Addr) (string, bool) {
	if clusterName != p.cfg.ClusterName() || !ip.IsValid() {
		return "", false
	}
	out, err := p.podsWithIP(ctx, ip.String())
	if err != nil {
		return "", false
	}
	return podAccountFromList(out, p.label)
}

// service reports whether the pod at ip is one of the instance's own
// service pods (servicePodFromList).
func (p *metadataPods) service(ctx context.Context, clusterName string, ip netip.Addr) bool {
	if clusterName != p.cfg.ClusterName() || !ip.IsValid() {
		return false
	}
	out, err := p.podsWithIP(ctx, ip.String())
	if err != nil {
		return false
	}
	return servicePodFromList(out)
}

// servicePodNamespace is where the instance deploys its own services.
const servicePodNamespace = "cloudburrow"

// servicePodFromList reports whether the one live pod, not on its node's
// network, in a pod list is one of the instance's own service pods (#3413):
// in its namespace, carrying its ownership label and an app label, and run
// by a ReplicaSet (a Deployment the instance applied). The console's
// terminal pod, which has no app label, is not one, nor is any workload
// (they name an account host and are answered as their account first).
func servicePodFromList(list string) bool {
	var pl podList
	if json.Unmarshal([]byte(list), &pl) != nil {
		return false
	}
	found, service := 0, false
	for _, it := range pl.Items {
		if it.Spec.HostNetwork || (it.Status.Phase != "Running" && it.Status.Phase != "Pending") {
			continue
		}
		found++
		m := it.Metadata
		owned := len(m.OwnerReferences) == 1 && m.OwnerReferences[0].Kind == "ReplicaSet"
		service = m.Namespace == servicePodNamespace && m.Labels["cloudburrow.dev/owned"] == "true" &&
			m.Labels["app"] != "" && owned
	}
	return found == 1 && service
}

// podList is what podAccountFromList reads of `kubectl get pods -o json`.
type podList struct {
	Items []struct {
		Metadata struct {
			Namespace       string            `json:"namespace"`
			Labels          map[string]string `json:"labels"`
			OwnerReferences []struct {
				Kind string `json:"kind"`
			} `json:"ownerReferences"`
		} `json:"metadata"`
		Spec struct {
			HostNetwork    bool `json:"hostNetwork"`
			InitContainers []struct {
				Env []struct{ Name, Value string } `json:"env"`
			} `json:"initContainers"`
			Containers []struct {
				Env []struct{ Name, Value string } `json:"env"`
			} `json:"containers"`
		} `json:"spec"`
		Status struct {
			Phase string `json:"phase"`
		} `json:"status"`
	} `json:"items"`
}

// podAccountFromList is the account of the one live pod, not on its node's
// network, in a pod list: the account host its containers' GCE_METADATA_HOST,
// or a mounter's runadapter.GCSFuseAccountHostEnv, names. Two pods at one address (one finished, one new) name nobody.
func podAccountFromList(list string, label func(string) (string, bool)) (string, bool) {
	var pl podList
	if json.Unmarshal([]byte(list), &pl) != nil {
		return "", false
	}
	email, found := "", 0
	for _, it := range pl.Items {
		if it.Spec.HostNetwork || (it.Status.Phase != "Running" && it.Status.Phase != "Pending") {
			continue
		}
		found++
		for _, c := range append(it.Spec.InitContainers, it.Spec.Containers...) {
			for _, e := range c.Env {
				if e.Name != "GCE_METADATA_HOST" && e.Name != runadapter.GCSFuseAccountHostEnv {
					continue
				}
				host := e.Value
				if h, _, err := net.SplitHostPort(host); err == nil {
					host = h
				}
				first, _, _ := strings.Cut(strings.ToLower(host), ".")
				if !strings.HasPrefix(first, metadata.AccountHostPrefix) {
					continue
				}
				if a, ok := label(first); ok {
					if email != "" && !strings.EqualFold(email, a) {
						return "", false
					}
					email = a
				}
			}
		}
	}
	if found != 1 || email == "" {
		return "", false
	}
	return email, true
}

// newMetadataPods resolves a pod's account host with label, the metadata
// server's, and then as an earlier release's label that up migrated
// (metadata.LegacyAccountHost, migrateLegacyAccountHosts): its pods,
// deployed before #3388, still carry it, and are answered as their account
// through their node's relay.
func newMetadataPods(cfg config.Config, label func(string) (string, bool)) *metadataPods {
	return &metadataPods{cfg: cfg, docker: images.ExecRunner{}, label: func(l string) (string, bool) {
		if a, ok := label(l); ok {
			return a, true
		}
		return metadata.LegacyAccountHost(l)
	}}
}
