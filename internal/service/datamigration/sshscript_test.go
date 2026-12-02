package datamigration

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

func TestGenerateSshScript(t *testing.T) {
	ctx := context.Background()
	f := newFake()
	f.existing["dest1"] = "MYSQL_8_4"
	s, err := NewServer("", Options{Backend: f, CloudSQL: true, Poll: 10 * time.Millisecond,
		ScriptEnv: func() ([]string, error) {
			return []string{"CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE='http://127.0.0.1:20999/compute/v1/'", "CLOUDSDK_AUTH_DISABLE_CREDENTIALS='true'"}, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, mysqlSource("my"))))
	mustOK(t, wait(t, s)(s.CreateConnectionProfile(ctx, existingMySQL("dst", "dest1"))))
	job := parent + "/migrationJobs/j"
	mustOK(t, wait(t, s)(s.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: "j",
		MigrationJob: &dmspb.MigrationJob{Type: dmspb.MigrationJob_CONTINUOUS, Source: parent + "/connectionProfiles/my",
			Destination: parent + "/connectionProfiles/dst"}})))

	create := &dmspb.GenerateSshScriptRequest_VmCreationConfig{VmCreationConfig: &dmspb.VmCreationConfig{VmMachineType: "e2-small", VmZone: "us-central1-a"}}
	for _, c := range []struct {
		what string
		req  *dmspb.GenerateSshScriptRequest
		code codes.Code
	}{
		{"no vm", &dmspb.GenerateSshScriptRequest{MigrationJob: job, VmPort: 2222, VmConfig: create}, codes.InvalidArgument},
		{"a bad vm name", &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "Bad_VM", VmPort: 2222, VmConfig: create}, codes.InvalidArgument},
		{"no port", &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmConfig: create}, codes.InvalidArgument},
		{"no vm config", &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmPort: 2222}, codes.InvalidArgument},
		{"no machine type", &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmPort: 2222,
			VmConfig: &dmspb.GenerateSshScriptRequest_VmCreationConfig{VmCreationConfig: &dmspb.VmCreationConfig{}}}, codes.InvalidArgument},
		{"a selection without a zone", &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmPort: 2222,
			VmConfig: &dmspb.GenerateSshScriptRequest_VmSelectionConfig{VmSelectionConfig: &dmspb.VmSelectionConfig{}}}, codes.InvalidArgument},
		{"a quote in the subnet", &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmPort: 2222,
			VmConfig: &dmspb.GenerateSshScriptRequest_VmCreationConfig{VmCreationConfig: &dmspb.VmCreationConfig{VmMachineType: "e2-small", Subnet: "a'b"}}}, codes.InvalidArgument},
		{"a missing job", &dmspb.GenerateSshScriptRequest{MigrationJob: parent + "/migrationJobs/none", Vm: "bastion", VmPort: 2222, VmConfig: create}, codes.NotFound},
	} {
		if _, err := s.GenerateSshScript(ctx, c.req); apierror.From(err).Code != c.code {
			t.Errorf("%s: %v, want %s", c.what, err, c.code)
		}
	}

	out, err := s.GenerateSshScript(ctx, &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmPort: 2222,
		VmConfig: &dmspb.GenerateSshScriptRequest_VmCreationConfig{VmCreationConfig: &dmspb.VmCreationConfig{VmMachineType: "e2-small", Subnet: "default"}}})
	if err != nil {
		t.Fatal(err)
	}
	script := out.GetScript()
	exports := strings.Index(script, "export CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE=")
	for _, want := range []string{"export SUBNET_NAME='default'", "gcloud compute instances create \"${VM_NAME}\"", "--machine-type=\"${VM_MACHINE_TYPE}\"",
		"export ZONE='us-central1-b'", "export SOURCE_DB_LOCAL_IP='mysrc'", "export SOURCE_DB_LOCAL_PORT=3306", "export VM_PORT=2222",
		"GatewayPorts yes", "gcloud compute ssh", `-R "0.0.0.0:${VM_PORT}:${SOURCE_DB_LOCAL_IP}:${SOURCE_DB_LOCAL_PORT}"`, "VM server IP:"} {
		if !strings.Contains(script, want) {
			t.Errorf("the script has no %q:\n%s", want, script)
		}
	}
	// The settings come before the first gcloud command.
	if exports < 0 || exports > strings.Index(script, "\ngcloud ") {
		t.Errorf("gcloud runs before its settings:\n%s", script)
	}
	sel, err := s.GenerateSshScript(ctx, &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmPort: 2222,
		VmConfig: &dmspb.GenerateSshScriptRequest_VmSelectionConfig{VmSelectionConfig: &dmspb.VmSelectionConfig{VmZone: "us-central1-c"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sel.GetScript(), "instances create") || !strings.Contains(sel.GetScript(), "export ZONE='us-central1-c'") {
		t.Errorf("the selected VM's script:\n%s", sel.GetScript())
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		for _, sc := range []string{script, sel.GetScript()} {
			cmd := exec.Command(bash, "-n")
			cmd.Stdin = strings.NewReader(sc)
			if b, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("bash -n: %v %s\n%s", err, b, sc)
			}
		}
	}
	// Without Compute Engine the script cannot be written.
	s.opts.ScriptEnv = nil
	if _, err := s.GenerateSshScript(ctx, &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "bastion", VmPort: 2222, VmConfig: create}); apierror.From(err).Code != codes.FailedPrecondition {
		t.Errorf("without Compute Engine: %v", err)
	}
}
