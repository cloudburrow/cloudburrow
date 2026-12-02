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
)

// TestVectorSearchThroughThePages (#2360): Agent Platform > Deploy and use
// > Vector Search, as Google's "Create an index" and "Deploy an index to a
// public endpoint" walk it. Create new index makes a tree-AH index from a
// Cloud Storage folder, listed with its vectors and read back through the
// official IndexClient; Create new endpoint on the Index endpoints tab
// makes a public endpoint; the index page's Deploy to endpoint deploys it.
// On the endpoint's page, Query answers with the nearest neighbours (and a
// restrict narrows them), and Read datapoints returns a datapoint. A
// streaming index takes Upsert datapoints and Remove datapoints. Undeploy,
// then Delete removes everything. The WCAG subtest audits every screen.
func TestVectorSearchThroughThePages(t *testing.T) {
	for _, s := range []string{"vertex-vector-search-indexes", "vertex-vector-search-endpoints", "storage"} {
		needService(t, s)
	}
	project := servedProject(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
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
	bucket := fmt.Sprintf("vector-search-%d", stamp)
	fixture(t, "storage", project, `{"name":"`+bucket+`"}`, bucket)
	uploadObject(t, project, []string{bucket, "emb"}, "a.json",
		`{"id": "red", "embedding": [1, 0], "restricts": [{"namespace": "color", "allow": ["red"]}]}`+"\n"+
			`{"id": "blue", "embedding": [0.8, 0.2], "restricts": [{"namespace": "color", "allow": ["blue"]}]}`+"\n"+
			`{"id": "green", "embedding": [0, 1], "restricts": [{"namespace": "color", "allow": ["green"]}]}`+"\n")

	type item struct {
		Name   string
		Fields map[string]string
	}
	find := func(service, name string) item {
		t.Helper()
		code, body := consoleDo(t, http.MethodGet, "/api/resources/"+service+q, "")
		if code != http.StatusOK {
			t.Fatalf("list %s = %d: %s", service, code, body)
		}
		var l struct{ Items []item }
		_ = json.Unmarshal([]byte(body), &l)
		for _, it := range l.Items {
			if it.Fields["Name"] == name {
				return it
			}
		}
		return item{}
	}
	await := func(service, name string) item {
		t.Helper()
		var it item
		for deadline := time.Now().Add(2 * time.Minute); it.Name == ""; time.Sleep(time.Second) {
			if it = find(service, name); it.Name == "" && time.Now().After(deadline) {
				t.Fatalf("%q is not listed by %s", name, service)
			}
		}
		return it
	}
	viewHas := func(texts ...string) string {
		var parts []string
		for _, s := range texts {
			parts = append(parts, fmt.Sprintf(`document.querySelector("#view").textContent.includes(%q)`, s))
		}
		return strings.Join(parts, " && ")
	}
	resultHas := func(texts ...string) string {
		var parts []string
		for _, s := range texts {
			parts = append(parts, fmt.Sprintf(`document.querySelector("#action-result") && document.querySelector("#action-result").textContent.includes(%q)`, s))
		}
		return strings.Join(parts, " && ")
	}
	closeModal := func(p *tab) {
		p.eval(`(() => { const b = [...document.querySelectorAll(".modal.is-open button")].find((b) => ["Close", "Done", "Cancel"].includes(b.textContent.trim())); if (b) b.click(); return true; })()`, nil)
		p.waitFor(`document.querySelector(".modal.is-open") === null`)
	}

	p := open(t)
	indexesPath := "/agent-platform/matching-engine/indexes" + q
	endpointsPath := "/agent-platform/matching-engine/index-endpoints" + q

	// Create new index: tree-AH from the folder.
	p.navigate(indexesPath)
	p.waitFor(settled)
	p.clickText("#view a, #view button", "Create new index")
	p.waitFor(`document.querySelector("#view h1") && document.querySelector("#view h1").textContent.includes("Create new index")`)
	var createPath string
	p.eval(`location.pathname + location.search`, &createPath)
	ixName := fmt.Sprintf("browser products %d", stamp)
	p.submitForm(map[string]string{"displayName": ixName, "contentsDeltaUri": "gs://" + bucket + "/emb", "dimensions": "2",
		"approximateNeighborsCount": "5"}, "displayName")
	ix := await("vertex-vector-search-indexes", ixName)
	ixFull := parent + "/indexes/" + ix.Name
	t.Cleanup(func() {
		if op, err := ic.DeleteIndex(context.Background(), &aiplatformpb.DeleteIndexRequest{Name: ixFull}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if ix.Fields["Vectors"] != "3" || ix.Fields["Algorithm"] != "Tree-AH" || ix.Fields["Update method"] != "Batch" {
		t.Errorf("the index's row = %+v", ix)
	}
	if got, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ixFull}); err != nil || got.GetIndexStats().GetVectorsCount() != 3 {
		t.Errorf("GetIndex = %v %v", got, err)
	}

	// Create new endpoint on the Index endpoints tab.
	p.navigate(endpointsPath)
	p.waitFor(settled)
	p.clickText("#view a, #view button", "Create new endpoint")
	epName := fmt.Sprintf("browser endpoint %d", stamp)
	p.submitForm(map[string]string{"displayName": epName}, "displayName")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	ep := await("vertex-vector-search-endpoints", epName)
	epFull := parent + "/indexEndpoints/" + ep.Name
	t.Cleanup(func() {
		if e, err := ec.GetIndexEndpoint(context.Background(), &aiplatformpb.GetIndexEndpointRequest{Name: epFull}); err == nil {
			for _, d := range e.GetDeployedIndexes() {
				if op, err := ec.UndeployIndex(context.Background(), &aiplatformpb.UndeployIndexRequest{IndexEndpoint: epFull, DeployedIndexId: d.GetId()}); err == nil {
					_, _ = op.Wait(context.Background())
				}
			}
		}
		if op, err := ec.DeleteIndexEndpoint(context.Background(), &aiplatformpb.DeleteIndexEndpointRequest{Name: epFull}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if !strings.HasSuffix(ep.Fields["Public endpoint domain"], ".vdb.vertexai.goog") || ep.Fields["Access"] != "Standard (public)" {
		t.Errorf("the endpoint's row = %+v", ep)
	}

	// The index page's Deploy to endpoint.
	ixPath := "/agent-platform/matching-engine/indexes/" + url.PathEscape(ix.Name) + q
	p.navigate(ixPath)
	p.waitFor(viewHas("Tree-AH", "Dot product"))
	deployed := fmt.Sprintf("browser_%d", stamp)
	p.clickText("#view .page-actions a, #view .page-actions button", "Deploy to endpoint")
	p.submitForm(map[string]string{"deployedIndexId": deployed, "endpoint": ep.Name}, "deployedIndexId")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if e, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epFull}); err != nil || len(e.GetDeployedIndexes()) != 1 ||
		e.GetDeployedIndexes()[0].GetId() != deployed {
		t.Fatalf("after Deploy to endpoint: %v %v", e, err)
	}

	// The endpoint's page: Query and Read datapoints.
	epPath := "/agent-platform/matching-engine/index-endpoints/" + url.PathEscape(ep.Name) + q
	p.navigate(epPath)
	p.waitFor(viewHas(deployed))
	p.clickText(`#view [role="tab"]`, "Details")
	p.waitFor(viewHas(ep.Fields["Public endpoint domain"]))
	p.clickText("#view .page-actions a, #view .page-actions button", "Query")
	p.submitForm(map[string]string{"vector": "1, 0", "neighborCount": "2"}, "vector")
	p.waitFor(resultHas("red", "blue"))
	var text string
	p.eval(`document.querySelector("#action-result").textContent`, &text)
	if strings.Contains(text, "green") || strings.Index(text, "red") > strings.Index(text, "blue") {
		t.Errorf("Query's neighbours: %s", text)
	}
	closeModal(p)
	p.clickText("#view .page-actions a, #view .page-actions button", "Query")
	p.submitForm(map[string]string{"vector": "1, 0", "restricts": "color=green"}, "vector")
	p.waitFor(resultHas("green"))
	p.eval(`document.querySelector("#action-result").textContent`, &text)
	if strings.Contains(text, "red") {
		t.Errorf("Query with color=green: %s", text)
	}
	closeModal(p)
	p.clickText("#view .page-actions a, #view .page-actions button", "Read datapoints")
	p.submitForm(map[string]string{"ids": "blue"}, "ids")
	p.waitFor(resultHas("blue", "0.8"))
	closeModal(p)

	// A streaming index: Upsert datapoints and Remove datapoints.
	streamName := fmt.Sprintf("browser stream %d", stamp)
	p.navigate(createPath)
	p.waitFor(`document.querySelector("#view #f-displayName") !== null`)
	p.eval(`document.activeElement && document.activeElement.blur(), true`, nil)
	clickRadio(p, "algorithm", 1)    // Brute force
	clickRadio(p, "updateMethod", 1) // Streaming
	p.submitForm(map[string]string{"displayName": streamName, "dimensions": "2"}, "displayName")
	stream := await("vertex-vector-search-indexes", streamName)
	streamFull := parent + "/indexes/" + stream.Name
	t.Cleanup(func() {
		if op, err := ic.DeleteIndex(context.Background(), &aiplatformpb.DeleteIndexRequest{Name: streamFull}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	streamPath := "/agent-platform/matching-engine/indexes/" + url.PathEscape(stream.Name) + q
	p.navigate(streamPath)
	p.waitFor(viewHas("Streaming", "Brute force"))
	p.clickText("#view .page-actions a, #view .page-actions button", "Upsert datapoints")
	p.submitForm(map[string]string{"datapoints": `{"datapointId": "s1", "featureVector": [1, 2]}` + "\n" + `{"datapointId": "s2", "featureVector": [3, 4]}`}, "datapoints")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if got, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: streamFull}); err != nil || got.GetIndexStats().GetVectorsCount() != 2 {
		t.Errorf("after Upsert datapoints: %v %v", got.GetIndexStats(), err)
	}
	p.navigate(streamPath)
	p.waitFor(viewHas("Streaming"))
	p.clickText("#view .page-actions a, #view .page-actions button", "Remove datapoints")
	p.submitForm(map[string]string{"ids": "s1"}, "ids")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if got, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: streamFull}); err != nil || got.GetIndexStats().GetVectorsCount() != 1 {
		t.Errorf("after Remove datapoints: %v %v", got.GetIndexStats(), err)
	}

	t.Run("WCAG", func(t *testing.T) {
		auditScreens(t, []a11yPage{
			{"indexes", indexesPath, rowReady(ix.Name), ""},
			{"index endpoints", endpointsPath, rowReady(ep.Name), ""},
			{"create new index", createPath, `document.querySelector("#view #f-displayName") !== null`, ""},
			{"index", ixPath, settled, ""},
			{"streaming index", streamPath, settled, ""},
			{"index endpoint", epPath, settled, ""},
		})
	})

	// Undeploy, then Delete each, its ID typed back.
	p = open(t)
	p.navigate(epPath)
	p.waitFor(viewHas(deployed))
	p.clickText("#view .page-actions a, #view .page-actions button", "Undeploy")
	p.submitForm(map[string]string{"deployedIndexId": deployed}, "deployedIndexId")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	for _, d := range []struct{ path, id string }{{endpointsPath, ep.Name}, {indexesPath, ix.Name}, {indexesPath, stream.Name}} {
		p.navigate(d.path)
		p.waitFor(rowReady(d.id))
		p.openRowDelete(d.id, "Delete")
		p.confirmByName(d.id)
		p.waitFor(`document.querySelector(".modal.is-open") === null && ![...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(` +
			fmt.Sprintf("%q", d.id) + `))`)
	}
	if _, err := ic.GetIndex(ctx, &aiplatformpb.GetIndexRequest{Name: ixFull}); err == nil {
		t.Errorf("the index %s is still there after Delete", ixFull)
	}
	if _, err := ec.GetIndexEndpoint(ctx, &aiplatformpb.GetIndexEndpointRequest{Name: epFull}); err == nil {
		t.Errorf("the endpoint %s is still there after Delete", epFull)
	}
}
