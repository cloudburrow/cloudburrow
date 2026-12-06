package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// GET /api/myip (#2548) answers the request's source address, and whether
// it is IPv4, for Use my IP.
func TestMyIP2548(t *testing.T) {
	s := &Server{}
	for remote, want := range map[string]struct {
		ip   string
		ipv4 bool
	}{
		"127.0.0.1:5555":          {"127.0.0.1", true},
		"[::ffff:203.0.113.9]:80": {"203.0.113.9", true},
		"[2001:db8::1]:443":       {"2001:db8::1", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/api/myip", nil)
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		s.handleMyIP(w, r)
		var got struct {
			IP   string `json:"ip"`
			IPv4 bool   `json:"ipv4"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.IP != want.ip || got.IPv4 != want.ipv4 {
			t.Errorf("%s: %s, %v; want %+v", remote, w.Body.String(), err, want)
		}
	}
}
