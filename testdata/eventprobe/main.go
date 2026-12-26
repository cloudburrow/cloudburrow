// Command eventprobe is the Cloud Run fixture of the event trigger tests
// (#1414): it records every CloudEvent POSTed to it, its ce-* headers, its
// Authorization header and its data, and GET /events answers them as JSON.
// PROBE_STDOUT and PROBE_STDERR, when set, are written to standard output
// and standard error as it starts: the Kubernetes Engine logging test's
// lines (#2100). PROBE_TICK, when set, is written to standard output as
// PROBE_TICK-1, PROBE_TICK-2, ... every half second from then on: the
// lines the logging agent must ship across a CLI restart.
// GET /lookup?name=NAME resolves NAME as the pod's own resolver does
// (/etc/resolv.conf, so the cluster's CoreDNS) and answers
// {"addrs": [...], "error": "..."}: Cloud DNS's private zones seen from a
// Kubernetes Engine pod (#2350); GET /lookup?addr=IP looks the address's
// names up the same way (PTR, round 3).
// PROBE_DIR, when set, is a directory, a mounted volume: POST /store/NAME
// writes the request's body to its file NAME, and GET /store/NAME answers
// it. An event delivered to /store/NAME is so kept in the volume, for the
// upgrade test (#3443).
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type event struct {
	Headers map[string]string `json:"headers"`
	Data    string            `json:"data"`
	// Path is the request's path: an Eventarc trigger's destination can
	// name one (#1877).
	Path string `json:"path"`
	// DataBase64 is the data as sent, for a binary one: Firestore's
	// events are protobuf (#1877).
	DataBase64 string `json:"dataBase64"`
}

func main() {
	if v := os.Getenv("PROBE_STDOUT"); v != "" {
		fmt.Fprintln(os.Stdout, v)
	}
	if v := os.Getenv("PROBE_STDERR"); v != "" {
		fmt.Fprintln(os.Stderr, v)
	}
	if v := os.Getenv("PROBE_TICK"); v != "" {
		go func() {
			for n := 1; ; n++ {
				fmt.Fprintf(os.Stdout, "%s-%d\n", v, n)
				time.Sleep(500 * time.Millisecond)
			}
		}()
	}
	var mu sync.Mutex
	var events []event
	http.HandleFunc("/events", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(events)
	})
	http.HandleFunc("/lookup", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		var addrs []string
		var err error
		if a := r.URL.Query().Get("addr"); a != "" {
			addrs, err = net.DefaultResolver.LookupAddr(ctx, a)
		} else {
			addrs, err = net.DefaultResolver.LookupHost(ctx, r.URL.Query().Get("name"))
		}
		out := map[string]any{"addrs": addrs}
		if err != nil {
			out["error"] = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	// The pod's resolver configuration (#2350, round 7: Cloud DNS for
	// GKE's nameserver and search path).
	http.HandleFunc("/resolvconf", func(w http.ResponseWriter, r *http.Request) {
		b, err := os.ReadFile("/etc/resolv.conf")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(b)
	})
	if dir := os.Getenv("PROBE_DIR"); dir != "" {
		http.HandleFunc("/store/{name}", func(w http.ResponseWriter, r *http.Request) {
			file := filepath.Join(dir, filepath.Base(r.PathValue("name")))
			var b []byte
			var err error
			if r.Method == http.MethodPost {
				if b, err = io.ReadAll(r.Body); err == nil {
					err = os.WriteFile(file, b, 0o644)
				}
			} else {
				b, err = os.ReadFile(file)
			}
			if err != nil {
				log.Print(err)
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(b)
		})
	}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST a CloudEvent", http.StatusMethodNotAllowed)
			return
		}
		b, _ := io.ReadAll(r.Body)
		e := event{Headers: map[string]string{}, Data: string(b), Path: r.URL.Path, DataBase64: base64.StdEncoding.EncodeToString(b)}
		for k, v := range r.Header {
			if lk := strings.ToLower(k); strings.HasPrefix(lk, "ce-") || lk == "authorization" || lk == "content-type" {
				e.Headers[lk] = strings.Join(v, ",")
			}
		}
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/fail") {
			// A destination that fails every delivery, for the
			// dead-letter tests (#1997): recorded, then refused.
			http.Error(w, "this path fails every event", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Fatal(http.ListenAndServe(":"+port, nil))
}
