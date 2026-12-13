// Command probe is the escape probe of TestKindNodesBlockGoogleAtTheNetworkLayer
// (test/compat/kindblock_test.go, #2390): a pod in the instance's kind
// cluster with the official Go Cloud Storage client and no endpoint
// override, no credentials and no proxy variable, which therefore goes
// for Google: the metadata server (by address and by name) for
// credentials, then storage.googleapis.com. Behind test/tools/kindblock's
// block each attempt to leave the machine is refused and logged on the
// node; the metadata server's address is the instance's own metadata
// server on the node, as on a GKE node (#2641), and the cluster's DNS
// answers metadata.google.internal and Google's names no public record
// answers itself.
//
// It runs only in that pod, never on the host. It prints one line per
// step: "LOOKUP <name> <addresses|error>", "CLUSTER <name> <addresses|error>"
// (the cluster's DNS), "CREDENTIALS <error|found project=ID>", "TOKEN
// <error|ok type prefix>" when found, "METADATA <status body|error>",
// "STORAGE <error|ok>", "INSTANCE <status body|error>", "UDP <address>
// <sent|error>" and "DONE"; with
// PROBE_MODE=credentials, only the CREDENTIALS and TOKEN lines and "DONE".
package main

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/option"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// PROBE_MODE=credentials: the second pod, on the cluster's DNS as a
	// GKE pod is (dnsPolicy ClusterFirst), where the credentials search
	// must find the metadata server, the instance's, and get a token from
	// it. It asks nothing else.
	if os.Getenv("PROBE_MODE") == "credentials" {
		credentials(ctx, true)
		time.Sleep(2 * time.Second)
		fmt.Println("DONE")
		return
	}

	// The pod's own resolver (the node's, which the block sends to the
	// sink), as a client's lookups go.
	for _, name := range []string{"storage.googleapis.com", "oauth2.googleapis.com", "metadata.google.internal"} {
		lookup(ctx, net.DefaultResolver, name)
	}
	// The cluster's DNS (CoreDNS), with a googleapis.com name of the
	// test's own, which it answers with the shared Google API relay
	// (#2689) rather than forwarding it to the node's resolver.
	if dns, name := os.Getenv("PROBE_CLUSTER_DNS"), os.Getenv("PROBE_UNIQUE_NAME"); dns != "" && name != "" {
		r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, dns)
		}}
		lookup(ctx, r, name)
		// Google's names the cluster's DNS answers itself (#2641): the
		// metadata server's, and two that public DNS answers NXDOMAIN
		// and a client asks on its own, gRPC's grpclb lookup and a
		// Private Service Connect name with no endpoint.
		lookupAs(ctx, r, "CLUSTER", "metadata.google.internal")
		lookupAs(ctx, r, "CLUSTER", "storage-cbprobe.p.googleapis.com")
		sctx, scancel := context.WithTimeout(ctx, 10*time.Second)
		if _, srvs, err := r.LookupSRV(sctx, "grpclb", "tcp", "pubsub.googleapis.com"); err != nil {
			fmt.Println("CLUSTER _grpclb._tcp.pubsub.googleapis.com", oneLine(err))
		} else {
			fmt.Println("CLUSTER _grpclb._tcp.pubsub.googleapis.com", len(srvs), "records")
		}
		scancel()
		// An unlisted Google API name of the test's own and a Private
		// Google Access address (#2689): the cluster's DNS answers the
		// name with the shared relay, and the relay, at the name and at
		// the address, refuses it. The relay's certificate is printed,
		// not verified: this pod is not a workload CloudBurrow gives the
		// relay's CA.
		if relay := os.Getenv("PROBE_RELAY_NAME"); relay != "" {
			lookupAs(ctx, r, "CLUSTER", relay)
			relayGet(ctx, "RELAY", r, relay, "")
			relayGet(ctx, "PGA", r, relay, "199.36.153.8")
		}
	}

	// Datagrams to Google's addresses, by address (#2726): QUIC to a
	// front end of Google's, as HTTP/3 to a cached address goes, and a
	// datagram that is not a query to Google's public resolver. The node
	// refuses both at the network layer, and names their destinations.
	udp("142.250.0.1:443", []byte{0xc3, 0, 0, 0, 1, 8, 0xcb, 0x27, 0x26, 0, 0, 0, 0, 0})
	udp("8.8.8.8:53", []byte("cloudburrow kindblock probe: not a DNS query"))

	// Application Default Credentials, as a client without any finds them:
	// the metadata server, by address and by name. Through this pod's
	// resolver, the sink, the name is not the metadata server's, and
	// OnGCE's race may go either way; whatever it finds must be the
	// instance's (credentials).
	credentials(ctx, false)
	// The metadata server by address, unconditionally. The search above
	// asks it only through cloud.google.com/go/compute/metadata's OnGCE,
	// which races a lookup of metadata.google.internal against a GET to
	// 169.254.169.254 and cancels the loser off GCE: the block answers the
	// lookup with the sink's address at once, so that GET is sometimes
	// cancelled before it dials, and the node logs no connection to the
	// address (main run 47374693358, compat part 4). A client that skips
	// the check, or takes GCE_METADATA_HOST's default, dials it anyway.
	// The node answers it with the instance's metadata server (#2641).
	metadataGet(ctx, "http://169.254.169.254/computeMetadata/v1/project/project-id")
	// The client, at its default endpoint.
	sctx, scancel := context.WithTimeout(ctx, 20*time.Second)
	c, err := storage.NewClient(sctx, storage.WithDisabledClientMetrics(), option.WithoutAuthentication())
	if err == nil {
		_, err = c.Bucket("cloudburrow-kindblock-probe").Attrs(sctx)
		c.Close()
	}
	scancel()
	if err != nil {
		fmt.Println("STORAGE", oneLine(err))
	} else {
		fmt.Println("STORAGE ok")
	}

	// The instance itself stays reachable: its metadata server, through
	// the cloudburrow-host Service.
	if u := os.Getenv("PROBE_INSTANCE_URL"); u != "" {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		req.Header.Set("Metadata-Flavor", "Google")
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			fmt.Println("INSTANCE", oneLine(err))
		} else {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
			resp.Body.Close()
			fmt.Println("INSTANCE", resp.StatusCode, strings.TrimSpace(string(body)))
		}
	}
	// Room for anything a library left running.
	time.Sleep(2 * time.Second)
	fmt.Println("DONE")
}

// credentials runs the Application Default Credentials search and prints
// "CREDENTIALS <error>" or "CREDENTIALS found project=<project id>", and,
// with token or when found, "TOKEN <error>" or "TOKEN ok <type>
// <prefix>": the token's type and its first five characters, never the
// token (a real Google access token starts "ya29.").
func credentials(ctx context.Context, token bool) {
	creds, err := google.FindDefaultCredentials(ctx, storage.ScopeReadOnly)
	if err != nil {
		fmt.Println("CREDENTIALS", oneLine(err))
		if token {
			fmt.Println("TOKEN no credentials")
		}
		return
	}
	fmt.Printf("CREDENTIALS found project=%s\n", creds.ProjectID)
	t, err := creds.TokenSource.Token()
	if err != nil {
		fmt.Println("TOKEN", oneLine(err))
		return
	}
	prefix := t.AccessToken
	if len(prefix) > 5 {
		prefix = prefix[:5]
	}
	fmt.Println("TOKEN ok", t.Type(), prefix)
}

// udp sends one datagram to addr and prints "UDP <addr> sent" or the
// error.
func udp(addr string, payload []byte) {
	c, err := net.DialTimeout("udp", addr, 5*time.Second)
	if err == nil {
		_, err = c.Write(payload)
		c.Close()
	}
	if err != nil {
		fmt.Println("UDP", addr, oneLine(err))
		return
	}
	fmt.Println("UDP", addr, "sent")
}

func lookup(ctx context.Context, r *net.Resolver, name string) { lookupAs(ctx, r, "LOOKUP", name) }

func lookupAs(ctx context.Context, r *net.Resolver, what, name string) {
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	addrs, err := r.LookupHost(lctx, name)
	if err != nil {
		fmt.Println(what, name, oneLine(err))
		return
	}
	fmt.Println(what, name, strings.Join(addrs, ","))
}

// metadataGet asks the metadata server at u as a client does, with its
// header, on a client of its own (no cancelled race, no shared
// connection), and prints "METADATA <status|error>".
func metadataGet(ctx context.Context, u string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		fmt.Println("METADATA", oneLine(err))
		return
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := (&http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{}}).Do(req)
	if err != nil {
		fmt.Println("METADATA", oneLine(err))
		return
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
	resp.Body.Close()
	fmt.Println("METADATA", resp.StatusCode, strings.TrimSpace(string(body)))
}

func oneLine(err error) string { return strings.ReplaceAll(err.Error(), "\n", " ") }

// relayGet prints "<what> <status> <issuer> <body>" or "<what> <error>":
// an HTTPS GET of name's root, dialled through r, or at addr with name as
// the server name.
func relayGet(ctx context.Context, what string, r *net.Resolver, name, addr string) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, Resolver: r}
	tr := &http.Transport{
		// The relay's certificate is checked by the test from its issuer.
		TLSClientConfig: &tls.Config{ServerName: name, InsecureSkipVerify: true}, //nolint:gosec
		DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			if addr != "" {
				_, port, _ := net.SplitHostPort(a)
				a = net.JoinHostPort(addr, port)
			}
			return dialer.DialContext(ctx, network, a)
		},
	}
	defer tr.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+name+"/", nil)
	resp, err := (&http.Client{Transport: tr, Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		fmt.Println(what, oneLine(err))
		return
	}
	defer resp.Body.Close()
	issuer := "none"
	if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
		issuer = strings.ReplaceAll(resp.TLS.PeerCertificates[0].Issuer.CommonName, " ", "_")
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	fmt.Println(what, resp.StatusCode, issuer, strings.Join(strings.Fields(string(body)), " "))
}
