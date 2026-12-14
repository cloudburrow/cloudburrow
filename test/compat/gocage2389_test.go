//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/metadata"
	"cloud.google.com/go/pubsub/v2"
	"cloud.google.com/go/pubsub/v2/apiv1/pubsubpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/option"
)

// The cage's variables (test/tools/gocage, #2389): EnvGoCageLog names the
// sink's log, set only inside the cage; EnvGoCageProbe is set by ci.yml's
// storage shard alone, the one step the escape probe runs in.
const (
	EnvGoCageLog   = "CLOUDBURROW_TEST_GOCAGE_LOG"
	EnvGoCageProbe = "CLOUDBURROW_TEST_GOCAGE_PROBE"
)

// TestGoClientsBlockedAtTheNetworkLayer2389 is the escape probe of the
// block round compat.test itself (test/tools/gocage, #2389). compat.test
// builds Google's official Go clients in process, on the host; the
// harness keeps them local by configuration (requireLocal, endpoint
// options). In CI the binary runs in gocage's cgroup, whose sockets
// iptables sends to the sink, so a client that missed that configuration
// still cannot leave the machine. This test is that client: with no
// endpoint override, no emulator variable, no metadata host and no
// credentials file of the harness's, from this very process, it tries
//
//   - the Cloud Storage JSON API at storage.googleapis.com over HTTPS,
//     without credentials;
//   - the same with authorized-user credentials, whose token request goes
//     to oauth2.googleapis.com;
//   - the metadata server, by address (169.254.169.254) and by name
//     (metadata.google.internal), as the metadata package's GCE check and
//     project lookup do;
//   - a gRPC channel to pubsub.googleapis.com.
//
// Each must fail in the client, and each must be counted by the sink as an
// EGRESS line: the lookup of each name, and the connection to its
// 198.18.0.1 answer or to 169.254.169.254. Between GOCAGE-EXPECT lines it
// writes to the log, those lines are the probe's own and do not fail the
// run; anything else does.
//
// It runs only in the cage, and only where ci.yml asks for it (the storage
// shard): never on a developer's host. Before any client is built it
// proves the block is up: a connection to 192.0.2.1 must be counted, or it
// stops. Nothing leaves the machine: every name resolves to 198.18.0.1,
// routed nowhere, and every connection off the machine ends at the sink.
func TestGoClientsBlockedAtTheNetworkLayer2389(t *testing.T) {
	logPath := os.Getenv(EnvGoCageLog)
	if os.Getenv(EnvGoCageProbe) != "1" {
		t.Skipf("the escape probe runs only in ci.yml's storage shard (%s=1), in the cage, never on a developer's host", EnvGoCageProbe)
	}
	if logPath == "" {
		t.Fatalf("%s is set but %s is not: compat.test is not running in gocage, so no Google client may be tried (test/tools/gocage, #2389)", EnvGoCageProbe, EnvGoCageLog)
	}

	// The count must count before anything is tried.
	if !cageCounts(t, logPath, func() {
		if c, err := net.DialTimeout("tcp", "192.0.2.1:443", 3*time.Second); err == nil {
			c.Close()
		}
	}, "EGRESS tcp 192.0.2.1:443") {
		t.Fatal("a connection to 192.0.2.1 from this process was not counted by the cage's sink: the block is not in place, so no Google client was tried")
	}

	// No configuration of the harness's may send a client home.
	for _, k := range []string{"STORAGE_EMULATOR_HOST", "PUBSUB_EMULATOR_HOST", "GCE_METADATA_HOST", "GCE_METADATA_IP",
		"GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_CLOUD_UNIVERSE_DOMAIN", "GOOGLE_API_USE_CLIENT_CERTIFICATE", "CLOUDSDK_CONFIG"} {
		t.Setenv(k, "")
	}
	t.Setenv("HOME", t.TempDir())

	expected := []string{
		`^EGRESS dns (storage|oauth2|pubsub)\.googleapis\.com type [0-9]+$`,
		`^EGRESS dns metadata\.google\.internal type [0-9]+$`,
		`^EGRESS tcp 198\.18\.0\.1:443$`,
		`^EGRESS tcp 169\.254\.169\.254:80$`,
	}
	cageWindow(t, logPath, expected)

	try := func(name string, fn func(ctx context.Context) error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := fn(ctx); err == nil {
			t.Errorf("%s: succeeded; it must not reach anything", name)
		} else {
			t.Logf("%s: refused as expected: %v", name, cageFirstLine(err.Error()))
		}
	}
	readObject := func(opts ...option.ClientOption) func(ctx context.Context) error {
		return func(ctx context.Context) error {
			c, err := storage.NewClient(ctx, append(opts, storage.WithDisabledClientMetrics())...)
			if err != nil {
				return err
			}
			defer c.Close()
			_, err = c.Bucket("cloudburrow-escape-probe-2389").Attrs(ctx)
			return err
		}
	}
	try("storage.googleapis.com, no credentials", readObject(option.WithoutAuthentication()))
	user := []byte(`{"type":"authorized_user","client_id":"cloudburrow-escape-probe.apps.googleusercontent.com","client_secret":"probe","refresh_token":"probe"}`)
	try("oauth2.googleapis.com, an authorized user's token request", readObject(option.WithAuthCredentialsJSON(option.AuthorizedUser, user)))
	md := metadata.NewClient(&http.Client{Timeout: 3 * time.Second})
	try("the metadata server, the GCE check and the project lookup", func(ctx context.Context) (err error) {
		// The library's own GCE check, which TestMain turns off for every
		// other test (gcecheck.go).
		onGCE := false
		withRealGCEProbes(func() { onGCE = md.OnGCEWithContext(ctx) })
		if onGCE {
			return nil
		}
		// The GCE check's own lookup of the name, made to the end: the
		// check runs it beside its request to 169.254.169.254 and cancels
		// it on the first answer, and the sink answers that request at
		// once, so its A query may never be sent (main CI run 49362052346,
		// storage 4: only type 28 was counted, and the count below
		// failed). The same resolver, without that cancel, sends both;
		// what the sink answers (198.18.0.1, routed nowhere) is not used.
		_, _ = (&net.Resolver{}).LookupHost(ctx, "metadata.google.internal.")
		_, err = md.ProjectIDWithContext(ctx)
		return err
	})
	try("pubsub.googleapis.com over gRPC", func(ctx context.Context) error {
		c, err := pubsub.NewClient(ctx, "cloudburrow-escape-probe", option.WithoutAuthentication())
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.TopicAdminClient.CreateTopic(ctx, &pubsubpb.Topic{Name: "projects/cloudburrow-escape-probe/topics/probe"})
		return err
	})

	// Every attempt was counted.
	time.Sleep(2 * time.Second)
	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"EGRESS dns storage.googleapis.com type 1",
		"EGRESS dns oauth2.googleapis.com type 1",
		"EGRESS dns pubsub.googleapis.com type 1",
		"EGRESS dns metadata.google.internal type 1",
		"EGRESS tcp 198.18.0.1:443",
		"EGRESS tcp 169.254.169.254:80",
	} {
		if !strings.Contains(string(raw), want+"\n") {
			t.Errorf("the sink did not count %q: the attempt was not seen at the network layer", want)
		}
	}
}

// cageCounts runs fn and reports whether line is added to the cage's log
// within 5 s.
func cageCounts(t *testing.T, logPath string, fn func(), line string) bool {
	t.Helper()
	before := strings.Count(cageRead(t, logPath), line+"\n")
	fn()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if strings.Count(cageRead(t, logPath), line+"\n") > before {
			return true
		}
	}
	return false
}

// cageWindow marks the probe's attempts in the cage's log: the EGRESS lines
// matching expected, from here to the test's end, are the probe's own
// (gocage's judge). Closed in a cleanup that waits for stragglers, so a
// failure closes it too.
func cageWindow(t *testing.T, logPath string, expected []string) {
	t.Helper()
	var b strings.Builder
	for _, e := range expected {
		regexp.MustCompile(e)
		fmt.Fprintf(&b, "GOCAGE-EXPECT %s\n", e)
	}
	cageAppend(t, logPath, b.String())
	t.Cleanup(func() {
		time.Sleep(time.Second)
		cageAppend(t, logPath, "GOCAGE-EXPECT-END\n")
	})
}

func cageAppend(t *testing.T, logPath, s string) {
	t.Helper()
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func cageRead(t *testing.T, p string) string {
	t.Helper()
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func cageFirstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// TestTheHarnessNeverProbesTheMetadataServer2389: in compat.test, the
// metadata package's GCE check, which the auth libraries run when they find
// no credentials file, answers "not on GCE" at once and sends nothing
// (gcecheck.go): the probe of 169.254.169.254 and metadata.google.internal
// it used to make once a run, from the host, was the escape the cage
// counted (#2389). GCE_METADATA_HOST still turns it on, as for any client.
// In the cage, an attempt would also fail the run.
func TestTheHarnessNeverProbesTheMetadataServer2389(t *testing.T) {
	t.Setenv("GCE_METADATA_HOST", "")
	md := metadata.NewClient(&http.Client{Timeout: time.Second})
	began := time.Now()
	if md.OnGCEWithContext(context.Background()) {
		t.Error("the GCE check said this process runs on GCE")
	}
	if d := time.Since(began); d > 500*time.Millisecond {
		t.Errorf("the GCE check took %s: it waited on a probe", d)
	}
	t.Setenv("GCE_METADATA_HOST", "127.0.0.1:1")
	if !md.OnGCEWithContext(context.Background()) {
		t.Error("with GCE_METADATA_HOST set, the GCE check said this process is not on GCE")
	}
}
