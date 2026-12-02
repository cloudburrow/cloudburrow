package main

import (
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// Query insights' Edit carries the index advisor's settings as its flags
// (#2317 round 3): defaults leave the flags unset, a change sets them.
func TestConsoleAlloyDBIndexAdvisorSettings2317(t *testing.T) {
	in := &alloydbpb.Instance{Name: "projects/p/locations/l/clusters/c/instances/primary",
		DatabaseFlags: map[string]string{"work_mem": "8192", "google_db_advisor.auto_advisor_schedule": "'EVERY 2 DAYS'"}}
	a := alloyDBEditInsightsAction(&alloydbpb.Cluster{DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_16}, in)
	got := map[string]string{}
	for _, f := range a.Fields {
		got[f.Name] = f.Default
	}
	if got["indexAdvisor"] != "true" || got["advisorRecommendations"] != "true" || got["advisorRefreshHours"] != "48" {
		t.Errorf("index advisor defaults = %v", got)
	}
	flags, changed, err := alloyDBAdvisorFlags(nil, map[string]string{"indexAdvisor": "true", "advisorRecommendations": "true", "advisorRefreshHours": "24"})
	if err != nil || changed || len(flags) != 0 {
		t.Errorf("defaults = %v, %v, %v; want no flags and no change", flags, changed, err)
	}
	flags, changed, err = alloyDBAdvisorFlags(map[string]string{"work_mem": "8192"},
		map[string]string{"indexAdvisor": "true", "advisorRecommendations": "true", "advisorRefreshHours": "12"})
	if err != nil || !changed || flags["google_db_advisor.auto_advisor_schedule"] != "EVERY 12 HOURS" || flags["work_mem"] != "8192" {
		t.Errorf("12 hours = %v, %v, %v", flags, changed, err)
	}
	flags, changed, err = alloyDBAdvisorFlags(map[string]string{"google_db_advisor.auto_advisor_schedule": "EVERY 12 HOURS"},
		map[string]string{"indexAdvisor": "true", "advisorRecommendations": "false"})
	if err != nil || !changed || flags["google_db_advisor.enable_auto_advisor"] != "off" {
		t.Errorf("recommendations off = %v, %v, %v", flags, changed, err)
	}
	flags, _, err = alloyDBAdvisorFlags(nil, map[string]string{"indexAdvisor": "false"})
	if err != nil || flags["google_db_advisor.enabled"] != "off" {
		t.Errorf("advisor off = %v, %v", flags, err)
	}
	if _, _, err := alloyDBAdvisorFlags(nil, map[string]string{"indexAdvisor": "true", "advisorRecommendations": "true", "advisorRefreshHours": "0"}); err == nil {
		t.Error("a refresh frequency of 0 hours was taken")
	}
}
