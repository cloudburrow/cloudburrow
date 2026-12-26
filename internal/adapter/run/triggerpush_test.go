package run

import "testing"

// Only a subscription whose name, label and endpoint are all a trigger's
// is taken for one the instance made (#3413).
func TestIsTriggerSubscription(t *testing.T) {
	t.Parallel()
	const (
		ea     = eventarcPushPrefix + "projects/p/locations/us-central1/triggers/on-order"
		eaSub  = "projects/p/subscriptions/eventarc-us-central1-on-order-sub-042"
		gcb    = cloudBuildPushPrefix + "projects/p/locations/global/triggers/9c1f"
		gcbSub = "projects/p/subscriptions/gcb-9c1f"
	)
	for _, tc := range []struct {
		name, sub, label, path string
		want                   bool
	}{
		{"Eventarc's", eaSub, "eventarc", ea, true},
		{"Cloud Build's", gcbSub, "cloudbuild", gcb, true},
		{"no label", eaSub, "", ea, false},
		{"another label", gcbSub, "eventarc", gcb, false},
		{"a user's name", "projects/p/subscriptions/mine", "eventarc", ea, false},
		{"another trigger's", "projects/p/subscriptions/eventarc-us-central1-other-sub-042", "eventarc", ea, false},
		{"another project's", "projects/q/subscriptions/gcb-9c1f", "cloudbuild", gcb, false},
		{"a user's endpoint", eaSub, "eventarc", "/push", false},
		{"below a trigger's endpoint", eaSub, "eventarc", ea + "/x", false},
	} {
		if got := IsTriggerSubscription(tc.sub, tc.label, tc.path); got != tc.want {
			t.Errorf("%s: %v; want %v", tc.name, got, tc.want)
		}
	}
}
