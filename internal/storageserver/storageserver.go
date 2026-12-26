// Package storageserver runs the builtin Cloud Storage server as a process.
package storageserver

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	pubsub "cloud.google.com/go/pubsub/v2"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/faultgate"
	"github.com/cloudburrow/cloudburrow/internal/frontready"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/sched"
	"github.com/cloudburrow/cloudburrow/internal/service/storage"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
)

// ErrUsage is a flag error; the flag set has already printed it.
var ErrUsage = errors.New("usage")

// Run is the builtin Cloud Storage server as a process: `cloudburrow
// storage-server` and the cloudburrow-storage binary the in-cluster
// Deployment runs (#514) are both this. It binds loopback unless
// --allow-remote says otherwise, as every CloudBurrow endpoint does
// (ADR-0004).
func Run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("storage-server", flag.ContinueOnError)
	fs.SetOutput(stderr)
	listen := fs.String("listen", "127.0.0.1:4443", "address to serve on")
	hosts := fs.String("host", "", "comma-separated host names for virtual-hosted XML requests")
	allowRemote := fs.Bool("allow-remote", false, "permit a non-loopback listen address")
	dataDir := fs.String("data-dir", "", "directory to keep state in (default: memory only)")
	mode := fs.String("mode", "persistent", "persistent keeps --data-dir across restarts; ephemeral deletes what an earlier run left there before serving")
	var certs signingCertFlag
	fs.Var(&certs, "signing-cert", "email=path.pem: a public certificate or key to verify that service account's signed URLs against (repeatable)")
	var inline signingKeyFlag
	fs.Var(&inline, "signing-key", "email=base64: the same, the PEM given inline as standard base64, for a server with no file to read (repeatable; what `up` passes, #577)")
	var certSources certSourceFlag
	fs.Var(&certSources, "service-account-certs", "domain=http://host:port: where the public certificates of the service accounts of an email domain "+
		"(such as gcp-sa-bigquery-condel.iam.gserviceaccount.com, or *.iam.gserviceaccount.com for every domain under it) are read, at /service_accounts/v1/metadata/x509/EMAIL, to verify their signed URLs "+
		"(repeatable; what `up` passes for BigQuery's connections, #1786, and IAM's service accounts, #1787)")
	var origins originsFlag
	fs.Var(&origins, "cors-allow-origin", "scheme://host[:port]: a web origin, beyond loopback ones, whose browser requests are answered; any other Origin is refused with 403 (repeatable or comma-separated, #677)")
	pubsubAddr := fs.String("pubsub-emulator", "", "host:port of a Pub/Sub emulator to deliver notifications to (default: notifications cannot be configured)")
	relayChannels := fs.Bool("relay-channels", false, "hand object change notification messages to a relay at "+storage.ChannelOutboxPath+" instead of POSTing them (what `up` passes: the CLI delivers them on the host, #1290)")
	resourceManager := fs.String("resourcemanager", "", "http://host:port of Resource Manager, whose projects and folders Storage Intelligence inheritance walks (what `up` passes, #1532; default: what inherits inherits the local organization's configuration)")
	iamCheck := fs.String("iam-check", "", "http://host:port of the host's IAM evaluator, which checks every request's caller when set (what `up --iam-enforcement=on` passes, #1879; default: nothing is checked)")
	kmsAddr := fs.String("kms", "", "host:port of the instance's Cloud KMS (gRPC), which objects with customer-managed keys are encrypted through (what `up` passes, #1938; default: kmsKeyName and default Cloud KMS keys are refused)")
	credsDir := fs.String("credentials", "", "standalone only: directory of this server's own issuer (#3386); it keeps a key and writes an ADC fixture (credentials.json) whose token_uri is this server, and the methods that need a credential, such as hmacKeys.create, accept the tokens it issues (default: with no --resourcemanager either, they refuse every caller)")
	credsProject := fs.String("credentials-project", "cloudburrow-local", "with --credentials: the project of the issuer's own account")
	if err := fs.Parse(args); err != nil {
		return ErrUsage
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		return fmt.Errorf("--listen %q: %w", *listen, err)
	}
	if ip := net.ParseIP(host); (ip == nil || !ip.IsLoopback()) && host != "localhost" && !*allowRemote {
		return fmt.Errorf("--listen %s is not a loopback address; it would expose an unauthenticated server, so pass --allow-remote to confirm", *listen)
	}
	var names []string
	for _, h := range strings.Split(*hosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			names = append(names, h)
		}
	}
	opts := storage.Options{Hosts: names, CORSAllowOrigins: origins, RelayChannels: *relayChannels, CertSources: certSources}
	if *iamCheck != "" {
		opts.IAMCheck = &iamcheck.Client{Base: *iamCheck}
	}
	// The process's credential verifier (#3413): under `up` every
	// request's credential is the host's to accept (apiauth.Remote, asked
	// on its Resource Manager port); standalone with --credentials, the
	// server's own issuer's (#3386, below). With neither no verifier is
	// set and every credential is refused: the check fails closed.
	if *resourceManager != "" {
		apiauth.Use(apiauth.Remote(*resourceManager))
		defer apiauth.Use(nil)
	}
	// The server's calls of the instance's other services present the
	// pod's credential (#3413), as Cloud Storage's service agent's on
	// Google; a URL a user chose (a channel's address) never gets it.
	instanceHosts := []string{*resourceManager, *iamCheck}
	for _, base := range certSources {
		instanceHosts = append(instanceHosts, base)
	}
	if *resourceManager != "" || *iamCheck != "" || len(certSources) > 0 {
		prev := http.DefaultTransport
		http.DefaultTransport = apiauth.PodTransport(prev, instanceHosts...)
		defer func() { http.DefaultTransport = prev }()
	}
	if *kmsAddr != "" {
		keys, conn, err := storage.DialKMS(*kmsAddr, apiauth.InstanceDial())
		if err != nil {
			return fmt.Errorf("--kms %s: %w", *kmsAddr, err)
		}
		defer conn.Close()
		opts.KMS = keys
	}
	var issuer http.Handler
	if *credsDir != "" {
		if *resourceManager != "" {
			return errors.New("--credentials is for a standalone server; with --resourcemanager the host issues credentials")
		}
		creds, h, fixture, err := standaloneCredentials(*credsDir, *credsProject, *listen)
		if err != nil {
			return err
		}
		local := localCredentials{creds: creds}
		opts.Credentials, issuer = local, h
		apiauth.Use(local.Accepts)
		defer apiauth.Use(nil)
		fmt.Fprintf(stdout, "Cloud Storage (builtin): credentials issued here; ADC fixture %s\n", fixture)
	}
	if *resourceManager != "" {
		// An HMAC key's secret needs a credential the host issued
		// (#3386): the host is asked, whatever --iam-check.
		opts.Credentials = &iamcheck.Credentials{Base: *resourceManager}
		// A request with no credential is allUsers', evaluated by the
		// host whatever --iam-check (#3413).
		opts.AnonymousCheck = &iamcheck.Client{Base: *resourceManager}
		opts.Hierarchy = storage.ResourceManagerHierarchy{Base: *resourceManager,
			Client: &http.Client{Transport: apiauth.PodTransport(nil, *resourceManager)}}
		// Organization policies are the host's, enforced whatever IAM
		// enforcement (#1890).
		orgpolicy.Use(orgpolicy.Remote{Base: *resourceManager})
		defer orgpolicy.Use(nil)
		// Disabled APIs (#1914) are the host's too.
		apienable.Use(&apienable.Remote{Base: *resourceManager})
		defer apienable.Use(nil)
		// Fault rules (#2113) are the host's, applied here.
		faultgate.Use(&faultgate.Remote{Base: *resourceManager})
		defer faultgate.Use(nil)
		opts.Faults = faultgate.Faulter{Service: "storage"}
	}
	if *mode != "persistent" && *mode != "ephemeral" {
		return fmt.Errorf("--mode %q: want persistent or ephemeral", *mode)
	}
	if *dataDir != "" {
		// Refused with a reason, not a crash on the first open that fails
		// (#780). Ephemeral mode starts empty whatever is there, so only a
		// persistent store is refused over an earlier server's buckets.
		if *mode == "persistent" {
			if err := CheckEarlierLayout(*dataDir); err != nil {
				return err
			}
		}
		if err := CheckWritable(*dataDir); err != nil {
			return err
		}
		if err := PrepareDir(*dataDir, *mode == "ephemeral"); err != nil {
			return err
		}
		meta, err := storage.OpenLogMetaStore(filepath.Join(*dataDir, "meta"))
		if err != nil {
			return err
		}
		defer meta.Close()
		blobs, err := storage.OpenFileBlobStore(filepath.Join(*dataDir, "objects"), storage.Limits{})
		if err != nil {
			return err
		}
		opts.Meta, opts.Blobs = meta, blobs
	}
	if len(certs) > 0 || len(inline) > 0 {
		opts.SigningKeys = map[string]*rsa.PublicKey{}
		for email, raw := range inline {
			k, err := storage.ParseSigningKey(raw)
			if err != nil {
				return fmt.Errorf("--signing-key %s: %w", email, err)
			}
			opts.SigningKeys[email] = k
		}
		for email, path := range certs {
			raw, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("--signing-cert %s: %w", email, err)
			}
			k, err := storage.ParseSigningKey(raw)
			if err != nil {
				return fmt.Errorf("--signing-cert %s=%s: %w", email, path, err)
			}
			opts.SigningKeys[email] = k
		}
	}
	if *pubsubAddr != "" {
		pub, err := newEmulatorPublisher(ctx, *pubsubAddr)
		if err != nil {
			return err
		}
		defer pub.Close()
		opts.Publisher = pub
	}
	srv, err := storage.NewServer(opts)
	if err != nil {
		return err
	}
	// The numbers the host's registry gave projects (#1544), for every
	// number this server reports.
	resource.SetProjectNumberResolver(srv.ProjectNumberOf)
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	// HTTP/1.1 for the JSON and XML APIs, and h2c for the gRPC API on the
	// same port (#1321), as STORAGE_EMULATOR_HOST names one address for
	// both.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	hs := &http.Server{Handler: hostguard.WrapHost(handlerWith(srv, issuer), AllowedHosts(names)...), ReadHeaderTimeout: 30 * time.Second, Protocols: &protocols}
	fmt.Fprintf(stdout, "Cloud Storage (builtin, in development) listening on http://%s\n", ln.Addr())
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()
	// Soft-deleted objects and buckets are removed at their hardDeleteTime
	// (#499); a sweep at start catches what fell due while it was stopped.
	sweepCtx, stopSweep := context.WithCancel(context.Background())
	defer stopSweep()
	go srv.Run(sweepCtx, sched.RealClock{})
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := hs.Shutdown(sctx)
		// Shutdown waits for ServeHTTP, which can return before a gRPC
		// call's handler has; Stop waits for those too, so none is still
		// at the stores when they are closed (#1804).
		_ = srv.Stop(sctx)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

// Handler is srv as the process serves it: behind the Host check (#676),
// with the readiness path the kubelet probes, which carries no credential
// (frontready.Path, #3413), before the API-enablement gate (#1914) and
// the system parameters (#1954).
func Handler(srv *storage.Server, hosts []string) http.Handler {
	return hostguard.WrapHost(handlerWith(srv, nil), AllowedHosts(hosts)...)
}

// handlerWith is Handler's inner handler with issuer, a standalone
// server's own token endpoint (--credentials, #3386), served ahead of the
// credential check: a client asks it for the token it then presents.
func handlerWith(srv *storage.Server, issuer http.Handler) http.Handler {
	return withCredentials(issuer, frontready.Wrap(apienable.Gate(nil, "storage.googleapis.com", systemParams(srv), srv.APIEnableOptions())))
}

// AllowedHosts are the names the server answers to beyond those every
// CloudBurrow listener does (#676): each --host name and the virtual-hosted
// bucket names under it, and for a Service name the shorter forms a pod in
// the cluster may use (storage, storage.<namespace>.svc). A port-forward
// from the host arrives as 127.0.0.1 or a .localhost name, and a kubelet
// probe or a cluster IP as an address, which every listener accepts.
func AllowedHosts(hosts []string) []string {
	var out []string
	for _, h := range hosts {
		out = append(out, h, "*."+h)
		if svc, rest, ok := strings.Cut(h, "."); ok {
			if ns, ok := strings.CutSuffix(rest, ".svc.cluster.local"); ok && ns != "" && !strings.Contains(ns, ".") {
				out = append(out, svc, svc+"."+ns+".svc")
			}
		}
	}
	return out
}

// emulatorPublisher publishes notifications to the instance's Pub/Sub
// (#506), over plaintext gRPC with the pod's credential (#3413).
type emulatorPublisher struct {
	client *pubsub.Client
}

func newEmulatorPublisher(ctx context.Context, addr string) (*emulatorPublisher, error) {
	// The client's project only names the client; every publish names its
	// topic in full.
	// The pod's credential (#3413): the instance's Pub/Sub checks every
	// call's.
	c, err := pubsub.NewClient(ctx, "cloudburrow-storage",
		option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())),
		option.WithGRPCDialOption(apiauth.PodDial()))
	if err != nil {
		return nil, fmt.Errorf("--pubsub-emulator %s: %w", addr, err)
	}
	return &emulatorPublisher{client: c}, nil
}

func (p *emulatorPublisher) Publish(ctx context.Context, topic string, data []byte, attrs map[string]string) error {
	pubCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	pb := p.client.Publisher(topic)
	defer pb.Stop()
	_, err := pb.Publish(pubCtx, &pubsub.Message{Data: data, Attributes: attrs}).Get(pubCtx)
	if err != nil {
		// The outbox retries it; the cause would otherwise go unseen.
		fmt.Fprintf(os.Stderr, "storage-server: publishing a notification to %s: %v\n", topic, err)
	}
	return err
}

func (p *emulatorPublisher) Close() { _ = p.client.Close() }

// originsFlag collects --cors-allow-origin (#677), repeated or
// comma-separated, each checked as an origin.
type originsFlag []string

func (f *originsFlag) String() string { return strings.Join(*f, ",") }

func (f *originsFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		o, err := hostguard.ParseOrigin(part)
		if err != nil {
			return err
		}
		*f = append(*f, o)
	}
	return nil
}

// certSourceFlag collects --service-account-certs domain=http://host:port
// (#1786).
type certSourceFlag map[string]string

func (f *certSourceFlag) String() string { return fmt.Sprint(map[string]string(*f)) }

func (f *certSourceFlag) Set(v string) error {
	domain, base, ok := strings.Cut(v, "=")
	if !ok || domain == "" || domain == "*." || strings.Contains(domain, "@") || strings.Contains(strings.TrimPrefix(domain, "*."), "*") || !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return fmt.Errorf("want domain=http://host:port, not %q", v)
	}
	if *f == nil {
		*f = certSourceFlag{}
	}
	(*f)[domain] = base
	return nil
}

// signingCertFlag collects --signing-cert email=path.pem (#509).
type signingCertFlag map[string]string

func (f *signingCertFlag) String() string { return fmt.Sprint(map[string]string(*f)) }

func (f *signingCertFlag) Set(v string) error {
	email, path, ok := strings.Cut(v, "=")
	if !ok || !strings.Contains(email, "@") || path == "" {
		return fmt.Errorf("want email=path.pem, not %q", v)
	}
	if *f == nil {
		*f = signingCertFlag{}
	}
	(*f)[email] = path
	return nil
}

// signingKeyFlag collects --signing-key email=base64(PEM) (#577): the
// public keys `up` registers, passed in the Deployment's arguments because
// they are not secret and the pod has no file of them to read.
type signingKeyFlag map[string][]byte

func (f *signingKeyFlag) String() string { return fmt.Sprint(len(*f), " keys") }

func (f *signingKeyFlag) Set(v string) error {
	email, enc, ok := strings.Cut(v, "=")
	if !ok || !strings.Contains(email, "@") || enc == "" {
		return fmt.Errorf("want email=base64, not %q", v)
	}
	raw, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return fmt.Errorf("--signing-key %s: not base64: %w", email, err)
	}
	if *f == nil {
		*f = signingKeyFlag{}
	}
	(*f)[email] = raw
	return nil
}

// PrepareDir readies a data directory for the mode (#512). In
// ephemeral mode nothing an earlier run left survives: the store's own
// directories (meta and objects) are deleted before anything opens them.
// The choice is made by mode alone, never by whether a directory exists,
// the lesson of #481, where state survived ephemeral mode because a store
// was found and reused.
func PrepareDir(dir string, ephemeral bool) error {
	if !ephemeral {
		return nil
	}
	for _, sub := range []string{"meta", "objects"} {
		if err := os.RemoveAll(filepath.Join(dir, sub)); err != nil {
			return fmt.Errorf("ephemeral mode: clear %s: %w", filepath.Join(dir, sub), err)
		}
	}
	return nil
}

// systemParams applies Google's REST system parameters (#1954) that the
// JSON API's handlers leave to it: the JSONP callback of an error, and a
// malformed parameter answered in the JSON API's envelope. Successes are
// formatted by the handlers (storage.writeResponse); errors already carry
// the v1 errors[] list.
func systemParams(h http.Handler) http.Handler {
	return sysparams.Wrap(h, sysparams.Options{
		V1Errors:   true,
		WriteError: func(w http.ResponseWriter, _ *http.Request, err error) { apierror.WriteStorageJSON(w, err) },
	})
}
