// Command goclient is the Go side of testdata/relayclients (#2689): a Cloud
// Run service whose official Cloud Storage client is built with no endpoint,
// credential or TLS option, as on Google Cloud, and reads CB_BUCKET/CB_OBJECT
// at storage.googleapis.com. The pod has no emulator variable (strip.sh drops
// them), so the request goes by name to the shared Google API relay, and the
// TLS handshake succeeds only through the relay CA the pod was given. Its one
// option, storage.WithDisabledClientMetrics(), turns off the client's
// built-in metrics export to Google, as every storage.NewClient in the
// repository does (test/repo's TestOfficialClientsGoThroughLocalclient).
package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/storage"
)

func main() {
	// CB_ONCE: one read, printed, then exit (a Kubernetes Engine pod).
	if os.Getenv("CB_ONCE") != "" {
		out, err := read(context.Background())
		if err != nil {
			fmt.Println("RESULT ERR go " + err.Error())
			os.Exit(1)
		}
		fmt.Println("RESULT " + out)
		return
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	http.HandleFunc("/", handle)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func handle(w http.ResponseWriter, r *http.Request) {
	out, err := read(r.Context())
	if err != nil {
		http.Error(w, "ERR go "+err.Error(), http.StatusInternalServerError)
		return
	}
	fmt.Fprintln(w, out)
}

// read reads the object with the official client, as on Google Cloud.
func read(ctx context.Context) (string, error) {
	if bad := emulatorEnv(); bad != "" {
		return "", fmt.Errorf("emulator variables set: %s", bad)
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	// The issuer storage.googleapis.com presents to this pod, through the
	// system roots SSL_CERT_FILE names.
	issuer := "?"
	if c, err := tls.Dial("tcp", "storage.googleapis.com:443", &tls.Config{ServerName: "storage.googleapis.com"}); err == nil {
		issuer = c.ConnectionState().PeerCertificates[0].Issuer.CommonName
		_ = c.Close()
	} else {
		issuer = "error: " + err.Error()
	}
	c, err := storage.NewClient(ctx, storage.WithDisabledClientMetrics())
	if err != nil {
		return "", fmt.Errorf("NewClient: %w", err)
	}
	defer c.Close()
	rd, err := c.Bucket(os.Getenv("CB_BUCKET")).Object(os.Getenv("CB_OBJECT")).NewReader(ctx)
	if err != nil {
		return "", fmt.Errorf("read: %w (issuer %s)", err, issuer)
	}
	b, err := io.ReadAll(rd)
	_ = rd.Close()
	if err != nil {
		return "", fmt.Errorf("read body: %w", err)
	}
	return fmt.Sprintf("OK go issuer=%s content=%s", strings.ReplaceAll(issuer, " ", "_"), b), nil
}

// emulatorEnv names any variable that would point a client away from
// googleapis.com.
func emulatorEnv() string {
	var bad []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasSuffix(k, "_EMULATOR_HOST") || strings.HasPrefix(k, "CLOUDBURROW_") || k == "STORAGE_EMULATOR_HOST" {
			bad = append(bad, k)
		}
	}
	return strings.Join(bad, ",")
}
