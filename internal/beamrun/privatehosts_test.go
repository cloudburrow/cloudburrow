package beamrun

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestPrivateHostsAndPublicCAs (#2266 round 6): the private services'
// names resolve to their addresses in the job's containers (each once),
// and each distinct CA of theirs is written for the JVMs to trust.
func TestPrivateHostsAndPublicCAs(t *testing.T) {
	private := []PrivateService{
		{Name: "a", IP: "10.0.0.2", Port: 9092, Hosts: []string{"bootstrap.x"}, TrustCA: []byte("CA1")},
		{Name: "a mTLS", IP: "10.0.0.2", Port: 9192, TrustCA: []byte("CA1")},
		{Name: "b", IP: "10.0.0.3", Port: 9092, Hosts: []string{"broker-0.x", "bootstrap.x"}, TrustCA: []byte("CA2")},
		{Name: "sql", IP: "10.1.0.5", Port: 5432},
	}
	got := privateHostArgs(private)
	want := []string{"--add-host", "bootstrap.x:10.0.0.2", "--add-host", "broker-0.x:10.0.0.3"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("privateHostArgs = %q; want %q", got, want)
	}
	dir := t.TempDir()
	if err := writePublicCAs(dir, private); err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]string{"public-ca-0.pem": "CA1", "public-ca-1.pem": "CA2"} {
		b, err := os.ReadFile(filepath.Join(dir, "tls", f))
		if err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", f, b, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "tls", "public-ca-2.pem")); err == nil {
		t.Error("a third CA file was written")
	}
	empty := t.TempDir()
	if err := writePublicCAs(empty, private[3:]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(empty, "tls")); err == nil {
		t.Error("tls/ was made with no CA to write")
	}
}
