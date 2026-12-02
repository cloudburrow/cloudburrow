//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	aiplatform "cloud.google.com/go/aiplatform/apiv1"
	"cloud.google.com/go/aiplatform/apiv1/aiplatformpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestVectorSearchPrivateEndpointThroughThePages (#2364): Create new
// endpoint's Private Service Connect access, with a project allowlist,
// makes an endpoint read back with private_service_connect_config through
// the official IndexEndpointClient; the index page's Deploy to endpoint
// deploys a streaming index to it, and the endpoint's page shows the
// deployment's service attachment and its allowlist, and offers Undeploy
// (not Query: a private endpoint is queried in its network).
func TestVectorSearchPrivateEndpointThroughThePages(t *testing.T) {
	for _, s := range []string{"vertex-vector-search-indexes", "vertex-vector-search-endpoints"} {
		needService(t, s)
	}
	project := servedProject(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	ic, err := aiplatform.NewIndexClient(ctx, localAIDial(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ic.Close() })
	ec, err := aiplatform.NewIndexEndpointClient(ctx, localAIDial(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ec.Close() })
	parent := "projects/" + project + "/locations/us-central1"
	q := "?project=" + url.QueryEscape(project) + "&region=us-central1"
	stamp := time.Now().UnixNano() % 1e6

	// The index, through the client.
	md, _ := structpb.NewValue(map[string]any{"config": map[string]any{"dimensions": 2, "algorithmConfig": map[string]any{"bruteForceConfig": map[string]any{}}}})
	op, err := ic.CreateIndex(ctx, &aiplatformpb.CreateIndexRequest{Parent: parent, Index: &aiplatformpb.Index{DisplayName: fmt.Sprintf("browser psc %d", stamp),
		IndexUpdateMethod: aiplatformpb.Index_STREAM_UPDATE, Metadata: md}})
	if err != nil {
		t.Fatal(err)
	}
	ix, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := ic.DeleteIndex(context.Background(), &aiplatformpb.DeleteIndexRequest{Name: ix.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	ixID := ix.GetName()[strings.LastIndex(ix.GetName(), "/")+1:]

	p := open(t)
	endpointsPath := "/agent-platform/matching-engine/index-endpoints" + q
	p.navigate(endpointsPath)
	p.waitFor(settled)
	p.clickText("#view a, #view button", "Create new endpoint")
	p.waitFor(`document.querySelector("#view #f-displayName") !== null`)
	p.eval(`document.activeElement && document.activeElement.blur(), true`, nil)
	clickRadio(p, "access", 2) // Private Service Connect
	epName := fmt.Sprintf("browser psc endpoint %d", stamp)
	p.submitForm(map[string]string{"displayName": epName, "projectAllowlist": project}, "displayName")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	var epID string
	for deadline := time.Now().Add(time.Minute); epID == "" && time.Now().Before(deadline); time.Sleep(time.Second) {
		code, body := consoleDo(t, http.MethodGet, "/api/resources/vertex-vector-search-endpoints"+q, "")
		if code != http.StatusOK {
			t.Fatalf("list = %d: %s", code, body)
		}
		var l struct {
			Items []struct {
				Name   string
				Fields map[string]string
			}
		}
		_ = json.Unmarshal([]byte(body), &l)
		for _, it := range l.Items {
			if it.Fields["Name"] == epName {
				epID = it.Name
				if it.Fields["Access"] != "Private Service Connect" {
					t.Errorf("the endpoint's row = %+v", it)
				}
			}
		}
	}
	if epID == "" {
		t.Fatalf("%q is not listed", epName)
	}
	epFull := parent + "/indexEndpoints/" + epID
	t.Cleanup(func() {
		bg := context.Background()
		if e, err := ec.GetIndexEndpoint(bg, &aiplatformpb.GetIndexEndpointRequest{Name: epFull}); err == nil {
			for _, d := range e.GetDeployedIndexes() {
				if op, err := ec.UndeployIndex(bg, &aiplatformpb.UndeployIndexRequest{IndexEndpoint: epFull, DeployedIndexId: d.GetId()}); err == nil {
					_, _ = op.Wait(bg)
				}
			}
		}
		if op, err := ec.DeleteIndexEndpoint(bg, &aiplatformpb.DeleteIndexEndpointRequest{Name: epFull}); err == nil {
			_ = op.Wait(bg)
		}
	})
	e, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epFull})
	if err != nil || !e.GetPrivateServiceConnectConfig().GetEnablePrivateServiceConnect() ||
		strings.Join(e.GetPrivateServiceConnectConfig().GetProjectAllowlist(), ",") != project || e.GetPublicEndpointEnabled() {
		t.Fatalf("the endpoint: %v %v", e, err)
	}

	// Deploy to endpoint from the index's page.
	ixPath := "/agent-platform/matching-engine/indexes/" + url.PathEscape(ixID) + q
	p.navigate(ixPath)
	p.waitFor(settled)
	deployed := fmt.Sprintf("browser_psc_%d", stamp)
	p.clickText("#view .page-actions a, #view .page-actions button", "Deploy to endpoint")
	p.submitForm(map[string]string{"deployedIndexId": deployed, "endpoint": epID}, "deployedIndexId")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	e, err = ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epFull})
	if err != nil || len(e.GetDeployedIndexes()) != 1 || e.GetDeployedIndexes()[0].GetPrivateEndpoints().GetServiceAttachment() == "" {
		t.Fatalf("after Deploy to endpoint: %v %v", e, err)
	}
	att := e.GetDeployedIndexes()[0].GetPrivateEndpoints().GetServiceAttachment()

	// The endpoint's page.
	epPath := "/agent-platform/matching-engine/index-endpoints/" + url.PathEscape(epID) + q
	p.navigate(epPath)
	p.waitFor(fmt.Sprintf(`document.querySelector("#view").textContent.includes(%q)`, att))
	var actions string
	p.eval(`[...document.querySelectorAll("#view .page-actions a, #view .page-actions button")].map((b) => b.textContent.trim()).join("|")`, &actions)
	if !strings.Contains(actions, "Undeploy") || strings.Contains(actions, "Query") {
		t.Errorf("the private endpoint's actions = %q, want Undeploy and no Query", actions)
	}
	p.clickText(`#view [role="tab"]`, "Details")
	p.waitFor(fmt.Sprintf(`document.querySelector("#view").textContent.includes("Private Service Connect") && document.querySelector("#view").textContent.includes(%q)`, project))

	t.Run("WCAG", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"private index endpoint", epPath, settled, ""}})
	})

	p = open(t)
	p.navigate(epPath)
	p.waitFor(settled)
	p.clickText("#view .page-actions a, #view .page-actions button", "Undeploy")
	p.submitForm(map[string]string{"deployedIndexId": deployed}, "deployedIndexId")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if e, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epFull}); err != nil || len(e.GetDeployedIndexes()) != 0 {
		t.Errorf("after Undeploy: %v %v", e, err)
	}
}
