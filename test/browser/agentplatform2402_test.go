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

// TestAgentPlatformAPIsThroughThePages (#2402): Agent Platform's
// Experiments > TensorBoard instances, Feature Store and RAG Engine pages.
// Create makes a TensorBoard; points the official client writes to a run's
// series are listed on its page with the last value, and Read data reads
// them. Create feature group registers a BigQuery table, Add features adds
// two; Create online store makes an Optimized store, and its page's Create
// feature view makes a view of the group's features. Create corpus makes a
// RAG corpus on the local embedding model, Import files imports a Cloud
// Storage object, and Test retrieval answers with its passage. Delete
// removes each, its ID typed back. The WCAG subtest audits every screen.
func TestAgentPlatformAPIsThroughThePages(t *testing.T) {
	for _, s := range []string{"vertex-tensorboards", "vertex-feature-groups", "vertex-feature-online-stores", "vertex-rag-corpora", "storage"} {
		needService(t, s)
	}
	project := servedProject(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	tc, err := aiplatform.NewTensorboardClient(ctx, localAIDial(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tc.Close() })
	reg, err := aiplatform.NewFeatureRegistryClient(ctx, localAIDial(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	admin, err := aiplatform.NewFeatureOnlineStoreAdminClient(ctx, localAIDial(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	data, err := aiplatform.NewVertexRagDataClient(ctx, localAIDial(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = data.Close() })
	parent := "projects/" + project + "/locations/us-central1"
	q := "?project=" + url.QueryEscape(project) + "&region=us-central1"
	stamp := time.Now().UnixNano() % 1e6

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
			if it.Name == name || it.Fields["Name"] == name {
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
	pageAction := func(p *tab, label string) {
		p.clickText("#view .page-actions a, #view .page-actions button", label)
	}

	p := open(t)

	// Experiments > TensorBoard instances: Create.
	tbPath := "/agent-platform/experiments/tensorboard-instances" + q
	p.navigate(tbPath)
	p.waitFor(settled)
	p.clickText("#view a, #view button", "Create a Vertex AI TensorBoard instance")
	tbDisplay := fmt.Sprintf("browser tb %d", stamp)
	p.submitForm(map[string]string{"displayName": tbDisplay, "description": "from the page"}, "displayName")
	tb := await("vertex-tensorboards", tbDisplay)
	tbFull := parent + "/tensorboards/" + tb.Name
	t.Cleanup(func() {
		if op, err := tc.DeleteTensorboard(context.Background(), &aiplatformpb.DeleteTensorboardRequest{Name: tbFull}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if b, err := tc.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: tbFull}); err != nil || b.GetDescription() != "from the page" {
		t.Fatalf("GetTensorboard = %v %v", b, err)
	}
	exp, err := tc.CreateTensorboardExperiment(ctx, &aiplatformpb.CreateTensorboardExperimentRequest{Parent: tbFull, TensorboardExperimentId: "browser-exp"})
	if err != nil {
		t.Fatal(err)
	}
	run, err := tc.CreateTensorboardRun(ctx, &aiplatformpb.CreateTensorboardRunRequest{Parent: exp.GetName(), TensorboardRunId: "browser-run",
		TensorboardRun: &aiplatformpb.TensorboardRun{DisplayName: "browser run"}})
	if err != nil {
		t.Fatal(err)
	}
	ts, err := tc.CreateTensorboardTimeSeries(ctx, &aiplatformpb.CreateTensorboardTimeSeriesRequest{Parent: run.GetName(), TensorboardTimeSeries: &aiplatformpb.TensorboardTimeSeries{
		DisplayName: "accuracy", ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tc.WriteTensorboardRunData(ctx, &aiplatformpb.WriteTensorboardRunDataRequest{TensorboardRun: run.GetName(), TimeSeriesData: []*aiplatformpb.TimeSeriesData{{
		TensorboardTimeSeriesId: ts.GetName()[strings.LastIndex(ts.GetName(), "/")+1:], ValueType: aiplatformpb.TensorboardTimeSeries_SCALAR,
		Values: []*aiplatformpb.TimeSeriesDataPoint{{Step: 1, Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 0.25}}},
			{Step: 2, Value: &aiplatformpb.TimeSeriesDataPoint_Scalar{Scalar: &aiplatformpb.Scalar{Value: 0.875}}}}}}}); err != nil {
		t.Fatal(err)
	}
	tbPage := "/agent-platform/experiments/tensorboard-instances/" + url.PathEscape(tb.Name) + q
	p.navigate(tbPage)
	p.waitFor(settled)
	p.clickText(`#view [role="tab"]`, "Experiments")
	p.waitFor(viewHas("browser-exp", "browser-run", "accuracy", "0.875"))
	pageAction(p, "Read data")
	p.submitForm(map[string]string{"maxDataPoints": "100"}, "maxDataPoints")
	p.waitFor(resultHas("0.25", "0.875"))
	closeModal(p)

	// Feature Store: a feature group and its features.
	fgPath := "/agent-platform/feature-store" + q
	p.navigate(fgPath)
	p.waitFor(settled)
	p.clickText("#view a, #view button", "Create feature group")
	group := fmt.Sprintf("browser_users_%d", stamp)
	p.submitForm(map[string]string{"id": group, "uri": "bq://" + project + ".browser_fs.users", "entity": "entity_id"}, "id")
	await("vertex-feature-groups", group)
	t.Cleanup(func() {
		if op, err := reg.DeleteFeatureGroup(context.Background(), &aiplatformpb.DeleteFeatureGroupRequest{Name: parent + "/featureGroups/" + group, Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	fgPage := "/agent-platform/feature-store/" + url.PathEscape(group) + q
	p.navigate(fgPage)
	p.waitFor(settled)
	pageAction(p, "Add features")
	p.submitForm(map[string]string{"features": "age\nhome country"}, "features")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if f, err := reg.GetFeature(ctx, &aiplatformpb.GetFeatureRequest{Name: parent + "/featureGroups/" + group + "/features/home"}); err != nil || f.GetVersionColumnName() != "country" {
		t.Errorf("the feature home: %v %v", f, err)
	}

	// An Optimized online store and a feature view of the group.
	fosPath := "/agent-platform/feature-store/online-stores" + q
	p.navigate(fosPath)
	p.waitFor(settled)
	p.clickText("#view a, #view button", "Create online store")
	store := fmt.Sprintf("browser_store_%d", stamp)
	p.submitForm(map[string]string{"id": store}, "id")
	fos := await("vertex-feature-online-stores", store)
	t.Cleanup(func() {
		if op, err := admin.DeleteFeatureOnlineStore(context.Background(), &aiplatformpb.DeleteFeatureOnlineStoreRequest{Name: parent + "/featureOnlineStores/" + store, Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if fos.Fields["Type"] != "Optimized" {
		t.Errorf("the store's row = %+v", fos)
	}
	fosPage := "/agent-platform/feature-store/online-stores/" + url.PathEscape(store) + q
	p.navigate(fosPage)
	p.waitFor(viewHas("featurestore.vertexai.goog"))
	pageAction(p, "Create feature view")
	p.submitForm(map[string]string{"id": "browser_view", "groups": group + " age home", "cron": "0 5 * * *", "syncNow": "false"}, "id")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if v, err := admin.GetFeatureView(ctx, &aiplatformpb.GetFeatureViewRequest{Name: parent + "/featureOnlineStores/" + store + "/featureViews/browser_view"}); err != nil ||
		len(v.GetFeatureRegistrySource().GetFeatureGroups()) != 1 || v.GetSyncConfig().GetCron() != "0 5 * * *" {
		t.Errorf("the feature view: %v %v", v, err)
	}
	p.navigate(fosPage)
	p.waitFor(viewHas("featurestore.vertexai.goog"))
	p.clickText(`#view [role="tab"]`, "Feature views")
	p.waitFor(viewHas("browser_view", "0 5 * * *"))

	// RAG Engine: a corpus on the local model, a file imported, retrieval.
	bucket := fmt.Sprintf("rag-browser-%d", stamp)
	fixture(t, "storage", project, `{"name":"`+bucket+`"}`, bucket)
	uploadObject(t, project, []string{bucket, "docs"}, "cats.txt", "Cats are small furry animals that purr and like to sleep in warm sunny places.")
	uploadObject(t, project, []string{bucket, "docs"}, "ships.txt", "Container ships carry cargo in steel boxes across the ocean between ports.")
	ragPath := "/agent-platform/rag" + q
	p.navigate(ragPath)
	p.waitFor(settled)
	p.clickText("#view a, #view button", "Create corpus")
	corpusName := fmt.Sprintf("browser corpus %d", stamp)
	p.submitForm(map[string]string{"displayName": corpusName}, "displayName")
	corpus := await("vertex-rag-corpora", corpusName)
	t.Cleanup(func() {
		if op, err := data.DeleteRagCorpus(context.Background(), &aiplatformpb.DeleteRagCorpusRequest{Name: parent + "/ragCorpora/" + corpus.Name, Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if !strings.Contains(corpus.Fields["Embedding model"], "embeddinggemma") || corpus.Fields["Vector database"] != "RagManagedDb" {
		t.Errorf("the corpus's row = %+v", corpus)
	}
	ragPage := "/agent-platform/rag/" + url.PathEscape(corpus.Name) + q
	p.navigate(ragPage)
	p.waitFor(settled)
	pageAction(p, "Import files")
	p.submitForm(map[string]string{"uris": "gs://" + bucket + "/docs/"}, "uris")
	p.waitFor(resultHas("Import"))
	closeModal(p)
	p.navigate(ragPage)
	p.waitFor(settled)
	p.clickText(`#view [role="tab"]`, "Files")
	p.waitFor(viewHas("cats.txt", "ships.txt"))
	pageAction(p, "Test retrieval")
	p.submitForm(map[string]string{"query": "Which animals purr?", "topK": "1"}, "query")
	p.waitFor(resultHas("cats.txt"))
	var text string
	p.eval(`document.querySelector("#action-result").textContent`, &text)
	if strings.Contains(text, "ships.txt") {
		t.Errorf("Test retrieval with top k 1: %s", text)
	}
	closeModal(p)

	t.Run("WCAG", func(t *testing.T) {
		auditScreens(t, []a11yPage{
			{"tensorboard instances", tbPath, rowReady(tb.Name), ""},
			{"tensorboard", tbPage, settled, ""},
			{"feature groups", fgPath, rowReady(group), ""},
			{"feature group", fgPage, settled, ""},
			{"online stores", fosPath, rowReady(store), ""},
			{"online store", fosPage, settled, ""},
			{"rag corpora", ragPath, rowReady(corpus.Name), ""},
			{"rag corpus", ragPage, settled, ""},
		})
	})

	// Delete each, its ID typed back.
	p = open(t)
	for _, d := range []struct{ path, id string }{{tbPath, tb.Name}, {fosPath, store}, {fgPath, group}, {ragPath, corpus.Name}} {
		p.navigate(d.path)
		p.waitFor(rowReady(d.id))
		p.openRowDelete(d.id, "Delete")
		p.confirmByName(d.id)
		p.waitFor(`document.querySelector(".modal.is-open") === null && ![...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(` +
			fmt.Sprintf("%q", d.id) + `))`)
	}
	if _, err := tc.GetTensorboard(ctx, &aiplatformpb.GetTensorboardRequest{Name: tbFull}); err == nil {
		t.Errorf("the TensorBoard %s is still there after Delete", tbFull)
	}
	if _, err := data.GetRagCorpus(ctx, &aiplatformpb.GetRagCorpusRequest{Name: parent + "/ragCorpora/" + corpus.Name}); err == nil {
		t.Errorf("the corpus %s is still there after Delete", corpus.Name)
	}
}
