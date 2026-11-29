package main

import (
	"encoding/json"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestConsoleAlloyDBAutoscaling2278: a read pool's Edit has Google's
// Autoscaling settings, filled from its configuration, and what the form
// sends back is that configuration; off is none; a maximum below the node
// count is refused before anything changes.
func TestConsoleAlloyDBAutoscaling2278(t *testing.T) {
	cfg := &alloydb.AutoScalingConfig{Policy: alloydb.NewAutoScalingPolicy(true, 5, 0.6, 40, 120),
		Schedules: []alloydb.AutoScalingSchedule{alloydb.NewAutoScalingSchedule("weekday", "0 9 * * 1-5", 28800, 3, "America/New_York")}}
	fields := alloyDBAutoscalingFields(cfg)
	values := map[string]string{}
	for _, f := range fields {
		values[f.Name] = f.Default
	}
	if values["autoscale"] != "true" || values["maxNodes"] != "5" || values["cpuTarget"] != "60" || values["connTarget"] != "40" ||
		values["coolDown"] != "120" || values["schedules"] != "weekday|0 9 * * 1-5|28800|3|America/New_York" {
		t.Fatalf("the Edit's Autoscaling = %v", values)
	}
	got := alloyDBConsoleAutoscalingConfig(values)
	a, _ := json.Marshal(cfg)
	b, _ := json.Marshal(got)
	if string(a) != string(b) {
		t.Errorf("sent back:\n%s\nwant\n%s", b, a)
	}
	if err := alloyDBConsoleAutoscalingCheck(values, 2); err != nil {
		t.Errorf("a pool of 2: %v", err)
	}
	if err := alloyDBConsoleAutoscalingCheck(values, 6); err == nil {
		t.Error("a maximum of 5 for a pool of 6 was accepted")
	}
	values["autoscale"] = "false"
	if c := alloyDBConsoleAutoscalingConfig(values); c != nil {
		t.Errorf("off = %+v", c)
	}
	if f := alloyDBAutoscalingFields(nil); f[0].Default != "false" || f[4].Default != "300" {
		t.Errorf("no configuration's fields = %+v", f)
	}
}
