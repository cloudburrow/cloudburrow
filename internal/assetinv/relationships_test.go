package assetinv

import "testing"

// Google's relationship types page lists 96 types, ten of them without
// the "Not available in the analysis and search APIs" note (#2361).
func TestRelationshipCatalog(t *testing.T) {
	if len(Relationships) != 96 {
		t.Errorf("%d relationship types, want 96", len(Relationships))
	}
	n := 0
	for name, r := range Relationships {
		if r.Name != name || r.Source == "" || r.Target == "" {
			t.Errorf("%s = %+v", name, r)
		}
		if r.Search {
			n++
		}
	}
	if n != 10 {
		t.Errorf("%d search relationship types, want 10", n)
	}
}

func TestRelateByName(t *testing.T) {
	const inst = "//bigtableadmin.googleapis.com/projects/p/instances/i"
	rs := []Resource{
		{Name: inst, AssetType: "bigtableadmin.googleapis.com/Instance"},
		{Name: inst + "/clusters/c", AssetType: "bigtableadmin.googleapis.com/Cluster"},
		{Name: inst + "/tables/t", AssetType: "bigtableadmin.googleapis.com/Table"},
		{Name: inst + "/appProfiles/a", AssetType: "bigtableadmin.googleapis.com/AppProfile"},
		{Name: inst + "/clusters/c/backups/b", AssetType: "bigtableadmin.googleapis.com/Backup"},
	}
	RelateByName(rs)
	RelateByName(rs) // idempotent
	for _, c := range []struct {
		i    int
		rel  string
		want string
	}{
		{0, "BIGTABLE_INSTANCE_TO_CLUSTER", inst + "/clusters/c"},
		{0, "BIGTABLE_INSTANCE_TO_TABLE", inst + "/tables/t"},
		{0, "BIGTABLE_INSTANCE_TO_APP_PROFILE", inst + "/appProfiles/a"},
		{1, "BIGTABLE_CLUSTER_TO_INSTANCE", inst},
		{2, "BIGTABLE_TABLE_TO_INSTANCE", inst},
		{3, "BIGTABLE_APP_PROFILE_TO_INSTANCE", inst},
	} {
		if x := rs[c.i].Related[c.rel]; len(x) != 1 || x[0].Name != c.want {
			t.Errorf("%s %s = %+v, want %s", rs[c.i].Name, c.rel, x, c.want)
		}
	}
	if len(rs[4].Related) != 0 {
		t.Errorf("a backup has relationships %+v", rs[4].Related)
	}
}

func TestCheckRelationshipTypes(t *testing.T) {
	topic, _ := ParseTypes([]string{"pubsub.googleapis.com/Topic"}, nil)
	for _, c := range []struct {
		rels, types []string
		want        *TypeFilter
		ok          bool
	}{
		{nil, []string{"pubsub.googleapis.com/Topic"}, topic, true},
		{nil, []string{"iam.googleapis.com/ServiceAccount"}, nil, false},
		{nil, []string{".*Instance"}, nil, true},
		{[]string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}, []string{"pubsub.googleapis.com/Topic"}, topic, true},
		{[]string{"PUBSUB_SUBSCRIPTION_TO_TOPIC"}, []string{"pubsub.googleapis.com/Topic"}, topic, false},
		{[]string{"NOPE"}, nil, nil, false},
	} {
		_, err := CheckRelationshipTypes(c.rels, c.types, c.want)
		if (err == nil) != c.ok {
			t.Errorf("%v %v: err = %v, want ok %v", c.rels, c.types, err, c.ok)
		}
	}
}
