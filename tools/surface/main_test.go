package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// repo writes files under a temp repository root.
func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const compatSrc = `package compat

import (
	"net/http"
	"testing"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	taskspb "cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	compute "cloud.google.com/go/compute/apiv1"
	computepb "cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/storage"
	dns "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
)

func tasksClient(t *testing.T) *cloudtasks.Client { c, _ := cloudtasks.NewClient(nil, option.WithoutAuthentication()); return c }

// A gapic call named for the RPC, through a helper.
func TestTasksCall(t *testing.T) {
	c := tasksClient(t)
	c.CreateQueue(nil, &taskspb.CreateQueueRequest{})
}

// A handwritten client: storage.objects.insert is NewWriter.
func TestStorageHandwritten(t *testing.T) {
	c, _ := storage.NewClient(nil)
	c.Bucket("b").Object("o").NewWriter(nil)
}

// Raw HTTP: no SDK at all, whatever it claims.
func TestRawHTTP(t *testing.T) {
	http.Post("http://x/storage/v1/b/b/o", "", nil)
}

// A REST client's resource and verb.
func TestDNS(t *testing.T) {
	s, _ := dns.NewService(nil)
	s.ManagedZones.Create("p", nil).Do()
}

// The Compute gapic client: the request type names the method.
func TestCompute(t *testing.T) {
	c, _ := compute.NewNetworksRESTClient(nil)
	c.Insert(nil, &computepb.InsertNetworkRequest{})
}

// gcloud, the Google Cloud SDK, by a method of a session type.
func TestGcloud(t *testing.T) {
	g := &session{}
	g.run("tasks", "queues", "list")
}

type session struct{}

func (s *session) run(args ...string) { exec("gcloud", args...) }

func exec(string, ...string) {}

// A Python program of testdata that installs the official SDK.
func TestPython(t *testing.T) {
	run("docker", "build", "testdata/aiplatformpy")
}

func run(...string) {}

// The wrong API's SDK: a Tasks client cannot call Cloud Storage.
func TestWrongSDK(t *testing.T) {
	tasksClient(t).GetQueue(nil, nil)
}
`

func TestEvidence(t *testing.T) {
	root := repo(t, map[string]string{
		"test/compat/x_test.go":            compatSrc,
		"testdata/aiplatformpy/Dockerfile": "FROM python\nRUN pip install google-cloud-aiplatform==2.9.0\n",
	})
	c, err := loadCompat(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		test, method string
		want         Evidence
	}{
		{"TestTasksCall", "google.cloud.tasks.v2.CloudTasks/CreateQueue", EvidenceCall},
		{"TestTasksCall", "google.cloud.tasks.v2.CloudTasks/DeleteQueue", EvidenceSDK},
		{"TestTasksCall", "google.cloud.location.Locations/ListLocations", EvidenceSDK},
		{"TestStorageHandwritten", "storage.objects.insert", EvidenceSDK},
		{"TestRawHTTP", "storage.objects.insert", EvidenceNone},
		{"TestDNS", "dns.managedZones.create", EvidenceCall},
		{"TestDNS", "dns.managedZones.delete", EvidenceSDK},
		{"TestCompute", "compute.networks.insert", EvidenceCall},
		{"TestCompute", "compute.firewalls.insert", EvidenceSDK},
		{"TestGcloud", "google.cloud.tasks.v2.CloudTasks/ListQueues", EvidenceSDK},
		{"TestPython", "google.cloud.aiplatform.v1.EndpointService/CreateEndpoint", EvidenceSDK},
		{"TestWrongSDK", "storage.objects.insert", EvidenceNone},
		{"TestNoSuchTest", "storage.objects.insert", EvidenceNone},
	} {
		if got := c.evidenceFor(tc.test, tc.method); got != tc.want {
			t.Errorf("evidenceFor(%s, %s) = %s; want %s", tc.test, tc.method, got, tc.want)
		}
	}
}

func TestSDKFor(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{"google.cloud.kms.v1.KeyManagementService/Encrypt", "cloud.google.com/go/kms/apiv1", true},
		{"google.cloud.kms.v1.KeyManagementService/Encrypt", "cloud.google.com/go/storage", false},
		{"google.devtools.cloudbuild.v1.CloudBuild/CreateBuild", "cloud.google.com/go/cloudbuild/apiv1/v2", true},
		{"sql.instances.insert", "google.golang.org/api/sqladmin/v1", true},
		{"cloudresourcemanager.projects.get", "cloud.google.com/go/resourcemanager/apiv3", true},
		{"google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob", "google.golang.org/api/datamigration/v1", true},
		{"google.cloud.aiplatform.v1.PredictionService/GenerateContent", "google.golang.org/genai", true},
		{"bigquery.jobs.insert", "cloud.google.com/go/pubsub", false},
		{"google.longrunning.Operations/GetOperation", "cloud.google.com/go/pubsub", true},
	} {
		if got := sdkFor(tc.method, tc.path); got != tc.want {
			t.Errorf("sdkFor(%s, %s) = %v; want %v", tc.method, tc.path, got, tc.want)
		}
	}
}

func TestOfficial(t *testing.T) {
	for path, want := range map[string]bool{
		"cloud.google.com/go/kms/apiv1":               true,
		"google.golang.org/api/dns/v1":                true,
		"google.golang.org/genai":                     true,
		"google.golang.org/api/option":                false,
		"google.golang.org/api/iterator":              false,
		"cloud.google.com/go/compute/metadata":        false,
		"google.golang.org/grpc":                      false,
		"github.com/cloudburrow/cloudburrow/internal": false,
	} {
		if got := isOfficial(path); got != want {
			t.Errorf("isOfficial(%s) = %v; want %v", path, got, want)
		}
	}
}

func TestRequestTypes(t *testing.T) {
	for method, want := range map[string][]string{
		"google.cloud.tasks.v2.CloudTasks/CreateQueue": {"CreateQueueRequest"},
		"compute.networks.insert":                      {"InsertNetworksRequest", "InsertNetworkRequest"},
		"compute.addresses.get":                        {"GetAddressesRequest", "GetAddressRequest", "GetAddresseRequest"},
		"compute.securityPolicies.list":                {"ListSecurityPoliciesRequest", "ListSecurityPolicyRequest", "ListSecurityPolicieRequest"},
		"bigquery.query":                               nil,
	} {
		if got := requestTypes(method); !reflect.DeepEqual(got, want) {
			t.Errorf("requestTypes(%s) = %v; want %v", method, got, want)
		}
	}
}

func TestClassify(t *testing.T) {
	root := repo(t, map[string]string{"test/compat/x_test.go": compatSrc})
	c, err := loadCompat(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		in   coverageRow
		want Row
	}{
		{coverageRow{Method: "storage.objects.insert", Status: "Verified", Tests: []string{"test/compat/x_test.go:9 TestRawHTTP", "test/compat/x_test.go:5 TestStorageHandwritten"}},
			Row{Service: "s", Method: "storage.objects.insert", Status: StatusTested, Evidence: "sdk", Tests: []string{"TestStorageHandwritten"}}},
		{coverageRow{Method: "storage.objects.insert", Status: "Verified", Tests: []string{"test/compat/x_test.go:9 TestRawHTTP"}},
			Row{Service: "s", Method: "storage.objects.insert", Status: StatusMissing, Evidence: "unbacked", Tests: []string{"TestRawHTTP"}}},
		{coverageRow{Method: "google.cloud.tasks.v2.CloudTasks/CreateQueue", Status: "Verified", Tests: []string{"a TestGcloud", "b TestTasksCall"}},
			Row{Service: "s", Method: "google.cloud.tasks.v2.CloudTasks/CreateQueue", Status: StatusTested, Evidence: "call", Tests: []string{"TestTasksCall"}}},
		{coverageRow{Method: "m/A", Status: "Unimplemented"}, Row{Service: "s", Method: "m/A", Status: Status501, Evidence: "unimplemented"}},
		{coverageRow{Method: "m/A", Status: "Refused", Tests: []string{"x TestT"}}, Row{Service: "s", Method: "m/A", Status: Status501, Evidence: "refused", Tests: []string{"TestT"}}},
		{coverageRow{Method: "m/A", Status: "Implemented"}, Row{Service: "s", Method: "m/A", Status: StatusMissing, Evidence: "untested"}},
		{coverageRow{Method: "m/A", Status: "Not served"}, Row{Service: "s", Method: "m/A", Status: StatusMissing, Evidence: "not-served"}},
		{coverageRow{Method: "m/A", Status: "Unknown"}, Row{Service: "s", Method: "m/A", Status: StatusMissing, Evidence: "unknown"}},
	} {
		if got := classify(c, nil, "s", tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("classify(%+v) =\n  %+v; want\n  %+v", tc.in, got, tc.want)
		}
	}
}

func TestBaseline(t *testing.T) {
	svcs := []Service{{Key: "s", Rows: []Row{
		{Service: "s", Method: "m/Old", Status: StatusMissing, Evidence: "untested"},
		{Service: "s", Method: "m/New", Status: StatusMissing, Evidence: "untested"},
		{Service: "s", Method: "m/Done", Status: StatusTested},
	}}}
	got := checkBaseline(svcs, map[string]bool{"s\tm/Old": true, "s\tm/Done": true})
	if len(got) != 2 || !strings.Contains(strings.Join(got, "\n"), "m/New (s) is missing") ||
		!strings.Contains(strings.Join(got, "\n"), "no longer missing") {
		t.Errorf("checkBaseline = %q; want m/New newly missing and m/Done no longer missing", got)
	}
	if got := checkBaseline(svcs, map[string]bool{"s\tm/Old": true, "s\tm/New": true}); len(got) != 0 {
		t.Errorf("checkBaseline with an exact baseline = %q; want nothing", got)
	}
	if got := checkShrinks(map[string]bool{"a": true, "b": true}, map[string]bool{"a": true}); len(got) != 0 {
		t.Errorf("checkShrinks of a shrunk baseline = %q", got)
	}
	if got := checkShrinks(map[string]bool{"s\ta": true}, map[string]bool{"s\ta": true, "s\tc": true}); len(got) != 1 || !strings.Contains(got[0], `gained "s c"`) {
		t.Errorf("checkShrinks of a grown baseline = %q", got)
	}
}

func TestReadBaseline(t *testing.T) {
	root := repo(t, map[string]string{"b.tsv": "# comment\n\ns\tm/A\n  s\tm/B  \n"})
	got, err := readBaseline(filepath.Join(root, "b.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]bool{"s\tm/A": true, "s\tm/B": true}; !reflect.DeepEqual(got, want) {
		t.Errorf("readBaseline = %v; want %v", got, want)
	}
}

// The committed audit is the repository's: current, and no method missing
// that the baseline does not list.
func TestRepositoryAudit(t *testing.T) {
	if err := run("../..", true, "", ""); err != nil {
		t.Fatal(err)
	}
}
