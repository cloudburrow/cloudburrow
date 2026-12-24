package bigqueryfront

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestStorageProxyForwardsToTheInstancesStorageOnly (#3413): the
// emulator's Cloud Storage proxy listens on loopback alone and sends every
// request, whatever it names, to the instance's Cloud Storage.
func TestStorageProxyForwardsToTheInstancesStorageOnly(t *testing.T) {
	var gotHost, gotPath string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost, gotPath = r.Host, r.URL.RequestURI()
		_, _ = io.WriteString(w, "object")
	}))
	t.Cleanup(up.Close)
	if _, err := serveStorageProxy("0.0.0.0:0", up.URL, t.Logf); err == nil {
		t.Fatal("the proxy listened beyond loopback")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	stop, err := serveStorageProxy(addr, up.URL, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	resp, err := http.Get("http://" + addr + "/storage/v1/b/b/o/x.parquet?alt=media")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "object" {
		t.Fatalf("through the proxy = %d %q", resp.StatusCode, body)
	}
	if gotHost != strings.TrimPrefix(up.URL, "http://") || gotPath != "/storage/v1/b/b/o/x.parquet?alt=media" {
		t.Errorf("Cloud Storage was asked %s%s; want its own host and the path as sent", gotHost, gotPath)
	}
}
