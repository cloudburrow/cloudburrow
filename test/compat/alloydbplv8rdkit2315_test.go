//go:build compat

package compat

// plv8 and rdkit on AlloyDB (#2315), as Google's extensions page lists
// them (docs.cloud.google.com/alloydb/docs/reference/extensions, re-read
// 2026-12-01): "plv8 | 3.2.3 | Provides a procedural language for enabling
// JavaScript" and "rdkit | 4.8.0 | Provides functions for comparing,
// manipulating, and identifying molecular structures", one version each
// on every instance, with no flag. TestAlloyDBExtensionsPostgres14 to 18
// (alloydbpostgis2310_test.go) run alloyDBCheckPLV8RDKit on each version's
// primary as their 2315 subtest.

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// alloyDBCheckPLV8RDKit checks, on a primary of version (pg, connected as
// postgres; primary, its name), that plv8 and rdkit are listed in
// pg_available_extensions at 3.2.3 and 4.8.0, trusted, and that a user the
// official client makes with alloydbsuperuser (not a superuser) creates
// them at those versions and owns them, while a user without it, given
// CREATE on the database, is refused; then, as the member, that each
// works: a JavaScript function (recursion, arrays, jsonb in and out, a
// query through plv8.execute, a DO block), and a substructure search over
// a GiST-indexed table of molecules, using the index, with a canonical
// SMILES, a molecular weight, an InChI and a Morgan fingerprint
// similarity.
func alloyDBCheckPLV8RDKit(ctx context.Context, t *testing.T, h *Harness, pg *pgx.Conn, primary string, version alloydbpb.DatabaseVersion) {
	want := map[string]string{"plv8": "3.2.3", "rdkit": "4.8.0"}
	for ext, v := range want {
		if got := alloyDBScalar(ctx, t, pg, "SELECT coalesce(max(default_version), 'none') FROM pg_available_extensions WHERE name = '"+ext+"'"); got != v {
			t.Errorf("%s: pg_available_extensions: %s %s, want %s", version, ext, got, v)
		}
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(name, ',' ORDER BY name), '') FROM pg_available_extension_versions WHERE name IN ('plv8', 'rdkit') AND NOT trusted"); v != "" {
		t.Errorf("not trusted: %s", v)
	}

	// Through the official client: a member of alloydbsuperuser and a user
	// without it.
	c := alloyDBClients(t, h)["grpc"]
	cluster := primary[:strings.LastIndex(primary, "/instances/")]
	for id, roles := range map[string][]string{"chem": {"alloydbsuperuser"}, "chemout": nil} {
		if _, err := c.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: cluster, UserId: id, User: &alloydbpb.User{
			UserType: alloydbpb.User_ALLOYDB_BUILT_IN, Password: id + "-pw", DatabaseRoles: roles}}); err != nil {
			t.Fatal(err)
		}
	}
	alloyDBExec(ctx, t, pg, "GRANT CREATE ON DATABASE postgres TO chemout")
	d := alloyDBDialer(t, h)
	outsider := alloyDBConn(ctx, t, d, primary, "chemout", "chemout-pw")
	for ext := range want {
		if _, err := outsider.Exec(ctx, "CREATE EXTENSION "+ext); err == nil || !strings.Contains(err.Error(), "not allowed") && !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("CREATE EXTENSION %s by a user without alloydbsuperuser: %v, want it refused", ext, err)
		}
	}
	_ = outsider.Close(ctx)
	member := alloyDBConn(ctx, t, d, primary, "chem", "chem-pw")
	defer member.Close(ctx)
	if super := alloyDBScalar(ctx, t, member, "SELECT rolsuper::text || ' ' || pg_has_role('chem', 'alloydbsuperuser', 'MEMBER')::text FROM pg_roles WHERE rolname = current_user"); super != "false true" {
		t.Errorf("chem's rolsuper and alloydbsuperuser membership: %s, want false true", super)
	}
	for ext, v := range want {
		alloyDBExec(ctx, t, member, "CREATE EXTENSION "+ext)
		if got := alloyDBScalar(ctx, t, pg, "SELECT extversion || ' ' || extowner::regrole::text FROM pg_extension WHERE extname = '"+ext+"'"); got != v+" chem" {
			t.Errorf("%s: CREATE EXTENSION %s by alloydbsuperuser's member made %s, want %s chem", version, ext, got, v)
		}
	}
	// The member's functions and tables go in its own schema: from
	// PostgreSQL 15, public grants CREATE only to the database's owner.
	alloyDBExec(ctx, t, member, "CREATE SCHEMA chem", "SET search_path = chem, public")
	pg = member

	// plv8: JavaScript.
	if v := alloyDBScalar(ctx, t, pg, "SELECT plv8_version()"); v != "3.2.3" {
		t.Errorf("plv8_version %s, want 3.2.3", v)
	}
	alloyDBExec(ctx, t, pg,
		`CREATE FUNCTION js_fib(n int) RETURNS int LANGUAGE plv8 IMMUTABLE STRICT AS $$
		   const fib = (k) => k < 2 ? k : fib(k - 1) + fib(k - 2);
		   return fib(n);
		 $$`,
		`CREATE FUNCTION js_summary(doc jsonb) RETURNS jsonb LANGUAGE plv8 AS $$
		   const xs = doc.items.map((i) => i.qty * i.price);
		   return { total: xs.reduce((a, b) => a + b, 0), lines: xs.length, names: doc.items.map((i) => i.name.toUpperCase()) };
		 $$`,
		"CREATE TABLE js_orders (id int, amount numeric)",
		"INSERT INTO js_orders VALUES (1, 10.5), (2, 20), (3, 4.5)",
		`CREATE FUNCTION js_order_total() RETURNS float8 LANGUAGE plv8 AS $$
		   return plv8.execute('SELECT sum(amount)::float8 AS s FROM js_orders WHERE id > $1', [1])[0].s;
		 $$`)
	if f := alloyDBScalar(ctx, t, pg, "SELECT js_fib(20)::text"); f != "6765" {
		t.Errorf("js_fib(20) %s, want 6765", f)
	}
	if s := alloyDBScalar(ctx, t, pg, `SELECT js_summary('{"items": [{"name": "a", "qty": 2, "price": 3}, {"name": "b", "qty": 1, "price": 4}]}')::text`); s != `{"lines": 2, "names": ["A", "B"], "total": 10}` {
		t.Errorf("js_summary %s", s)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT js_order_total()::text"); s != "24.5" {
		t.Errorf("js_order_total %s, want 24.5", s)
	}
	alloyDBExec(ctx, t, pg, `DO $$ plv8.execute('INSERT INTO js_orders VALUES (4, 1)') $$ LANGUAGE plv8`)
	if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM js_orders"); s != "4" {
		t.Errorf("a plv8 DO block's insert: %s rows, want 4", s)
	}

	// rdkit: molecules.
	// rdkit_version() is the cartridge's own number (0.77.0, RDKITVER in
	// RDKit's CMake), not the extension's; rdkit_toolkit_version() is the
	// RDKit release, which Google does not give.
	if s := alloyDBScalar(ctx, t, pg, "SELECT rdkit_toolkit_version()"); !strings.HasPrefix(s, "20") {
		t.Errorf("rdkit_toolkit_version %q, want an RDKit release", s)
	}
	alloyDBExec(ctx, t, pg, "CREATE TABLE molecules (id int, name text, m mol)",
		`INSERT INTO molecules SELECT id, name, mol_from_smiles(smiles::cstring) FROM (VALUES
		   (1, 'benzene', 'c1ccccc1'), (2, 'phenol', 'Oc1ccccc1'), (3, 'cyclohexane', 'C1CCCCC1'),
		   (4, 'ethanol', 'CCO'), (5, 'toluene', 'Cc1ccccc1'), (6, 'aspirin', 'CC(=O)Oc1ccccc1C(=O)O')) AS v(id, name, smiles)`,
		"CREATE INDEX molecules_m ON molecules USING gist (m)")
	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	var names string
	if err := tx.QueryRow(ctx, "SELECT string_agg(name, ',' ORDER BY id) FROM molecules WHERE m @> 'c1ccccc1'::qmol").Scan(&names); err != nil {
		t.Errorf("a substructure search: %v", err)
	} else if names != "benzene,phenol,toluene,aspirin" {
		t.Errorf("molecules with a benzene ring: %s, want benzene,phenol,toluene,aspirin", names)
	}
	var plan string
	if err := tx.QueryRow(ctx, "EXPLAIN (COSTS off) SELECT id FROM molecules WHERE m @> 'c1ccccc1'::qmol").Scan(&plan); err != nil {
		t.Errorf("EXPLAIN: %v", err)
	}
	_ = tx.Rollback(ctx)
	if plan != "Bitmap Heap Scan on molecules" && plan != "Index Scan using molecules_m on molecules" {
		t.Errorf("the substructure search does not use the GiST index: %s", plan)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT string_agg(name, ',' ORDER BY id) FROM molecules WHERE m @> 'C(=O)O'::mol"); s != "aspirin" {
		t.Errorf("molecules with a carboxyl: %s, want aspirin", s)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT mol_to_smiles('C1=CC=CC=C1'::mol)::text"); s != "c1ccccc1" {
		t.Errorf("the canonical SMILES of benzene %s, want c1ccccc1", s)
	}
	if w, err := strconv.ParseFloat(alloyDBScalar(ctx, t, pg, "SELECT mol_amw('CC(=O)Oc1ccccc1C(=O)O'::mol)::text"), 64); err != nil || w < 180.1 || w > 180.2 {
		t.Errorf("aspirin's molecular weight %v (%v), want about 180.16", w, err)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT mol_inchi('c1ccccc1'::mol)::text"); s != "InChI=1S/C6H6/c1-2-4-6-5-3-1/h1-6H" {
		t.Errorf("benzene's InChI %q", s)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT tanimoto_sml(morganbv_fp('c1ccccc1'::mol), morganbv_fp('C1=CC=CC=C1'::mol))::text"); s != "1" {
		t.Errorf("benzene's Tanimoto similarity to itself %s, want 1", s)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT (tanimoto_sml(morganbv_fp('c1ccccc1'::mol), morganbv_fp('CCO'::mol)) < 0.2)::text"); s != "true" {
		t.Errorf("benzene and ethanol are similar: %s", s)
	}
}
