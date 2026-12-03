package config

import (
	"strings"
	"testing"
)

// The AlloyDB connector listener (#2386) defaults to the bind address at
// 5433, the connectors' own port, as every fixed default sits at its
// default with the default layout; --port-base moves it to the base+85,
// a slot no default endpoint takes; and the flag, the variable and the
// file key each set it with the usual precedence, above the base.
func TestAlloyDBConnectorAddress(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := writeFile(t, dir, "cb.json", `{"alloydbConnector":"127.0.0.3:5433"}`)
	for _, c := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"default", nil, nil, "127.0.0.1:5433"},
		{"the default base", []string{"--port-base", "9000"}, nil, "127.0.0.1:5433"},
		{"port base", []string{"--port-base", "23100"}, nil, "127.0.0.1:23185"},
		{"bind address", []string{"--bind-address", "127.0.0.2", "--port-base", "23100"}, nil, "127.0.0.2:23185"},
		{"file", []string{"--config", file, "--port-base", "23100"}, nil, "127.0.0.3:5433"},
		{"env", []string{"--config", file}, map[string]string{"CLOUDBURROW_ALLOYDB_CONNECTOR": "127.0.0.2:5433"}, "127.0.0.2:5433"},
		{"flag", []string{"--config", file, "--alloydb-connector", "127.0.0.1:23433"},
			map[string]string{"CLOUDBURROW_ALLOYDB_CONNECTOR": "127.0.0.2:5433"}, "127.0.0.1:23433"},
	} {
		cfg, err := Load(Options{Args: c.args, Getenv: envMap(c.env), WorkDir: dir})
		if err != nil {
			t.Fatalf("%s: Load: %v", c.name, err)
		}
		if got := cfg.AlloyDBConnectorAddr(); got != c.want {
			t.Errorf("%s: AlloyDBConnectorAddr = %s, want %s", c.name, got, c.want)
		}
	}
}

// TestAlloyDBConnectorOffsetIsFree: base+85 is no default endpoint's
// place in the layout, and within the block MaxPortBase keeps below 65536.
func TestAlloyDBConnectorOffsetIsFree(t *testing.T) {
	t.Parallel()
	d := Default().Endpoints
	top := 0
	for _, f := range d.fields() {
		if *f.port-DefaultPortBase == AlloyDBConnectorPortOffset {
			t.Errorf("%s's default %d is the AlloyDB connectors' place", f.name, *f.port)
		}
		top = max(top, *f.port-DefaultPortBase)
	}
	if AlloyDBConnectorPortOffset > top {
		t.Errorf("offset %d is above the layout's top %d: MaxPortBase would not keep it below 65536", AlloyDBConnectorPortOffset, top)
	}
}

func TestAlloyDBConnectorValidation(t *testing.T) {
	t.Parallel()
	for addr, want := range map[string]string{
		"127.0.0.2:5433": "",
		"[::1]:23433":    "",
		"127.0.0.1":      "must be host:port",
		"127.0.0.1:0":    "must be host:port",
		"localhost:5433": "IP address literal",
		"10.1.2.3:5433":  "non-loopback",
	} {
		cfg := Default()
		cfg.AlloyDBConnector = addr
		err := cfg.Validate()
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", addr, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: %v, want %q", addr, err, want)
		}
	}
}
