package config

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// The range an instance's own port choices come from (#2376): --port-range,
// else the port base's block of 100, else none (the OS's choice).
func TestListenerRange(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		env  map[string]string
		want portrange.Range
		ok   bool
	}{
		{"none", nil, nil, portrange.Range{}, false},
		{"the base's block", []string{"--port-base", "21000"}, nil, portrange.Range{Lo: 21000, Hi: 21099}, true},
		{"explicit", []string{"--port-base", "21000", "--port-range", "21000-21999"}, nil, portrange.Range{Lo: 21000, Hi: 21999}, true},
		{"by environment", []string{"--port-base", "21000"}, map[string]string{EnvPrefix + "PORT_RANGE": "20900-21199"}, portrange.Range{Lo: 20900, Hi: 21199}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Load(Options{Args: tt.args, Getenv: envMap(tt.env), WorkDir: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			got, ok := cfg.ListenerRange()
			if got != tt.want || ok != tt.ok {
				t.Errorf("ListenerRange = %v, %v; want %v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}

// Every fixed port must lie in an explicit range, so an instance confined
// to it is confined whole; a malformed range is named.
func TestPortRangeValidation(t *testing.T) {
	_, err := Load(Options{Args: []string{"--port-range", "21000-21099"}, Getenv: envMap(nil), WorkDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "outside portRange 21000-21099") {
		t.Errorf("the default layout with --port-range 21000-21099: %v; want each port named outside it", err)
	}
	_, err = Load(Options{Args: []string{"--port-base", "21000", "--port-range", "21000-21099", "--port-console", "21200"}, Getenv: envMap(nil), WorkDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "endpoints.console") {
		t.Errorf("--port-console outside the range: %v; want endpoints.console named", err)
	}
	_, err = Load(Options{Args: []string{"--port-range", "21099-21000"}, Getenv: envMap(nil), WorkDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "portRange") {
		t.Errorf("a reversed range: %v; want portRange named", err)
	}
	if _, err := Load(Options{Args: []string{"--port-base", "21000", "--port-range", "21000-21099", "--port-control", "0"}, Getenv: envMap(nil), WorkDir: t.TempDir()}); err != nil {
		t.Errorf("the base's layout in its block: %v", err)
	}
}
