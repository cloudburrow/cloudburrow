//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"cloud.google.com/go/alloydbconn"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestAlloyDBAIProxyRetraining2289 (#2289): optimized ai.if's periodic
// retraining, as <https://docs.cloud.google.com/alloydb/docs/ai/accelerate-queries-optimized-functions>
// documents it (read 2026-11-29): "On instances with 32 or more vCPUs with
// default configuration settings, AlloyDB can retrain proxy models
// periodically in the background", every
// google_ml_integration.proxy_models_retraining_interval_minutes,
// proxy_models_retraining_batch_size models an iteration, and not "on
// database instances with fewer than 32 vCPUs". On a POSTGRES_18 cluster
// whose primary the official AlloyDB client creates with a 1-minute
// interval and a batch of 1, every model call answered by CloudBurrow's
// local Agent Platform endpoint, through the official Go connector:
//
//   - two proxy models (online training) learn the LLM's answers to a
//     table of reviews; the reviews' texts are then flipped, their
//     embeddings left stale, so the models answer as the LLM did before,
//     not as it does now;
//   - with 16 vCPUs, no model is retrained over more than an interval;
//   - UpdateInstance to 32 vCPUs: the background job retrains them, one
//     an iteration (batch size 1, so their retrainings start an interval
//     apart), each RETRAINING_IN_PROGRESS in ai.optimized_functions_view
//     and a job in google_ml.proxy_training_jobs while it trains, then
//     READY, times_trained 2, and each model's answers are the LLM's for
//     the new texts again (proxy_models_enable_llm_fallback off, so no
//     row reaches the LLM).
//
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance
func TestAlloyDBAIProxyRetraining2289(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvLocalAI)
	c := alloyDBClients(t, h)["grpc"]
	project := h.Project()
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)

	loc := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("rt18-%d", time.Now().UnixNano()%1e6)
	name := loc + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_18,
		PscConfig:       &alloydbpb.Cluster_PscConfig{PscEnabled: true},
		InitialUser:     &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	flags := map[string]string{
		"google_ml_integration.enable_faster_embedding_generation":       "on",
		"google_ml_integration.enable_cost_optimized_ai_functions":       "on",
		"google_ml_integration.enable_ai_function_acceleration":          "on",
		"google_ml_integration.proxy_models_sampling_percentage":         "100",
		"google_ml_integration.proxy_models_retraining_interval_minutes": "1",
		"google_ml_integration.proxy_models_retraining_batch_size":       "1",
	}
	iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
		InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 16}, DatabaseFlags: flags}})
	if err != nil {
		t.Fatal(err)
	}
	primary, err := waitLRO(ctx, iop)
	if err != nil {
		t.Fatal(err)
	}
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pg.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("CREATE EXTENSION IF NOT EXISTS google_ml_integration")
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'local-embed', model_request_url => 'publishers/google/models/%[1]s',
		model_provider => 'google', model_qualified_name => '%[1]s', model_type => 'text_embedding',
		model_auth_type => 'alloydb_service_agent_iam')`, embeddingModel))
	exec(fmt.Sprintf(`CALL google_ml.create_model(model_id => 'local-llm',
		model_request_url => 'https://aiplatform.googleapis.com/v1/projects/%s/locations/global/publishers/google/models/%s:generateContent',
		model_qualified_name => '%[2]s', model_provider => 'google', model_type => 'llm', model_auth_type => 'alloydb_service_agent_iam')`,
		project, localModel))
	good := []string{"The food was delicious and the staff were wonderful.", "Absolutely loved this place, the best meal I have had all year.",
		"Fantastic service, friendly waiters and perfect desserts.", "A delightful evening, everything was excellent."}
	bad := []string{"The food was cold and the staff were rude.", "Terrible experience, the worst meal I have had all year.",
		"Awful service, we waited an hour and the soup was spoiled.", "A miserable evening, everything was disappointing."}
	exec("CREATE TABLE reviews (id int PRIMARY KEY, review text, emb real[])")
	for i := range good {
		exec("INSERT INTO reviews VALUES ($1, $2), ($3, $4)", 2*i+1, good[i], 2*i+2, bad[i])
	}
	exec(`CALL ai.initialize_embeddings(model_id => 'local-embed', table_name => 'reviews', content_column => 'review', embedding_column => 'emb')`)

	prompts := []string{"Is the following restaurant review positive? Review: ", "Is the following restaurant review a complaint? Review: "}
	answers := func(q string) string {
		t.Helper()
		rs, err := pg.Query(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		vs, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (string, error) {
			var id int32
			var v bool
			err := r.Scan(&id, &v)
			return fmt.Sprintf("%d:%v", id, v), err
		})
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return strings.Join(vs, " ")
	}
	llm := func(p string) string {
		return answers("SELECT id, ai.if(prompt => '" + p + "' || review, model_id => 'local-llm') FROM reviews ORDER BY id")
	}
	proxy := func(p string) string {
		return answers("SELECT r.id, ai.if('" + p + "' || r.review, r.emb, 'local-llm') FROM reviews r ORDER BY r.id")
	}
	// Online training, no fallback: each query trains its model and
	// answers with it, no row reaching the LLM.
	exec("SET google_ml_integration.proxy_models_enable_online_training = on")
	exec("SET google_ml_integration.proxy_models_enable_llm_fallback = off")
	before := make([]string, len(prompts))
	for i, p := range prompts {
		want := llm(p)
		if before[i] = proxy(p); before[i] != want {
			t.Errorf("model %d trained online answered %s, the LLM %s", i, before[i], want)
		}
	}
	exec("RESET google_ml_integration.proxy_models_enable_online_training")
	trained := time.Now()
	type model struct {
		id, status string
		times      int
		started    time.Time
	}
	models := func(conn *pgx.Conn) []model {
		t.Helper()
		rs, err := conn.Query(ctx, `SELECT m.model_id, v.status, v.times_trained, coalesce(v.last_training_time_start, 'epoch')
			FROM ai.optimized_functions_view v JOIN google_ml.proxy_models_expr_mapping m USING (content_expr)
			WHERE v.table_name = 'reviews' ORDER BY m.model_id`)
		if err != nil {
			t.Fatal(err)
		}
		ms, err := pgx.CollectRows(rs, func(r pgx.CollectableRow) (model, error) {
			var m model
			return m, r.Scan(&m.id, &m.status, &m.times, &m.started)
		})
		if err != nil {
			t.Fatal(err)
		}
		return ms
	}
	if ms := models(pg); len(ms) != 2 || ms[0].times != 1 || ms[1].times != 1 || ms[0].status != "READY" || ms[1].status != "READY" {
		t.Fatalf("after online training: %+v; want two READY models trained once", ms)
	}

	// The reviews' texts flipped, their embeddings stale: the models
	// still answer as the LLM did for the old texts.
	exec("UPDATE reviews SET review = CASE WHEN id % 2 = 1 THEN $1 ELSE $2 END", bad[0], good[0])
	after := make([]string, len(prompts))
	for i, p := range prompts {
		after[i] = llm(p)
		if after[i] == before[i] {
			t.Fatalf("the LLM answers prompt %d as it did before the texts flipped: %s", i, after[i])
		}
		if got := proxy(p); got != before[i] {
			t.Errorf("model %d before retraining answered %s; want its training answers %s", i, got, before[i])
		}
	}

	// 16 vCPUs: no periodic retraining over more than an interval.
	time.Sleep(time.Until(trained.Add(80 * time.Second)))
	if ms := models(pg); len(ms) != 2 || ms[0].times != 1 || ms[1].times != 1 {
		t.Errorf("with 16 vCPUs, after 80 s: %+v; want no model retrained", ms)
	}

	// 32 vCPUs.
	uop, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary.GetName(),
		MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 32}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"machine_config.cpu_count"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, uop); err != nil {
		t.Fatal(err)
	}
	pg = alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw", alloydbconn.WithPSC())
	if ms := models(pg); len(ms) != 2 || ms[0].times != 1 || ms[1].times != 1 {
		t.Fatalf("after the resize: %+v", ms)
	}
	sawRetraining, sawJob := false, false
	var ms []model
	for deadline := time.Now().Add(5 * time.Minute); ; {
		ms = models(pg)
		for _, m := range ms {
			sawRetraining = sawRetraining || m.status == "RETRAINING_IN_PROGRESS"
		}
		var jobs int
		if err := pg.QueryRow(ctx, "SELECT count(*) FROM google_ml.proxy_training_jobs").Scan(&jobs); err != nil {
			t.Fatal(err)
		}
		sawJob = sawJob || jobs > 0
		if len(ms) == 2 && ms[0].times >= 2 && ms[1].times >= 2 && ms[0].status == "READY" && ms[1].status == "READY" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("with 32 vCPUs, after 5 minutes: %+v", ms)
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !sawRetraining || !sawJob {
		t.Errorf("while retraining: RETRAINING_IN_PROGRESS seen %v, a proxy_training_jobs row seen %v", sawRetraining, sawJob)
	}
	if ms[0].times != 2 || ms[1].times != 2 {
		t.Errorf("times_trained = %d, %d; want 2 (one periodic retraining each)", ms[0].times, ms[1].times)
	}
	if gap := ms[0].started.Sub(ms[1].started).Abs(); gap < 45*time.Second {
		t.Errorf("the two retrainings started %v apart; a batch of 1 retrains one model an iteration, a minute apart", gap)
	}
	// Retrained on the new texts, each model answers as the LLM now does.
	exec("SET google_ml_integration.proxy_models_enable_llm_fallback = off")
	for i, p := range prompts {
		if got := proxy(p); got != after[i] {
			t.Errorf("model %d after periodic retraining answered %s; the LLM %s", i, got, after[i])
		}
	}
}
