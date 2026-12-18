package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestJudge(t *testing.T) {
	log := strings.Join([]string{
		control,
		"EGRESS dns example.org type 1",
		"GOCAGE-EXPECT ^EGRESS dns storage\\.googleapis\\.com type [0-9]+$",
		"GOCAGE-EXPECT ^EGRESS tcp 198\\.18\\.0\\.1:443$",
		control,
		"EGRESS dns storage.googleapis.com type 1",
		"EGRESS tcp 198.18.0.1:443",
		"EGRESS dns oauth2.googleapis.com type 1", // in the window, but not expected
		"GOCAGE-EXPECT-END",
		"EGRESS tcp 198.18.0.1:443", // after the window
		"GOCAGE-EXPECT ^EGRESS tcp 169\\.254\\.169\\.254:80$",
		"EGRESS tcp 169.254.169.254:80", // an open window excuses nothing
		"",
	}, "\n")
	v := judge(log)
	if !v.control {
		t.Error("the control was not seen")
	}
	if want := []string{"EGRESS dns storage.googleapis.com type 1", "EGRESS tcp 198.18.0.1:443"}; !reflect.DeepEqual(v.expected, want) {
		t.Errorf("expected = %q, want %q", v.expected, want)
	}
	want := []string{"EGRESS dns example.org type 1", "EGRESS dns oauth2.googleapis.com type 1", "EGRESS tcp 198.18.0.1:443", "EGRESS tcp 169.254.169.254:80"}
	if !reflect.DeepEqual(v.escapes, want) {
		t.Errorf("escapes = %q, want %q", v.escapes, want)
	}
	if v := judge("EGRESS tcp 1.2.3.4:443\n"); v.control || len(v.escapes) != 1 {
		t.Errorf("a log without the control: %+v", v)
	}
}

func TestRejectedPackets(t *testing.T) {
	listing := `Chain CBGC-42 (1 references)
    pkts      bytes target     prot opt in     out     source               destination
     120     7200 RETURN     all  --  *      *       0.0.0.0/0            127.0.0.0/8
       0        0 RETURN     all  --  *      *       0.0.0.0/0            10.0.0.0/8
       3      180 DROP       all  --  *      *       0.0.0.0/0            224.0.0.0/4
       2      120 REJECT     tcp  --  *      *       0.0.0.0/0            0.0.0.0/0            reject-with tcp-reset
       1       84 REJECT     all  --  *      *       0.0.0.0/0            0.0.0.0/0            reject-with icmp-port-unreachable
`
	if n := rejectedPackets(listing); n != 3 {
		t.Errorf("rejectedPackets = %d, want 3", n)
	}
	if n := rejectedPackets(""); n != 0 {
		t.Errorf("rejectedPackets of nothing = %d", n)
	}
}

func TestCageEnv(t *testing.T) {
	in := []string{"PATH=/bin", "HTTPS_PROXY=http://p:3128", "https_proxy=x", "NO_PROXY=a", "GOPROXY=https://proxy.golang.org|direct",
		envInside + "=1", envCgroup + "=cg", envProxy + "=http://127.0.0.1:1", envLogPath + "=/old", "HOME=/h"}
	got := cageEnv(in, "http://127.0.0.1:5", "/tmp/egress.log")
	want := []string{"PATH=/bin", "HOME=/h", "GOPROXY=http://127.0.0.1:5", envLogPath + "=/tmp/egress.log"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("cageEnv = %q, want %q", got, want)
	}
}

func TestModuleRequest(t *testing.T) {
	for raw, want := range map[string]bool{
		"/cloud.google.com/go/storage/@v/list":        true,
		"/cloud.google.com/go/storage/@v/v1.70.0.zip": true,
		"/golang.org/x/net/@latest":                   true,
		"/sumdb/sum.golang.org/supported":             true,
		"/storage/v1/b/bucket":                        false,
		"/":                                           false,
		"/cloud.google.com/go/storage/@v/list?x=1":    false,
		"/a/@v/../../../storage/v1/b":                 false,
		"/token":                                      false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := moduleRequest(u); got != want {
			t.Errorf("moduleRequest(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestUpstreamProxy(t *testing.T) {
	for in, want := range map[string]string{
		"":                                "https://proxy.golang.org",
		"https://proxy.golang.org|direct": "https://proxy.golang.org",
		"direct":                          "",
		"off":                             "",
		"https://goproxy.example/,direct": "https://goproxy.example",
	} {
		if got := upstreamProxy(in); got != want {
			t.Errorf("upstreamProxy(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTally(t *testing.T) {
	got := tally([]string{"a", "b", "a", "c", "a", "b"})
	if want := []string{"a (x3)", "b (x2)", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("tally = %q, want %q", got, want)
	}
}

// TestRelay: the GOPROXY relay serves module requests from the caller's
// GOPROXY and refuses anything else.
func TestRelay(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "upstream "+r.URL.Path)
	}))
	defer up.Close()
	t.Setenv("GOPROXY", up.URL+",direct")
	c := &cage{}
	base, err := c.startRelay()
	if err != nil {
		t.Fatal(err)
	}
	defer c.relay.Close()
	get := func(path string) (int, string) {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get("/golang.org/x/net/@v/list"); code != 200 || body != "upstream /golang.org/x/net/@v/list" {
		t.Errorf("a module request: %d %q", code, body)
	}
	if code, _ := get("/storage/v1/b/x"); code != http.StatusNotFound {
		t.Errorf("a request that is not the module protocol: %d, want 404", code)
	}
	if resp, err := http.Post(base+"/golang.org/x/net/@v/list", "text/plain", nil); err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("a POST: %v %v", resp, err)
	} else {
		resp.Body.Close()
	}
	if n := c.fetched.Load(); n != 1 {
		t.Errorf("fetched = %d, want 1", n)
	}
}

// TestWatchLogPrintsEachAttemptAsItComes: the sink's lines, as they are
// appended, each once with the time; the control connection and other
// lines left out; a line cut mid-write printed once it is whole.
func TestWatchLogPrintsEachAttemptAsItComes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "egress.log")
	if err := os.WriteFile(path, []byte(control+"\nEGRESS dns example.org type 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	stop := watchLog(path, &out)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("GOCAGE-EXPECT x\nEGRESS tcp 198.18.0.1")
	time.Sleep(700 * time.Millisecond)
	_, _ = f.WriteString(":443\n")
	_ = f.Close()
	stop()
	got := out.String()
	for _, want := range []string{" seen: EGRESS dns example.org type 1\n", " seen: EGRESS tcp 198.18.0.1:443\n"} {
		if strings.Count(got, want) != 1 {
			t.Errorf("watchLog printed:\n%s\nwant %q once", got, want)
		}
	}
	if strings.Contains(got, "192.0.2.1") || strings.Contains(got, "GOCAGE-EXPECT") || strings.Count(got, "\n") != 2 {
		t.Errorf("watchLog printed more than the attempts:\n%s", got)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// selfNames are the names a resolver asks for the host's own: the name,
// its first label, and each under every search domain, once each.
func TestSelfNames(t *testing.T) {
	resolv := "# generated\nnameserver 127.0.0.53\noptions edns0 trust-ad\nsearch ec2.internal corp.example\n"
	got := strings.Join(selfNames("IP-10-0-138-214", resolv), ",")
	want := "ip-10-0-138-214,ip-10-0-138-214.ec2.internal,ip-10-0-138-214.corp.example"
	if got != want {
		t.Errorf("selfNames = %s, want %s", got, want)
	}
	got = strings.Join(selfNames("runner.ec2.internal.", "domain ec2.internal\n"), ",")
	want = "runner.ec2.internal,runner.ec2.internal.ec2.internal,runner"
	if got != want {
		t.Errorf("selfNames of a dotted name = %s, want %s", got, want)
	}
	if n := selfNames("", "search x\n"); n != nil {
		t.Errorf("selfNames of no name = %v", n)
	}
}

// TestZoneRules: the raw table puts every DNS query of the cage's, which
// the nat table sends to the sink whatever its server, and the sink's
// answers from its DNS port, in the cage's conntrack zone, never the
// host's 0 (#3234); and nothing else, so the sink's SO_ORIGINAL_DST and
// Docker's DNAT keep working in the host's zone.
func TestZoneRules(t *testing.T) {
	for _, pid := range []int{1, 2, 21316, 65534, 65535, 131069, 4194304} {
		if z := ctZone(pid); z < 1 || z > 65535 {
			t.Errorf("ctZone(%d) = %d, want 1 to 65535 (0 is the host's)", pid, z)
		}
	}
	raw, sinkSide := zoneRules(7, sinkPorts{dns: 40454, tcp: 40081, udp: 55177})
	if want := []string{"-p udp --dport 53 -j CT --zone 7", "-p tcp --dport 53 -j CT --zone 7"}; !reflect.DeepEqual(raw, want) {
		t.Errorf("raw = %q\nwant %q", raw, want)
	}
	if want := []string{"-p udp --sport 40454 -j CT --zone 7", "-p tcp --sport 40454 -j CT --zone 7"}; !reflect.DeepEqual(sinkSide, want) {
		t.Errorf("sinkSide = %q\nwant %q", sinkSide, want)
	}
}

// TestWatchLogLeavesTheProbesWindowOut: the escape probe's own attempts, in
// its GOCAGE-EXPECT window, use none of watchLog's lines, so an unexpected
// attempt after a probe that made more than watchLogMax is still printed
// with its time (main run 50400369367, #3234). One after the window closes
// is printed even when it matches.
func TestWatchLogLeavesTheProbesWindowOut(t *testing.T) {
	var log strings.Builder
	log.WriteString(control + "\nGOCAGE-EXPECT ^EGRESS dns storage\\.googleapis\\.com \n")
	for i := 0; i < 2*watchLogMax; i++ {
		log.WriteString("EGRESS dns storage.googleapis.com type 1\n")
	}
	log.WriteString("GOCAGE-EXPECT-END\nEGRESS dns runner.example type 1\nEGRESS dns storage.googleapis.com type 28\n")
	path := filepath.Join(t.TempDir(), "egress.log")
	if err := os.WriteFile(path, []byte(log.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	var out syncBuffer
	watchLog(path, &out)()
	got := out.String()
	for _, want := range []string{" seen: EGRESS dns runner.example type 1\n", " seen: EGRESS dns storage.googleapis.com type 28\n"} {
		if strings.Count(got, want) != 1 {
			t.Errorf("watchLog printed:\n%s\nwant %q once", got, want)
		}
	}
	if strings.Count(got, "\n") != 2 {
		t.Errorf("watchLog printed the probe's window:\n%s", got)
	}
}
