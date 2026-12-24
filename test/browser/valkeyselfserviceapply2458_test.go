//go:build browser

package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	memorystore "cloud.google.com/go/memorystore/apiv1"
	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"github.com/chromedp/chromedp"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
)

// TestValkeySelfServiceApplyThroughThePage2458 (#2458), in the memorystore
// shard. A Memorystore for Valkey instance (CLUSTER_DISABLED, VALKEY_9_1)
// is put on its line's previous release through CloudBurrow's control
// endpoint (:setMaintenanceVersion with "api":"memorystore"). Its
// Overview tab, whose Maintenance section stands for the Maintenance card
// of Google's "Instance at a glance" page
// (docs.cloud.google.com/memorystore/docs/valkey/self-service-maintenance),
// then shows that version and Self-service maintenance reading Update
// available. View and apply opens the Self-service maintenance dialog with
// the newer release chosen in Choose maintenance version; Apply moves the
// instance onto it, read back with cloud.google.com/go/memorystore
// (effectiveMaintenanceVersion, no availableMaintenanceVersions left), and
// the page then reads No updates are available. The page in the Update
// available state, and its dialog, meet WCAG 2.1 AA.
func TestValkeySelfServiceApplyThroughThePage2458(t *testing.T) {
	needService(t, "memorystore-valkey")
	addr := strings.TrimSpace(os.Getenv(envMemorystoreAdmin))
	project := strings.TrimSpace(os.Getenv(envMemorystoreProject))
	if addr == "" || project == "" {
		t.Skipf("%s and %s are not set: the instance is made and read back through the admin API itself", envMemorystoreAdmin, envMemorystoreProject)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	c, err := memorystore.NewClient(ctx, option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	id := fmt.Sprintf("br-vssa-%d", time.Now().UnixNano()%1e7)
	parent := "projects/" + project + "/locations/us-central1"
	name := parent + "/instances/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	op, err := c.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0), NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		EngineVersion:      "VALKEY_9_1",
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	get := func() *memorystorepb.Instance {
		t.Helper()
		inst, err := c.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}
	res, err := instanceHTTP.Post("http://"+addr+"/cloudburrow/v1/"+name+":setMaintenanceVersion", "application/json",
		bytes.NewBufferString(`{"maintenanceVersion":"`+browserPreviousRedisRelease+`","api":"memorystore"}`))
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Operation string }
	err = json.NewDecoder(res.Body).Decode(&out)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK || out.Operation == "" {
		t.Fatalf("setMaintenanceVersion: %d %+v %v", res.StatusCode, out, err)
	}
	for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(time.Second) {
		inst := get()
		if inst.GetState() == memorystorepb.Instance_ACTIVE && inst.GetEffectiveMaintenanceVersion() == browserPreviousRedisRelease {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the instance is %s on %q, not ACTIVE on %s", inst.GetState(), inst.GetEffectiveMaintenanceVersion(), browserPreviousRedisRelease)
		}
	}
	if av := get().GetAvailableMaintenanceVersions(); strings.Join(av, ",") != browserCurrentRedisRelease {
		t.Fatalf("before Apply availableMaintenanceVersions = %v, want [%s]", av, browserCurrentRedisRelease)
	}

	page := "/memorystore-valkey/" + id + "?project=" + project + "&tab=overview"
	link := `[...document.querySelectorAll("#view a.property-action")].find((a) => a.textContent.trim() === "View and apply")`
	ready := settled + ` && ` + link + ` !== undefined && document.querySelector("#view").textContent.includes("Update available")`
	auditScreens(t, []a11yPage{
		{"Memorystore for Valkey instance with an update available", page, ready, ""},
		{"Memorystore for Valkey self-service maintenance dialog with an update", page, ready, link + `.click()`},
	})

	p := open(t)
	p.navigate(page)
	p.waitFor(ready)
	var text, heading string
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Maintenance version", browserPreviousRedisRelease, "Self-service maintenance", "Update available"} {
		if !strings.Contains(text, want) {
			t.Errorf("the page has no %q: %q", want, text)
		}
	}
	p.eval(`[...document.querySelectorAll("#overview h2, #overview h3, #view h2, #view h3")].map((h) => h.textContent.trim()).join("|")`, &heading)
	if !strings.Contains(heading, "Maintenance") {
		t.Errorf("the Overview tab has no Maintenance section: headings %q", heading)
	}
	p.eval(link+`.click()`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-maintenanceVersion") !== null`)
	var chosen, options string
	p.eval(`document.querySelector(".modal.is-open #f-maintenanceVersion").value`, &chosen)
	p.eval(`[...document.querySelector(".modal.is-open #f-maintenanceVersion").options].map((o) => o.value).join(",")`, &options)
	if chosen != browserCurrentRedisRelease || options != browserCurrentRedisRelease {
		t.Errorf("Choose maintenance version: %q chosen of %q; want %s alone", chosen, options, browserCurrentRedisRelease)
	}
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	// Apply waits for the update's operation: the nodes are replaced, the
	// data kept.
	p.waitForWithin(`document.querySelector(".modal.is-open") === null ||
		[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`, 10*time.Minute)
	var refusal string
	p.eval(`[...document.querySelectorAll(".modal.is-open .form-error")].filter((e) => !e.hidden).map((e) => e.textContent).join(" ")`, &refusal)
	if refusal != "" {
		t.Fatalf("Apply of %s was refused: %s", browserCurrentRedisRelease, refusal)
	}
	if inst := get(); inst.GetEffectiveMaintenanceVersion() != browserCurrentRedisRelease || len(inst.GetAvailableMaintenanceVersions()) != 0 ||
		inst.GetState() != memorystorepb.Instance_ACTIVE {
		t.Errorf("after Apply: %s on %q, available %v; want ACTIVE on %s, none available", inst.GetState(), inst.GetEffectiveMaintenanceVersion(),
			inst.GetAvailableMaintenanceVersions(), browserCurrentRedisRelease)
	}
	p.navigate(page)
	p.waitFor(settled + ` && ` + link + ` !== undefined`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	if !strings.Contains(text, "No updates are available") || !strings.Contains(text, browserCurrentRedisRelease) || strings.Contains(text, "Update available") {
		t.Errorf("after Apply the page reads %q; want %s and No updates are available", text, browserCurrentRedisRelease)
	}
}
