package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeUpstream is the relay's dial in the tests: nothing leaves the
// machine. Each dial is recorded and answered by an echo of what the
// client sends, after a greeting naming the address.
type fakeUpstream struct {
	mu     sync.Mutex
	dialed []string
}

func (f *fakeUpstream) dial(_ context.Context, _, addr string) (net.Conn, error) {
	f.mu.Lock()
	f.dialed = append(f.dialed, addr)
	f.mu.Unlock()
	if strings.HasPrefix(addr, "files.pythonhosted.org") {
		return nil, errors.New("no route (the test's)")
	}
	a, b := net.Pipe()
	go func() {
		defer b.Close()
		fmt.Fprintf(b, "hello from %s\n", addr)
		_, _ = io.Copy(b, b)
	}()
	return a, nil
}

func (f *fakeUpstream) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.dialed...)
}

func startTestRelay(t *testing.T) (addr string, up *fakeUpstream, lines func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	up = &fakeUpstream{}
	var mu sync.Mutex
	var log []string
	r := &relay{allow: relayHosts, dial: up.dial, logf: func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, "1 "+fmt.Sprintf(format, args...))
	}}
	go r.serve(ln)
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String(), up, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), log...)
	}
}

// ask sends one raw request to the relay and returns its status line and
// the first line after it (the upstream's greeting, through a tunnel).
func ask(t *testing.T, addr, request string) (status, next string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, request); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("%q: %v", request, err)
	}
	status = resp.Status
	if resp.StatusCode == http.StatusOK {
		next, _ = br.ReadString('\n')
	}
	return status, strings.TrimSpace(next)
}

// The relay carries CONNECT to port 443 of a listed host, and refuses,
// before dialling anything, every other host (a Google one above all),
// port and method, logging each request.
func TestRelayAllowsTheListedHostsAndRefusesTheRest(t *testing.T) {
	addr, up, lines := startTestRelay(t)

	for _, host := range []string{"pypi.org", "download.pytorch.org", "huggingface.co", "us.aws.cdn.hf.co", "HuggingFace.co"} {
		status, greeting := ask(t, addr, "CONNECT "+host+":443 HTTP/1.1\r\nHost: "+host+":443\r\n\r\n")
		if !strings.HasPrefix(status, "200") || greeting != "hello from "+host+":443" {
			t.Errorf("CONNECT %s:443 = %q, %q; want 200 and the tunnel", host, status, greeting)
		}
	}
	refused := map[string]string{
		"CONNECT storage.googleapis.com:443 HTTP/1.1\r\nHost: storage.googleapis.com:443\r\n\r\n": "403",
		"CONNECT oauth2.googleapis.com:443 HTTP/1.1\r\nHost: oauth2.googleapis.com:443\r\n\r\n":   "403",
		"CONNECT huggingface.co.example:443 HTTP/1.1\r\nHost: huggingface.co.example:443\r\n\r\n": "403",
		"CONNECT evil.huggingface.co:443 HTTP/1.1\r\nHost: evil.huggingface.co:443\r\n\r\n":       "403", // exact hosts, no suffixes
		"CONNECT pypi.org:22 HTTP/1.1\r\nHost: pypi.org:22\r\n\r\n":                               "403",
		"CONNECT 140.82.112.3:443 HTTP/1.1\r\nHost: 140.82.112.3:443\r\n\r\n":                     "403",
		"CONNECT 199.36.153.9:443 HTTP/1.1\r\nHost: 199.36.153.9:443\r\n\r\n":                     "403",
		"GET http://pypi.org/simple/ HTTP/1.1\r\nHost: pypi.org\r\n\r\n":                          "405",
		"GET / HTTP/1.1\r\nHost: pypi.org\r\n\r\n":                                                "405",
	}
	for req, want := range refused {
		if status, _ := ask(t, addr, req); !strings.HasPrefix(status, want) {
			t.Errorf("%q = %q, want %s", strings.SplitN(req, "\r\n", 2)[0], status, want)
		}
	}
	for _, d := range up.list() {
		if host, _, _ := net.SplitHostPort(d); !relayHosts[strings.ToLower(host)] {
			t.Errorf("the relay dialled %s, which is not on its list", d)
		}
	}
	// A listed host that cannot be reached is a 502, not a refusal.
	if status, _ := ask(t, addr, "CONNECT files.pythonhosted.org:443 HTTP/1.1\r\nHost: files.pythonhosted.org:443\r\n\r\n"); !strings.HasPrefix(status, "502") {
		t.Errorf("an unreachable listed host = %q, want 502", status)
	}

	relayed, refusedLines, other := relayLines([]byte(strings.Join(lines(), "\n")))
	if len(relayed) != 5 || len(refusedLines) != len(refused) || len(other) != 1 {
		t.Fatalf("relay.log: %d RELAYED, %d REFUSED, %d other, want 5, %d, 1:\n%s", len(relayed), len(refusedLines), len(other), len(refused), strings.Join(lines(), "\n"))
	}
	joined := strings.Join(refusedLines, "\n")
	for _, want := range []string{"storage.googleapis.com:443 (a Google host) from 127.0.0.1", "evil.huggingface.co:443 (not on the list)",
		"pypi.org:22 (not port 443)", "GET pypi.org (not CONNECT)", "199.36.153.9:443 (a Google host)"} {
		if !strings.Contains(joined, want) {
			t.Errorf("relay.log has no REFUSED line with %q:\n%s", want, joined)
		}
	}
}

// No Google host is on the relay's list, whatever is added to it later.
func TestRelayListHasNoGoogleHost(t *testing.T) {
	for h := range relayHosts {
		if isGoogle("EGRESS dns "+h) || h != strings.ToLower(h) || strings.HasPrefix(h, "*") {
			t.Errorf("relayHosts has %q: a Google host, or not an exact lower-case name", h)
		}
	}
}

// check fails the run on a request the relay refused, and prints what it
// carried without failing.
func TestCheckFailsOnARefusedRelayRequest(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "relay.log"), []byte("1 RELAYED pypi.org:443 from 10.244.0.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	err := check(context.Background(), "cloudburrow-kbtest-none", dir, &out)
	if err == nil || strings.Contains(err.Error(), "relay refused") {
		t.Fatalf("check with a RELAYED line: %v (want only the watch's absence)", err)
	}
	if !strings.Contains(out.String(), "RELAYED 1 RELAYED pypi.org:443") {
		t.Errorf("check did not print the relayed line:\n%s", out.String())
	}
	if err := os.WriteFile(filepath.Join(dir, "relay.log"), []byte("1 RELAYED pypi.org:443 from 10.244.0.9\n2 REFUSED CONNECT storage.googleapis.com:443 (a Google host) from 10.244.0.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err = check(context.Background(), "cloudburrow-kbtest-none", dir, &out)
	if err == nil || !strings.Contains(err.Error(), "1 requests the Model Garden relay refused") || !strings.Contains(err.Error(), "storage.googleapis.com:443") {
		t.Errorf("check with a REFUSED line: %v", err)
	}
}

// The sink answers a cluster Service's <service>.<namespace>, asked as
// itself (the end of an AAAA search walk), NXDOMAIN and unlogged, once the
// names file lists it; any other name is logged as before.
func TestSinkAnswersClusterServiceNamesNXDOMAIN(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the sink is built for linux (SO_MARK)")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "sink")
	build := exec.Command("go", "build", "-o", bin, "../../compat/testdata/egress/sink")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the sink: %v %s", err, out)
	}
	free := func(network string) string {
		if network == "udp" {
			pc, err := net.ListenPacket("udp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer pc.Close()
			return pc.LocalAddr().String()
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		return ln.Addr().String()
	}
	names := filepath.Join(dir, "cluster-names")
	logPath := filepath.Join(dir, "egress.log")
	dnsAddr := free("udp")
	cmd := exec.Command(bin, "-log", logPath, "-ready", filepath.Join(dir, "ready"), "-dns-listen", dnsAddr,
		"-tcp-listen", free("tcp"), "-udp-listen", free("udp"), "-dns-nxdomain-names-file", names)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(dir, "ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sink did not come up")
		}
	}
	query := func(name string, qtype uint16) byte {
		t.Helper()
		q := []byte{0x12, 0x34, 1, 0, 0, 1, 0, 0, 0, 0, 0, 0}
		for _, l := range strings.Split(name, ".") {
			q = append(append(q, byte(len(l))), l...)
		}
		q = binary.BigEndian.AppendUint16(append(q, 0), qtype)
		q = binary.BigEndian.AppendUint16(q, 1)
		c, err := net.Dial("udp", dnsAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(3 * time.Second))
		if _, err := c.Write(q); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 512)
		n, err := c.Read(buf)
		if err != nil || n < 4 {
			t.Fatalf("query %s: %v", name, err)
		}
		return buf[3] & 0x0f
	}
	const kourier = "net-kourier-controller.knative-serving"
	if rcode := query(kourier, 28); rcode != 0 {
		t.Errorf("%s AAAA before the names file: rcode %d, want 0 (logged)", kourier, rcode)
	}
	if err := os.WriteFile(names, []byte(kourier+"\nkubernetes.default\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{kourier, "Kubernetes.Default"} {
		if rcode := query(name, 28); rcode != 3 {
			t.Errorf("%s AAAA with the names file: rcode %d, want 3 (NXDOMAIN)", name, rcode)
		}
	}
	if rcode := query("storage.googleapis.com", 28); rcode != 0 {
		t.Errorf("storage.googleapis.com AAAA: rcode %d, want 0 (logged)", rcode)
	}
	time.Sleep(200 * time.Millisecond)
	b, _ := os.ReadFile(logPath)
	got := string(b)
	if strings.Count(got, kourier) != 1 || strings.Contains(strings.ToLower(got), "kubernetes.default") || !strings.Contains(got, "storage.googleapis.com type 28") {
		t.Errorf("the sink's log:\n%s\nwant kourier's first query only, and the Google one", got)
	}
}
