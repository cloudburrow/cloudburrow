package run

import (
	"regexp"
	"strings"
)

// Trigger subscriptions of releases before #3413.
//
// An Eventarc trigger's and a Cloud Build Pub/Sub trigger's push
// subscription is made by the instance, and until #3413 carried no OIDC
// token. Triggers are not kept when an instance stops, and neither is
// Pub/Sub, so such a subscription reaches this release one way: from an
// archive an earlier one saved (`cloudburrow state save`), loaded beside
// a trigger of the same name. Loading it gives it the token a new
// trigger's has (cmd/cloudburrow's pubsubSnapshotter.Import), or its
// pushes, which the earlier release took, would be refused.

var (
	instanceTriggerPath   = regexp.MustCompile(`^projects/([^/]+)/locations/([^/]+)/triggers/([^/]+)$`)
	eventarcSubscriptionN = regexp.MustCompile(`^[0-9]{3}$`)
)

// IsTriggerSubscription reports whether a push subscription, by its name,
// its goog-managed-by label and its endpoint's path, is one the instance
// made for a trigger: all three must be what makeTransport or
// subscribeTrigger gives one, so a user's own subscription, whatever label
// it has, is never taken for one.
func IsTriggerSubscription(name, managedBy, path string) bool {
	switch managedBy {
	case "eventarc":
		trigger, ok := strings.CutPrefix(path, eventarcPushPrefix)
		m := instanceTriggerPath.FindStringSubmatch(trigger)
		if !ok || m == nil {
			return false
		}
		n, ok := strings.CutPrefix(name, "projects/"+m[1]+"/subscriptions/eventarc-"+m[2]+"-"+m[3]+"-sub-")
		return ok && eventarcSubscriptionN.MatchString(n)
	case "cloudbuild":
		trigger, ok := strings.CutPrefix(path, cloudBuildPushPrefix)
		m := instanceTriggerPath.FindStringSubmatch(trigger)
		return ok && m != nil && name == "projects/"+m[1]+"/subscriptions/gcb-"+m[3]
	}
	return false
}
