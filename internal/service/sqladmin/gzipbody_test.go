package sqladmin

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"testing"
)

// A body sent with Content-Encoding: gzip, as google-http-client sends
// generateEphemeralCert's (#2358), is inflated before it is decoded; a
// body that is not gzip is a 400.
func TestGzipRequestBody(t *testing.T) {
	var zb bytes.Buffer
	zw := gzip.NewWriter(&zb)
	_, _ = zw.Write([]byte(`{"public_key":"k","access_token":"t"}`))
	_ = zw.Close()
	r := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(zb.Bytes()))
	r.Header.Set("Content-Encoding", "gzip")
	r2, err := gunzipBody(r)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		PublicKey   string `json:"public_key"`
		AccessToken string `json:"access_token"`
	}
	if err := decode(r2, &v); err != nil || v.PublicKey != "k" || v.AccessToken != "t" || r2.Header.Get("Content-Encoding") != "" {
		t.Fatalf("decode = %+v, %v", v, err)
	}
	plain := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
	if got, err := gunzipBody(plain); err != nil || got != plain {
		t.Fatalf("a plain body: %v", err)
	}
	bad := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{}`)))
	bad.Header.Set("Content-Encoding", "gzip")
	if _, err := gunzipBody(bad); err == nil {
		t.Fatal("a body that is not gzip was accepted")
	}
}
