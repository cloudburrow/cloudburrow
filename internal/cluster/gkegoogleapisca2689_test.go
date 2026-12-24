package cluster

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/workloadca"
)

// caRunner answers SetGoogleAPIsCA's reads: the namespaces, and the
// admissionregistration.k8s.io/v1 discovery document.
type caRunner struct {
	calls      []string
	namespaces string
	discovery  string
}

func (r *caRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	joined := strings.Join(args, " ")
	r.calls = append(r.calls, name+" "+joined)
	switch {
	case strings.Contains(joined, "get namespaces"):
		return r.namespaces, nil
	case strings.Contains(joined, "get --raw /apis/admissionregistration.k8s.io/v1"):
		return r.discovery, nil
	}
	return "", nil
}

// caForTest is a self-signed CA, as the relay makes one.
func caForTest(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test relay CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// SetGoogleAPIsCA (#2689): the ConfigMap goes into every namespace but the
// kube-* ones, once per namespace (by UID), and the policy is applied once
// on a cluster that serves MutatingAdmissionPolicy v1; a 1.35 cluster,
// which does not, gets the ConfigMaps and NoPolicy; a cluster not ours is
// refused.
func TestSetGoogleAPIsCA2689(t *testing.T) {
	t.Parallel()
	ca := caForTest(t)
	for _, tc := range []struct {
		name      string
		discovery string
		policy    bool
	}{
		{"1.36", `{"kind":"APIResourceList","resources":[{"name":"mutatingadmissionpolicies","kind":"MutatingAdmissionPolicy"}]}`, true},
		{"1.35", `{"kind":"APIResourceList","resources":[{"name":"validatingadmissionpolicies","kind":"ValidatingAdmissionPolicy"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			kind := "cloudburrow-x-gke-a"
			if err := os.MkdirAll(filepath.Join(dir, kind), 0o700); err != nil {
				t.Fatal(err)
			}
			r := &caRunner{namespaces: "default/u1\nkube-system/u2\nkube-public/u3\nteam-a/u4\n", discovery: tc.discovery}
			g := &GKE{Dir: dir, Runner: r}
			st := &GoogleAPIsCA{}
			if err := g.SetGoogleAPIsCA(context.Background(), kind, ca, st); err != nil {
				t.Fatalf("SetGoogleAPIsCA: %v", err)
			}
			joined := strings.Join(r.calls, "\n")
			for _, ns := range []string{"default", "team-a"} {
				if !strings.Contains(joined, "-n "+ns+" apply --server-side --force-conflicts --field-manager cloudburrow -f") {
					t.Errorf("no ConfigMap applied in %s:\n%s", ns, joined)
				}
			}
			for _, ns := range []string{"kube-system", "kube-public"} {
				if strings.Contains(joined, "-n "+ns+" apply") {
					t.Errorf("a ConfigMap was applied in %s", ns)
				}
			}
			policyApply := "apply -f " + filepath.Join(dir, kind, workloadca.PolicyName+"-policy.yaml")
			if got := strings.Contains(joined, policyApply); got != tc.policy || st.Policy != tc.policy || st.NoPolicy == tc.policy {
				t.Errorf("policy applied %v, state %+v; want %v", got, st, tc.policy)
			}
			// Again, with a namespace made since and one made again: only
			// they get the ConfigMap, and nothing else is read or applied.
			r.calls = nil
			r.namespaces = "default/u1\nteam-a/u9\nteam-b/u5\n"
			if err := g.SetGoogleAPIsCA(context.Background(), kind, ca, st); err != nil {
				t.Fatal(err)
			}
			joined = strings.Join(r.calls, "\n")
			if strings.Count(joined, " apply --server-side") != 2 || !strings.Contains(joined, "-n team-a apply") || !strings.Contains(joined, "-n team-b apply") ||
				strings.Contains(joined, "--raw") {
				t.Errorf("the second round:\n%s", joined)
			}
		})
	}
	if err := (&GKE{Dir: t.TempDir(), Runner: &caRunner{}}).SetGoogleAPIsCA(context.Background(), "other", ca, &GoogleAPIsCA{}); err == nil {
		t.Error("a cluster not ours was set")
	}
}

// metaNodesRunner answers `kind get nodes` with its nodes.
type metaNodesRunner struct {
	calls []string
	nodes string
}

func (r *metaNodesRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	if name == "kind" {
		return r.nodes, nil
	}
	return "", nil
}

// ServeMetadata (#2689): each node of a GKE cluster runs MetadataNodeScript
// once with the instance's metadata address, a node added since gets it
// too, and a cluster not ours is refused. The cluster's DNS then answers
// metadata.google.internal with 169.254.169.254 beside the relay's names,
// and the rest of google.internal NXDOMAIN.
func TestGKEServeMetadata2689(t *testing.T) {
	t.Parallel()
	r := &metaNodesRunner{nodes: "cloudburrow-x-gke-a-control-plane\n"}
	g := &GKE{Dir: t.TempDir(), Runner: r}
	done := map[string]bool{}
	if err := g.ServeMetadata(context.Background(), "cloudburrow-x-gke-a", "192.168.65.254:24555", "/state/metadata-relay/cloudburrow-x-gke-a.token", done); err != nil {
		t.Fatal(err)
	}
	r.nodes = "cloudburrow-x-gke-a-control-plane cloudburrow-x-gke-a-worker\n"
	if err := g.ServeMetadata(context.Background(), "cloudburrow-x-gke-a", "192.168.65.254:24555", "/state/metadata-relay/cloudburrow-x-gke-a.token", done); err != nil {
		t.Fatal(err)
	}
	var execs []string
	copied := map[string]bool{}
	for _, c := range r.calls {
		// The node's relay token (#3388) is copied from its file, never
		// on a command line, before the script runs.
		if strings.HasPrefix(c, "docker cp ") {
			f := strings.Fields(c)
			if len(f) != 4 || f[2] != "/state/metadata-relay/cloudburrow-x-gke-a.token" || !strings.HasSuffix(f[3], ":"+MetadataRelayTokenPath) {
				t.Errorf("not the token file to the node: %s", c)
			}
			copied[strings.TrimSuffix(f[3], ":"+MetadataRelayTokenPath)] = true
		}
		if strings.HasPrefix(c, "docker exec ") && strings.Contains(c, " sh -c ") {
			if !copied[strings.Fields(c)[2]] {
				t.Errorf("the script ran on %s before its token was copied", strings.Fields(c)[2])
			}
			if !strings.HasSuffix(c, " sh 192.168.65.254:24555 ") || !strings.Contains(c, "CLOUDBURROW-METADATA") {
				t.Errorf("not the metadata script to the address: %.120s", c)
			}
			execs = append(execs, strings.Fields(c)[2])
		}
	}
	if strings.Join(execs, ",") != "cloudburrow-x-gke-a-control-plane,cloudburrow-x-gke-a-worker" {
		t.Errorf("the script ran on %v; want each node once", execs)
	}
	if err := g.ServeMetadata(context.Background(), "other", "192.168.65.254:24555", "/t", done); err == nil {
		t.Error("a cluster not ours was set")
	}
	lines := strings.Join(gkeGoogleAPIs("10.96.44.7"), "\n")
	for _, want := range []string{`match "(?i)^metadata\.google\.internal\.$"`, `answer "{{ .Name }} 30 IN A 169.254.169.254"`,
		"template ANY ANY google.internal {\n    rcode NXDOMAIN\n}"} {
		if !strings.Contains(lines, want) {
			t.Errorf("the GKE templates lack %q:\n%s", want, lines)
		}
	}
	if strings.Contains(strings.Join(gkeGoogleAPIs(""), "\n"), "169.254.169.254") {
		t.Error("metadata.google.internal is answered before the relay's Service exists")
	}
}
