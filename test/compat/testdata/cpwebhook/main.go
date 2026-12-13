// Command cpwebhook is TestGKEControlPlaneToNodesUnderTheFirewall2563's
// admission webhook: it serves HTTPS on :8443 with /tls/tls.crt and
// /tls/tls.key and allows every AdmissionReview it is sent at /validate.
// It makes no outgoing connection.
package main

import (
	"encoding/json"
	"log"
	"net/http"
)

func main() {
	http.HandleFunc("/validate", func(w http.ResponseWriter, r *http.Request) {
		var review map[string]any
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req, _ := review["request"].(map[string]any)
		log.Printf("admission review %v from %s", req["uid"], r.RemoteAddr)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "admission.k8s.io/v1",
			"kind":       "AdmissionReview",
			"response":   map[string]any{"uid": req["uid"], "allowed": true},
		})
	})
	log.Print("cpwebhook listening on :8443")
	log.Fatal(http.ListenAndServeTLS(":8443", "/tls/tls.crt", "/tls/tls.key", nil))
}
