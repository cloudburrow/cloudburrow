//go:build compat

package compat

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	"cloud.google.com/go/datastore"
	"cloud.google.com/go/firestore"
	adminpb "cloud.google.com/go/firestore/apiv1/admin/adminpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
)

// Google's Firestore to Firestore template (#2256,
// templates/provided/firestore-to-firestore): a batch job that copies a
// Firestore database's documents into another. Without collectionGroupIds
// it finds the source's collection groups with a Datastore `__kind__`
// query against the source database (DataflowTemplates'
// FirestoreToFirestore), which Google's Datastore API answers for a Native
// mode database although it refuses its other calls; then it reads each
// collection group with FirestoreIO's PartitionQuery and RunQuery and
// writes the documents with BatchWrite.

// firestoreCopyEnv is what the Firestore to Firestore tests share: a
// source and a destination Native mode database, the source's documents
// written, and clients of both.
type firestoreCopyEnv struct {
	*providedEnv
	src, dst   string
	srcC, dstC *firestore.Client
}

func newFirestoreCopyEnv(t *testing.T, prefix string) *firestoreCopyEnv {
	t.Helper()
	e := newProvidedEnv(t, prefix, EnvFirestore, EnvDatastore)
	t.Setenv("FIRESTORE_EMULATOR_HOST", e.h.Endpoint(EnvFirestore))
	f := &firestoreCopyEnv{providedEnv: e, src: uniqueDB("f2f-src"), dst: uniqueDB("f2f-dst")}
	for _, id := range []string{f.src, f.dst} {
		if _, err := createDB(t, e.h, id, &adminpb.Database{LocationId: "nam5", Type: adminpb.Database_FIRESTORE_NATIVE}); err != nil {
			t.Fatalf("CreateDatabase(%s): %v", id, err)
		}
	}
	f.srcC, f.dstC = firestoreDatabaseClient(t, e.h, f.src), firestoreDatabaseClient(t, e.h, f.dst)
	for path, data := range map[string]map[string]any{
		"users/ada":                 {"name": "Ada", "age": int64(36), "tags": []any{"math", "engines"}},
		"users/grace":               {"name": "Grace", "age": int64(45), "admin": true},
		"orders/o1":                 {"total": 12.5, "when": time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), "items": map[string]any{"apple": int64(3)}},
		"users/ada/messages/m1":     {"text": "hello"},
		"users/missing/messages/m2": {"text": "under a missing parent"},
	} {
		if _, err := f.srcC.Doc(path).Set(e.ctx, data); err != nil {
			t.Fatalf("Set(%s): %v", path, err)
		}
	}
	return f
}

// firestoreDump is every document of the database c is a client of, as
// "path field=value ..." lines, sorted.
func firestoreDump(t *testing.T, ctx context.Context, c *firestore.Client) string {
	t.Helper()
	var out []string
	var walk func(cols *firestore.CollectionIterator)
	walk = func(cols *firestore.CollectionIterator) {
		for {
			col, err := cols.Next()
			if err == iterator.Done {
				return
			}
			if err != nil {
				t.Fatalf("collections: %v", err)
			}
			refs, err := col.DocumentRefs(ctx).GetAll()
			if err != nil {
				t.Fatalf("documents of %s: %v", col.Path, err)
			}
			for _, ref := range refs {
				snap, err := ref.Get(ctx)
				if err == nil {
					data := snap.Data()
					keys := make([]string, 0, len(data))
					for k := range data {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					line := strings.SplitN(ref.Path, "/documents/", 2)[1]
					for _, k := range keys {
						line += fmt.Sprintf(" %s=%v", k, data[k])
					}
					out = append(out, line)
				}
				walk(ref.Collections(ctx))
			}
		}
	}
	walk(c.Collections(ctx))
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate, google.datastore.v1.Datastore/RunQuery
//
// TestDataflowProvidedFirestoreToFirestore (#2256): the Datastore API
// answers a Native mode database's `__kind__` query with its collection
// groups, subcollections' too, and refuses its other queries with
// FAILED_PRECONDITION, through the official Datastore client; Google's
// Cloud_Firestore_to_Firestore, launched through LaunchFlexTemplate at
// Google's path with no collectionGroupIds, then copies every document of
// the source database, fields and subcollections, into the destination.
func TestDataflowProvidedFirestoreToFirestore(t *testing.T) {
	f := newFirestoreCopyEnv(t, "f2f")
	ctx := f.ctx
	t.Setenv("DATASTORE_EMULATOR_HOST", f.h.Endpoint(EnvDatastore))
	dc, err := datastore.NewClientWithDatabase(ctx, f.project, f.src, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	keys, err := dc.GetAll(ctx, datastore.NewQuery("__kind__").KeysOnly(), nil)
	if err != nil {
		t.Fatalf("__kind__ query of the Native mode database: %v", err)
	}
	var kinds []string
	for _, k := range keys {
		kinds = append(kinds, k.Name)
	}
	if got := strings.Join(kinds, ","); got != "messages,orders,users" {
		t.Fatalf("__kind__ of the Native mode database = %s, want messages,orders,users", got)
	}
	var users []datastore.PropertyList
	_, err = dc.GetAll(ctx, datastore.NewQuery("users"), &users)
	wantRefusal(t, "a users query of the Native mode database", err, codes.FailedPrecondition, "Native mode")

	want := firestoreDump(t, ctx, f.srcC)
	if n := len(strings.Split(want, "\n")); n != 5 {
		t.Fatalf("the source holds %d documents, want 5:\n%s", n, want)
	}
	if got := firestoreDump(t, ctx, f.dstC); got != "" {
		t.Fatalf("the destination holds documents before the job:\n%s", got)
	}
	id := launchProvidedFlex(t, ctx, f.c, f.project, "Cloud_Firestore_to_Firestore", "provided-f2f-"+f.suffix, "gs://"+f.bucket+"/tmp",
		map[string]string{"sourceProjectId": f.project, "sourceDatabaseId": f.src, "destinationDatabaseId": f.dst})
	f.done(t, "Cloud_Firestore_to_Firestore", id)
	if got := firestoreDump(t, ctx, f.dstC); got != want {
		t.Fatalf("the destination holds:\n%s\nwant the source's:\n%s", got, want)
	}
	t.Logf("copied:\n%s\nthe job's messages:\n%s", want, jobMessages(t, ctx, f.c, f.project, id))
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestGcloudDataflowProvidedFirestoreToFirestore (#2256): `gcloud dataflow
// flex-template run` of Google's Cloud_Firestore_to_Firestore with
// collectionGroupIds copies those collection groups alone: `messages`
// at any depth, without the documents of the collections above it.
func TestGcloudDataflowProvidedFirestoreToFirestore(t *testing.T) {
	f := newFirestoreCopyEnv(t, "f2fgc")
	gc := gcloudDataflow(t, f.h, f.project)
	var want []string
	for _, line := range strings.Split(firestoreDump(t, f.ctx, f.srcC), "\n") {
		if strings.HasPrefix(line, "orders/") || strings.Contains(strings.SplitN(line, " ", 2)[0], "/messages/") {
			want = append(want, line)
		}
	}
	// collectionGroupIds is comma-separated, so --parameters takes another
	// delimiter (gcloud topic escaping).
	out, err := gc("dataflow", "flex-template", "run", "provided-f2f-gcloud-"+f.suffix, "--region=us-central1",
		"--template-file-gcs-location=gs://dataflow-templates-us-central1/latest/flex/Cloud_Firestore_to_Firestore",
		"--temp-location=gs://"+f.bucket+"/tmp",
		"--parameters=^~^sourceProjectId="+f.project+"~sourceDatabaseId="+f.src+"~destinationDatabaseId="+f.dst+"~collectionGroupIds=orders,messages",
		"--format=value(job.id)")
	id := strings.TrimSpace(out)
	if err != nil || id == "" || strings.ContainsAny(id, " \n") {
		t.Fatalf("flex-template run: %v\n%s", err, out)
	}
	f.done(t, "Cloud_Firestore_to_Firestore", id)
	if got := firestoreDump(t, f.ctx, f.dstC); got != strings.Join(want, "\n") || len(want) != 3 {
		t.Fatalf("the destination holds:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
	if j := waitDataflowJob(t, f.ctx, f.c, f.project, id, dataflowpb.JobState_JOB_STATE_DONE); j.Type != dataflowpb.JobType_JOB_TYPE_BATCH {
		t.Errorf("the job is %s, want a batch job", j.Type)
	}
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate, google.datastore.v1.Datastore/RunQuery
//
// TestDataflowProvidedFirestoreToFirestoreDefault (#2256): a project's
// (default) database, a Native mode one, as the source and as the
// destination of Google's Cloud_Firestore_to_Firestore. The Datastore
// API's `__kind__` query of (default), through the official Datastore
// client, lists its Firestore collection groups (subcollections' too),
// so a job with no collectionGroupIds copies every document of (default)
// into a named database; and a job copies a named database's documents
// into (default).
func TestDataflowProvidedFirestoreToFirestoreDefault(t *testing.T) {
	e := newProvidedEnv(t, "f2fdef", EnvFirestore, EnvDatastore)
	ctx := e.ctx
	t.Setenv("FIRESTORE_EMULATOR_HOST", e.h.Endpoint(EnvFirestore))
	t.Setenv("DATASTORE_EMULATOR_HOST", e.h.Endpoint(EnvDatastore))
	dst, src := uniqueDB("f2f-dst"), uniqueDB("f2f-src")
	for _, id := range []string{dst, src} {
		if _, err := createDB(t, e.h, id, &adminpb.Database{LocationId: "nam5", Type: adminpb.Database_FIRESTORE_NATIVE}); err != nil {
			t.Fatalf("CreateDatabase(%s): %v", id, err)
		}
	}
	def, dstC, srcC := firestoreDatabaseClient(t, e.h, "(default)"), firestoreDatabaseClient(t, e.h, dst), firestoreDatabaseClient(t, e.h, src)
	fruit, notes, veg := "fruit"+e.suffix, "notes"+e.suffix, "veg"+e.suffix
	seed := func(c *firestore.Client, docs map[string]map[string]any) {
		for path, data := range docs {
			if _, err := c.Doc(path).Set(ctx, data); err != nil {
				t.Fatalf("Set(%s): %v", path, err)
			}
			t.Cleanup(func() { _, _ = c.Doc(path).Delete(context.Background()) })
		}
	}
	seed(def, map[string]map[string]any{fruit + "/apple": {"qty": int64(3)}, fruit + "/kiwi": {"qty": int64(5)},
		fruit + "/apple/" + notes + "/n1": {"text": "crisp"}})
	seed(srcC, map[string]map[string]any{veg + "/leek": {"qty": int64(2)}})

	dc, err := datastore.NewClient(ctx, e.project, instanceGRPC())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	keys, err := dc.GetAll(ctx, datastore.NewQuery("__kind__").KeysOnly(), nil)
	if err != nil {
		t.Fatalf("__kind__ query of (default): %v", err)
	}
	kinds := map[string]bool{}
	for _, k := range keys {
		kinds[k.Name] = true
	}
	if !kinds[fruit] || !kinds[notes] || kinds[veg] {
		t.Fatalf("__kind__ of (default) = %v; want %s and %s, not %s", keys, fruit, notes, veg)
	}

	want := firestoreDump(t, ctx, def)
	id := launchProvidedFlex(t, ctx, e.c, e.project, "Cloud_Firestore_to_Firestore", "provided-f2f-def-"+e.suffix, "gs://"+e.bucket+"/tmp",
		map[string]string{"sourceProjectId": e.project, "sourceDatabaseId": "(default)", "destinationDatabaseId": dst})
	e.done(t, "Cloud_Firestore_to_Firestore", id)
	got := firestoreDump(t, ctx, dstC)
	if got != want || !strings.Contains(got, fruit+"/apple/"+notes+"/n1 text=crisp") {
		t.Fatalf("the destination holds:\n%s\nwant (default)'s:\n%s", got, want)
	}
	for _, d := range strings.Split(got, "\n") {
		path := strings.SplitN(d, " ", 2)[0]
		t.Cleanup(func() { _, _ = dstC.Doc(path).Delete(context.Background()) })
	}

	id = launchProvidedFlex(t, ctx, e.c, e.project, "Cloud_Firestore_to_Firestore", "provided-f2f-to-def-"+e.suffix, "gs://"+e.bucket+"/tmp",
		map[string]string{"sourceProjectId": e.project, "sourceDatabaseId": src, "destinationDatabaseId": "(default)"})
	e.done(t, "Cloud_Firestore_to_Firestore", id)
	t.Cleanup(func() { _, _ = def.Doc(veg + "/leek").Delete(context.Background()) })
	snap, err := def.Doc(veg + "/leek").Get(ctx)
	if err != nil || snap.Data()["qty"] != int64(2) {
		t.Fatalf("(default)'s %s/leek after the copy: %v %v", veg, snap, err)
	}
}
