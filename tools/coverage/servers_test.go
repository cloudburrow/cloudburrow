package main

import (
	dsadminpb "cloud.google.com/go/datastore/admin/apiv1/adminpb"
	adminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	functionspb "cloud.google.com/go/functions/apiv2/functionspb"
	"context"
	"fmt"
	"net"
	"sort"
	"strings"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	apphubpb "cloud.google.com/go/apphub/apiv1/apphubpb"
	ahpb "cloud.google.com/go/bigquery/analyticshub/apiv1/analyticshubpb"
	"cloud.google.com/go/billing/apiv1/billingpb"
	"cloud.google.com/go/billing/budgets/apiv1/budgetspb"
	"cloud.google.com/go/certificatemanager/apiv1/certificatemanagerpb"
	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"cloud.google.com/go/cloudquotas/apiv1/cloudquotaspb"
	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	dataprocpb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"cloud.google.com/go/filestore/apiv1/filestorepb"
	iamadminpb "cloud.google.com/go/iam/admin/apiv1/adminpb"
	iamv2pb "cloud.google.com/go/iam/apiv2/iampb"
	iamv3pb "cloud.google.com/go/iam/apiv3/iampb"
	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"cloud.google.com/go/networksecurity/apiv1/networksecuritypb"
	"cloud.google.com/go/networkservices/apiv1/networkservicespb"
	"cloud.google.com/go/orgpolicy/apiv2/orgpolicypb"
	pmpb "cloud.google.com/go/parametermanager/apiv1/parametermanagerpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	"cloud.google.com/go/security/privateca/apiv1/privatecapb"
	"cloud.google.com/go/vpcaccess/apiv1/vpcaccesspb"
	"cloud.google.com/go/workflows/apiv1/workflowspb"
	"cloud.google.com/go/workflows/executions/apiv1/executionspb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/callfront"
	"github.com/cloudburrow/cloudburrow/internal/firestoreadmin"
	"github.com/cloudburrow/cloudburrow/internal/grafeas"
	"github.com/cloudburrow/cloudburrow/internal/modelgarden"
	"github.com/cloudburrow/cloudburrow/internal/sched"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/analyticshub"
	"github.com/cloudburrow/cloudburrow/internal/service/apphub"
	"github.com/cloudburrow/cloudburrow/internal/service/billing"
	"github.com/cloudburrow/cloudburrow/internal/service/certificatemanager"
	"github.com/cloudburrow/cloudburrow/internal/service/cloudquotas"
	dataflowsvc "github.com/cloudburrow/cloudburrow/internal/service/dataflow"
	"github.com/cloudburrow/cloudburrow/internal/service/dataform"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
	"github.com/cloudburrow/cloudburrow/internal/service/dataproc"
	"github.com/cloudburrow/cloudburrow/internal/service/datatransfer"
	"github.com/cloudburrow/cloudburrow/internal/service/filestore"
	"github.com/cloudburrow/cloudburrow/internal/service/filestore/filestorev1beta1pb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"github.com/cloudburrow/cloudburrow/internal/service/iap"
	"github.com/cloudburrow/cloudburrow/internal/service/kms"
	"github.com/cloudburrow/cloudburrow/internal/service/kmsinventory"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
	"github.com/cloudburrow/cloudburrow/internal/service/monitoring"
	"github.com/cloudburrow/cloudburrow/internal/service/networkconnectivity"
	"github.com/cloudburrow/cloudburrow/internal/service/networksecurity"
	"github.com/cloudburrow/cloudburrow/internal/service/networkservices"
	"github.com/cloudburrow/cloudburrow/internal/service/parametermanager"
	"github.com/cloudburrow/cloudburrow/internal/service/privateca"
	"github.com/cloudburrow/cloudburrow/internal/service/redisadmin"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/service/scheduler"
	"github.com/cloudburrow/cloudburrow/internal/service/secrets"
	"github.com/cloudburrow/cloudburrow/internal/service/servicedirectory"
	"github.com/cloudburrow/cloudburrow/internal/service/tasks"
	"github.com/cloudburrow/cloudburrow/internal/service/trace"
	"github.com/cloudburrow/cloudburrow/internal/service/vertexai"
	"github.com/cloudburrow/cloudburrow/internal/service/vpcaccess"
	"github.com/cloudburrow/cloudburrow/internal/service/workflows"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// TestTheRegistryMatchesTheServers calls every RPC of the services
// CloudBurrow implements, in-process, with an empty request, and holds the
// registry to what the servers do: an unimplemented or unserved method must
// return codes.Unimplemented, and an implemented one must not.
//
// In-process, over memory stores, because probing a live instance would run
// mutating methods against state someone cares about (#288). An empty
// request is enough to tell the two apart: an implemented handler rejects it
// as invalid or not found; only an unimplemented one answers UNIMPLEMENTED.
func TestTheRegistryMatchesTheServers(t *testing.T) {
	reg, err := loadRegistry("../..")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	tasks.NewGRPCServer(tasks.NewStore(store.NewMemory())).Register(srv)
	secrets.NewGRPCServer(secrets.NewStore(store.NewMemory())).Register(srv)
	kms.NewServer(store.NewMemory()).Register(srv)
	(&kmsinventory.Server{}).Register(srv)
	// Certificate Authority Service alone: its IAM, Locations and
	// Operations mixins are other services' rows, registered by them.
	pca, err := privateca.NewServer("")
	if err != nil {
		t.Fatal(err)
	}
	privatecapb.RegisterCertificateAuthorityServiceServer(srv, pca.API())
	// Workflows and Executions alone (#1986): their Locations and
	// Operations mixins are other services' rows.
	wfs, err := workflows.NewServer("", workflows.Options{})
	if err != nil {
		t.Fatal(err)
	}
	workflowspb.RegisterWorkflowsServer(srv, wfs.Workflows())
	executionspb.RegisterExecutionsServer(srv, wfs.Executions())
	// Parameter Manager alone (#2054): its Locations mixin is another
	// service's row.
	pm, err := parametermanager.NewServer("", parametermanager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	pmpb.RegisterParameterManagerServer(srv, pm)
	// Dataform alone (#2105): its Locations and Operations mixins are
	// other services' rows.
	df, err := dataform.NewServer(dataform.Options{})
	if err != nil {
		t.Fatal(err)
	}
	dfpb.RegisterDataformServer(srv, df)
	df.RegisterBeta(srv)
	// Serverless for Apache Spark (#2156): the three controllers; its
	// Locations and Operations mixins are other services' rows.
	dp, err := dataproc.NewServer(dataproc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	dataprocpb.RegisterBatchControllerServer(srv, dp)
	dataprocpb.RegisterSessionControllerServer(srv, dp)
	dataprocpb.RegisterSessionTemplateControllerServer(srv, dp)
	// Dataproc on Compute Engine (#2162).
	dataprocpb.RegisterClusterControllerServer(srv, dp)
	dataprocpb.RegisterJobControllerServer(srv, dp)
	dataprocpb.RegisterAutoscalingPolicyServiceServer(srv, dp)
	dataprocpb.RegisterWorkflowTemplateServiceServer(srv, dp)
	dataprocpb.RegisterNodeGroupControllerServer(srv, dp)
	// Dataflow (#2215): its six services, no engine.
	dfl, err := dataflowsvc.NewServer(dataflowsvc.Options{})
	if err != nil {
		t.Fatal(err)
	}
	dfl.Register(srv)
	// Database Migration Service alone (#2252), with no destinations: its
	// mixins are other services' rows.
	dms, err := datamigration.NewServer("", datamigration.Options{})
	if err != nil {
		t.Fatal(err)
	}
	dmspb.RegisterDataMigrationServiceServer(srv, dms)
	// Managed Service for Apache Kafka alone (#2358), with no brokers: its
	// mixins are other services' rows.
	mk, err := managedkafka.NewServer(managedkafka.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mkpb.RegisterManagedKafkaServer(srv, mk)
	mkpb.RegisterManagedKafkaConnectServer(srv, mk.Connect())
	mk.Registry().Register(srv)
	// App Hub alone (#2110): its mixins are other services' rows.
	ah, err := apphub.NewServer("", apphub.Options{})
	if err != nil {
		t.Fatal(err)
	}
	apphubpb.RegisterAppHubServer(srv, ah)
	// AlloyDB alone (#2191), with no engine: its mixins are other
	// services' rows.
	adb, err := alloydb.NewServer("", "", alloydb.Options{})
	if err != nil {
		t.Fatal(err)
	}
	alloydbpb.RegisterAlloyDBAdminServer(srv, adb)
	// Filestore alone (#2192): its mixins are other services' rows.
	fst, err := filestore.NewServer("", filestore.Options{})
	if err != nil {
		t.Fatal(err)
	}
	filestorepb.RegisterCloudFilestoreManagerServer(srv, fst)
	filestorev1beta1pb.RegisterCloudFilestoreManagerServer(srv, fst.Beta())
	// Cloud Trace (#2118): v1 and v2.
	tr, err := trace.NewServer("")
	if err != nil {
		t.Fatal(err)
	}
	tr.RegisterCloudTrace(srv)
	// The Network Connectivity API alone (#2141): its Locations and
	// Operations mixins are other services' rows.
	ncs, err := networkconnectivity.NewServer(networkconnectivity.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ncs.RegisterAPI(srv)
	// Serverless VPC Access alone (#2140): its mixins are other services'
	// rows.
	va, err := vpcaccess.New(vpcaccess.Options{})
	if err != nil {
		t.Fatal(err)
	}
	vpcaccesspb.RegisterVpcAccessServiceServer(srv, va)
	// Certificate Manager and IAP alone (#2160): their mixins are other
	// services' rows.
	cmSrv, err := certificatemanager.New(certificatemanager.Options{})
	if err != nil {
		t.Fatal(err)
	}
	certificatemanagerpb.RegisterCertificateManagerServer(srv, cmSrv)
	nsSrv, err := networksecurity.New(networksecurity.Options{})
	if err != nil {
		t.Fatal(err)
	}
	networksecuritypb.RegisterNetworkSecurityServer(srv, nsSrv)
	nsSrv.RegisterAddressGroups(srv)
	nsvSrv, err := networkservices.New(networkservices.Options{})
	if err != nil {
		t.Fatal(err)
	}
	networkservicespb.RegisterNetworkServicesServer(srv, nsvSrv)
	networkservicespb.RegisterDepServiceServer(srv, nsvSrv)
	iapSrv, err := iap.New(iap.Options{})
	if err != nil {
		t.Fatal(err)
	}
	iapSrv.Register(srv)
	// Service Directory alone (#2357): its Locations mixin is another
	// service's row.
	sdSrv, err := servicedirectory.New(servicedirectory.Options{})
	if err != nil {
		t.Fatal(err)
	}
	sdSrv.RegisterAPI(srv)
	gkeSrv, err := gke.NewServer(nil, gke.Options{Versions: []gke.Version{{GKE: "1.36.4-gke.0", Image: "kindest/node:v1.36.4"}}})
	if err != nil {
		t.Fatal(err)
	}
	gkeSrv.Register(srv)
	// BigQuery sharing alone: its Operations mixin is another service's row.
	hub, err := analyticshub.NewServer("", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ahpb.RegisterAnalyticsHubServiceServer(srv, hub)
	mon, err := monitoring.NewServer("")
	if err != nil {
		t.Fatal(err)
	}
	mon.Register(srv)
	dts, err := datatransfer.NewServer(store.NewMemory(), sched.RealClock{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	dts.Register(srv)
	rmReg := resourcemanager.New(store.NewMemory())
	rmpb.RegisterProjectsServer(srv, resourcemanager.NewProjectsServer(rmReg))
	rmpb.RegisterFoldersServer(srv, resourcemanager.NewFoldersServer(rmReg))
	rmpb.RegisterOrganizationsServer(srv, resourcemanager.NewOrganizationsServer(rmReg))
	rmpb.RegisterTagKeysServer(srv, resourcemanager.NewTagKeysServer(rmReg))
	rmpb.RegisterTagValuesServer(srv, resourcemanager.NewTagValuesServer(rmReg))
	rmpb.RegisterTagBindingsServer(srv, resourcemanager.NewTagBindingsServer(rmReg))
	rmpb.RegisterTagHoldsServer(srv, resourcemanager.NewTagHoldsServer(rmReg))
	iamadminpb.RegisterIAMServer(srv, resourcemanager.NewIAMAdminServer(rmReg))
	iamv2pb.RegisterPoliciesServer(srv, resourcemanager.NewPoliciesServer(rmReg))
	iamv3pb.RegisterPrincipalAccessBoundaryPoliciesServer(srv, resourcemanager.NewPABServer(rmReg))
	iamv3pb.RegisterPolicyBindingsServer(srv, resourcemanager.NewBindingsServer(rmReg))
	orgpolicypb.RegisterOrgPolicyServer(srv, resourcemanager.NewOrgPolicyServer(rmReg))
	bill := billing.NewServer(store.NewMemory(), nil, "organizations/1")
	billingpb.RegisterCloudBillingServer(srv, bill)
	billingpb.RegisterCloudCatalogServer(srv, &billing.Catalog{})
	budgetspb.RegisterBudgetServiceServer(srv, bill.Budgets())
	quotas := cloudquotas.NewServer(store.NewMemory(), nil, nil)
	cloudquotaspb.RegisterCloudQuotasServer(srv, quotas)
	cloudquotaspb.RegisterQuotaAdjusterSettingsManagerServer(srv, quotas.Adjuster())
	schedStore := scheduler.NewStore(store.NewMemory())
	scheduler.NewGRPCServer(schedStore, scheduler.NewRunner(schedStore, nil, nil, nil, time.Second), nil).Register(srv)
	// The Locations mixin is registered once, by KMS above (#1291): Cloud
	// Scheduler serves it too, on its own port, and the registry key is global.
	logging.NewServer(logging.NewStore(10)).Register(srv)
	redis := redisadmin.NewServer(redisadmin.Instance{Project: "coverage"}, nil)
	redis.EnableCreate(context.Background(), nil, nil, nil, nil)
	redis.Register(srv)
	redis.EnableClusters(context.Background(), nil, nil, nil)
	redisadmin.NewInstanceV1Beta1Server(redis).Register(srv) // #2433
	redisadmin.NewClusterServer(redis).Register(srv)
	redis.EnableValkey(context.Background(), nil, nil, nil)
	valkey := redisadmin.NewMemorystoreServer(redis)
	valkey.Register(srv)
	valkey.RegisterV1Beta(srv) // #2467
	// With Model Garden deployments (#1840), which an empty request never
	// reaches: no state file is written, no container started.
	ai := vertexai.NewServer(nil)
	ai.SetModelGarden(&modelgarden.Manager{})
	// And the Model Registry (#1940), in memory, with nothing to run a
	// model or copy an artifact: an empty request is refused first.
	ai.SetRegistry("", nil, nil)
	ai.RegisterGRPC(srv)
	adminpb.RegisterFirestoreAdminServer(srv, firestoreadmin.New(""))
	dsadminpb.RegisterDatastoreAdminServer(srv, callfront.NewDatastoreAdmin("127.0.0.1:1", ""))
	logging.NewAdmin(store.NewMemory()).Register(srv)
	// No Knative: every Cloud Run handler validates its request before
	// reaching the cluster, and an empty request never gets that far.
	runSrv := runadapter.NewServer(nil, "coverage", time.Second)
	runSrv.Register(srv)
	runSrv.Revisions().Register(srv)
	runSrv.Jobs().Register(srv)
	runSrv.WorkerPools().Register(srv)
	runSrv.Instances().Register(srv)
	runSrv.Executions().Register(srv)
	runSrv.Tasks().Register(srv)
	runSrv.Builds(nil, nil).Register(srv)
	runSrv.Builds(nil, nil).SourceUpload().Register(srv) // #1958
	runSrv.ArtifactRegistry().Register(srv)
	runSrv.CloudBuild().Register(srv)
	runSrv.SecureSourceManager(func() string { return "" }).Register(srv)
	runSrv.DeveloperConnect().Register(srv)
	runSrv.Builds(nil, nil).RepositoryManager().Register(srv) // #2197
	grafeas.NewServer(grafeas.NewStore(nil)).Register(srv)
	// FunctionService alone: its IAM and Locations mixins are KMS's above;
	// and Cloud Functions v1 (#1428) over the same functions.
	fns := runSrv.Functions(runSrv.Builds(nil, nil), func() string { return "" })
	functionspb.RegisterFunctionServiceServer(srv, fns)
	fns.V1().Register(srv)
	fns.Eventarc().Register(srv)          // Eventarc (#1877), on the functions' event transport
	fns.EventarcPublisher().Register(srv) // the Eventarc Publishing API (#1947)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()
	conn, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	methods := make([]string, 0, len(reg))
	for m := range reg {
		// Cloud Storage's registry is the server's own method table, and
		// TestStorageEveryUnbuiltMethodIsNotImplemented checks its 501s
		// over HTTP (internal/service/storage).
		if strings.HasPrefix(m, "storage.") {
			continue
		}
		// The Cloud SQL Admin API's registry is its server's method table,
		// and TestEveryUnservedMethodIsNotImplemented checks its 501s over
		// HTTP (internal/service/sqladmin).
		// Cloud Identity's (#1812) is groups_methods.go's table, and
		// TestCloudIdentityUnservedAre501 checks its 501s over HTTP
		// (internal/service/resourcemanager).
		// Compute Engine's (#1936) is methods.go's table, and
		// TestEveryUnservedMethodIsNotImplemented checks its 501s over HTTP
		// (internal/service/compute).
		if strings.HasPrefix(m, "sql.") || strings.HasPrefix(m, "serviceusage.") || strings.HasPrefix(m, "apikeys.") || strings.HasPrefix(m, "backupdr.") ||
			strings.HasPrefix(m, "firebaserules.") ||
			strings.HasPrefix(m, "cloudidentity.") || strings.HasPrefix(m, "compute.") || strings.HasPrefix(m, "siteVerification.") ||
			// The Observability API's (#2117) is logging.ObservabilityMethodStatuses.
			// Cloud Asset Inventory's (#2361) is JSON only, its 501s
			// checked over HTTP by TestCloudAssetUnservedAre501.
			strings.HasPrefix(m, "google.cloud.asset.v1.") ||
			strings.HasPrefix(m, "observability.") ||
			// Cloud DNS's (#2350) is dns.MethodStatuses, its 501s checked
			// through the official client by TestEveryUnservedMethodIs501.
			strings.HasPrefix(m, "dns.") ||
			// The GKE Hub API's (#2357 round 5), its 501s checked over HTTP
			// by TestUnimplementedMethodsAnswer501 (internal/service/gkehub).
			strings.HasPrefix(m, "gkehub.") ||
			strings.HasPrefix(m, "storagebatchoperations.") ||
			strings.HasPrefix(m, "storageinsights.") || strings.HasPrefix(m, "storagetransfer.") ||
			// Workload Identity Federation's (#1941) is
			// workloadidentity_methods.go's table, its 501s checked over
			// HTTP by TestWorkloadIdentityUnservedAre501.
			strings.HasPrefix(m, "iam.projects.locations.workloadIdentityPools.") || m == "sts.token" ||
			// And Workforce Identity Federation's (#2056), by TestWorkforceSubjectsAndUnserved.
			strings.HasPrefix(m, "iam.locations.workforcePools.") {
			continue
		}
		// Cloud Run v1's is the adapter's method table, and
		// TestV1EveryUnservedMethodIsNotImplemented checks its 501s through
		// the official v1 client (internal/adapter/run).
		if strings.HasPrefix(m, "run.") {
			continue
		}
		// The Cloud Storage gRPC API's proto is registered under
		// CloudBurrow's own name, so TestGRPCRegistryMatchesTheServer checks
		// it in its own package (internal/service/storage).
		if strings.HasPrefix(m, "google.storage.v2.") || strings.HasPrefix(m, "google.storage.control.v2.") {
			continue
		}
		// Folder capabilities are v3 REST only (#1519), checked over HTTP
		// by TestFolderCapabilities (internal/service/resourcemanager).
		if strings.HasPrefix(m, "cloudresourcemanager.folders.capabilities.") {
			continue
		}
		// Colab Enterprise runtime templates' IAM methods (#2105) are the
		// IAMPolicy mixin, named by their discovery IDs; TestNotebookTemplateIAM
		// checks them over gRPC and REST (internal/service/vertexai).
		if strings.HasPrefix(m, "aiplatform.projects.locations.notebookRuntimeTemplates.") {
			continue
		}
		// KMS DeleteKeyRing (#1595) has no descriptor (service.proto has
		// no such RPC yet); TestDeleteKeyRingOverGRPC calls it over gRPC
		// (internal/service/kms).
		if m == "google.cloud.kms.v1.KeyManagementService/DeleteKeyRing" {
			continue
		}
		// IAM ListRoles with no parent lists Google's predefined roles,
		// which are UNIMPLEMENTED by design (#1743); with a parent it is
		// served, as TestCustomRolesThroughTheOfficialClient checks
		// (internal/service/resourcemanager).
		if m == "google.iam.admin.v1.IAM/ListRoles" {
			continue
		}
		methods = append(methods, m)
	}
	sort.Strings(methods)
	for _, full := range methods {
		want := reg[full]
		svcName, name, _ := cut(full)
		d, err := protoregistry.GlobalFiles.FindDescriptorByName(protoreflect.FullName(svcName))
		if err != nil {
			t.Errorf("%s: %v", full, err)
			continue
		}
		md := d.(protoreflect.ServiceDescriptor).Methods().ByName(protoreflect.Name(name))
		if md == nil {
			t.Errorf("%s: no such method", full)
			continue
		}
		st := invoke(t, conn, full, md)
		code := st.Code()
		unimplemented := code == codes.Unimplemented
		switch {
		case (want == regUnimplemented || want == regNotServed) && !unimplemented:
			t.Errorf("%s is %s in the registry, but the server returned %v", full, want, code)
		case want == regImplemented && unimplemented:
			t.Errorf("%s is implemented in the registry, but the server returned UNIMPLEMENTED", full)
		case unimplemented && !namesMethod(st.Message(), full):
			t.Errorf("%s answers UNIMPLEMENTED with %q, which does not name the method: a 501 must say which method is not served (#2623)", full, st.Message())
		}
	}
}

// namesMethod reports whether an UNIMPLEMENTED message names the method
// full (package.Service/Method): by its name, Method, as gRPC's own
// "method Method not implemented" does; by its REST name, method, as in
// "migrationJobs.method"; or by its full name. A client that gets a 501
// learns what was refused, not only that something was (#2623).
func namesMethod(msg, full string) bool {
	_, name, _ := cut(full)
	if name == "" {
		return false
	}
	rest := strings.ToLower(name[:1]) + name[1:]
	return containsWord(msg, name) || containsWord(msg, rest) || strings.Contains(msg, full) || strings.Contains(msg, strings.Replace(full, "/", ".", 1))
}

// containsWord reports whether s holds word bounded by non-identifier
// characters, so that Get is not found in GetFoo.
func containsWord(s, word string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], word)
		if j < 0 {
			return false
		}
		start, end := i+j, i+j+len(word)
		if (start == 0 || !isIdent(s[start-1])) && (end == len(s) || !isIdent(s[end])) {
			return true
		}
		i = start + 1
	}
}

func isIdent(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func cut(full string) (service, method string, ok bool) {
	for i := len(full) - 1; i >= 0; i-- {
		if full[i] == '/' {
			return full[:i], full[i+1:], true
		}
	}
	return full, "", false
}

func invoke(t *testing.T, conn *grpc.ClientConn, full string, md protoreflect.MethodDescriptor) (st *status.Status) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s panicked on an empty request: %v", full, r)
			st = status.New(codes.Internal, fmt.Sprint(r))
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := fmt.Sprintf("/%s", full)
	if md.IsStreamingClient() || md.IsStreamingServer() {
		stream, err := conn.NewStream(ctx, &grpc.StreamDesc{ServerStreams: md.IsStreamingServer(), ClientStreams: md.IsStreamingClient()}, path)
		if err != nil {
			return status.Convert(err)
		}
		_ = stream.SendMsg(dynamicpb.NewMessage(md.Input()))
		_ = stream.CloseSend()
		return status.Convert(stream.RecvMsg(dynamicpb.NewMessage(md.Output())))
	}
	return status.Convert(conn.Invoke(ctx, path, dynamicpb.NewMessage(md.Input()), dynamicpb.NewMessage(md.Output())))
}

func TestNamesMethod(t *testing.T) {
	for _, c := range []struct {
		msg  string
		want bool
	}{
		{"method CreateFoo not implemented", true},
		{"projects.locations.foos.createFoo is not served", true},
		{"a.b.v1.Svc/CreateFoo is not served", true},
		{"a.b.v1.Svc.CreateFoo is not served", true},
		{"not implemented", false},
		{"method CreateFooBar not implemented", false},
		{"encryptionSpec is not supported", false},
	} {
		if got := namesMethod(c.msg, "a.b.v1.Svc/CreateFoo"); got != c.want {
			t.Errorf("namesMethod(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
}
