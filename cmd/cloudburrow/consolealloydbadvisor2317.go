package main

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// Query insights' Edit carries the index advisor's settings (#2317 round
// 3; use-index-advisor-with-query-insights, read 2026-12-01): Enable index
// advisor, Enable recommendations ("enabled by default") and the
// recommendations' refresh frequency ("every 24 hours" by default). The
// API has no field for them: they are the database flags
// google_db_advisor.enabled, google_db_advisor.enable_auto_advisor and
// google_db_advisor.auto_advisor_schedule (reference/index-advisor-flags).
// UNVERIFIED (re-read 2026-12-01): the console's labels past those the page names, and the
// frequency given in hours.

const (
	advisorEnabledFlag  = "google_db_advisor.enabled"
	advisorAutoFlag     = "google_db_advisor.enable_auto_advisor"
	advisorScheduleFlag = "google_db_advisor.auto_advisor_schedule"
)

var advisorScheduleRE = regexp.MustCompile(`(?i)^'?\s*EVERY\s+([0-9]+)\s+(HOURS?|DAYS?)\s*'?$`)

// alloyDBAdvisorHours is a schedule flag's frequency in hours, 24 when
// it is unset or not one.
func alloyDBAdvisorHours(v string) int {
	m := advisorScheduleRE.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return 24
	}
	n, _ := strconv.Atoi(m[1])
	if strings.HasPrefix(strings.ToUpper(m[2]), "DAY") {
		n *= 24
	}
	if n <= 0 {
		return 24
	}
	return n
}

func flagOn(flags map[string]string, name string) bool {
	v, ok := flags[name]
	return !ok || strings.EqualFold(strings.TrimSpace(v), "on")
}

// withIndexAdvisor adds the index advisor's fields to Query insights' Edit.
func withIndexAdvisor(in *alloydbpb.Instance, a console.Action) console.Action {
	flags := in.GetDatabaseFlags()
	a.Fields = append(a.Fields,
		console.Field{Name: "indexAdvisor", Label: "Enable index advisor", Type: "checkbox", Default: strconv.FormatBool(flagOn(flags, advisorEnabledFlag)),
			Help: "Recommends B-tree and ScaNN vector indexes for the instance's queries (google_db_advisor.enabled). Changing it restarts the instance."},
		console.Field{Name: "advisorRecommendations", Label: "Enable recommendations", Type: "checkbox", ShowWhen: "indexAdvisor",
			Default: strconv.FormatBool(flagOn(flags, advisorAutoFlag)),
			Help:    "Runs the index advisor's analysis on a schedule (google_db_advisor.enable_auto_advisor). Enabled by default."},
		console.Field{Name: "advisorRefreshHours", Label: "Refresh frequency (hours)", Type: "number", ShowWhen: "indexAdvisor&advisorRecommendations",
			Default: strconv.Itoa(alloyDBAdvisorHours(flags[advisorScheduleFlag])), Pattern: `^[1-9][0-9]{0,4}$`,
			Help: "How often the recommendations are refreshed: every 24 hours by default (google_db_advisor.auto_advisor_schedule)."},
	)
	return a
}

// alloyDBAdvisorFlags is flags with the Edit's index advisor settings, and
// whether they changed. A setting at its default leaves its flag unset.
func alloyDBAdvisorFlags(flags map[string]string, values map[string]string) (map[string]string, bool, error) {
	next := maps.Clone(flags)
	if next == nil {
		next = map[string]string{}
	}
	set := func(name string, v, def string) {
		if v == def {
			delete(next, name)
		} else {
			next[name] = v
		}
	}
	onOff := func(b bool) string {
		if b {
			return "on"
		}
		return "off"
	}
	enabled := on(values["indexAdvisor"])
	set(advisorEnabledFlag, onOff(enabled), "on")
	if enabled {
		auto := on(values["advisorRecommendations"])
		set(advisorAutoFlag, onOff(auto), "on")
		if auto {
			h, err := strconv.Atoi(strings.TrimSpace(values["advisorRefreshHours"]))
			if err != nil || h < 1 || h > 99999 {
				return nil, false, fmt.Errorf("the refresh frequency is 1 to 99999 hours")
			}
			set(advisorScheduleFlag, fmt.Sprintf("EVERY %d HOURS", h), "EVERY 24 HOURS")
		}
	}
	return next, !maps.Equal(flags, next) && !(len(flags) == 0 && len(next) == 0), nil
}

// alloyDBUpdateAdvisorFlags applies the Edit's index advisor settings to
// the instance's database flags, when they change them.
func alloyDBUpdateAdvisorFlags(ctx context.Context, s *alloydb.Server, name string, values map[string]string) error {
	if _, ok := values["indexAdvisor"]; !ok {
		return nil
	}
	in, err := s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if err != nil {
		return err
	}
	flags, changed, err := alloyDBAdvisorFlags(in.GetDatabaseFlags(), values)
	if err != nil || !changed {
		return err
	}
	op, err := s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name, DatabaseFlags: flags},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}}})
	if err != nil {
		return err
	}
	return alloyDBWait(ctx, s, op, 5*time.Second)
}
