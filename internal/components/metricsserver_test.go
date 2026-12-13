package components

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type fakeKubectl func(args []string) (string, error)

func (f fakeKubectl) Run(_ context.Context, _ string, args ...string) (string, error) { return f(args) }

// The metrics-server pins match dependencies.json, and the verified
// manifest is applied with the pinned image and kind's kubelet flag
// (#1789); bytes that do not match the pin are refused before kubectl.
func TestMetricsServerPinAndManifest(t *testing.T) {
	// As the release's components.yaml has them.
	probe := "        readinessProbe:\n          failureThreshold: 3\n          httpGet:\n            path: /readyz\n" +
		"            port: https\n            scheme: HTTPS\n          initialDelaySeconds: 20\n          periodSeconds: 10\n"
	body := "      containers:\n      - args:\n        - --cert-dir=/tmp\n        - --secure-port=10250\n" +
		"        image: registry.k8s.io/metrics-server/metrics-server:v0.9.1\n" + probe
	y, err := metricsServerYAML([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(y, "        - --cert-dir=/tmp\n        - --kubelet-insecure-tls\n        - --secure-port") ||
		!strings.Contains(y, "image: "+MetricsServerImage+"\n") {
		t.Errorf("rendered:\n%s", y)
	}
	// The readiness probe asks from the start, every 2 s (#2621), at the
	// same /readyz.
	if !strings.Contains(y, "            scheme: HTTPS\n          periodSeconds: 2\n") || strings.Contains(y, "initialDelaySeconds") {
		t.Errorf("the readiness probe still waits before its first try:\n%s", y)
	}
	if _, err := metricsServerYAML([]byte("image: other:1\n")); err == nil {
		t.Error("a manifest without the pinned image was accepted")
	}
	if _, err := metricsServerYAML([]byte(strings.TrimSuffix(body, probe))); err == nil {
		t.Error("a manifest without the release's readiness probe was accepted")
	}
	if !strings.HasPrefix(MetricsServerImage, metricsServerTagImage+"@sha256:") {
		t.Errorf("MetricsServerImage %q is not the release tag pinned by digest", MetricsServerImage)
	}

	var applied bool
	i := &Installer{Kube: fakeKubectl(func(args []string) (string, error) {
		if slices.Contains(args, "apply") {
			applied = true
		}
		return "", errors.New("NotFound")
	}), Fetch: func(context.Context, string) ([]byte, error) { return []byte(body), nil }}
	if err := i.InstallMetricsServer(context.Background(), 0); err == nil || applied {
		t.Errorf("bytes that do not match the pin: err %v, applied %v", err, applied)
	}
}

// An installed metrics-server of the pinned image is kept only with the
// readiness probe that asks from the start; one with the release's probe
// is applied again (#2621).
func TestMetricsServerReappliesTheReleaseProbe(t *testing.T) {
	for _, tc := range []struct {
		running string
		apply   bool
	}{
		{MetricsServerImage + " 2", false},
		{MetricsServerImage + " 10", true},
		{"registry.k8s.io/metrics-server/metrics-server:v0.8.0 2", true},
	} {
		var applied, fetched bool
		i := &Installer{Kube: fakeKubectl(func(args []string) (string, error) {
			if slices.Contains(args, "apply") {
				applied = true
			}
			if slices.Contains(args, "get") {
				return tc.running, nil
			}
			return "", nil
		}), Fetch: func(context.Context, string) ([]byte, error) {
			fetched = true
			return nil, errors.New("offline")
		}}
		_ = i.InstallMetricsServer(context.Background(), 0)
		if fetched != tc.apply || applied {
			t.Errorf("running %q: fetched the manifest %v, want %v (applied %v)", tc.running, fetched, tc.apply, applied)
		}
	}
}
