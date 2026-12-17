//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/dataflow/apiv1beta3/dataflowpb"
	dataplex "cloud.google.com/go/dataplex/apiv1"
	dpb "cloud.google.com/go/dataplex/apiv1/dataplexpb"
	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
)

// dataplexLakeFor makes a lake with a RAW and a CURATED zone in project,
// through cloud.google.com/go/dataplex at the Resource Manager port, for
// the Dataplex templates' assets; everything is deleted when the test
// ends (entities with their assets, as Google deletes them).
func dataplexLakeFor(t *testing.T, ctx context.Context, h *Harness, project, suffix string) (*dataplex.Client, *dataplex.MetadataClient, string, string) {
	t.Helper()
	ep := h.Endpoint(EnvResourceManager)
	lc, err := dataplex.NewClient(ctx, rmOptionsAt(ep)...)
	if err != nil {
		t.Fatal(err)
	}
	mc, err := dataplex.NewMetadataClient(ctx, rmOptionsAt(ep)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lc.Close(); _ = mc.Close() })
	op, err := lc.CreateLake(ctx, &dpb.CreateLakeRequest{Parent: "projects/" + project + "/locations/us-central1", LakeId: "tmpl-" + suffix, Lake: &dpb.Lake{}})
	if err != nil {
		t.Fatalf("CreateLake: %v", err)
	}
	lake, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var zones []string
	for _, z := range []struct {
		id  string
		typ dpb.Zone_Type
	}{{"raw-" + suffix, dpb.Zone_RAW}, {"cur-" + suffix, dpb.Zone_CURATED}} {
		op, err := lc.CreateZone(ctx, &dpb.CreateZoneRequest{Parent: lake.GetName(), ZoneId: z.id, Zone: &dpb.Zone{Type: z.typ,
			ResourceSpec: &dpb.Zone_ResourceSpec{LocationType: dpb.Zone_ResourceSpec_SINGLE_REGION}, DiscoverySpec: &dpb.Zone_DiscoverySpec{}}})
		if err != nil {
			t.Fatalf("CreateZone(%s): %v", z.id, err)
		}
		zone, err := op.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		zones = append(zones, zone.GetName())
	}
	t.Cleanup(func() {
		bg := context.Background()
		for _, z := range zones {
			for it := lc.ListAssets(bg, &dpb.ListAssetsRequest{Parent: z}); ; {
				a, err := it.Next()
				if err != nil {
					break
				}
				if op, err := lc.DeleteAsset(bg, &dpb.DeleteAssetRequest{Name: a.GetName()}); err == nil {
					_ = op.Wait(bg)
				}
			}
			if op, err := lc.DeleteZone(bg, &dpb.DeleteZoneRequest{Name: z}); err == nil {
				_ = op.Wait(bg)
			}
		}
		if op, err := lc.DeleteLake(bg, &dpb.DeleteLakeRequest{Name: lake.GetName()}); err == nil {
			_ = op.Wait(bg)
		}
	})
	return lc, mc, zones[0], zones[1]
}

// dataplexBucketAsset attaches bucket to zone as asset id.
func dataplexBucketAsset(t *testing.T, ctx context.Context, lc *dataplex.Client, project, zone, id, bucket string) string {
	t.Helper()
	op, err := lc.CreateAsset(ctx, &dpb.CreateAssetRequest{Parent: zone, AssetId: id, Asset: &dpb.Asset{
		ResourceSpec:  &dpb.Asset_ResourceSpec{Type: dpb.Asset_ResourceSpec_STORAGE_BUCKET, Name: "projects/" + project + "/buckets/" + bucket},
		DiscoverySpec: &dpb.Asset_DiscoverySpec{}}})
	if err != nil {
		t.Fatalf("CreateAsset(%s): %v", id, err)
	}
	a, err := op.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return a.GetName()
}

// bucketObjects reads every object under prefix in bucket, by name.
func bucketObjects(t *testing.T, ctx context.Context, sc *storage.Client, bucket, prefix string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	it := sc.Bucket(bucket).Objects(ctx, &storage.Query{Prefix: prefix})
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		r, err := sc.Bucket(bucket).Object(a.Name).NewReader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			t.Fatal(err)
		}
		out[a.Name] = b
	}
	return out
}

// zoneEntity is the entity of zone whose data path is path, read in its
// FULL view, or nil.
func zoneEntity(t *testing.T, ctx context.Context, mc *dataplex.MetadataClient, zone, path string) *dpb.Entity {
	t.Helper()
	e, err := mc.ListEntities(ctx, &dpb.ListEntitiesRequest{Parent: zone, View: dpb.ListEntitiesRequest_TABLES, Filter: fmt.Sprintf("data_path=%q", path)}).Next()
	if errors.Is(err, iterator.Done) {
		return nil
	}
	if err != nil {
		t.Fatalf("ListEntities(data_path=%s): %v", path, err)
	}
	full, err := mc.GetEntity(ctx, &dpb.GetEntityRequest{Name: e.GetName(), View: dpb.GetEntityRequest_FULL})
	if err != nil {
		t.Fatalf("GetEntity(%s): %v", e.GetName(), err)
	}
	return full
}

func schemaFieldNames(e *dpb.Entity) string {
	var out []string
	for _, f := range e.GetSchema().GetFields() {
		out = append(out, f.GetName()+":"+f.GetType().String())
	}
	return strings.Join(out, ",")
}

// covers: google.dataflow.v1beta3.FlexTemplatesService/LaunchFlexTemplate
//
// TestDataflowProvidedDataplex (#3041): Google's Dataplex templates
// (module v2/dataplex), launched at their paths, against the instance's
// Dataplex API, which their launchers and workers reach at
// dataplex.googleapis.com (DefaultDataplexClient) through the job's relay:
//   - Dataplex_File_Format_Conversion
//     (templates/provided/dataplex-file-format-conversion) reads a raw
//     zone's CSV entity (its schema and format from GetEntity), converts
//     its file to Avro in the curated zone's bucket asset, and registers
//     the output as an entity of the curated zone (updateDataplexMetadata)
//     with the source's schema and the Avro format;
//   - Dataplex_JDBC_Ingestion (templates/provided/dataplex-jdbc-ingestion)
//     reads a Cloud SQL for PostgreSQL query, writes Parquet files
//     partitioned by day (year=/month=/day=) to a bucket asset, creates
//     its entity with the query's schema and three partition keys, and,
//     from the workers, a partition per day at its location.
//
// Dataplex_BigQuery_to_GCS is not served yet: its launcher reads BigQuery's
// DATASET.__TABLES__ meta-table, which the instance's BigQuery does not
// answer (a follow-up of #3041).
func TestDataflowProvidedDataplex(t *testing.T) {
	h, _, c := dataflowEnv(t)
	h.Endpoint(EnvStorage)
	h.Endpoint(EnvBigQuery)
	_, project := bigqueryClient(t, h)
	sc := storageClient(t, h)
	// The first use of the module builds it with Maven.
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
	defer cancel()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	lc, mc, raw, curated := dataplexLakeFor(t, ctx, h, project, suffix)
	tmpBucket := fmt.Sprintf("%s-dataplex-tmp-%s", h.Project(), suffix)
	dataflowBucket(t, ctx, sc, h.Project(), tmpBucket)
	launch := func(t *testing.T, name, job string, p map[string]string) string {
		t.Helper()
		resp, err := c.flex.LaunchFlexTemplate(ctx, &dataflowpb.LaunchFlexTemplateRequest{ProjectId: project, Location: "us-central1",
			LaunchParameter: &dataflowpb.LaunchFlexTemplateParameter{JobName: job + "-" + suffix,
				Template:    &dataflowpb.LaunchFlexTemplateParameter_ContainerSpecGcsPath{ContainerSpecGcsPath: "gs://dataflow-templates-us-central1/latest/flex/" + name},
				Parameters:  p,
				Environment: &dataflowpb.FlexTemplateRuntimeEnvironment{TempLocation: "gs://" + tmpBucket + "/tmp"}}})
		if err != nil {
			t.Fatalf("LaunchFlexTemplate(%s): %v", name, err)
		}
		return resp.GetJob().GetId()
	}

	t.Run("Dataplex_File_Format_Conversion", func(t *testing.T) {
		in := fmt.Sprintf("%s-dataplex-in-%s", h.Project(), suffix)
		out := fmt.Sprintf("%s-dataplex-out-%s", h.Project(), suffix)
		dataflowBucket(t, ctx, sc, h.Project(), in)
		dataflowBucket(t, ctx, sc, h.Project(), out)
		dataplexBucketAsset(t, ctx, lc, project, raw, "in-"+suffix, in)
		outAsset := dataplexBucketAsset(t, ctx, lc, project, curated, "out-"+suffix, out)
		bucketWriter(t, ctx, sc, in)("people/people.csv", "name,age\nAda,36\nGrace,45\n")
		src, err := mc.CreateEntity(ctx, &dpb.CreateEntityRequest{Parent: raw, Entity: &dpb.Entity{Id: "people", Type: dpb.Entity_TABLE,
			Asset: "in-" + suffix, DataPath: "gs://" + in + "/people", System: dpb.StorageSystem_CLOUD_STORAGE,
			Format: &dpb.StorageFormat{MimeType: "text/csv", Options: &dpb.StorageFormat_Csv{Csv: &dpb.StorageFormat_CsvOptions{HeaderRows: 1, Delimiter: ","}}},
			Schema: &dpb.Schema{UserManaged: true, Fields: []*dpb.Schema_SchemaField{
				{Name: "name", Type: dpb.Schema_STRING, Mode: dpb.Schema_NULLABLE}, {Name: "age", Type: dpb.Schema_INT64, Mode: dpb.Schema_NULLABLE}}}}})
		if err != nil {
			t.Fatalf("CreateEntity(people): %v", err)
		}
		done(t, ctx, c, project, "Dataplex_File_Format_Conversion", launch(t, "Dataplex_File_Format_Conversion", "provided-dataplex-ffc", map[string]string{
			"inputAssetOrEntitiesList": src.GetName(), "outputFileFormat": "AVRO", "outputFileCompression": "UNCOMPRESSED",
			"outputAsset": outAsset, "updateDataplexMetadata": "true"}))
		files := bucketObjects(t, ctx, sc, out, "people/")
		avro, ok := files["people/people.avro"]
		if !ok {
			t.Fatalf("the output bucket has %v; want people/people.avro", dataplexObjectNames(files))
		}
		if !strings.HasPrefix(string(avro), "Obj\x01") || !strings.Contains(string(avro), "Ada") || !strings.Contains(string(avro), "Grace") {
			t.Errorf("people.avro is not an Avro file of the rows: %q", avro)
		}
		e := zoneEntity(t, ctx, mc, curated, "gs://"+out+"/people")
		if e == nil {
			t.Fatalf("the curated zone has no entity at gs://%s/people", out)
		}
		if e.GetId() != "people" || e.GetFormat().GetFormat() != dpb.StorageFormat_AVRO || e.GetAsset() != "out-"+suffix ||
			schemaFieldNames(e) != "name:STRING,age:INT64" || !e.GetSchema().GetUserManaged() {
			t.Errorf("the output entity is %v", e)
		}
	})

	t.Run("Dataplex_JDBC_Ingestion", func(t *testing.T) {
		h := h.For(t)
		src := newJDBCSource(t, h, ctx, project, suffix)
		eventually(t, "create the members table", func() error {
			_, err := src.db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS members (name TEXT, age INTEGER, joined TIMESTAMP); TRUNCATE members; "+
				"INSERT INTO members VALUES ('Ada', 36, '2026-12-01 10:00:00'), ('Grace', 45, '2026-12-02 11:00:00')")
			return err
		})
		lake := fmt.Sprintf("%s-dataplex-lake-%s", h.Project(), suffix)
		dataflowBucket(t, ctx, sc, h.Project(), lake)
		asset := dataplexBucketAsset(t, ctx, lc, project, curated, "jdbc-"+suffix, lake)
		driver := putJDBCDriver(t, ctx, sc, tmpBucket)
		done(t, ctx, c, project, "Dataplex_JDBC_Ingestion", launch(t, "Dataplex_JDBC_Ingestion", "provided-dataplex-jdbc", map[string]string{
			"connectionURL": src.url(), "driverClassName": "org.postgresql.Driver", "driverJars": driver,
			// connectionProperties is optional in the template's metadata
			// but @Validation.Required in its options
			// (DataplexJdbcIngestionOptions): without it the launcher
			// fails, on Google too.
			"connectionProperties": "ApplicationName=dataplex",
			"username":             "postgres", "password": pgRootPassword, "query": "SELECT name, age, joined FROM members",
			"outputTable": "members", "outputAsset": asset, "paritionColumn": "joined", "partitioningScheme": "DAILY",
			"fileFormat": "PARQUET", "updateDataplexMetadata": "true"}))
		files := bucketObjects(t, ctx, sc, lake, "members/")
		var dirs []string
		for name := range files {
			dirs = append(dirs, name[:strings.LastIndex(name, "/")])
		}
		sort.Strings(dirs)
		if want := "members/year=2026/month=12/day=1,members/year=2026/month=12/day=2"; strings.Join(dirs, ",") != want {
			t.Errorf("the files are in %v; want one in each of %s", dirs, want)
		}
		e := zoneEntity(t, ctx, mc, curated, "gs://"+lake+"/members")
		if e == nil {
			t.Fatalf("the curated zone has no entity at gs://%s/members", lake)
		}
		if e.GetFormat().GetFormat() != dpb.StorageFormat_PARQUET || len(e.GetSchema().GetPartitionFields()) != 3 ||
			e.GetSchema().GetPartitionStyle() != dpb.Schema_HIVE_COMPATIBLE {
			t.Errorf("the output entity is %v", e)
		}
		var parts []string
		for it := mc.ListPartitions(ctx, &dpb.ListPartitionsRequest{Parent: e.GetName()}); ; {
			p, err := it.Next()
			if errors.Is(err, iterator.Done) {
				break
			}
			if err != nil {
				t.Fatalf("ListPartitions: %v", err)
			}
			parts = append(parts, strings.Join(p.GetValues(), "-")+"@"+strings.TrimPrefix(p.GetLocation(), "gs://"+lake+"/"))
		}
		sort.Strings(parts)
		if want := "2026-12-1@members/year=2026/month=12/day=1,2026-12-2@members/year=2026/month=12/day=2"; strings.Join(parts, ",") != want {
			t.Errorf("the entity's partitions are %v; want %s", parts, want)
		}
	})
}

func dataplexObjectNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
