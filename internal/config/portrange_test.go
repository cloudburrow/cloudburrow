package config

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/portrange"
)

// The range an instance's own port choices come from (#2376): --port-range,
// else base to base+999, else none (the OS's choice).
func TestListenerRange(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		env  map[string]string
		want portrange.Range
		ok   bool
	}{
		{"none", nil, nil, portrange.Range{}, false},
		{"from the base", []string{"--port-base", "21000"}, nil, portrange.Range{Lo: 21000, Hi: 21999}, true},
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

// A range derived from --port-base leaves out where instances 100, 200,
// ... 900 ports above put their fixed ports, so instances side by side at
// the documented spacing never take each other's; an explicit range is
// its owner's, and leaves out nothing of the kind.
func TestLayoutPortsAbove(t *testing.T) {
	cfg, err := Load(Options{Args: []string{"--port-base", "21000"}, Getenv: envMap(nil), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	above := map[int]bool{}
	for _, p := range cfg.LayoutPortsAbove() {
		above[p] = true
	}
	r, _ := cfg.ListenerRange()
	next, err := Load(Options{Args: []string{"--port-base", "21100"}, Getenv: envMap(nil), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, np := range next.Endpoints.Named() {
		if np.Port > 0 && r.Contains(np.Port) && !above[np.Port] {
			t.Errorf("the instance at 21100's %s port %d is not left out", np.Name, np.Port)
		}
	}
	for p := range above {
		if p < 21100 || p > 21999 {
			t.Errorf("port %d is outside the blocks above the base's own", p)
		}
	}
	// 55 fixed ports in each block leave 45; ten blocks, 450.
	if spare := r.Size() - len(above) - len(fixedOf(cfg)); spare < 400 {
		t.Errorf("%d spare ports in %s; want at least 400", spare, r)
	}
	ex, err := Load(Options{Args: []string{"--port-base", "21000", "--port-range", "21000-21999"}, Getenv: envMap(nil), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if got := ex.LayoutPortsAbove(); got != nil {
		t.Errorf("with an explicit range: %v; want none", got)
	}
}

func fixedOf(c Config) []int {
	var out []int
	for _, np := range c.Endpoints.Named() {
		if np.Port > 0 {
			out = append(out, np.Port)
		}
	}
	return out
}

// --alloydb-connector (CLOUDBURROW_ALLOYDB_CONNECTOR, alloydbConnector)
// is checked as --cloudsql-connector is (#2376).
func TestAlloyDBConnector(t *testing.T) {
	cfg, err := Load(Options{Args: []string{"--alloydb-connector", "127.0.0.2:5433"}, Getenv: envMap(nil), WorkDir: t.TempDir()})
	if err != nil || cfg.AlloyDBConnector != "127.0.0.2:5433" {
		t.Fatalf("the flag: %q, %v", cfg.AlloyDBConnector, err)
	}
	cfg, err = Load(Options{Getenv: envMap(map[string]string{EnvPrefix + "ALLOYDB_CONNECTOR": "127.0.0.1:21433"}), WorkDir: t.TempDir()})
	if err != nil || cfg.AlloyDBConnector != "127.0.0.1:21433" {
		t.Fatalf("the variable: %q, %v", cfg.AlloyDBConnector, err)
	}
	for _, bad := range []string{"localhost:5433", "127.0.0.1", "127.0.0.1:0", "10.1.2.3:5433"} {
		if _, err := Load(Options{Args: []string{"--alloydb-connector", bad}, Getenv: envMap(nil), WorkDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "alloydbConnector") {
			t.Errorf("--alloydb-connector %s: %v; want alloydbConnector named", bad, err)
		}
	}
}
