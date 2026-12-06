package console

// Use my IP (#2548): Google's AlloyDB Authorized external networks has a
// "Use my IP" button that fills in "the IPv4 address of the client
// machine", and "isn't available for clients that use IPv6 addresses"
// (docs.cloud.google.com/alloydb/docs/connect-public-ip, re-read
// 2026-12-05). The client machine's address is the one this console's
// requests come from, as the instance's listeners see a direct connection
// from the same machine.

import (
	"net"
	"net/http"
)

// handleMyIP is GET /api/myip: {"ip": the request's source address,
// "ipv4": whether it is an IPv4 address}.
func (s *Server) handleMyIP(w http.ResponseWriter, r *http.Request) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ip": host, "ipv4": false})
		return
	}
	v4 := ip.To4() != nil
	if v4 {
		host = ip.To4().String()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ip": host, "ipv4": v4})
}
