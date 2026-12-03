package main

import "testing"

// TestAuthorityAPI (#2357 round 3): a gRPC call's :authority names the
// API by its googleapis.com host's first label, with or without a port
// or the mTLS host; the port's own address names none.
func TestAuthorityAPI(t *testing.T) {
	for in, want := range map[string]string{
		"servicedirectory.googleapis.com":          "servicedirectory",
		"servicedirectory.googleapis.com:443":      "servicedirectory",
		"servicedirectory.mtls.googleapis.com:443": "servicedirectory",
		"NetworkSecurity.googleapis.com.":          "networksecurity",
		"127.0.0.1:20443":                          "",
		"localhost:20443":                          "",
		"[::1]:20443":                              "",
		"servicedirectory.example.com":             "",
	} {
		if got := authorityAPI(in); got != want {
			t.Errorf("authorityAPI(%q) = %q, want %q", in, got, want)
		}
	}
}
