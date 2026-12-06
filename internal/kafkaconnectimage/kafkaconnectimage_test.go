package kafkaconnectimage

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// Every plugin is pinned by digest, and dependencies.json pins the same.
func TestPluginsPinned(t *testing.T) {
	b, err := os.ReadFile("../../dependencies.json")
	if err != nil {
		t.Fatal(err)
	}
	var deps struct {
		Components map[string]map[string]json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(b, &deps); err != nil {
		t.Fatal(err)
	}
	var entry struct {
		Plugins map[string]struct {
			URL, SHA256, License string
		} `json:"plugins"`
		SocketFactory struct {
			License string            `json:"license"`
			Jars    map[string]string `json:"jars"`
		} `json:"cloudSqlSocketFactory"`
	}
	raw := deps.Components["emulatorBackends"]["managedKafkaConnectPlugins"]
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatalf("dependencies.json components.emulatorBackends.managedKafkaConnectPlugins: %v", err)
	}
	for _, p := range Plugins {
		if len(p.SHA256) != 64 || p.License != "Apache-2.0" {
			t.Errorf("%s: %+v", p.Name, p)
		}
		d, ok := entry.Plugins[p.Name]
		if !ok || d.URL != p.URL || d.SHA256 != p.SHA256 || d.License != p.License {
			t.Errorf("%s: dependencies.json has %+v", p.Name, d)
		}
	}
	if len(entry.SocketFactory.Jars) != len(SocketFactoryJars) {
		t.Errorf("dependencies.json pins %d socket factory jars, the image %d", len(entry.SocketFactory.Jars), len(SocketFactoryJars))
	}
	for _, j := range SocketFactoryJars {
		if len(j.SHA256) != 64 || entry.SocketFactory.Jars[j.Path] != j.SHA256 {
			t.Errorf("%s: dependencies.json pins %q", j.Path, entry.SocketFactory.Jars[j.Path])
		}
	}
	df := Dockerfile()
	if len(Downloads()) != len(Plugins)+len(SocketFactoryJars) || strings.Count(df, "  ") < len(Downloads()) || strings.Count(df, components.ManagedKafkaImage) != 2 {
		t.Errorf("Dockerfile:\n%s", df)
	}
	if !strings.HasPrefix(Tag(), Repository+":") {
		t.Error(Tag())
	}
}
