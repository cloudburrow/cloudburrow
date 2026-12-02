//go:build compat

package compat

// PostGIS and pgRouting on AlloyDB by PostgreSQL version (#2310), as
// Google's extensions page lists them (docs.cloud.google.com/alloydb/docs/
// reference/extensions, re-read 2026-11-30): PostGIS 3.6.4, "PostGIS
// includes additional extensions" postgis, postgis_raster,
// postgis_sfcgal, postgis_tiger_geocoder, postgis_topology,
// address_standardizer and address_standardizer_data_us, and pgRouting
// "3.3.0 (PostgreSQL 14) 3.6.2 (PostgreSQL 15 and later)", with no flag.

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// alloyDBPostGISWant are the extensions' versions on each database
// version: pg_extension's extversion.
func alloyDBPostGISWant(version alloydbpb.DatabaseVersion) map[string]string {
	want := map[string]string{"pgrouting": "3.6.2"}
	if version == alloydbpb.DatabaseVersion_POSTGRES_14 {
		want["pgrouting"] = "3.3.0"
	}
	for _, e := range []string{"postgis", "postgis_raster", "postgis_sfcgal", "postgis_tiger_geocoder", "postgis_topology",
		"address_standardizer", "address_standardizer_data_us"} {
		want[e] = "3.6.4"
	}
	return want
}

// alloyDBCheckPostGIS checks, on pg, a primary of version (with no flag
// PostGIS needs), that each of PostGIS's extensions and pgRouting is
// listed in pg_available_extensions at its version and made by CREATE
// EXTENSION at it, and that each works: a geography distance
// (ST_Distance) and a point in a polygon (ST_Within) with a GiST index, a
// transform between SRIDs (PROJ), a raster's value (GDAL), a topology, an
// SFCGAL 3D area, an address standardized and one normalized by the TIGER
// geocoder, and a pgr_dijkstra route.
func alloyDBCheckPostGIS(ctx context.Context, t *testing.T, pg *pgx.Conn, version alloydbpb.DatabaseVersion) {
	want := alloyDBPostGISWant(version)
	// In dependency order: the TIGER geocoder needs PostGIS and
	// fuzzystrmatch, the others PostGIS.
	order := []string{"postgis", "postgis_raster", "postgis_sfcgal", "postgis_topology", "fuzzystrmatch", "postgis_tiger_geocoder",
		"address_standardizer", "address_standardizer_data_us", "pgrouting"}
	for _, ext := range order {
		v, ok := want[ext]
		if ok {
			if got := alloyDBScalar(ctx, t, pg, "SELECT coalesce(max(default_version), 'none') FROM pg_available_extensions WHERE name = '"+ext+"'"); got != v {
				t.Errorf("pg_available_extensions: %s %s, want %s", ext, got, v)
			}
		}
		alloyDBExec(ctx, t, pg, `CREATE EXTENSION "`+ext+`"`)
		if !ok {
			continue
		}
		if got := alloyDBScalar(ctx, t, pg, "SELECT extversion FROM pg_extension WHERE extname = '"+ext+"'"); got != v {
			t.Errorf("CREATE EXTENSION %s made %s, want %s", ext, got, v)
		}
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT postgis_lib_version()"); v != "3.6.4" {
		t.Errorf("postgis_lib_version %s, want 3.6.4", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT pgr_version()"); v != want["pgrouting"] {
		t.Errorf("pgr_version %s, want %s", v, want["pgrouting"])
	}

	// ST_Distance: the Empire State Building to the Statue of Liberty,
	// about 8.24 km on the spheroid.
	d, err := strconv.ParseFloat(alloyDBScalar(ctx, t, pg,
		"SELECT ST_Distance('SRID=4326;POINT(-73.9857 40.7484)'::geography, 'SRID=4326;POINT(-74.0445 40.6892)'::geography)::text"), 64)
	if err != nil || d < 8200 || d > 8300 {
		t.Errorf("ST_Distance %v (%v), want about 8240 m", d, err)
	}
	// ST_Within over a GiST-indexed table: which parks hold the point.
	alloyDBExec(ctx, t, pg, "CREATE TABLE parks (name text, area geometry(Polygon, 4326))",
		"INSERT INTO parks VALUES ('central', ST_MakeEnvelope(-73.9819, 40.7681, -73.9498, 40.8006, 4326)), ('prospect', ST_MakeEnvelope(-73.9800, 40.6500, -73.9580, 40.6720, 4326))",
		"CREATE INDEX parks_area ON parks USING gist (area)")
	if n := alloyDBScalar(ctx, t, pg, "SELECT string_agg(name, ',') FROM parks WHERE ST_Within(ST_SetSRID(ST_MakePoint(-73.9654, 40.7829), 4326), area)"); n != "central" {
		t.Errorf("ST_Within: %q, want central", n)
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM parks WHERE ST_Within(ST_SetSRID(ST_MakePoint(-74.0445, 40.6892), 4326), area)"); n != "0" {
		t.Errorf("ST_Within outside every park: %s", n)
	}
	// PROJ: WGS 84 to Web Mercator.
	if x := alloyDBScalar(ctx, t, pg, "SELECT round(ST_X(ST_Transform(ST_SetSRID(ST_MakePoint(-73.9857, 40.7484), 4326), 3857)))::text"); x != "-8236050" {
		t.Errorf("ST_Transform's x %s, want -8236050", x)
	}
	// postgis_raster (GDAL): a polygon rasterized, a pixel's value.
	if v := alloyDBScalar(ctx, t, pg, "SELECT ST_Value(ST_AsRaster(ST_GeomFromText('POLYGON((0 0,10 0,10 10,0 10,0 0))'), 1.0, 1.0, '8BUI', 7), 1, 5, 5)::text"); v != "7" {
		t.Errorf("ST_Value %s, want 7", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT coalesce(postgis_gdal_version(), '')"); !strings.HasPrefix(v, "GDAL 3.") {
		t.Errorf("postgis_gdal_version %q", v)
	}
	// postgis_topology.
	if id := alloyDBScalar(ctx, t, pg, "SELECT topology.CreateTopology('roads', 4326)::text"); id == "" || id == "0" {
		t.Errorf("CreateTopology %q", id)
	}
	// postgis_sfcgal.
	if a := alloyDBScalar(ctx, t, pg, "SELECT CG_3DArea(ST_GeomFromText('POLYGON((0 0 0,1 0 0,1 1 0,0 1 0,0 0 0))'))::text"); a != "1" {
		t.Errorf("CG_3DArea %s, want 1", a)
	}
	// address_standardizer with address_standardizer_data_us's tables,
	// and the TIGER geocoder's normalize_address.
	if s := alloyDBScalar(ctx, t, pg, "SELECT house_num || ' ' || name FROM standardize_address('us_lex', 'us_gaz', 'us_rules', '1 Devonshire Place, Boston, MA 02109')"); s != "1 DEVONSHIRE" {
		t.Errorf("standardize_address %q", s)
	}
	if z := alloyDBScalar(ctx, t, pg, "SELECT (normalize_address('1 Devonshire Place, Boston, MA 02109')).zip"); z != "02109" {
		t.Errorf("normalize_address's zip %q", z)
	}

	// pgRouting: the cheapest route from 1 to 4 goes through 2 and 3.
	alloyDBExec(ctx, t, pg, "CREATE TABLE edges (id bigint, source bigint, target bigint, cost float8, reverse_cost float8)",
		"INSERT INTO edges VALUES (1, 1, 2, 1, 1), (2, 2, 3, 1, 1), (3, 3, 4, 1, 1), (4, 1, 4, 5, 5)")
	if p := alloyDBScalar(ctx, t, pg, "SELECT string_agg(node::text, '>' ORDER BY seq) || ' ' || max(agg_cost)::text FROM pgr_dijkstra('SELECT id, source, target, cost, reverse_cost FROM edges', 1, 4)"); p != "1>2>3>4 3" {
		t.Errorf("pgr_dijkstra: %q, want 1>2>3>4 3", p)
	}
}

// alloyDBExtensionsOf (#2302, #2310, #2311, #2315, #2317) creates a cluster of
// version with a primary whose extension flags are on, and through the
// official AlloyDB Go client, its Go connector and pgx checks #2302's
// extensions, PostGIS's and pgRouting, the page's contrib versions, then
// plv8 and rdkit, and AlloyDB's own extensions on it. A test a version, as each version's
// extensions and PostGIS images are built the first time a server of it
// starts (about 2 minutes each on an M-series Mac, more on CI's runners),
// so a part of the alloydb shard builds the versions of its own tests
// alone.
func alloyDBExtensionsOf(t *testing.T, version alloydbpb.DatabaseVersion) {
	h := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	defer cancel()
	pg, primary := alloyDBExtensionsPrimary(ctx, t, h, version, time.Now().UnixNano()%1e6)
	t.Run("2302", func(t *testing.T) { alloyDBCheckExtensions(ctx, t, pg, version) })
	t.Run("2310", func(t *testing.T) { alloyDBCheckPostGIS(ctx, t, pg, version) })
	t.Run("2311-contrib", func(t *testing.T) { alloyDBCheckContrib(ctx, t, pg, version) })
	t.Run("2315", func(t *testing.T) {
		h := h.For(t)
		alloyDBCheckPLV8RDKit(ctx, t, h, pg, primary, version)
	})
	t.Run("2317", func(t *testing.T) {
		h := h.For(t)
		alloyDBCheckGoogleExtensions(ctx, t, h, pg, primary, version)
	})
}

// TestAlloyDBExtensionsPostgres14 (#2302, #2310, #2311, #2315, #2317):
// PostgreSQL 14's extensions, pgRouting 3.3.0 among them, and btree_gist
// 1.7, pageinspect 1.11 and pg_stat_statements 1.10, built from 15's
// contrib.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser
func TestAlloyDBExtensionsPostgres14(t *testing.T) {
	alloyDBExtensionsOf(t, alloydbpb.DatabaseVersion_POSTGRES_14)
}

// TestAlloyDBExtensionsPostgres15 (#2302, #2310, #2315, #2317): PostgreSQL 15's
// extensions.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser
func TestAlloyDBExtensionsPostgres15(t *testing.T) {
	alloyDBExtensionsOf(t, alloydbpb.DatabaseVersion_POSTGRES_15)
}

// TestAlloyDBExtensionsPostgres16 (#2302, #2310, #2315, #2317): PostgreSQL 16's
// extensions.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser
func TestAlloyDBExtensionsPostgres16(t *testing.T) {
	alloyDBExtensionsOf(t, alloydbpb.DatabaseVersion_POSTGRES_16)
}

// TestAlloyDBExtensionsPostgres17 (#2302, #2310, #2315, #2317): PostgreSQL 17's
// extensions, pg_textsearch among them.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser
func TestAlloyDBExtensionsPostgres17(t *testing.T) {
	alloyDBExtensionsOf(t, alloydbpb.DatabaseVersion_POSTGRES_17)
}

// TestAlloyDBExtensionsPostgres18 (#2302, #2310, #2315, #2317): PostgreSQL 18's
// extensions, pg_textsearch and pgcrypto 1.3 among them.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser
func TestAlloyDBExtensionsPostgres18(t *testing.T) {
	alloyDBExtensionsOf(t, alloydbpb.DatabaseVersion_POSTGRES_18)
}
