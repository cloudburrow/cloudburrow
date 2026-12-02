//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
	resourcemanagerpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The #2257 round-4 tests: IAM database authentication and Private
// Service Connect for destination profiles, REGIONAL Cloud SQL
// destinations, generateSshScript and Promote's failback.

// TestDataMigrationIAMAuthenticationPrivateServiceConnect (#2257),
// through gcloud and the official Go client: a destination profile of an
// existing Cloud SQL for PostgreSQL instance created with Private Service
// Connect enabled and the IAM authentication flag on, made with gcloud's
// `connection-profiles create postgresql --role=DESTINATION
// --cloudsql-instance --enable-iam-authentication
// --psc-service-attachment --host=<the instance's dnsName>`: its username
// is Database Migration Service's service agent,
// service-PROJECT_NUMBER@gcp-sa-datamigration.iam.gserviceaccount.com
// ("The username will be overridden by the DMS service agent
// principal"), and its connectivity the instance's
// pscServiceAttachmentLink. The flag on a source, and an attachment with
// a host other than the instance's dnsName, are refused. A conversion
// workspace seeded from the profile signs in as the agent: it fails while
// the agent is not an IAM user of the instance, and while the agent lacks
// roles/cloudsql.instanceUser, and succeeds once it is and holds it.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/GetConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/SeedConversionWorkspace, google.cloud.clouddms.v1.DataMigrationService/DescribeDatabaseEntities
func TestDataMigrationIAMAuthenticationPrivateServiceConnect(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	project := iamProject(t, h, "dmsiam-")
	c := dmsClient(t, h)
	ctx := dmsCtx(t)
	svc := sqlAdminService(t, h)
	g := newGcloudSession(t, h)
	try := func(a ...string) (string, error) {
		return g.run(nil, append(append([]string{"database-migration"}, a...), "--region", "us-central1", "--project", project, "--quiet")...)
	}
	run := func(a ...string) string {
		t.Helper()
		out, err := try(a...)
		if err != nil {
			t.Fatalf("gcloud database-migration %s: %v\n%s", strings.Join(a, " "), err, out)
		}
		return out
	}
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6

	// The agent's email, from the project's number.
	rm, err := resourcemanager.NewProjectsClient(ctx, rmOptionsAt(h.Endpoint(EnvResourceManager))...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rm.Close() })
	pr, err := rm.GetProject(ctx, &resourcemanagerpb.GetProjectRequest{Name: "projects/" + project})
	if err != nil {
		t.Fatal(err)
	}
	agent := "service-" + strings.TrimPrefix(pr.GetName(), "projects/") + "@gcp-sa-datamigration.iam.gserviceaccount.com"

	inst := fmt.Sprintf("dms-psc-%d", n)
	createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: inst, DatabaseVersion: "POSTGRES_16", Region: "us-central1",
		RootPassword: pgRootPassword, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
			DatabaseFlags:   []*sqladmin.DatabaseFlags{{Name: "cloudsql.iam_authentication", Value: "on"}},
			IpConfiguration: &sqladmin.IpConfiguration{Ipv4Enabled: true, PscConfig: &sqladmin.PscConfig{PscEnabled: true, AllowedConsumerProjects: []string{project}}}}})
	in, err := svc.Instances.Get(project, inst).Do()
	if err != nil || in.PscServiceAttachmentLink == "" || in.DnsName == "" {
		t.Fatalf("the PSC instance: %+v %v", in, err)
	}

	dstID, cwID := fmt.Sprintf("iam-dst-%d", n), fmt.Sprintf("iam-cw-%d", n)
	dst, cw := parent+"/connectionProfiles/"+dstID, parent+"/conversionWorkspaces/"+cwID
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := c.DeleteConversionWorkspace(ctx, &dmspb.DeleteConversionWorkspaceRequest{Name: cw}); err == nil {
			_ = op.Wait(ctx)
		}
		if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: dst}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	// The flag is a destination's: a source profile with it is refused.
	if out, err := try("connection-profiles", "create", "postgresql", dstID+"-src", "--host", "10.1.2.3", "--port", "5432",
		"--enable-iam-authentication", "--role", "SOURCE", "--no-async"); err == nil || !strings.Contains(out, "only supported for PostgreSQL destinations") {
		t.Errorf("an IAM source profile: %v %s", err, out)
	}
	// The host with an attachment is the instance's dnsName.
	if out, err := try("connection-profiles", "create", "postgresql", dstID+"-host", "--role", "DESTINATION", "--cloudsql-instance", inst,
		"--host", "10.9.9.9", "--port", "5432", "--enable-iam-authentication", "--psc-service-attachment", in.PscServiceAttachmentLink, "--no-async"); err == nil ||
		!strings.Contains(out, "dns_name") {
		t.Errorf("a PSC profile with another host: %v %s", err, out)
	}
	run("connection-profiles", "create", "postgresql", dstID, "--role", "DESTINATION", "--cloudsql-instance", inst,
		"--host", in.DnsName, "--port", "5432", "--enable-iam-authentication", "--psc-service-attachment", in.PscServiceAttachmentLink, "--no-async")
	p, err := c.GetConnectionProfile(ctx, &dmspb.GetConnectionProfileRequest{Name: dst})
	if err != nil {
		t.Fatal(err)
	}
	pg := p.GetPostgresql()
	if p.GetState() != dmspb.ConnectionProfile_READY || pg.GetUsername() != agent || pg.GetPasswordSet() || pg.GetCloudSqlId() != inst ||
		pg.GetPrivateServiceConnectConnectivity().GetServiceAttachment() != in.PscServiceAttachmentLink {
		t.Fatalf("the IAM PSC profile (want username %s): %v", agent, p)
	}
	if out := run("connection-profiles", "describe", dstID, "--format", "value(postgresql.enableIamAuthentication)"); !strings.Contains(strings.ToLower(out), "true") {
		t.Errorf("gcloud describe's enableIamAuthentication: %s", out)
	}

	cop, err := c.CreateConversionWorkspace(ctx, &dmspb.CreateConversionWorkspaceRequest{Parent: parent, ConversionWorkspaceId: cwID,
		ConversionWorkspace: &dmspb.ConversionWorkspace{Source: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_ORACLE, Version: "19"},
			Destination: &dmspb.DatabaseEngineInfo{Engine: dmspb.DatabaseEngine_POSTGRESQL, Version: "16"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	seed := func() error {
		op, err := c.SeedConversionWorkspace(ctx, &dmspb.SeedConversionWorkspaceRequest{Name: cw,
			SeedFrom: &dmspb.SeedConversionWorkspaceRequest_DestinationConnectionProfile{DestinationConnectionProfile: dst}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	// Not yet an IAM user of the instance.
	if err := seed(); err == nil || !strings.Contains(err.Error(), "not an IAM user") {
		t.Fatalf("a seed before the agent is a database user: %v", err)
	}
	op, err := svc.Users.Insert(project, inst, &sqladmin.User{Name: agent, Type: "CLOUD_IAM_SERVICE_ACCOUNT"}).Do()
	if err != nil {
		t.Fatalf("users.insert of %s: %v", agent, err)
	}
	waitSQLOp(t, svc, project, op)
	// A database user without the login permission.
	if err := seed(); err == nil || !strings.Contains(err.Error(), "cloudsql.instances.login") {
		t.Fatalf("a seed before the agent holds %s: %v", sqlInstanceUserRole, err)
	}
	projectRoles(t, h, project, "serviceAccount:"+agent)(sqlInstanceUserRole, true)
	eventually(t, "a seed as the service agent", seed)
	it := c.DescribeDatabaseEntities(ctx, &dmspb.DescribeDatabaseEntitiesRequest{ConversionWorkspace: cw, Tree: dmspb.DescribeDatabaseEntitiesRequest_DESTINATION_TREE})
	if _, err := it.Next(); err != nil && !strings.Contains(err.Error(), "no more items") {
		t.Errorf("the seeded destination tree: %v", err)
	}
}

// TestDataMigrationRegionalCloudSQLDestination (#2257): continuous
// migrations of a PostgreSQL and a MySQL server into Cloud SQL
// destinations the destination profile creates highly available, made
// with gcloud's `connection-profiles create cloudsql
// --availability-type=REGIONAL --zone --secondary-zone` (Google's
// console's "Multiple zones (Highly available)"); the same zone twice is
// refused ("they must be different zones"). The instance is REGIONAL in
// its primary and secondary zones; the full dump and a row written after
// reach it. On the PostgreSQL job, gcloud's `migration-jobs
// generate-ssh-script` writes the reverse-SSH tunnel's script for a VM to
// create and for an existing one, which bash parses, and `migration-jobs
// promote --failback`, outside a FAILBACK phase, fails with
// FAILED_PRECONDITION and leaves the job running. Promote leaves the
// instance standalone, still REGIONAL, and writable.
// covers: google.cloud.clouddms.v1.DataMigrationService/CreateConnectionProfile, google.cloud.clouddms.v1.DataMigrationService/CreateMigrationJob, google.cloud.clouddms.v1.DataMigrationService/StartMigrationJob, google.cloud.clouddms.v1.DataMigrationService/GenerateSshScript, google.cloud.clouddms.v1.DataMigrationService/PromoteMigrationJob, google.cloud.clouddms.v1.DataMigrationService/DeleteMigrationJob
func TestDataMigrationRegionalCloudSQLDestination(t *testing.T) {
	h := New(t)
	type engine struct {
		name, env, version, rootUser string
		mysql                        bool
	}
	var engines []engine
	if os.Getenv(EnvCloudSQL) != "" {
		engines = append(engines, engine{"postgres", EnvCloudSQL, "POSTGRES_15", "postgres", false})
	}
	if os.Getenv(EnvMySQL) != "" {
		engines = append(engines, engine{"mysql", EnvMySQL, "MYSQL_8_0", "root", true})
	}
	if len(engines) == 0 {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	c := dmsClient(t, h)
	ctx := dmsCtx(t)
	run, try, project := dmsGcloud(t, h)
	svc := sqlAdminService(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	for _, eng := range engines {
		t.Run(eng.name, func(t *testing.T) {
			h := h.For(t)
			src := startDMSSource(t, eng.mysql)
			if eng.mysql {
				src.mustExec(t, "", "CREATE DATABASE shop")
				src.mustExec(t, "shop", "CREATE TABLE orders (id int AUTO_INCREMENT PRIMARY KEY, item varchar(64) NOT NULL) ENGINE=InnoDB",
					"INSERT INTO orders (item) VALUES ('a'), ('b'), ('c'), ('d'), ('e')")
			} else {
				dmsPostgresSeed(t, src)
			}
			want := 5
			if !eng.mysql {
				want = 50
			}
			srcID, dstID, jobID := fmt.Sprintf("ha-src-%s-%d", eng.name[:2], n), fmt.Sprintf("ha-dst-%s-%d", eng.name[:2], n), fmt.Sprintf("ha-job-%s-%d", eng.name[:2], n)
			job := parent + "/migrationJobs/" + jobID
			t.Cleanup(func() {
				ctx := context.Background()
				if op, err := c.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: job, Force: true}); err == nil {
					_ = op.Wait(ctx)
				}
				for _, p := range []string{dstID, srcID} {
					if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/" + p}); err == nil {
						_ = op.Wait(ctx)
					}
				}
				if op, err := svc.Instances.Delete(project, dstID).Do(); err == nil {
					waitSQLOp(t, svc, project, op)
				}
			})
			dmsCreateProfile(t, ctx, c, parent, srcID, dmsSourceProfile(src))
			if out, err := try("connection-profiles", "create", "cloudsql", dstID+"-x", "--source-id", srcID, "--database-version", eng.version,
				"--tier", "db-custom-1-3840", "--root-password", "Root-pass1", "--availability-type", "REGIONAL",
				"--zone", "us-central1-a", "--secondary-zone", "us-central1-a", "--no-async"); err == nil || !strings.Contains(out, "different zones") {
				t.Errorf("the same primary and secondary zone: %v %s", err, out)
			}
			run("connection-profiles", "create", "cloudsql", dstID, "--source-id", srcID, "--database-version", eng.version,
				"--tier", "db-custom-1-3840", "--root-password", "Root-pass1", "--availability-type", "REGIONAL",
				"--zone", "us-central1-a", "--secondary-zone", "us-central1-c", "--no-async")
			in, err := svc.Instances.Get(project, dstID).Do()
			if err != nil || in.Settings.AvailabilityType != "REGIONAL" || in.GceZone != "us-central1-a" || in.SecondaryGceZone != "us-central1-c" {
				t.Fatalf("the destination instance: %+v %v", in, err)
			}
			jop, err := c.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: jobID, MigrationJob: &dmspb.MigrationJob{
				Type: dmspb.MigrationJob_CONTINUOUS, Source: parent + "/connectionProfiles/" + srcID, Destination: parent + "/connectionProfiles/" + dstID,
				Connectivity: &dmspb.MigrationJob_StaticIpConnectivity{StaticIpConnectivity: &dmspb.StaticIpConnectivity{}}}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := jop.Wait(ctx); err != nil {
				t.Fatal(err)
			}
			sop, err := c.StartMigrationJob(ctx, &dmspb.StartMigrationJobRequest{Name: job, SkipValidation: !eng.mysql})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := sop.Wait(ctx); err != nil {
				t.Fatalf("start: %v", err)
			}
			dmsWaitFor(t, ctx, c, job, "the CDC phase", inCDC)

			conn := project + ":us-central1:" + dstID
			var db *sql.DB
			if eng.mysql {
				db = mysqlOpen(t, h, conn, "root", "Root-pass1", "shop")
			} else {
				db = sqlEngine{}.open(t, h, conn, "postgres", "Root-pass1", "shop")
			}
			count := func() (int, error) {
				var k int
				err := db.QueryRowContext(ctx, "SELECT count(*) FROM orders").Scan(&k)
				return k, err
			}
			eventually(t, "the full dump", func() error {
				if k, err := count(); err != nil || k != want {
					return fmt.Errorf("%d rows, %v", k, err)
				}
				return nil
			})
			src.mustExec(t, "shop", "INSERT INTO orders (item) VALUES ('after-start')")
			eventually(t, "the CDC row", func() error {
				if k, err := count(); err != nil || k != want+1 {
					return fmt.Errorf("%d rows, %v", k, err)
				}
				return nil
			})

			if !eng.mysql {
				// generateSshScript, for a VM to create and an existing one.
				create := run("migration-jobs", "generate-ssh-script", jobID, "--vm", "dms-bastion", "--vm-port", "2222",
					"--vm-machine-type", "e2-micro", "--vm-zone-create", "us-central1-a", "--subnet", "default", "--format", "value(script)")
				for _, w := range []string{"gcloud compute instances create", "export SUBNET_NAME='default'", "export VM_PORT=2222",
					"export SOURCE_DB_LOCAL_IP='" + src.ip + "'", "export SOURCE_DB_LOCAL_PORT=5432", "GatewayPorts yes", "gcloud compute ssh",
					"export CLOUDSDK_API_ENDPOINT_OVERRIDES_COMPUTE=", "VM server IP"} {
					if !strings.Contains(create, w) {
						t.Errorf("the creating script lacks %q:\n%s", w, create)
					}
				}
				existing := run("migration-jobs", "generate-ssh-script", jobID, "--vm", "dms-bastion", "--vm-port", "2222",
					"--vm-zone", "us-central1-c", "--format", "value(script)")
				if strings.Contains(existing, "instances create") || !strings.Contains(existing, "export ZONE='us-central1-c'") {
					t.Errorf("the existing VM's script:\n%s", existing)
				}
				for _, sc := range []string{create, existing} {
					cmd := exec.Command("bash", "-n")
					cmd.Stdin = strings.NewReader(sc)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Errorf("bash -n: %v %s", err, out)
					}
				}
				if _, err := c.GenerateSshScript(ctx, &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: "dms-bastion", VmPort: 2222,
					VmConfig: &dmspb.GenerateSshScriptRequest_VmCreationConfig{VmCreationConfig: &dmspb.VmCreationConfig{}}}); status.Code(err) != codes.InvalidArgument {
					t.Errorf("a VM to create without a machine type: %v", err)
				}
				// --failback outside the FAILBACK phase.
				if out, err := try("migration-jobs", "promote", jobID, "--failback"); err == nil || !strings.Contains(out, "FAILBACK phase") {
					t.Errorf("promote --failback in the CDC phase: %v %s", err, out)
				}
				if j := dmsJobState(t, ctx, c, job); !inCDC(j) {
					t.Errorf("the job after a refused failback: %v %v", j.GetState(), j.GetPhase())
				}
			}

			run("migration-jobs", "promote", jobID)
			dmsWaitFor(t, ctx, c, job, "COMPLETED", func(j *dmspb.MigrationJob) bool { return j.GetState() == dmspb.MigrationJob_COMPLETED })
			in, err = svc.Instances.Get(project, dstID).Do()
			if err != nil || in.MasterInstanceName != "" || in.Settings.AvailabilityType != "REGIONAL" || in.SecondaryGceZone != "us-central1-c" {
				t.Fatalf("the promoted instance: %+v %v", in, err)
			}
			eventually(t, "a write on the promoted instance", func() error {
				_, err := db.ExecContext(ctx, "INSERT INTO orders (item) VALUES ('on-destination')")
				return err
			})
		})
	}
}

// TestDataMigrationGenerateSshScriptRuns (#2257): the script
// generateSshScript writes, run as Google's guide says ("in bash from a
// machine that has" gcloud and access to the source), against this
// instance's Compute Engine: it creates the bastion VM, sets its sshd's
// GatewayPorts, prints the VM server IP, and opens the reverse tunnel, so
// the VM's port answers with the source's MySQL greeting. The source is
// published on 127.0.0.1, as the script's machine reaches it. It needs
// Compute Engine VMs (CLOUDBURROW_TEST_COMPUTE).
// covers: google.cloud.clouddms.v1.DataMigrationService/GenerateSshScript
func TestDataMigrationGenerateSshScriptRuns(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	shardEndpoint(h, envSQLCompute, EnvCompute) // the sql shard's Compute Engine, as SQL_COMPUTE
	c := dmsClient(t, h)
	ctx := dmsCtx(t)
	project := h.Project()
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	// The source as the script's machine reaches it: published on
	// 127.0.0.1.
	src := startDMSSourceWith(t, true, dmsSourceOpts{publish: true})
	host, lport, _ := strings.Cut(src.local, ":")

	srcID, dstID, jobID, vm := fmt.Sprintf("ss-src-%d", n), fmt.Sprintf("ss-dst-%d", n), fmt.Sprintf("ss-job-%d", n), fmt.Sprintf("dms-bastion-%d", n)
	job := parent + "/migrationJobs/" + jobID
	sp := dmsSourceProfile(src)
	sp.GetMysql().Host = host
	fmt.Sscan(lport, &sp.GetMysql().Port)
	dmsCreateProfile(t, ctx, c, parent, srcID, sp)
	dmsCreateProfile(t, ctx, c, parent, dstID, &dmspb.ConnectionProfile{ConnectionProfile: &dmspb.ConnectionProfile_Cloudsql{
		Cloudsql: &dmspb.CloudSqlConnectionProfile{Settings: &dmspb.CloudSqlSettings{SourceId: parent + "/connectionProfiles/" + srcID,
			DatabaseVersion: dmspb.CloudSqlSettings_MYSQL_8_0, Tier: "db-custom-1-3840", RootPassword: "Root-pass1"}}}})
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := c.DeleteMigrationJob(ctx, &dmspb.DeleteMigrationJobRequest{Name: job, Force: true}); err == nil {
			_ = op.Wait(ctx)
		}
		if op, err := c.DeleteConnectionProfile(ctx, &dmspb.DeleteConnectionProfileRequest{Name: parent + "/connectionProfiles/" + srcID}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	jop, err := c.CreateMigrationJob(ctx, &dmspb.CreateMigrationJobRequest{Parent: parent, MigrationJobId: jobID, MigrationJob: &dmspb.MigrationJob{
		Type: dmspb.MigrationJob_CONTINUOUS, Source: parent + "/connectionProfiles/" + srcID, Destination: parent + "/connectionProfiles/" + dstID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	out, err := c.GenerateSshScript(ctx, &dmspb.GenerateSshScriptRequest{MigrationJob: job, Vm: vm, VmPort: 3306,
		VmConfig: &dmspb.GenerateSshScriptRequest_VmCreationConfig{VmCreationConfig: &dmspb.VmCreationConfig{VmMachineType: "e2-small",
			VmZone: "us-central1-a", Subnet: "default"}}})
	if err != nil {
		t.Fatal(err)
	}
	// The script needs nothing of the test's environment but PATH, a
	// home for gcloud's SSH key and a configuration directory: its
	// exports point gcloud at this instance.
	home, cfg := t.TempDir(), t.TempDir()
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CLOUDSDK_CONFIG=" + cfg}
	gcloud := func(a ...string) (string, error) {
		// The script's own settings, for the test's checks after it.
		var exports []string
		for _, l := range strings.Split(out.GetScript(), "\n") {
			if strings.HasPrefix(l, "export CLOUDSDK_") || strings.HasPrefix(l, "export GCE_") || strings.HasPrefix(l, "export GOOGLE_") {
				exports = append(exports, l)
			}
		}
		cmd := exec.Command("bash", "-c", strings.Join(exports, "\n")+"\nexec gcloud \"$@\"", "gcloud")
		cmd.Args = append(cmd.Args, a...)
		cmd.Env = env
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	t.Cleanup(func() {
		// The tunnel's ssh, which the script left in the background.
		_ = exec.Command("pkill", "-f", "0.0.0.0:3306:"+host+":"+lport).Run()
		_, _ = gcloud("compute", "instances", "delete", vm, "--zone", "us-central1-a", "--project", project, "--quiet")
	})
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader(out.GetScript())
	cmd.Env = env
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the script: %v\n%s", err, b)
	}
	ip := regexp.MustCompile(`VM server IP: (\S+)`).FindSubmatch(b)
	if ip == nil {
		t.Fatalf("the script printed no VM server IP:\n%s", b)
	}
	if got, err := gcloud("compute", "instances", "describe", vm, "--zone", "us-central1-a", "--project", project,
		"--format", "value(networkInterfaces[0].networkIP)"); err != nil || strings.TrimSpace(got) != string(ip[1]) {
		t.Fatalf("the VM server IP %s: %s %v", ip[1], got, err)
	}
	_, sshPort, _ := strings.Cut(vmSSHAddress(t, h.Endpoint(EnvCompute), project, "us-central1-a", vm), ":")
	// On the VM, its port 3306 is the source's MySQL.
	eventually(t, "the tunnel's port on the VM", func() error {
		got, err := gcloud("compute", "ssh", vm, "--zone", "us-central1-a", "--project", project, "--strict-host-key-checking=no",
			"--ssh-flag=-p "+sshPort, "--ssh-flag=-o HostName=127.0.0.1",
			"--command", "timeout 5 bash -c 'exec 3<>/dev/tcp/127.0.0.1/3306; cat <&3' | tr -dc '[:print:]'") // the greeting, as cat reads it
		if err != nil || !strings.Contains(got, "mysql_native_password") && !strings.Contains(got, "caching_sha2_password") {
			return fmt.Errorf("%v: %s", err, got)
		}
		return nil
	})
}
