package datamigration

import (
	"net/http"
	"strings"
	"testing"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"
)

func ddlOf(ents []*dmspb.DatabaseEntity) string {
	var b strings.Builder
	for _, e := range ents {
		for _, d := range e.GetEntityDdl() {
			b.WriteString(d.GetDdl() + "\n")
		}
	}
	return b.String()
}

// TestConvertSQLServerTypesAndRules: the type map, T-SQL defaults and
// the mapping rules (#2257 round 7).
func TestConvertSQLServerTypesAndRules(t *testing.T) {
	cat := &MSCatalog{Schemas: []string{"Sales"}, Tables: []MSTable{{Schema: "Sales", Name: "Customer", Columns: []MSColumn{
		{Name: "CustomerID", Type: "uniqueidentifier", Default: "(newid())", Position: 1},
		{Name: "Active", Type: "bit", Default: "((1))", Position: 2},
		{Name: "Created", Type: "datetime2", Scale: 7, Default: "(getdate())", Nullable: true, Position: 3},
		{Name: "Photo", Type: "varbinary", MaxLength: -1, Nullable: true, Position: 4},
		{Name: "Shape", Type: "geography", Nullable: true, Position: 5},
		{Name: "Code", Type: "char", MaxLength: 4, Nullable: true, Position: 6},
	}, PrimaryKey: &MSKey{Name: "PK_Customer", Columns: []string{"CustomerID"}},
		ForeignKeys: []MSForeignKey{{Name: "FK_Self", Columns: []string{"CustomerID"}, RefSchema: "Sales", RefTable: "Customer", RefColumns: []string{"CustomerID"}, OnDelete: "CASCADE"}},
		Indexes:     []MSIndex{{Name: "IX_Code", Type: "NONCLUSTERED", Columns: []string{"Code"}}}}}}
	src := msSourceTree(cat)
	plain := ddlOf(convertSQLServer(src, nil))
	for _, want := range []string{`"customerid" uuid DEFAULT gen_random_uuid() NOT NULL`, `"active" boolean`, `"created" timestamp(6)`,
		`CURRENT_TIMESTAMP`, `"photo" bytea`, `"shape" text`, `ON DELETE CASCADE`, `CREATE INDEX "ix_code"`} {
		if !strings.Contains(plain, want) {
			t.Errorf("the conversion lacks %q:\n%s", want, plain)
		}
	}
	rules := []*dmspb.MappingRule{
		{RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_SCHEMA, RuleOrder: 1, State: dmspb.MappingRule_ENABLED,
			Filter:  &dmspb.MappingRuleFilter{Entities: []string{"Sales"}},
			Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: "crm"}}},
		{RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, RuleOrder: 2,
			Filter:  &dmspb.MappingRuleFilter{EntityNamePrefix: "cust"},
			Details: &dmspb.MappingRule_MultiEntityRename{MultiEntityRename: &dmspb.MultiEntityRename{NewNamePattern: "t_{name}"}}},
		{RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_COLUMN, RuleOrder: 3,
			Filter:  &dmspb.MappingRuleFilter{ParentEntity: "Sales.Customer", Entities: []string{"Sales.Customer.Code"}},
			Details: &dmspb.MappingRule_SingleColumnChange{SingleColumnChange: &dmspb.SingleColumnChange{DataType: "varchar", Length: 8, Nullable: true}}},
		{RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, RuleOrder: 4,
			Filter:  &dmspb.MappingRuleFilter{Entities: []string{"Sales.Customer"}},
			Details: &dmspb.MappingRule_FilterTableColumns{FilterTableColumns: &dmspb.FilterTableColumns{ExcludeColumns: []string{"Photo"}}}},
		{RuleScope: dmspb.DatabaseEntityType_DATABASE_ENTITY_TYPE_TABLE, RuleOrder: 5, State: dmspb.MappingRule_DISABLED,
			Filter:  &dmspb.MappingRuleFilter{Entities: []string{"Sales.Customer"}},
			Details: &dmspb.MappingRule_SingleEntityRename{SingleEntityRename: &dmspb.SingleEntityRename{NewName: "never"}}},
	}
	ruled := ddlOf(convertSQLServer(src, rules))
	for _, want := range []string{`CREATE SCHEMA IF NOT EXISTS "crm"`, `CREATE TABLE "crm"."t_customer"`, `"code" varchar(8)`} {
		if !strings.Contains(ruled, want) {
			t.Errorf("the rules' conversion lacks %q:\n%s", want, ruled)
		}
	}
	if strings.Contains(ruled, "photo") || strings.Contains(ruled, "never") {
		t.Errorf("an excluded column or a disabled rule:\n%s", ruled)
	}
}

// TestCloudSQLDataCacheAndHyperdisk: dataCacheConfig is MySQL Enterprise
// Plus's; Hyperdisk Balanced's IOPS and throughput are kept (round 7).
func TestCloudSQLDataCacheAndHyperdisk(t *testing.T) {
	s := testServer(t, "", newFake())
	h := NewRESTHandler(s)
	_, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId=my",
		`{"mysql":{"host":"mysrc","port":3306,"username":"migrator","password":"pw"}}`)
	waitJSONOp(t, s, m)
	body := func(version, edition string) string {
		return `{"cloudsql":{"settings":{"sourceId":"` + parent + `/connectionProfiles/my","tier":"db-perf-optimized-N-2","rootPassword":"r",` +
			`"databaseVersionName":"` + version + `","edition":"` + edition + `","dataCacheConfig":{"dataCacheEnabled":true},` +
			`"dataDiskType":"HYPERDISK_BALANCED","dataDiskProvisionedIops":"3000","dataDiskProvisionedThroughput":"140"}}}`
	}
	if c, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId=pg", body("POSTGRES_16", "ENTERPRISE_PLUS")); c != 400 {
		t.Fatalf("a PostgreSQL data cache: %d %v", c, m)
	}
	if c, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId=ent", body("MYSQL_8_4", "ENTERPRISE")); c != 400 {
		t.Fatalf("an Enterprise data cache: %d %v", c, m)
	}
	c, m := restCall(t, h, http.MethodPost, "/v1/"+parent+"/connectionProfiles?connectionProfileId=ok", body("MYSQL_8_4", "ENTERPRISE_PLUS"))
	if c != 200 {
		t.Fatalf("a MySQL Enterprise Plus data cache: %d %v", c, m)
	}
	waitJSONOp(t, s, m)
	_, got := restCall(t, h, http.MethodGet, "/v1/"+parent+"/connectionProfiles/ok", "")
	cs, _ := got["cloudsql"].(map[string]any)
	st, _ := cs["settings"].(map[string]any)
	if dc, _ := st["dataCacheConfig"].(map[string]any); dc["dataCacheEnabled"] != true || st["dataDiskType"] != "HYPERDISK_BALANCED" ||
		st["dataDiskProvisionedIops"] != "3000" || st["dataDiskProvisionedThroughput"] != "140" {
		t.Fatalf("the settings: %v", st)
	}
}
