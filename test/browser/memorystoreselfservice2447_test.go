//go:build browser

package browser

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	redisadmin "cloud.google.com/go/redis/apiv1"
	"cloud.google.com/go/redis/apiv1/redispb"
	cluster "cloud.google.com/go/redis/cluster/apiv1"
	"cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestMemorystoreSelfServiceMaintenanceThroughThePage2447 (#2447), in the
// memorystore shard. On a Redis instance's and a Redis cluster's pages, the
// Maintenance tab shows Google's Maintenance version and Self-service
// maintenance, which reads No updates are available (each line has one
// release today, #2446), with View and apply beside it. View and apply,
// reached and opened by the keyboard, is the Self-service maintenance
// dialog: Choose maintenance version, Apply. Apply of the running version
// gets Memorystore's refusal in the dialog ("only to a newer version") and
// leaves the resource as it was. The cluster's Simulate maintenance event,
// confirmed, runs a maintenance event; the cluster is ACTIVE after it. The
// tabs and dialogs meet WCAG 2.1 AA (names, contrast in both themes, the
// keyboard, reflow at 320 px).
func TestMemorystoreSelfServiceMaintenanceThroughThePage2447(t *testing.T) {
	needService(t, "memorystore")
	addr := strings.TrimSpace(os.Getenv(envMemorystoreAdmin))
	project := strings.TrimSpace(os.Getenv(envMemorystoreProject))
	if addr == "" || project == "" {
		t.Skipf("%s and %s are not set: the instance and cluster are made and read back through the admin API itself", envMemorystoreAdmin, envMemorystoreProject)
	}
	ctx := context.Background()
	opts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	rc, err := redisadmin.NewCloudRedisClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	cc, err := cluster.NewCloudRedisClusterClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	parent := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e8
	iid, cid := fmt.Sprintf("browser-ssm-%d", n), fmt.Sprintf("browser-ssmcl-%d", n)
	iname, cname := parent+"/instances/"+iid, parent+"/clusters/"+cid
	t.Cleanup(func() {
		if op, err := cc.DeleteCluster(context.Background(), &clusterpb.DeleteClusterRequest{Name: cname}); err == nil {
			_ = op.Wait(context.Background())
		}
		if op, err := rc.DeleteInstance(context.Background(), &redispb.DeleteInstanceRequest{Name: iname}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	iop, err := rc.CreateInstance(ctx, &redispb.CreateInstanceRequest{Parent: parent, InstanceId: iid,
		Instance: &redispb.Instance{Tier: redispb.Instance_BASIC, MemorySizeGb: 1}})
	if err != nil {
		t.Fatal(err)
	}
	cop, err := cc.CreateCluster(ctx, &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: cid, Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), ReplicaCount: proto.Int32(0), NodeType: clusterpb.NodeType_REDIS_SHARED_CORE_NANO,
		AuthorizationMode: clusterpb.AuthorizationMode_AUTH_MODE_DISABLED,
		PscConfigs:        []*clusterpb.PscConfig{{Network: "projects/" + project + "/global/networks/default"}}}})
	if err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	inst, err := iop.Wait(wctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cop.Wait(wctx); err != nil {
		t.Fatal(err)
	}
	mv := inst.GetMaintenanceVersion()
	if mv == "" || len(inst.GetAvailableMaintenanceVersions()) != 0 {
		t.Fatalf("the instance's maintenance version %q, available %v", mv, inst.GetAvailableMaintenanceVersions())
	}

	link := `[...document.querySelectorAll("#view a.property-action")].find((a) => a.textContent.trim() === "View and apply")`
	tabText := `document.querySelector("#view").textContent`
	release := regexp.MustCompile(`^[0-9]{8}_[0-9]{2}_[0-9]{2}$`)
	pages := []struct {
		what, page, id string
		isCluster      bool
	}{
		{"instance", "/memorystore/" + iid + "?project=" + project + "&tab=maintenance", iid, false},
		{"cluster", "/memorystore-clusters/" + cid + "?project=" + project + "&tab=maintenance", cid, true},
	}
	// The audit first: Simulate maintenance event ends with the cluster deleted.
	var screens []a11yPage
	for _, pg := range pages {
		ready := settled + ` && ` + link + ` !== undefined`
		screens = append(screens,
			a11yPage{"Memorystore " + pg.what + " maintenance tab", pg.page, ready, ""},
			a11yPage{"Memorystore " + pg.what + " self-service maintenance dialog", pg.page, ready, link + `.click()`})
	}
	auditScreens(t, screens)

	for _, pg := range pages {
		t.Run(pg.what, func(t *testing.T) {
			p := open(t)
			// Apply's refusal is the action route's 400.
			p.expected = append(p.expected, "status of 400 (Bad Request) http://"+endpoint(t, envConsole)+"/api/actions/")
			p.navigate(pg.page)
			p.waitFor(settled + ` && ` + link + ` !== undefined`)
			var text, label, version string
			p.eval(tabText, &text)
			for _, want := range []string{"Maintenance version", "Self-service maintenance", "No updates are available"} {
				if !strings.Contains(text, want) {
					t.Errorf("the Maintenance tab has no %q: %q", want, text)
				}
			}
			if !pg.isCluster && !strings.Contains(text, mv) {
				t.Errorf("the Maintenance tab has no maintenance version %s", mv)
			}
			p.eval(link+`.getAttribute("aria-label")`, &label)
			if label != "View and apply self-service maintenance" {
				t.Errorf("View and apply's accessible name: %q", label)
			}

			// Reached and opened by the keyboard.
			p.tabTo(`document.activeElement.classList.contains("property-action") && document.activeElement.textContent.trim() === "View and apply"`)
			p.run(chromedp.KeyEvent(kb.Enter))
			p.waitFor(`document.querySelector(".modal.is-open #f-maintenanceVersion") !== null`)
			p.waitFor(`document.querySelector(".modal.is-open").contains(document.activeElement)`)
			var title, fieldLabel string
			p.eval(`document.querySelector(".modal.is-open h2").textContent.trim()`, &title)
			p.eval(`document.querySelector(".modal.is-open #f-maintenanceVersion").value`, &version)
			p.eval(`document.querySelector(".modal.is-open label[for=f-maintenanceVersion]").textContent.trim()`, &fieldLabel)
			if !strings.HasPrefix(title, "Self-service maintenance") || !strings.HasPrefix(fieldLabel, "Choose maintenance version") || !release.MatchString(version) {
				t.Errorf("the dialog: %q, field %q, version %q", title, fieldLabel, version)
			}
			if !pg.isCluster && version != mv {
				t.Errorf("the dialog chooses %q; the instance runs %q", version, mv)
			}
			p.tabTo(`document.activeElement.tagName === "BUTTON" && document.activeElement.textContent.trim() === "Apply"`)

			// Apply: the running version is refused, as Memorystore refuses it.
			p.run(chromedp.KeyEvent(kb.Enter))
			p.waitForWithin(`[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`, time.Minute)
			var refusal string
			p.eval(`[...document.querySelectorAll(".modal.is-open .form-error")].filter((e) => !e.hidden).map((e) => e.textContent).join(" ")`, &refusal)
			if !strings.Contains(refusal, "newer version") {
				t.Errorf("Apply of the running version: %q, want Memorystore's refusal", refusal)
			}
			p.clickText(".modal.is-open button", "Cancel")
			p.waitFor(`document.querySelector(".modal.is-open") === null`)

			if !pg.isCluster {
				got, err := rc.GetInstance(ctx, &redispb.GetInstanceRequest{Name: iname})
				if err != nil || got.GetState() != redispb.Instance_READY || got.GetMaintenanceVersion() != mv {
					t.Errorf("after the refused Apply: %v, %v", got, err)
				}
				return
			}
			// Simulate maintenance event, confirmed by the cluster's name.
			p.navigate(pg.page)
			p.waitFor(settled)
			p.clickAction("Simulate maintenance event", pg.id)
			// The event is due at once: maintenance_schedule holds it until
			// the cluster's maintenance loop starts it, and while its nodes
			// are replaced the cluster has an operation in progress, so a
			// delete is refused. Once accepted, the event has ended.
			seen := false
			for end := time.Now().Add(5 * time.Minute); ; time.Sleep(500 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatal("the simulated maintenance event did not end within 5 minutes")
				}
				c, err := cc.GetCluster(ctx, &clusterpb.GetClusterRequest{Name: cname})
				if err != nil {
					t.Fatal(err)
				}
				if c.GetMaintenanceSchedule() != nil {
					seen = true
					continue
				}
				op, err := cc.DeleteCluster(ctx, &clusterpb.DeleteClusterRequest{Name: cname})
				if status.Code(err) == codes.FailedPrecondition {
					seen = true
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := op.Wait(wctx); err != nil {
					t.Fatal(err)
				}
				break
			}
			if !seen {
				t.Error("no maintenance event was seen after Simulate maintenance event")
			}
		})
	}
}
