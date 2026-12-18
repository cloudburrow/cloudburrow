//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dmsBrowserMySQLBackup starts a MySQL 8.0 source (the instance's own
// Cloud SQL for MySQL 8.0 image, the prebuilt test image dmsMySQLImage) on
// the kind network with GTIDs on and a
// database of three rows, takes a full Percona XtraBackup backup of it and
// prepares it, as Google's guide does, and uploads the backup's files to a
// new bucket's folder xb; it answers the source's address and the folder.
func dmsBrowserMySQLBackup(t *testing.T, project string) (ip, folder string) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("needs docker")
	}
	c, _ := storageSDK(t)
	ctx := context.Background()
	name := fmt.Sprintf("cb-dms-browser-my-%d", time.Now().UnixNano()%1e9)
	if out, err := exec.Command("docker", "run", "--pull=never", "-d", "--name", name, "--network", "kind", "-e", "MYSQL_ROOT_PASSWORD=Src-pass1",
		dmsMySQLImage(ctx, t), "--server-id=79", "--log-bin=mysql-bin", "--binlog-format=ROW", "--gtid-mode=ON",
		"--enforce-gtid-consistency=ON").CombinedOutput(); err != nil {
		t.Fatalf("docker run the source: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	out, err := exec.Command("docker", "inspect", "-f", "{{(index .NetworkSettings.Networks \"kind\").IPAddress}}", name).Output()
	if err != nil || strings.TrimSpace(string(out)) == "" {
		t.Fatalf("the source's address: %v %s", err, out)
	}
	run := func(stmt string) error {
		out, err := exec.Command("docker", "exec", "-e", "MYSQL_PWD=Src-pass1", name, "mysql", "-h127.0.0.1", "-uroot", "-e", stmt).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s: %v: %s", stmt, err, out)
		}
		return nil
	}
	for deadline := time.Now().Add(3 * time.Minute); run("SELECT 1") != nil; {
		if time.Now().After(deadline) {
			t.Fatal("the source did not start")
		}
		time.Sleep(time.Second)
	}
	if err := run("CREATE DATABASE shop; CREATE TABLE shop.orders (id int AUTO_INCREMENT PRIMARY KEY, item varchar(64)) ENGINE=InnoDB; " +
		"INSERT INTO shop.orders (item) VALUES ('a'), ('b'), ('c')"); err != nil {
		t.Fatal(err)
	}
	xb := name + "-xb"
	script := "set -e; xtrabackup --backup --no-server-version-check --datadir=/var/lib/mysql --target-dir=/backup " +
		"--host=127.0.0.1 --port=3306 --user=root --password=Src-pass1; xtrabackup --prepare --target-dir=/backup"
	if out, err := exec.Command("docker", "create", "--pull=never", "--name", xb, "--user", "0", "--volumes-from", name, "--network", "container:"+name,
		"--entrypoint", "bash", xtraBackup80Image(ctx, t), "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("docker create XtraBackup: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", xb).Run() })
	if out, err := exec.Command("docker", "start", "-a", xb).CombinedOutput(); err != nil {
		s := string(out)
		if len(s) > 2000 {
			s = s[len(s)-2000:]
		}
		t.Fatalf("XtraBackup: %v\n%s", err, s)
	}
	dir := t.TempDir()
	if out, err := exec.Command("docker", "cp", xb+":/backup/.", dir).CombinedOutput(); err != nil {
		t.Fatalf("docker cp the backup: %v: %s", err, out)
	}
	bucket := fmt.Sprintf("%s-xb-%d", project, time.Now().UnixNano()%1e6)
	if err := c.Bucket(bucket).Create(ctx, project, nil); err != nil {
		t.Fatal(err)
	}
	n := 0
	err = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		w := c.Bucket(bucket).Object("xb/" + filepath.ToSlash(rel)).NewWriter(ctx)
		if _, err := w.Write(data); err != nil {
			return err
		}
		n++
		return w.Close()
	})
	if err != nil || n == 0 {
		t.Fatalf("upload the backup (%d files): %v", n, err)
	}
	return strings.TrimSpace(string(out)), "gs://" + bucket + "/xb"
}

// TestDataMigrationPhysicalThroughThePage (#2257), in the sql shard:
// Create migration job's Full dump method, as Google's "Migrate your
// databases by using a Percona XtraBackup physical file" has it: a
// one-time job from a MySQL source whose prepared XtraBackup backup is in
// a Cloud Storage folder, Physical based chosen (which shows Provide your
// folder, with Browse, and hides the dump flags and manual dump file) and
// the folder given, created and started at once; the destination restores
// the backup and the one-time job is Completed, its destination promoted;
// its page shows Physical based and the backup folder; the form with
// Physical based chosen passes the accessibility audit.
func TestDataMigrationPhysicalThroughThePage(t *testing.T) {
	needService(t, "datamigration")
	needService(t, "cloudsql-mysql")
	svc := sqlAdminSDK(t)
	project := uniqueProject(t)
	n := time.Now().UnixNano() % 1e6
	srcID, dstID, jobID := fmt.Sprintf("bp-src-%d", n), fmt.Sprintf("bp-dst-%d", n), fmt.Sprintf("bp-job-%d", n)
	parent := "projects/" + project + "/locations/us-central1"
	ip, folder := dmsBrowserMySQLBackup(t, project)
	t.Cleanup(func() {
		act := func(service, name, action string, values map[string]string) {
			b, _ := json.Marshal(map[string]any{"Path": []string{name}, "Action": action, "Values": values})
			consoleDo(t, http.MethodPost, "/api/actions/"+service+"?project="+url.QueryEscape(project), string(b))
		}
		act("datamigration", parent+"/migrationJobs/"+jobID, "delete", map[string]string{"force": "true"})
		act("datamigration-profiles", parent+"/connectionProfiles/"+dstID, "delete", map[string]string{})
		act("datamigration-profiles", parent+"/connectionProfiles/"+srcID, "delete", map[string]string{})
	})

	p := open(t)
	p.navigate("/dbmigrate/connection-profiles/create?project=" + project)
	p.submitForm(map[string]string{"kind": "mysql", "profileId": srcID, "displayName": "Backed-up source", "host": ip, "port": "3306",
		"username": "root", "password": "Src-pass1"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", srcID), time.Minute)
	p.navigate("/dbmigrate/connection-profiles/create?project=" + project)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#f-sourceId option")].some((o) => o.value === %q)`, parent+"/connectionProfiles/"+srcID))
	p.submitForm(map[string]string{"kind": "cloudsql", "profileId": dstID, "sourceId": parent + "/connectionProfiles/" + srcID,
		"version": "MYSQL_8_0", "tier": "db-custom-1-3840", "rootPassword": "Root-pass1"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", dstID), 8*time.Minute)
	for deadline := time.Now().Add(8 * time.Minute); ; {
		q := url.Values{"project": {project}, "name": {parent + "/connectionProfiles/" + dstID}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/datamigration-profiles?"+q.Encode(), "")
		if code == http.StatusOK && strings.Contains(body, `"READY"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the destination profile is not ready: %d %s", code, body)
		}
		time.Sleep(3 * time.Second)
	}

	create := "/dbmigrate/migrations/create?project=" + url.QueryEscape(project)
	// Physical based, chosen as a person would: its radio button.
	choosePhysical := `(() => { const r = [...document.querySelectorAll('#view input[type=radio][name="f-dumpType-choice"]')].find((r) => r.value === "PHYSICAL");
		if (!r) return false; r.click(); return true; })()`
	t.Run("WCAG form", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"Create migration job, Physical based", create, settled + ` && document.querySelector("#f-dumpType") !== null`, choosePhysical}})
	})
	p.navigate(create)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#f-destination option")].some((o) => o.value === %q)`, parent+"/connectionProfiles/"+dstID))
	p.waitFor(choosePhysical)
	// Provide your folder shows, with Browse; the logical dump's fields
	// do not.
	p.waitFor(`(() => { const f = document.querySelector("#f-dumpFolder"); const d = document.querySelector("#f-dumpPath");
		return !!f && f.getClientRects().length > 0 && (!d || d.getClientRects().length === 0); })()`)
	p.submitForm(map[string]string{"jobId": jobID, "displayName": "From a physical backup", "type": "ONE_TIME",
		"source": parent + "/connectionProfiles/" + srcID, "destination": parent + "/connectionProfiles/" + dstID,
		"dumpFolder": folder, "startNow": "true"}, "jobId")
	p.waitForWithin(listedRow("/dbmigrate/migrations", jobID), time.Minute)
	job := parent + "/migrationJobs/" + jobID
	for deadline := time.Now().Add(10 * time.Minute); ; {
		body := dmsDetail(t, project, job)
		if strings.Contains(body, `"Completed"`) {
			if !strings.Contains(body, "Physical based") || !strings.Contains(body, folder) {
				t.Errorf("the job's page does not show its physical dump: %s", body)
			}
			break
		}
		if strings.Contains(body, `"Failed"`) || time.Now().After(deadline) {
			t.Fatalf("the one-time physical job did not complete: %s", body)
		}
		time.Sleep(3 * time.Second)
	}
	in, err := svc.Instances.Get(project, dstID).Do()
	if err != nil || in.MasterInstanceName != "" {
		t.Fatalf("the destination after the one-time job: %+v %v", in, err)
	}
	p.navigate("/dbmigrate/migrations/" + url.PathEscape(job) + "?project=" + url.QueryEscape(project))
	p.waitFor(`document.querySelector("#view").textContent.includes("Physical based")`)
}
