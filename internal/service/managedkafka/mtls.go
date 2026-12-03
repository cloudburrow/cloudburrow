package managedkafka

// mTLS (#2358 round 3), as Google documents it
// (docs.cloud.google.com/managed-service-for-apache-kafka/docs/authentication-kafka-mtls
// and troubleshooting/troubleshoot-mTLS, read 2026-12-02):
//
//   - tls_config.trust_config.cas_configs names up to 10 Certificate
//     Authority Service CA pools, "projects/{project}/locations/{location}/caPools/{caPool}",
//     each once; the pools "do not need to be in the same project or
//     location as the Kafka cluster";
//   - the brokers' trust store is every pool's CA certificates
//     (FetchCaCerts, as Google's service agent fetches them), refreshed
//     when the cluster is created or its tls_config updated and then
//     "once per hour for each cluster"; a pool that cannot be read keeps
//     its last certificates and logs Google's "Managed Service for Apache
//     Kafka failed to fetch certificates from CA pool POOL. Error: ERR.",
//     and a store over 1000 KiB is not updated;
//   - clients connect at the bootstrap address with port 9192
//     (security.protocol=SSL, a client certificate of a trusted CA), on
//     the front's mTLS listener, which picks the cluster by SNI as the
//     SASL_SSL one does;
//   - the client's Kafka principal is its certificate's subject mapped by
//     ssl_principal_mapping_rules (mtlsrules.go); "mTLS principals must be
//     authorized with Kafka ACLs rather than IAM roles", so no IAM
//     permission is checked. The front signs in to the broker's MTLS
//     listener as that principal, as it signs SASL clients in, so the
//     cluster's ACLs apply to User:PRINCIPAL;
//   - setting or changing the mapping rules restarts the brokers one at a
//     time ("This is a static Kafka broker configuration. Setting or
//     modifying this field will trigger a rolling restart").

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/components"
)

// MTLSPort is the port Google's mTLS clients dial: the brokers advertise
// their names at it on the MTLS listener.
const MTLSPort = 9192

// Google's trust-store limits.
const (
	maxCAPools    = 10
	maxTrustStore = 1000 << 10
	TrustRefresh  = time.Hour
)

var caPoolRE = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/caPools/[^/]+$`)

// CAPoolLookup answers a CA pool's CA certificates, PEM, as Certificate
// Authority Service's FetchCaCerts does.
type CAPoolLookup func(ctx context.Context, pool string) ([]string, error)

// PlatformLog writes a cluster's log entry to Cloud Logging: severity
// INFO, WARNING or ERROR.
type PlatformLog func(cluster, severity, message string)

// checkTLS checks tls_config as Google does, with its wording
// (troubleshoot-mTLS).
func checkTLS(t *mkpb.TlsConfig) error {
	if t == nil {
		return nil
	}
	pools := t.GetTrustConfig().GetCasConfigs()
	if len(pools) > maxCAPools {
		return apierror.InvalidArgument("The request was invalid: maximum of 10 CA pools can be specified")
	}
	seen := map[string]bool{}
	for _, c := range pools {
		p := c.GetCaPool()
		if !caPoolRE.MatchString(p) {
			return apierror.InvalidArgument("The request was invalid: ca_pool: %s doesn't match the expected format: projects/{project}/locations/{location}/caPools/{caPool}", p)
		}
		if seen[p] {
			return apierror.InvalidArgument("The request was invalid: duplicate CA pool: %s. All CA pools must be unique", p)
		}
		seen[p] = true
	}
	if _, err := parseMappingRules(t.GetSslPrincipalMappingRules()); err != nil {
		return err
	}
	return nil
}

// trustStore is a cluster's mTLS trust: the CA certificates of its pools
// and its principal mapping.
type trustStore struct {
	pools  map[string][]string // CA pool -> its certificates, PEM
	cas    *x509.CertPool
	mapper *principalMapper
	size   int
}

func (t *trustStore) empty() bool { return t == nil || t.cas == nil || t.size == 0 }

// trustOf is a cluster's trust store, nil without one.
func (s *Server) trustOf(cluster string) *trustStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trust[cluster]
}

func (s *Server) platformLog(cluster, severity, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	if s.opts.Log != nil {
		s.opts.Log(cluster, severity, msg)
	}
	if s.opts.Logf != nil {
		s.opts.Logf("managedkafka: %s: %s", cluster, msg)
	}
}

// refreshTrust fetches a cluster's CA pools' certificates into its trust
// store, as Google's hourly refresh does.
func (s *Server) refreshTrust(ctx context.Context, cluster string, tc *mkpb.TlsConfig) {
	s.mu.Lock()
	if _, ok := s.clusters[cluster]; !ok {
		s.mu.Unlock()
		return
	}
	old := s.trust[cluster]
	s.mu.Unlock()
	mapper, err := parseMappingRules(tc.GetSslPrincipalMappingRules())
	if err != nil {
		mapper, _ = parseMappingRules("")
	}
	next := &trustStore{pools: map[string][]string{}, mapper: mapper}
	var names []string
	for _, c := range tc.GetTrustConfig().GetCasConfigs() {
		names = append(names, c.GetCaPool())
	}
	for _, pool := range names {
		var certs []string
		var err error
		if s.opts.CAPools == nil {
			err = fmt.Errorf("Certificate Authority Service is not served by this CloudBurrow instance")
		} else {
			certs, err = s.opts.CAPools(ctx, pool)
		}
		if err != nil {
			s.platformLog(cluster, "ERROR", "Managed Service for Apache Kafka failed to fetch certificates from CA pool %s. Error: %v.", pool, err)
			if old != nil {
				certs = old.pools[pool]
			}
		}
		next.pools[pool] = certs
	}
	added := 0
	cas := x509.NewCertPool()
	seen := map[string]bool{}
	for _, pool := range names {
		for _, c := range next.pools[pool] {
			if seen[c] {
				continue
			}
			seen[c] = true
			next.size += len(c)
			if cas.AppendCertsFromPEM([]byte(c)) {
				added++
			}
		}
	}
	if next.size > maxTrustStore {
		s.platformLog(cluster, "ERROR", "Trust store size %d bytes exceeds the maximum allowed size of 1000 KiB and cannot be updated.", next.size)
		if old != nil {
			next.pools, next.cas, next.size = old.pools, old.cas, old.size
		} else {
			next.pools, next.cas, next.size = map[string][]string{}, nil, 0
		}
	} else if added > 0 {
		next.cas = cas
	}
	s.mu.Lock()
	if _, ok := s.clusters[cluster]; ok {
		s.trust[cluster] = next
	}
	s.mu.Unlock()
	if next.size > 0 && next.size <= maxTrustStore && !samePools(old, next) {
		for i := 0; i < added; i++ {
			s.platformLog(cluster, "INFO", "Added root CA certificate to trust store.")
		}
		s.platformLog(cluster, "INFO", "Managed Service for Apache Kafka updated the mTLS trust store")
	}
}

func samePools(a, b *trustStore) bool {
	if a == nil || b == nil || len(a.pools) != len(b.pools) {
		return false
	}
	for k, v := range a.pools {
		w, ok := b.pools[k]
		if !ok || strings.Join(v, "") != strings.Join(w, "") {
			return false
		}
	}
	return true
}

// watchTrust refreshes every cluster's trust store each TrustRefresh.
func (s *Server) watchTrust() {
	every := s.opts.TrustRefresh
	if every <= 0 {
		every = TrustRefresh
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.bg.Done():
			return
		case <-t.C:
		}
		s.mu.Lock()
		tcs := map[string]*mkpb.TlsConfig{}
		var names []string
		for n, r := range s.clusters {
			if r.C.GetTlsConfig() != nil && r.BootstrapAddrs != nil {
				names = append(names, n)
				tcs[n] = r.C.GetTlsConfig()
			}
		}
		s.mu.Unlock()
		sort.Strings(names)
		for _, n := range names {
			ctx, cancel := context.WithTimeout(s.bg, time.Minute)
			s.refreshTrust(ctx, n, tcs[n])
			cancel()
		}
	}
}

// brokerIndex is the broker a server name means: bootstrap is broker 0's
// listener, broker-N broker N's.
func brokerIndex(name string) int {
	host, _, _ := strings.Cut(name, ".")
	if n, ok := strings.CutPrefix(host, "broker-"); ok {
		if i, err := strconv.Atoi(n); err == nil {
			return i
		}
	}
	return 0
}

// MTLSProvisioner opens the host address of a broker's MTLS listener; a
// Provisioner without it serves mTLS on the client listeners' addresses
// (tests' stand-ins).
type MTLSProvisioner interface {
	// MTLSAddr answers broker n's MTLS listener's host address; fresh
	// reopens it (a broker restarted since).
	MTLSAddr(ctx context.Context, spec Spec, n int, fresh bool) (string, error)
}

// mtlsAddr is the host address of a cluster's broker n's MTLS listener.
func (s *Server) mtlsAddr(ctx context.Context, cluster string, n int, fresh bool) (string, error) {
	s.mu.Lock()
	r, ok := s.clusters[cluster]
	if !ok || r.BootstrapAddrs == nil {
		s.mu.Unlock()
		return "", fmt.Errorf("cluster %s does not serve", cluster)
	}
	spec := r.Spec
	addrs := append([]string(nil), r.BootstrapAddrs...)
	s.mu.Unlock()
	if n >= len(addrs) {
		return "", fmt.Errorf("cluster %s has no broker %d", cluster, n)
	}
	if mp, ok := s.opts.Provisioner.(MTLSProvisioner); ok {
		return mp.MTLSAddr(ctx, spec, n, fresh)
	}
	return addrs[n], nil
}

// ListenMTLS serves the clusters' mTLS listener on addr.
func (f *Front) ListenMTLS(addr string) error {
	ln, err := netListen(addr)
	if err != nil {
		return err
	}
	f.mu.Lock()
	f.mln = ln
	f.mu.Unlock()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handleMTLS(c)
		}
	}()
	return nil
}

// MTLSAddr is the mTLS listener's bound address, "" without one.
func (f *Front) MTLSAddr() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mln == nil {
		return ""
	}
	return f.mln.Addr().String()
}

// mtlsConfig is the TLS configuration of a client naming a cluster with a
// trust store: its certificate, and a client certificate required of the
// store's CAs.
func (f *Front) mtlsConfig(hello *tls.ClientHelloInfo) (*tls.Config, error) {
	name := strings.ToLower(hello.ServerName)
	f.mu.Lock()
	rt, ok := f.routes[name]
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("no Managed Service for Apache Kafka cluster is %q", hello.ServerName)
	}
	ts := f.srv.trustOf(rt.cluster)
	if ts.empty() {
		return nil, fmt.Errorf("cluster %s trusts no CA for mTLS (tls_config.trust_config)", rt.cluster)
	}
	cert, err := f.certificate(hello)
	if err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{*cert},
		ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: ts.cas}, nil
}

// mtlsPrincipal is a verified client certificate's principal name.
func mtlsPrincipal(ts *trustStore, cert *x509.Certificate) (string, error) {
	dn, err := rfc2253(cert)
	if err != nil {
		return "", err
	}
	return ts.mapper.name(dn)
}

// reservedPrincipal is whether name is one of CloudBurrow's own users on
// cluster's brokers, which no client certificate may sign in as.
func (s *Server) reservedPrincipal(cluster, name string) bool {
	if name == "" || strings.EqualFold(name, components.KafkaAdminUser) {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.clusters[cluster]
	return ok && r.Spec.Agent != "" && strings.EqualFold(name, r.Spec.Agent)
}

// PEMCerts splits PEM text into its certificates, each PEM.
func PEMCerts(text string) []string {
	var out []string
	rest := []byte(text)
	for {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			return out
		}
		if b.Type == "CERTIFICATE" {
			out = append(out, string(pem.EncodeToMemory(b)))
		}
	}
}
