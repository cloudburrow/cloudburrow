package beamrun

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRelayUpstreamTLS (#2266): a Firestore with MongoDB compatibility
// host's route (";tls") is answered with the job CA's certificate for
// that name and relayed to its target over TLS, verified with the
// endpoint's own CA (tls/upstream-ca.pem); a target whose certificate is
// of another CA is not relayed to.
func TestRelayUpstreamTLS(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is not on PATH: the relay runs in Python: %v", err)
	}
	const host = "0123abcd.nam5.firestore.goog"
	dir := t.TempDir()
	tlsDir := filepath.Join(dir, "tls")
	if err := writeRelayTLS(tlsDir, "127.0.0.1", host); err != nil {
		t.Fatal(err)
	}
	// The instance's endpoint: a server certificate of its own CA, and a
	// stranger with another's.
	endpoint := func(name string) (string, []byte) {
		d := filepath.Join(dir, name)
		if err := writeRelayTLS(d, "127.0.0.1"); err != nil {
			t.Fatal(err)
		}
		cert, err := tls.LoadX509KeyPair(filepath.Join(d, "cert.pem"), filepath.Join(d, "key.pem"))
		if err != nil {
			t.Fatal(err)
		}
		l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					line, _ := bufio.NewReader(c).ReadString('\n')
					_, _ = io.WriteString(c, "endpoint:"+line)
				}()
			}
		}()
		ca, err := os.ReadFile(filepath.Join(d, "ca.pem"))
		if err != nil {
			t.Fatal(err)
		}
		return l.Addr().String(), ca
	}
	good, goodCA := endpoint("good")
	bad, _ := endpoint("bad")
	if err := os.WriteFile(filepath.Join(tlsDir, "upstream-ca.pem"), goodCA, 0o644); err != nil {
		t.Fatal(err)
	}
	free := func() int {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().(*net.TCPAddr).Port
	}
	p1, p2 := free(), free()
	src, err := assets.ReadFile("assets/relay.py")
	if err != nil {
		t.Fatal(err)
	}
	relay := filepath.Join(dir, "relay.py")
	if err := os.WriteFile(relay, src, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, "-I", relay,
		fmt.Sprintf("127.0.0.1:%d+tls@%s=%s;tls", p1, host, good),
		fmt.Sprintf("127.0.0.1:%d+tls@%s=%s;tls", p2, host, bad))
	cmd.Env = append(os.Environ(), "CB_RELAY_TLS_DIR="+tlsDir)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); strings.TrimSpace(line) != "ready" {
		t.Fatalf("the relay printed %q, want ready", line)
	}
	jobCA, _ := os.ReadFile(filepath.Join(tlsDir, "ca.pem"))
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(jobCA)
	call := func(port int) (string, error) {
		c, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", fmt.Sprintf("127.0.0.1:%d", port),
			&tls.Config{ServerName: host, RootCAs: roots})
		if err != nil {
			return "", err
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c, "hello\n"); err != nil {
			return "", err
		}
		b, err := io.ReadAll(c)
		return string(b), err
	}
	if got, err := call(p1); got != "endpoint:hello\n" {
		t.Errorf("through the relay to the endpoint = %q, %v; want endpoint:hello", got, err)
	}
	if got, _ := call(p2); got != "" {
		t.Errorf("an endpoint of another CA answered %q through the relay; want nothing", got)
	}
}

// TestFirestoreMongoHosts (#2266): the databases FirestoreMongo answers
// for a job's project are Google hosts of the job (resolved to the relay,
// named by its certificate) answered by the instance's endpoint, whose CA
// is written for the relay; with no endpoint served there are none.
func TestFirestoreMongoHosts(t *testing.T) {
	dir := t.TempDir()
	var asked string
	d := &Docker{FirestoreMongo: func(project string) ([]string, []byte) {
		asked = project
		return []string{"u1.nam5.firestore.goog"}, []byte("CA")
	}}
	live := map[string]string{"storage": "h:1", "firestore-mongodb": "h:9026"}
	if err := d.firestoreMongo("p1", dir, live); err != nil {
		t.Fatal(err)
	}
	if asked != "p1" {
		t.Errorf("asked for project %q, want p1", asked)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "tls", "upstream-ca.pem")); err != nil || string(b) != "CA" {
		t.Errorf("upstream-ca.pem = %q, %v", b, err)
	}
	hosts := jobGoogleHosts(live)
	if !strings.Contains(strings.Join(hosts, ","), "u1.nam5.firestore.goog") || strings.Contains(strings.Join(hosts, ","), "firestore-mongodb-host") {
		t.Errorf("jobGoogleHosts = %v, want u1.nam5.firestore.goog", hosts)
	}
	if got := googleHostTarget(live, "u1.nam5.firestore.goog"); got != "h:9026" {
		t.Errorf("its target = %q, want the endpoint h:9026", got)
	}
	if got := googleHostTarget(live, "storage.googleapis.com"); got != "h:1" {
		t.Errorf("storage.googleapis.com's target = %q", got)
	}
	none := map[string]string{"storage": "h:1"}
	if err := d.firestoreMongo("p1", t.TempDir(), none); err != nil || len(none) != 1 {
		t.Errorf("without the endpoint: %v, %v", none, err)
	}
}
