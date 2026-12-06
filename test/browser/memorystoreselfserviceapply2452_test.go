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

	"github.com/chromedp/chromedp"
	"google.golang.org/api/option"
	redisrest "google.golang.org/api/redis/v1"
)

// The releases of every Memorystore for Redis line (#2446).
const (
	browserPreviousRedisRelease = "20261101_00_00"
	browserCurrentRedisRelease  = "20261201_00_00"
)

// TestMemorystoreSelfServiceApplyThroughThePage2452 (#2452), in the
// memorystore shard. A Redis instance and a Redis cluster are put on their
// line's previous release through CloudBurrow's control endpoint
// (:setMaintenanceVersion, #2446). The instance's Overview tab, in its
// Maintenance section as Google's console has it
// (docs.cloud.google.com/memorystore/docs/redis/self-service-maintenance),
// and the cluster's Maintenance tab then show that version and Self-service
// maintenance reading Update available. View and apply opens the
// Self-service maintenance dialog with the newer release chosen; Apply
// moves the resource onto it, read back over Memorystore's v1 REST API
// (the instance's maintenanceVersion, the cluster's
// effectiveMaintenanceVersion, no availableMaintenanceVersions left), and
// the page then reads No updates are available. The page in the Update
// available state meets WCAG 2.1 AA, as #2447's audit checks the other.
func TestMemorystoreSelfServiceApplyThroughThePage2452(t *testing.T) {
	needService(t, "memorystore")
	addr := strings.TrimSpace(os.Getenv(envMemorystoreAdmin))
	project := strings.TrimSpace(os.Getenv(envMemorystoreProject))
	if addr == "" || project == "" {
		t.Skipf("%s and %s are not set: the instance and cluster are made and read back through the admin API itself", envMemorystoreAdmin, envMemorystoreProject)
	}
	ctx := context.Background()
	v1, err := redisrest.NewService(ctx, option.WithEndpoint("http://"+addr+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	wait := func(op string) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Minute); ; time.Sleep(time.Second) {
			o, err := v1.Projects.Locations.Operations.Get(op).Context(ctx).Do()
			if err != nil {
				t.Fatalf("operations.get %s: %v", op, err)
			}
			if o.Done {
				if o.Error != nil {
					t.Fatalf("operation %s: %s", op, o.Error.Message)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("operation %s is not done after 10 minutes", op)
			}
		}
	}
	setRelease := func(name, release string) {
		t.Helper()
		res, err := http.Post("http://"+addr+"/cloudburrow/v1/"+name+":setMaintenanceVersion", "application/json",
			bytes.NewBufferString(`{"maintenanceVersion":"`+release+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct{ Operation string }
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != http.StatusOK || out.Operation == "" {
			t.Fatalf("setMaintenanceVersion %s on %s: %d %+v %v", release, name, res.StatusCode, out, err)
		}
		wait(out.Operation)
	}

	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e8
	iid, cid := fmt.Sprintf("browser-ssa-%d", n), fmt.Sprintf("browser-ssacl-%d", n)
	iname, cname := parent+"/instances/"+iid, parent+"/clusters/"+cid
	t.Cleanup(func() {
		if op, err := v1.Projects.Locations.Clusters.Delete(cname).Context(context.Background()).Do(); err == nil {
			wait(op.Name)
		}
		if op, err := v1.Projects.Locations.Instances.Delete(iname).Context(context.Background()).Do(); err == nil {
			wait(op.Name)
		}
	})
	iop, err := v1.Projects.Locations.Instances.Create(parent, &redisrest.Instance{Tier: "BASIC", MemorySizeGb: 1, RedisVersion: "REDIS_7_0"}).
		InstanceId(iid).Context(ctx).Do()
	if err != nil {
		t.Fatal(err)
	}
	cop, err := v1.Projects.Locations.Clusters.Create(parent, &redisrest.Cluster{ShardCount: 1, NodeType: "REDIS_SHARED_CORE_NANO",
		AuthorizationMode: "AUTH_MODE_DISABLED",
		PscConfigs:        []*redisrest.PscConfig{{Network: "projects/" + project + "/global/networks/default"}}}).
		ClusterId(cid).Context(ctx).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(iop.Name)
	wait(cop.Name)
	setRelease(iname, browserPreviousRedisRelease)
	setRelease(cname, browserPreviousRedisRelease)
	// release reads the resource's running release and the ones it can
	// move to.
	release := func(isCluster bool) (string, []string, string) {
		t.Helper()
		if isCluster {
			c, err := v1.Projects.Locations.Clusters.Get(cname).Context(ctx).Do()
			if err != nil {
				t.Fatal(err)
			}
			return c.EffectiveMaintenanceVersion, c.AvailableMaintenanceVersions, c.State
		}
		in, err := v1.Projects.Locations.Instances.Get(iname).Context(ctx).Do()
		if err != nil {
			t.Fatal(err)
		}
		return in.MaintenanceVersion, in.AvailableMaintenanceVersions, in.State
	}

	link := `[...document.querySelectorAll("#view a.property-action")].find((a) => a.textContent.trim() === "View and apply")`
	pages := []struct {
		what, page string
		isCluster  bool
	}{
		// Google's instance page shows it in the Overview tab's Maintenance
		// section; the cluster's on its Maintenance tab (#2447).
		{"instance", "/memorystore/" + iid + "?project=" + project + "&tab=overview", false},
		{"cluster", "/memorystore-clusters/" + cid + "?project=" + project + "&tab=maintenance", true},
	}
	var screens []a11yPage
	for _, pg := range pages {
		ready := settled + ` && ` + link + ` !== undefined && document.querySelector("#view").textContent.includes("Update available")`
		screens = append(screens,
			a11yPage{"Memorystore " + pg.what + " with an update available", pg.page, ready, ""},
			a11yPage{"Memorystore " + pg.what + " self-service maintenance dialog with an update", pg.page, ready, link + `.click()`})
	}
	auditScreens(t, screens)

	for _, pg := range pages {
		t.Run(pg.what, func(t *testing.T) {
			if mv, avail, state := release(pg.isCluster); mv != browserPreviousRedisRelease || strings.Join(avail, ",") != browserCurrentRedisRelease {
				t.Fatalf("before Apply: %s, available %v, %s; want %s with %s available", mv, avail, state, browserPreviousRedisRelease, browserCurrentRedisRelease)
			}
			p := open(t)
			p.navigate(pg.page)
			p.waitFor(settled + ` && ` + link + ` !== undefined`)
			var text string
			p.eval(`document.querySelector("#view").textContent`, &text)
			for _, want := range []string{"Maintenance version", browserPreviousRedisRelease, "Self-service maintenance", "Update available"} {
				if !strings.Contains(text, want) {
					t.Errorf("the page has no %q: %q", want, text)
				}
			}
			if !pg.isCluster {
				var heading string
				p.eval(`[...document.querySelectorAll("#overview h2, #overview h3, #view h2, #view h3")].map((h) => h.textContent.trim()).join("|")`, &heading)
				if !strings.Contains(heading, "Maintenance") {
					t.Errorf("the Overview tab has no Maintenance section: headings %q", heading)
				}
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
			// Apply waits for the update's operation: the instance's server
			// is replaced with its data, the cluster's nodes shard by shard.
			p.waitForWithin(`document.querySelector(".modal.is-open") === null ||
				[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`, 10*time.Minute)
			var refusal string
			p.eval(`[...document.querySelectorAll(".modal.is-open .form-error")].filter((e) => !e.hidden).map((e) => e.textContent).join(" ")`, &refusal)
			if refusal != "" {
				t.Fatalf("Apply of %s was refused: %s", browserCurrentRedisRelease, refusal)
			}
			if mv, avail, state := release(pg.isCluster); mv != browserCurrentRedisRelease || len(avail) != 0 || (state != "READY" && state != "ACTIVE") {
				t.Errorf("after Apply: %s, available %v, %s; want %s, none available, ready", mv, avail, state, browserCurrentRedisRelease)
			}
			p.navigate(pg.page)
			p.waitFor(settled + ` && ` + link + ` !== undefined`)
			p.eval(`document.querySelector("#view").textContent`, &text)
			if !strings.Contains(text, "No updates are available") || !strings.Contains(text, browserCurrentRedisRelease) || strings.Contains(text, "Update available") {
				t.Errorf("after Apply the page reads %q; want %s and No updates are available", text, browserCurrentRedisRelease)
			}
		})
	}
}
