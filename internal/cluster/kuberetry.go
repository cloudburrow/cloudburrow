package cluster

import (
	"context"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// kubeRetry is the backoff of the kubectl calls `up` makes once and would
// otherwise fail on (#3101): CoreDNS's changes (changeCoreDNS) and the
// cluster's stamp (Cluster.kubectl). Tests shorten it.
var kubeRetry = k8s.UpBackoff

// retryKube is a Runner whose kubectl calls that are safe to run again
// (k8s.RetrySafe) run again while they fail transiently (k8s.IsTransient:
// "etcdserver: request timed out", "the server is currently unable to
// handle the request", the API server refusing connections as it
// restarts); every other call, and every other failure, is r's alone.
type retryKube struct{ r Runner }

// withKubeRetry wraps r in retryKube, once.
func withKubeRetry(r Runner) Runner {
	if _, ok := r.(retryKube); ok {
		return r
	}
	return retryKube{r: r}
}

func (k retryKube) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name != "kubectl" {
		return k.r.Run(ctx, name, args...)
	}
	return k8s.RetryTransient(ctx, kubeRetry, args, func() (string, error) { return k.r.Run(ctx, name, args...) })
}
