package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"google.golang.org/grpc"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/authplatform"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/filestoreserver"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
	"github.com/cloudburrow/cloudburrow/internal/metadata"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/certificatemanager"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/dns"
	"github.com/cloudburrow/cloudburrow/internal/service/filestore"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"github.com/cloudburrow/cloudburrow/internal/service/iap"
	"github.com/cloudburrow/cloudburrow/internal/service/networkconnectivity"
	"github.com/cloudburrow/cloudburrow/internal/service/networksecurity"
	"github.com/cloudburrow/cloudburrow/internal/service/networkservices"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai"
	"github.com/cloudburrow/cloudburrow/internal/service/vpcaccess"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
	"github.com/cloudburrow/cloudburrow/internal/transport/rest"
)

// computeService serves the Compute Engine API (#1936, #1963)
// in the CLI process, on a port of its own (endpoints.compute), as
// compute.googleapis.com is an API of its own. With Kubernetes Engine
// enabled too, it also answers the node pools' instance group managers
// (gke.Server.ServeInstanceGroupManagers), which the GKE port answers on
// its own without Compute, so an instance without compute keeps today's
// behaviour and cloudburrow terraform points compute_custom_endpoint here
// when compute is on.
type computeService struct {
	cfg      config.Config
	requests func(rest.Request)
	// wrapJSON wraps the API (IAM enforcement, #1879); nil is none.
	wrapJSON func(http.Handler) http.Handler
	gke      *gkeService
	// privateca is Certificate Authority Service, when served: Secure Web
	// Proxy's TLS inspection leaves (#2160); nil inspects nothing.
	privateca *privateCAService
	// kms is this instance's Cloud KMS: disks' customer-managed
	// encryption keys (#2206); nil when kms is not in --services.
	kms *kmsService
	api *compute.Server
	// onprem are the on-premises sites Cloud VPN reaches (#2383,
	// onprem.go); set once Compute Engine starts.
	onprem *onPremSites
	// gkeLB are Kubernetes Engine's LoadBalancer Services' routes to the
	// nodes and gkeLBFile where their loop keeps what it made
	// (gkeservicelb.go, #2365).
	gkeLB     *gkeLBRoutes
	gkeLBFile string
	// gkeLBs is the loop's state, once it runs: a new cluster's Service
	// watch starts there before its create operation is DONE (#2493).
	gkeLBs atomic.Pointer[gkeServiceLBs]
	// vpcAccess is Serverless VPC Access (vpcaccess.googleapis.com,
	// #2140), served on this port beside /compute/v1/, as its connectors
	// live in the networks served here.
	vpcAccess *vpcaccess.Server
	// certManager is Certificate Manager (certificatemanager.googleapis.com)
	// and iap Identity-Aware Proxy (iap.googleapis.com), #2160, served on
	// this port too: the load balancers here serve their certificate maps
	// and enforce IAP on backend services (computecertiap.go).
	certManager *certificatemanager.Server
	iap         *iap.Server
	// netSec is Network Security (networksecurity.googleapis.com, #2160):
	// the server TLS policies, client TLS policies and authorization
	// policies the load balancers here read (computenetsec.go).
	netSec *networksecurity.Server
	// netSvc is Network Services (networkservices.googleapis.com, #2160):
	// Secure Web Proxy's gateways, each a forward proxy here, and Service
	// Extensions' authorization extensions (computenetsvc.go).
	netSvc *networkservices.Server
	// cloudDNS is Cloud DNS (dns.googleapis.com, #2350), its API served on
	// this port and its DNS server on endpoints.cloudDNS (clouddns.go).
	cloudDNS *cloudDNS
	// runRefresh syncs Cloud Run's VPC egress now (computerunegress.go).
	runRefresh func(context.Context)
	// serviceDirectory is Service Directory (servicedirectory.googleapis.com,
	// #2357), served on this port; its namespaces back Cloud DNS's Service
	// Directory zones (servicedirectory.go). sdInterpose and sdWrapJSON are
	// IAM enforcement's, set by up (useServiceDirectoryIAM).
	serviceDirectory *servicedirectory.Server
	sdInterpose      grpc.UnaryServerInterceptor
	sdWrapJSON       func(http.Handler) http.Handler
	// sdAuthorize checks a forwarding rule's Service Directory
	// permissions (#2357 round 3); nil when IAM is not enforced.
	sdAuthorize compute.SDAuthorizer
	// sdLn, sdSrv and sdGRPC are Service Directory's own port (#2357
	// round 4, startServiceDirectoryPort).
	sdLn   net.Listener
	sdSrv  *http.Server
	sdGRPC *grpc.Server
	// apisGRPC is the gRPC surface of the APIs on this port (computegrpc.go).
	apisGRPC *computeGRPC
	// iapEval and creds are the host's IAM evaluator and credentials, which
	// IAP checks requests with; up sets them (useIAP).
	iapEval *iameval.Evaluator
	creds   *metadata.Credentials
	// authPlatform and metaAddr are IAP's browser sign-in: Google Auth
	// Platform's store and the metadata server's address, where the
	// authorization endpoint is (useIAPSignIn).
	authPlatform *authplatform.Store
	metaAddr     func() string
	// callerOf names a bearer token's caller (the IAM enforcer's), for
	// IAP TCP forwarding's tunnels; tunnel is their relay.
	callerOf func(string) iameval.Caller
	tunnel   *iap.Tunnel
	// vms runs the VM instances (#1963); guestBase is set by up once the
	// cluster host is known, and tokens (the instance's credentials) mint
	// a VM's service account tokens on its metadata server (#2177).
	vms       *computeVMs
	guestBase func() string
	tokens    compute.GuestTokens
	// relayAt is the VM relay's in-cluster address (#2160), set by up.
	relayAt func() string
	// relayCA reports whether the Google API relay's CA is applied (#2689),
	// set by up.
	relayCA func() bool
	// nodeRelayAt is the relay's address as a Kubernetes Engine node
	// reaches it (clusterHost.HostAddr, #2365 round 5), set by up.
	nodeRelayAt func() string
	// firewallLog writes Firewall Rules Logging records to this
	// instance's Cloud Logging (#2180), set by up when it is served.
	firewallLog func(compute.FirewallLogEntry)
	// opsAgentHosts are the in-cluster Cloud Logging and Cloud Monitoring
	// addresses a VM's Ops Agent writes to (#2139, computeopsagent.go).
	opsAgentHosts func() (logging, monitoring string)
	// guestReach is where a VM's pod reaches a loopback listener of this
	// machine (clusterHost.Reach, #2140).
	guestReach func(loopback string) string
	// hostAddress is the address pods reach this machine at
	// (clusterHost.Address), outside Kubernetes Engine nodes' firewall
	// (computegkenodes.go, #2365).
	hostAddress func() string
	// natLogs writes Cloud NAT's nat_flows entries to Cloud Logging
	// (computenat.go); set by up while Logging is served.
	natLogs func(context.Context, *loggingpb.WriteLogEntriesRequest) error
	// storage is the Cloud Storage port's host address, for image import
	// (#2139); set by up, "" or nil when Storage is not served.
	storage func() string
	cancel  context.CancelFunc
	// sql is the Cloud SQL Admin API, whose private IPs the VPC networks
	// reach (#2141); nil without Cloud SQL.
	sql    func() *sqladmin.Server
	svcIPs *serviceIPs
	// alloydb is AlloyDB's API, whose instances' private IPs the VPC
	// networks reach (#2448); nil without AlloyDB.
	alloydb func() *alloydb.Server
	// memorystore is the Memorystore API, whose instances' service
	// attachments forwarding rules target (#1578); nil without it.
	memorystore func() *redisadmin.Server
	// filestore is Filestore's API, whose PRIVATE_SERVICE_ACCESS
	// instances' NFS servers resolve peered DNS domains (#2514); nil
	// without Filestore.
	filestore func() *filestore.Server
	// sqlConnector is the address pods dial Cloud SQL's connector
	// listener at, port 3307 (the cloudburrow-host Service's cluster IP),
	// or "": where a Private Service Connect endpoint's port 3307 goes
	// (#2348). Set by up.
	sqlConnector func() string
	// vectors is the Agent Platform endpoint, whose Vector Search private
	// endpoints the VPC networks reach (#2364); nil without it.
	vectors func() *vertexai.Server
	// kafkaEndpoints are Managed Service for Apache Kafka's endpoints on a
	// network, kafkaReserved its addresses in a subnet, and kafkaRecords
	// its Cloud DNS records (#2358 round 5, managedkafkanet.go); set by up,
	// nil without it.
	kafkaEndpoints func(network string) []compute.PrivateService
	kafkaReserved  func(subnet string) map[string]string
	kafkaRecords   func() []dns.AutoRecord
	// nc is the Network Connectivity API (#2141), served on this port,
	// and ncGRPC its gRPC server.
	nc     *networkconnectivity.Server
	ncGRPC *grpc.Server
	// ncStop stops Network Connectivity Center's data plane sync (#2400).
	ncStop chan struct{}
	// registry is the project registry, for Shared VPC's organization
	// rule (#2140); nil allows every project.
	registry func() *resourcemanager.Registry
	srv      *http.Server
	ln       net.Listener
	// handler is the port's own handler, before IAM enforcement and the
	// request log: the console's calls to the APIs served beside
	// /compute/v1/ (Certificate Manager and IAP, #2160) go through it.
	handler http.Handler
	// logw is up.log, for what the VM backend's tunnels and failed boots
	// did (#2250); nil discards it.
	logw io.Writer
	// clusterSettled is closed once up's cluster component has started
	// (cluster.Component.Settled); set by up.
	clusterSettled <-chan struct{}
}

// v1Handler is the Compute port's handler as the console calls it: the
// APIs served on the port, unwrapped; the Compute API's alone before Start
// has built it (the console's tests). nil without compute.
func (s *computeService) v1Handler() http.Handler {
	switch {
	case s == nil:
		return nil
	case s.handler != nil:
		return s.handler
	case s.api != nil:
		return s.api
	}
	return nil
}

func newComputeService(cfg config.Config) *computeService {
	if !computeEnabled(cfg) {
		return nil
	}
	return &computeService{cfg: cfg}
}

// computeEnabled is whether `up` binds the Compute Engine API's port.
func computeEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceCompute) && cfg.Endpoints.Compute >= 0
}

func (s *computeService) Name() string { return "compute" }

// API is the server, available after Start; nil without compute.
func (s *computeService) API() *compute.Server {
	if s == nil {
		return nil
	}
	return s.api
}

// VPCAccess is Serverless VPC Access, available after Start; nil without
// compute.
func (s *computeService) VPCAccess() *vpcaccess.Server {
	if s == nil {
		return nil
	}
	return s.vpcAccess
}

// Addr is the bound address.
// RelayAddr is the VM relay's bound address, "" when it does not listen.
func (s *computeService) RelayAddr() string {
	if s == nil || s.api == nil {
		return ""
	}
	return s.api.RelayAddr()
}

func (s *computeService) Addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// computeStateFile is the Compute Engine service's persisted state in the
// instance directory.
const computeStateFile = "compute.json"

func (s *computeService) Start(ctx context.Context) error {
	state := ""
	if s.cfg.Mode == config.ModePersistent {
		state = filepath.Join(s.cfg.InstanceDir(), computeStateFile)
	}
	bg, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.vms = newComputeVMs(s.cfg, bg)
	s.vms.logw = s.logw
	s.vms.settled = s.clusterSettled
	s.vms.guestBase = func() string {
		if s.guestBase == nil {
			return ""
		}
		return s.guestBase()
	}
	s.svcIPs = &serviceIPs{kubeconfig: s.cfg.KubeconfigPath(), namespace: s.cfg.Cluster.Namespace}
	dir := func(name string) string {
		if state == "" {
			return ""
		}
		return filepath.Join(s.cfg.InstanceDir(), name)
	}
	cm, err := certificatemanager.New(certificatemanager.Options{State: dir("certificatemanager.json")})
	if err != nil {
		return err
	}
	s.certManager = cm
	ia, err := iap.New(iap.Options{State: dir("iap.json")})
	if err != nil {
		return err
	}
	s.iap = ia
	ns, err := networksecurity.New(networksecurity.Options{State: dir("networksecurity.json")})
	if err != nil {
		return err
	}
	s.netSec = ns
	// The xDS API's TLS bootstrap files (#2160): its CA and each
	// project's workload credentials, beside the state.
	xdsCredDir := ""
	if state != "" {
		xdsCredDir = filepath.Join(filepath.Dir(state), "xds-credentials")
	}
	nsv, err := networkservices.New(networkservices.Options{State: dir("networkservices.json"), Bind: s.cfg.BindAddress})
	if err != nil {
		return err
	}
	s.netSvc = nsv
	s.vms.opsAgentHosts = s.telemetryHosts
	s.vms.relayCA = func() bool { return s.relayCA != nil && s.relayCA() }
	s.gkeLB, s.gkeLBFile = newGKELBRoutes(), dir("gke-service-lbs.json")
	api, err := compute.New(compute.Options{State: state, Extra: s.instanceGroupManagers, ExtraGroups: s.gkeGroups, NetworkUsers: s.networkUsers, SecondaryRangeUsers: s.secondaryRangeUsers, VMs: s.vms,
		PrivateServices: s.privateServices, ServiceAttachment: s.serviceAttachment,
		ReservedAddresses: func(subnet string) map[string]string {
			if s.kafkaReserved == nil {
				return nil
			}
			return s.kafkaReserved(subnet)
		},
		ProjectOrganization: s.projectOrganization, ReadObject: imageObjectReader(func() string {
			if s.storage == nil {
				return ""
			}
			return s.storage()
		}), LB: &computeLB{cfg: s.cfg, vms: s.vms, gke: s.gkeLB},
		LocalAPIAuth: func(r *http.Request) { withOwner(r) },
		CertMaps:     cm, IAP: computeIAPGate{svc: s}, NetSec: computeNetSec{ns: ns, cm: cm, endpoints: xdsEndpointPolicies(nsv)}, XDSCredentialDir: xdsCredDir, SourceTags: s.sourceTags,
		CheckParent: s.checkFirewallPolicyParent, NodeAncestry: s.nodeAncestry, FirewallTag: s.firewallTag,
		RelayBind: s.cfg.BindAddress, FirewallLog: func(e compute.FirewallLogEntry) {
			if s.firewallLog != nil {
				s.firewallLog(e)
			}
		},
		GuestReach: func(loopback string) string {
			if s.guestReach == nil {
				return ""
			}
			return s.guestReach(loopback)
		}, Tokens: s.tokens, IntegrityEvents: s.integrityEvent})
	if err != nil {
		return err
	}
	s.api = api
	// The encrypted disks' mappings no instance that runs has open: a node
	// stopped or deleted with them open, or a run killed, leaves them on
	// the Docker VM's loop devices (#2536). Before Compute Engine serves:
	// a stale mapping of a disk's name would be mounted in its place.
	if gone, err := s.vms.sweepCrypt(ctx, api.OpenDiskKeys()); err != nil {
		s.vms.logf("releasing the encrypted disks no running instance has open: %v", err)
	} else if len(gone) > 0 {
		s.vms.logf("released the encrypted disks no running instance has open: %s", strings.Join(gone, ", "))
	}
	// The firewall policy quotas' usage, for Cloud Quotas' check that a
	// decrease stays above it (#2359).
	for _, id := range []string{compute.FPQuotaOrgRuleAttributes, compute.FPQuotaUnassociatedOrgPolicies, compute.FPQuotaGlobalRuleAttributes,
		compute.FPQuotaRegionRuleAttributes, compute.FPQuotaGlobalPolicies, compute.FPQuotaRegionPolicies} {
		quotalimit.RegisterUsage("compute.googleapis.com", id, func(container string, dims map[string]string) (int64, error) {
			return api.FirewallPolicyQuotaUsage(container, id, dims), nil
		})
	}
	// The internal forwarding rules quota's usage (#2517).
	quotalimit.RegisterUsage("compute.googleapis.com", compute.InternalRulesQuotaID, func(project string, dims map[string]string) (int64, error) {
		return api.InternalRulesQuotaUsage(project, dims), nil
	})
	// diskEncryptionKey.kmsKeyName (#2206) wraps a disk's data key with
	// this instance's Cloud KMS, in process.
	if s.kms != nil {
		api.UseKMS(sqlAdminKMS{svc: s.kms})
	}
	// The running and suspended instances, whatever their disks, as
	// Compute Engine has them after a host event (#2572, #2679, compute's
	// hostevent.go): a guest that still runs (its node kept running, or
	// started again with it) is taken back, with its SSH tunnel, which
	// died with the last run; one whose encrypted disks the sweep above
	// closed is restarted with them opened again, or terminated when
	// their keys are not at hand. Once Cloud KMS is in use, to unwrap the
	// customer-managed keys, and once the cluster answers: Cloud KMS keeps
	// its keys there, and the guests run there (a node that was stopped
	// is still starting), and once up will not restart its API server any
	// more: a guest asked for while it was away was taken for gone, and
	// its restart, which needs the API server too, failed and left the
	// instance TERMINATED (#3430).
	go func() {
		if !s.vms.waitCluster(s.vms.bg, 10*time.Minute) {
			s.vms.logf("the cluster did not answer: the running instances are not taken back, and have no SSH tunnel")
			return
		}
		for _, l := range api.RecoverInstances(s.vms.bg) {
			s.vms.logf("%s", l)
		}
	}()
	api.UseRelayAddress(func() string {
		if s.relayAt == nil {
			return ""
		}
		return s.relayAt()
	})
	api.UseNodeRelayAddress(func() string {
		if s.nodeRelayAt == nil {
			return ""
		}
		return s.nodeRelayAt()
	})
	cm.UseIssuer(api)
	cm.UseTargets(func(project string) []certificatemanager.Target { return certMapTargets(api, project) })
	ia.SetBackendServices(func(rel string) bool { return backendServiceExists(api, rel) })
	ia.SetNormalizer(s.iapNormalize)
	s.tunnel = s.newIAPTunnel(api, ia)
	useNetSec(api, ns, cm, nsv)
	s.useNetSvc(api, ns, nsv, cm)
	nsv.Start()
	// The schedules' and autoscalers' loops (#2139); with no Addr, Start
	// listens on nothing.
	if err := api.Start(ctx); err != nil {
		return err
	}
	vstate := ""
	if state != "" {
		vstate = filepath.Join(s.cfg.InstanceDir(), "vpcaccess.json")
	}
	va, err := vpcaccess.New(vpcaccess.Options{State: vstate, Networks: api})
	if err != nil {
		return err
	}
	s.vpcAccess = va
	// Cloud Run's pods onto VPC networks through connectors and Direct
	// VPC egress (#2140, computerunegress.go).
	s.startRunEgress(bg)
	// Kubernetes Engine's nodes onto their clusters' networks (#2365,
	// computegkenodes.go).
	s.startGKENodes(bg)
	s.startNAT(bg)
	// Cloud Router's BGP sessions with router appliances (#2140,
	// computebgp.go).
	s.startRouterBGP(bg)
	// Cloud VPN's on-premises sites and its endpoints' dials (#2383,
	// round 2, onprem.go).
	ofile := ""
	if state != "" {
		ofile = filepath.Join(s.cfg.InstanceDir(), "onprem.json")
	}
	s.onprem = newOnPremSites(s, ofile)
	api.UseOnPremSites(s.onprem.computeSites)
	api.UseEndpointDial(s.endpointDial)
	if s.vms != nil {
		s.onprem.start(bg)
	}
	// --port-compute 0 takes a port of the instance's range (#2376).
	ln, err := portrange.Listen("tcp", net.JoinHostPort(s.cfg.BindAddress, strconv.Itoa(s.cfg.Endpoints.Compute)))
	if err != nil {
		return fmt.Errorf("compute: %w", err)
	}
	// A Shielded VM's HTTPS metadata server (#2179): its guest's relay
	// carries port 443 to this port, TLS and all, after a line naming the
	// instance, which the API's own HTTP server would answer 400.
	ln = api.MDSListener(ln)
	s.ln = ln
	// The xDS API over TLS (#2160), as proxyless gRPC reaches Google's:
	// a TLS handshake on this port gets a certificate from the load
	// balancing CA for its bound address, and HTTP/2.
	if cfg, err := api.XDSServerTLS([]string{s.cfg.BindAddress}); err == nil {
		ln = newTLSSniffListener(ln, cfg)
	}
	// Service Directory (#2357), which Cloud DNS's Service Directory
	// zones answer from.
	sd, err := newServiceDirectory(dir("servicedirectory.json"), nil)
	if err != nil {
		_ = ln.Close()
		return err
	}
	s.serviceDirectory = sd
	// Cloud DNS (#2350): its zones' networks are this API's, its
	// clusters Kubernetes Engine's.
	cd, err := startCloudDNS(bg, s.cfg, dir("clouddns.json"), api, sd, func() *gke.Server { return s.gke.API() }, func(loopback string) string {
		if s.guestReach == nil {
			return ""
		}
		return s.guestReach(loopback)
	}, s.logw, s.projectOrganization)
	if err != nil {
		_ = ln.Close()
		return err
	}
	s.cloudDNS = cd
	extra := func() []dns.AutoRecord {
		if s.kafkaRecords == nil {
			return nil
		}
		return s.kafkaRecords()
	}
	cd.extra.Store(&extra)
	// Read when asked: AlloyDB's, Memorystore's and Filestore's are set
	// after Compute Engine starts.
	cd.producers.Store(&producerPods{producer: api.ServiceNetworkingProducerNetwork,
		servers: func() map[string]string { return producerServers(s.alloydb, s.memorystore) },
		addrs:   func() map[string]string { return producerAddrs(s.filestore) },
		list: func(ctx context.Context) (string, error) {
			vms := s.vms
			if vms == nil || vms.installer == nil {
				return "", errNoCluster
			}
			return vms.installer.Kubectl(ctx, "get", "pods", "-A", "-o", "json")
		}})
	cd.setRunRefresh(s.runRefresh)
	// Its query logs go to Cloud Logging as Cloud NAT's do (#2350).
	cd.writeLog = func(ctx context.Context, req *loggingpb.WriteLogEntriesRequest) error {
		if s.natLogs == nil {
			return nil
		}
		return s.natLogs(ctx, req)
	}
	// Service Directory for GKE (#2357): a fleet's member clusters'
	// Services, while its servicedirectory feature exists.
	startFleetSD(bg, s.cfg, sd, s.gke, s.logw)
	// Forwarding rules' serviceDirectoryRegistrations (#2357).
	api.UseServiceDirectory(computeSD{sd: sd, dns: cd.api})
	if s.sdAuthorize != nil {
		api.UseSDAuthorizer(s.sdAuthorize)
	}
	// Certificate Manager's DNS authorizations: a certificate is issued
	// once its CNAME records are in a Cloud DNS public zone (#2350, round
	// 4), checked again every 3 seconds.
	cm.UseDNS(cd.api.PublicCNAME)
	// The Cloud SQL connector listener's lookup of the domains connectors
	// name instances by (WithDNSResolver, #2350 round 4).
	if s.sql != nil {
		if srv := s.sql(); srv != nil {
			srv.UseDomainRecords(cd.api.DomainRecords)
		}
	}
	go func() {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-bg.Done():
				return
			case <-t.C:
				cm.CheckDNSAuthorizations()
			}
		}
	}()
	dnsrest := dns.NewRESTHandler(cd.api, nil)
	sdrest := s.serviceDirectoryREST(sd)
	vrest := vpcaccess.NewRESTHandler(va)
	cmrest := certificatemanager.NewRESTHandler(cm)
	iaprest := iap.NewRESTHandler(ia)
	nsrest := networksecurity.NewRESTHandler(ns)
	nsvrest := networkservices.NewRESTHandler(nsv)
	// The Service Networking API (#2476): its connections are the
	// networks' servicenetworking-googleapis-com peerings.
	snrest := api.ServiceNetworkingHandler()
	api.SetServiceNetworkingUsers(s.serviceNetworkingUsers)
	if s.registry != nil {
		api.SetServiceNetworkingRoles(s.serviceNetworkingRoles)
	}
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if compute.ServiceNetworkingHandles(r.URL.Path) {
			snrest.ServeHTTP(w, r)
			return
		}
		if iap.Handles(r.URL.Path) {
			iaprest.ServeHTTP(w, r)
			return
		}
		if dns.Handles(r) {
			dnsrest.ServeHTTP(w, r)
			return
		}
		if servicedirectory.Handles(r) {
			sdrest.ServeHTTP(w, r)
			return
		}
		if ns.Handles(r) {
			nsrest.ServeHTTP(w, r)
			return
		}
		if nsv.Handles(r) {
			nsvrest.ServeHTTP(w, r)
			return
		}
		if cm.Handles(r) {
			cmrest.ServeHTTP(w, r)
			return
		}
		if vpcaccess.Handles(r.URL.Path) {
			vrest.ServeHTTP(w, r)
			return
		}
		api.ServeHTTP(w, r)
	})
	s.handler = h
	if s.wrapJSON != nil {
		h = s.wrapJSON(h)
	}
	// The Network Connectivity API (#2141), gRPC and JSON, on this port.
	h, err = s.startNetworkConnectivity(api, h)
	if err != nil {
		_ = ln.Close()
		return err
	}
	if s.requests != nil {
		h = rest.Observe(h, s.requests)
	}
	jsonAPI := sysparams.Wrap(h, sysparams.Options{V1Errors: true})
	// gRPC over HTTP/2 without TLS is the xDS API of proxyless gRPC
	// (#2160), served beside the JSON API, ahead of its system
	// parameters.
	var protos http.Protocols
	protos.SetHTTP1(true)
	protos.SetUnencryptedHTTP2(true)
	protos.SetHTTP2(true)
	// Network Security's, Network Services', Certificate Manager's, IAP's
	// and Serverless VPC Access's gRPC APIs beside it (computegrpc.go).
	s.apisGRPC = newComputeGRPC(api.XDSHandler(),
		computeGRPCAPI{pkg: "google.cloud.networksecurity.v1", g: computeGRPCServer(ns.Register), owns: ns.HasOperation, isLoc: true, host: "networksecurity"},
		computeGRPCAPI{pkg: "google.cloud.networkservices.v1", g: computeGRPCServer(nsv.Register), owns: nsv.HasOperation, host: "networkservices"},
		computeGRPCAPI{pkg: "google.cloud.certificatemanager.v1", g: computeGRPCServer(cm.Register), owns: cm.HasOperation, host: "certificatemanager"},
		computeGRPCAPI{pkg: "google.cloud.iap.v1", g: computeGRPCServer(ia.Register), host: "iap"},
		// Service Directory (#2357), v1 and v1beta1, which has no
		// operations.
		// Its Locations are its own for the servicedirectory host
		// (computegrpc.go).
		computeGRPCAPI{pkg: servicedirectory.GRPCPackage, g: s.serviceDirectoryGRPC(sd), host: "servicedirectory"},
		// The Network Connectivity API (#2141), whose operations it owns.
		computeGRPCAPI{pkg: "google.cloud.networkconnectivity.v1", g: s.ncGRPC, owns: s.nc.HasOperation, host: "networkconnectivity"},
		computeGRPCAPI{pkg: "google.cloud.vpcaccess.v1", g: computeGRPCServer(va.Register), owns: func(string) bool { return true }, host: "vpcaccess"})
	apisGRPC := s.apisGRPC
	// Every call needs a credential the instance issued (#3413), gRPC and
	// JSON, IAP's tunnel included, but for what Google serves without one
	// (compute.OpenPath).
	guarded := hostguard.Wrap(apiauth.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			apisGRPC.ServeHTTP(w, r)
			return
		}
		jsonAPI.ServeHTTP(w, r)
	}), apiauth.Options{Envelope: apiauth.V1Envelope, Open: compute.OpenPath}))
	// IAP TCP forwarding (#2160): gcloud's
	// --iap-tunnel-url-override=ws://THIS_PORT. gcloud opens the
	// WebSocket with Origin: bot:iap-tunneler, which is no browser
	// origin, so the tunnel takes it beside the usual cross-site rule;
	// the Host check still applies.
	s.srv = &http.Server{Handler: hostguard.WrapHost(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(iap.TunnelPaths, r.URL.Path) {
			guarded.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Origin") != iap.TunnelOrigin && !hostguard.CrossSiteAllowed(r) {
			hostguard.RefuseOrigin(w, r)
			return
		}
		// gcloud opens IAP's tunnel with its credential, as Google's
		// tunnel needs one (#3413).
		if err := apiauth.Check(r.Context(), "iap.googleapis.com", "", apiauth.Authorization(r)); err != nil {
			apiauth.WriteJSON(w, err, apiauth.StatusEnvelope)
			return
		}
		s.tunnel.ServeHTTP(w, r)
	})), ReadHeaderTimeout: 10 * time.Second, Protocols: &protos}
	// Service Directory's own port (#2357 round 4).
	if err := s.startServiceDirectoryPort(sd); err != nil {
		_ = ln.Close()
		return err
	}
	go func() { _ = s.srv.Serve(ln) }()
	return nil
}

func (s *computeService) Stop(ctx context.Context) error {
	if s.api != nil {
		_ = s.api.Stop(ctx)
	}
	if s.netSvc != nil {
		s.netSvc.Stop()
	}
	if s.apisGRPC != nil {
		s.apisGRPC.Stop()
	}
	if s.vms != nil {
		s.vms.stopAll()
	}
	s.cloudDNS.stop(ctx)
	s.stopServiceDirectoryPort(ctx)
	if s.cancel != nil {
		s.cancel()
	}
	if s.srv == nil {
		return nil
	}
	defer s.stopNetworkConnectivity()
	return s.srv.Shutdown(ctx)
}

// instanceGroupManagers answers Kubernetes Engine's instance group
// managers (#1913) on the Compute port, when the compute service runs
// without VMs; with them, the Compute API serves its own managed instance
// groups and lists GKE's beside them (gkeGroups, #2139).
func (s *computeService) instanceGroupManagers(w http.ResponseWriter, r *http.Request) bool {
	if !strings.Contains(r.URL.Path, "/instanceGroupManagers") || s.vms != nil {
		return false
	}
	api := s.gke.API()
	if api == nil {
		return false
	}
	return api.ServeInstanceGroupManagers(w, r)
}

// gkeGroups are a zone's Kubernetes Engine node-pool groups.
func (s *computeService) gkeGroups(project, zone string) map[string]map[string]any {
	if api := s.gke.API(); api != nil {
		return api.InstanceGroupManagers(project, zone)
	}
	return nil
}

func (s *computeService) register(coord *lifecycle.Coordinator) {
	if s != nil {
		coord.Register(s)
	}
}

// networkUsers are the Kubernetes Engine clusters on a network or subnet,
// which keep it from being deleted, as on Google.
func (s *computeService) networkUsers(rel string) []string {
	out := s.sqlNetworkUsers(rel)
	if v := s.vectorServer(); v != nil {
		out = append(out, v.VectorNetworkUsers(rel)...)
	}
	if api := s.gke.API(); api != nil {
		out = append(out, api.NetworkUsers(rel)...)
	}
	// Serverless VPC Access connectors keep their network and subnet
	// (#2140).
	if s.vpcAccess != nil {
		out = append(out, s.vpcAccess.NetworkUsers(rel)...)
	}
	return out
}

// secondaryRangeUsers are the Kubernetes Engine clusters that use a
// subnet's secondary range, which keep it from being removed or changed
// (#2546).
func (s *computeService) secondaryRangeUsers(subnet, name string) []string {
	if api := s.gke.API(); api != nil {
		return api.SecondaryRangeUsers(subnet, name)
	}
	return nil
}

// The networks each service checks against: nil interfaces (not a nil
// *compute.Server in one) without Compute, so each checks nothing.

// Memorystore for Redis's PRIVATE_SERVICE_ACCESS and Filestore's
// PRIVATE_SERVICE_ACCESS connect mode take their ranges from the
// network's Service Networking connection, as Cloud SQL and AlloyDB do
// (#2482): a range allocated with no connection is no range.

func (s *computeService) memorystoreNetworks() redisadmin.Networks {
	if api := s.API(); api != nil {
		return connectedNetworks{api}
	}
	return nil
}

func (s *computeService) filestoreNetworks() filestore.Networks {
	if api := s.API(); api != nil {
		return connectedNetworks{api}
	}
	return nil
}

// filestoreClients are the VMs whose NFS traffic Filestore's servers see
// from their internal IPs (#2194).
func (s *computeService) filestoreClients() []filestoreserver.Client {
	api := s.API()
	if api == nil {
		return nil
	}
	var out []filestoreserver.Client
	for _, v := range api.VMAddresses() {
		out = append(out, filestoreserver.Client{PodIP: v.PodIP, InternalIP: v.InternalIP})
	}
	return out
}

// coreDNSPods are the running CoreDNS pods' IPs of the instance's
// cluster, which Filestore's NFS servers ask (#2514); errNoCluster before
// it is up.
func (s *computeService) coreDNSPods(ctx context.Context) ([]string, error) {
	vms := s.vms
	if vms == nil || vms.installer == nil {
		return nil, errNoCluster
	}
	out, err := vms.installer.Kubectl(ctx, "get", "pods", "-n", "kube-system", "-l", "k8s-app=kube-dns",
		"--field-selector=status.phase=Running", "-o", "jsonpath={.items[*].status.podIP}")
	if err != nil {
		return nil, err
	}
	return strings.Fields(out), nil
}

func (s *computeService) gkeNetworks() gke.Networks {
	if api := s.API(); api != nil {
		return gkeComputeNetworks{api}
	}
	return nil
}

// gkeComputeNetworks are Compute Engine's networks as Kubernetes Engine
// checks and lists them (ListUsableSubnetworks, #2100).
type gkeComputeNetworks struct{ *compute.Server }

// It keeps Private Service Connect endpoints' addresses (#2365).
var _ gke.ControlPlaneAddresses = gkeComputeNetworks{}

// It reserves dual-stack clusters' pod IPv6 /96s (#2483).
var _ gke.PodIPv6Ranges = gkeComputeNetworks{}

func (n gkeComputeNetworks) UsableSubnetworks(project string) []gke.UsableSubnet {
	var out []gke.UsableSubnet
	for _, sn := range n.ListSubnetworks(project) {
		out = append(out, gke.UsableSubnet{Subnetwork: sn.Name, Network: sn.Network, IPCIDRRange: sn.IPCIDRRange, Secondary: sn.Secondary,
			StackType: sn.StackType, IPv6CIDRRange: sn.IPv6CIDRRange})
	}
	return out
}

// SetClusterFirewalls makes a Kubernetes Engine cluster's automatic
// firewall rules (#2365, compute/gkefirewalls.go).
func (n gkeComputeNetworks) SetClusterFirewalls(f gke.FirewallSpec) error {
	_, err := n.SetGKEClusterFirewalls(compute.GKEClusterFirewalls{Network: f.Network, Subnetwork: f.Subnetwork, Prefix: f.Prefix,
		NodeTag: f.NodeTag, PodRange: f.PodRange, ExtraPodRanges: f.ExtraPodRanges, MasterRange: f.MasterRange, IPv6Range: f.IPv6Range})
	return err
}

// DeleteClusterFirewalls removes a deleted cluster's automatic rules.
func (n gkeComputeNetworks) DeleteClusterFirewalls(network, prefix string) error {
	return n.DeleteGKEClusterFirewalls(network, prefix)
}

// AddPodRange adds a cluster's GKE-managed pod range to its subnet
// (#2444, compute/gkepodranges.go).
func (n gkeComputeNetworks) AddPodRange(subnet, name, cidr string) error {
	return n.AddGKEPodRange(subnet, name, cidr)
}

// RemovePodRange removes a deleted cluster's pod range from its subnet.
func (n gkeComputeNetworks) RemovePodRange(subnet, name string) error {
	return n.RemoveGKEPodRange(subnet, name)
}

var _ gke.SubnetRanges = gkeComputeNetworks{}

// alloyDBNetworks is sqlNetworks for AlloyDB (#2448).
func (s *computeService) alloyDBNetworks() alloydb.Networks {
	if api := s.API(); api != nil {
		return connectedNetworks{api}
	}
	return nil
}

func (s *computeService) sqlNetworks() sqladmin.Networks {
	if api := s.API(); api != nil {
		return connectedNetworks{api}
	}
	return nil
}

// connectedNetworks are Compute Engine's networks as a producer (Cloud
// SQL, AlloyDB) sees them through private services access (#2476): a
// network's ranges are those its Service Networking connection reserves,
// so a range allocated with no connection is no range, and the producer
// refuses the network with NETWORK_NOT_PEERED, as Google's do.
type connectedNetworks struct{ *compute.Server }

func (n connectedNetworks) AllocatedRanges(network string) map[string]*net.IPNet {
	return n.ConnectedRanges(network)
}

func (n connectedNetworks) AllocatedRange(network, name string) (*net.IPNet, bool) {
	return n.ConnectedRange(network, name)
}

// serviceNetworkingUsers are the private IPs Cloud SQL's and AlloyDB's
// instances hold on network, which Service Networking's deleteConnection
// refuses to pull from under them (#2476).
func (s *computeService) serviceNetworkingUsers(network string) []string {
	var out []string
	if s.sql != nil {
		if srv := s.sql(); srv != nil {
			for _, ep := range srv.PrivateEndpoints() {
				if ep.Network == network {
					out = append(out, ep.IP)
				}
			}
		}
	}
	if s.alloydb != nil {
		if srv := s.alloydb(); srv != nil {
			for _, ep := range srv.PrivateEndpoints() {
				if ep.Network == network {
					out = append(out, ep.IP)
				}
			}
		}
	}
	return out
}

// computeResetter forgets the networks, as a reset forgets every
// service's resources.
type computeResetter struct{ svc *computeService }

func (r *computeResetter) Name() string { return "compute" }

func (r *computeResetter) Reset(ctx context.Context) error { return r.ResetProject(ctx, "") }

func (r *computeResetter) ResetProject(ctx context.Context, project string) error {
	api := r.svc.API()
	if api == nil {
		return errors.New("the Compute Engine API has not started")
	}
	// The Network Connectivity API's policies and maps (#2141) first:
	// they remove the endpoints they made.
	if nc := r.svc.NetworkConnectivity(); nc != nil {
		if err := nc.ResetProject(project); err != nil {
			return err
		}
	}
	// Cloud DNS's zones (#2350), which bind the networks.
	if cd := r.svc.cloudDNS; cd != nil {
		if err := cd.api.ResetProject(project); err != nil {
			return err
		}
	}
	// Service Directory's namespaces (#2357).
	if sd := r.svc.serviceDirectory; sd != nil {
		if err := sd.ResetProject(project); err != nil {
			return err
		}
	}
	if err := api.ResetProject(ctx, project); err != nil {
		return err
	}
	if va := r.svc.VPCAccess(); va != nil {
		if err := va.ResetProject(project); err != nil {
			return err
		}
	}
	if cm := r.svc.certManager; cm != nil {
		if err := cm.ResetProject(project); err != nil {
			return err
		}
	}
	if ns := r.svc.netSec; ns != nil {
		if err := ns.ResetProject(project); err != nil {
			return err
		}
	}
	if nsv := r.svc.netSvc; nsv != nil {
		if err := nsv.ResetProject(project); err != nil {
			return err
		}
	}
	if ia := r.svc.iap; ia != nil {
		return ia.ResetProject(project)
	}
	return nil
}

// checkFirewallPolicyParent checks an organization or folder a
// hierarchical firewall policy is made under or associated with (#2359).
func (s *computeService) checkFirewallPolicyParent(parent string) error {
	reg := s.reg()
	if reg == nil {
		return fmt.Errorf("resource manager is not served")
	}
	return reg.CheckParent(parent)
}

// nodeAncestry are the folders and the organization above projects/P or
// folders/F, the nearest first (#2359).
func (s *computeService) nodeAncestry(node string) []string {
	reg := s.reg()
	if reg == nil {
		return nil
	}
	var out []string
	if p, ok := strings.CutPrefix(node, "projects/"); ok {
		anc, err := reg.Ancestry(p)
		if err != nil {
			return nil
		}
		for _, a := range anc[1:] {
			switch a.Type {
			case "folder":
				out = append(out, "folders/"+a.ID)
			case "organization":
				out = append(out, "organizations/"+a.ID)
			}
		}
		return out
	}
	for parent, i := node, 0; strings.HasPrefix(parent, "folders/") && i < 32; i++ {
		f, err := reg.Folder(parent)
		if err != nil {
			return out
		}
		parent = f.Parent
		if parent != "" {
			out = append(out, parent)
		}
	}
	return out
}

// firewallTag looks up a secure tag's value for firewall policy rules
// (#2359): its key's GCE_FIREWALL purpose and the network its purpose data
// names, "" for organization=auto.
func (s *computeService) firewallTag(value string) (string, bool, bool) {
	reg := s.reg()
	if reg == nil {
		return "", false, false
	}
	v, err := reg.TagValue(value)
	if err != nil {
		return "", false, false
	}
	k, err := reg.TagKey(v.GetParent())
	if err != nil {
		return "", false, false
	}
	if k.GetPurpose() != rmpb.Purpose_GCE_FIREWALL {
		return "", false, true
	}
	n := k.GetPurposeData()["network"]
	switch {
	case n == "":
	case strings.Contains(n, "/global/networks/"):
		n = compute.Rel(n, "")
	case strings.Count(n, "/") == 1:
		p := strings.SplitN(n, "/", 2)
		n = "projects/" + p[0] + "/global/networks/" + p[1]
	}
	return n, true, true
}

func (s *computeService) reg() *resourcemanager.Registry {
	if s.registry == nil {
		return nil
	}
	return s.registry()
}

// projectOrganization is the organization a registered project is in, for
// Shared VPC (#2140): the local organization for a project under it or one
// of its folders, "" for a top-level project, and unknown for a project
// the registry does not keep.
func (s *computeService) projectOrganization(project string) (string, bool) {
	if s.registry == nil {
		return "", false
	}
	reg := s.registry()
	if reg == nil {
		return "", false
	}
	p, err := reg.Get(project)
	if err != nil {
		return "", false
	}
	if p.Parent == "" {
		return "", true
	}
	return resourcemanager.OrganizationName, true
}
