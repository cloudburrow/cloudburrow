package main

import "testing"

// TestServicePodFromList (#3413): only a live pod the instance deployed as
// a service (its namespace, ownership and app labels, a ReplicaSet's) is a
// service pod; the console's terminal, a user's pod elsewhere, and an
// address two pods share are not.
func TestServicePodFromList(t *testing.T) {
	pod := func(ns, labels, owner, phase string) string {
		return `{"metadata":{"namespace":"` + ns + `","labels":{` + labels + `},"ownerReferences":[` + owner + `]},` +
			`"spec":{"containers":[{"env":[]}]},"status":{"phase":"` + phase + `"}}`
	}
	const rs = `{"kind":"ReplicaSet"}`
	const front = `"app":"pubsub","cloudburrow.dev/owned":"true"`
	list := func(items ...string) string {
		out := `{"items":[`
		for i, it := range items {
			if i > 0 {
				out += ","
			}
			out += it
		}
		return out + "]}"
	}
	for _, tc := range []struct {
		name string
		list string
		want bool
	}{
		{"a front", list(pod("cloudburrow", front, rs, "Running")), true},
		{"a finished pod beside a front", list(pod("cloudburrow", front, rs, "Running"), pod("default", `"app":"x"`, rs, "Succeeded")), true},
		{"the terminal", list(pod("cloudburrow", `"cloudburrow.dev/owned":"true","cloudburrow.dev/service":"terminal"`, "", "Running")), false},
		{"another namespace", list(pod("default", front, rs, "Running")), false},
		{"not owned", list(pod("cloudburrow", `"app":"pubsub"`, rs, "Running")), false},
		{"a bare pod", list(pod("cloudburrow", front, "", "Running")), false},
		{"two pods", list(pod("cloudburrow", front, rs, "Running"), pod("cloudburrow", front, rs, "Pending")), false},
		{"none", list(), false},
	} {
		if got := servicePodFromList(tc.list); got != tc.want {
			t.Errorf("%s: servicePodFromList = %v, want %v", tc.name, got, tc.want)
		}
	}
}
