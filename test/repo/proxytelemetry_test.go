package repo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Google's Auth Proxies and its non-Go connectors export built-in telemetry
// to monitoring.googleapis.com by default from some release on, as the Go
// connectors do (TestSQLConnectorsOptOutOfTelemetry). Each opt-out below is
// the one its pinned release documents:
//
//   - the AlloyDB Auth Proxy: --disable-built-in-telemetry (v1.18.0's
//     cmd/root.go). Its v1.18.0 release binary still dials Cloud Monitoring
//     with the flag, through alloydbconn v1.20.0, so the harness builds a
//     pinned commit of its main branch, which requires alloydbconn v1.21.0
//     (test/compat/testdata/alloydbconnectors/Dockerfile, #2855).
//   - the Cloud SQL Auth Proxy: --enable-builtin-metrics=false, from v2.27.0
//     (its changelog: "add built-in client metrics flags and upgrade
//     cloudsqlconn to v1.26.0"). v2.19.0, the pin, has neither the metrics
//     nor the flag, and refuses an unknown flag.
//   - google-cloud-alloydb-connector (Python): enable_builtin_telemetry=False,
//     from 1.16.0 ("enable built-in telemetry by default"); 1.15.0, the pin,
//     has no such argument.
//   - alloydb-jdbc-connector (Java): the alloydbEnableBuiltinTelemetry
//     connection property, and ConnectorConfig.Builder's
//     withEnableBuiltinTelemetry(false) for a named connector, from 1.5.0
//     ("enable built-in metrics by default"); 1.4.1, the pin, keeps them off.
//
// The Cloud SQL Python connector (1.24.1), the Java socket factories
// (1.31.1) and the Node.js connector (1.13.1) have no built-in telemetry at
// those releases (their source trees have no metric exporter).
const (
	alloyDBProxyOptOut    = "--disable-built-in-telemetry"
	cloudSQLProxyOptOut   = "--enable-builtin-metrics=false"
	alloyDBPythonOptOut   = "enable_builtin_telemetry=False"
	alloyDBJavaOptOutProp = `"alloydbEnableBuiltinTelemetry", "false"`
	alloyDBJavaOptOutCfg  = "withEnableBuiltinTelemetry(false)"
)

var (
	// The first release of each that exports built-in telemetry by default.
	cloudSQLProxyMetricsFrom  = []int{2, 27, 0}
	alloyDBPythonMetricsFrom  = []int{1, 16, 0}
	alloyDBJavaMetricsFrom    = []int{1, 5, 0}
	alloyDBProxyInvocation    = regexp.MustCompile(`(?:^|[\s/"'(;&|])alloydb-auth-proxy[ \t]+(?:"?\$|projects/|--?[a-z])`)
	cloudSQLProxyInvocation   = regexp.MustCompile(`(?:^|[\s/"'(;&|])cloud-sql-proxy[ \t]+(?:"?\$|--?[a-z]|[a-z0-9-]+:[a-z0-9-]+:)`)
	cloudSQLProxyPins         = regexp.MustCompile(`cloud-sql-proxy[:/]v?(\d+\.\d+\.\d+)\b|CLOUD_SQL_PROXY_VERSION\s*:?=\s*v(\d+\.\d+\.\d+)`)
	alloyDBPythonPins         = regexp.MustCompile(`(?m)^google-cloud-alloydb-connector(?:\[[^\]]*\])?==(\d+\.\d+\.\d+)`)
	alloyDBJavaPins           = regexp.MustCompile(`<artifactId>alloydb-jdbc-connector</artifactId>\s*<version>(\d+\.\d+\.\d+)</version>`)
	pythonAlloyDBConnectorUse = regexp.MustCompile(`\b(?:Async)?Connector\(`)
)

// TestAuthProxiesAndConnectorsOptOutOfTelemetry: every AlloyDB and Cloud SQL
// Auth Proxy the repository starts (product sidecars, the compat harness,
// its tools containers, scripts and docs examples), and every Python and
// Java AlloyDB connector the harness runs, is given its built-in telemetry
// opt-out where its pinned release has one; and a bump to a release that
// turns telemetry on fails here until the opt-out is added.
func TestAuthProxiesAndConnectorsOptOutOfTelemetry(t *testing.T) {
	root := repoRoot(t)
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	srcs := map[string]string{}
	for _, f := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		rel := filepath.ToSlash(f)
		if rel == "" || strings.HasPrefix(rel, "third_party/") || rel == "CHANGELOG.md" ||
			rel == "test/repo/proxytelemetry_test.go" || !proxyScanned(rel) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			continue // deleted in the worktree
		}
		srcs[rel] = string(b)
	}
	problems, seen := proxyTelemetryProblems(srcs)
	for _, p := range problems {
		t.Error(p)
	}
	// The check must be finding what it checks.
	for what, min := range map[string]int{"AlloyDB Auth Proxy invocations": 1, "Cloud SQL Auth Proxy invocations": 2,
		"Cloud SQL Auth Proxy pins": 3, "AlloyDB Python connector pins": 1, "AlloyDB Java connector pins": 1} {
		if seen[what] < min {
			t.Errorf("found %d %s, want at least %d: is the check still finding them?", seen[what], what, min)
		}
	}
}

// proxyScanned reports whether a file can start a proxy or pin one.
func proxyScanned(rel string) bool {
	base := baseName(rel)
	switch {
	case strings.HasPrefix(base, "Dockerfile"), base == "Makefile", base == "pom.xml", base == "requirements.txt":
		return true
	}
	switch filepath.Ext(rel) {
	case ".sh", ".md", ".go", ".py", ".java", ".yml", ".yaml", ".mjs", ".js", ".json", ".tf":
		return true
	}
	return false
}

func baseName(rel string) string { return rel[strings.LastIndex(rel, "/")+1:] }

// proxyTelemetryProblems checks srcs (path -> content) and returns one line
// per proxy or connector run without its opt-out, with counts of what it saw.
func proxyTelemetryProblems(srcs map[string]string) ([]string, map[string]int) {
	var problems []string
	seen := map[string]int{}
	files := make([]string, 0, len(srcs))
	for f := range srcs {
		files = append(files, f)
	}
	sort.Strings(files)

	// The pins.
	cloudSQLProxyOn, pythonOn, javaOn := false, false, false
	for _, f := range files {
		for _, m := range cloudSQLProxyPins.FindAllStringSubmatch(srcs[f], -1) {
			v := m[1] + m[2]
			seen["Cloud SQL Auth Proxy pins"]++
			if versionAtLeast(v, cloudSQLProxyMetricsFrom) {
				cloudSQLProxyOn = true
			}
		}
		for _, m := range alloyDBPythonPins.FindAllStringSubmatch(srcs[f], -1) {
			seen["AlloyDB Python connector pins"]++
			if versionAtLeast(m[1], alloyDBPythonMetricsFrom) {
				pythonOn = true
			}
		}
		for _, m := range alloyDBJavaPins.FindAllStringSubmatch(srcs[f], -1) {
			seen["AlloyDB Java connector pins"]++
			if versionAtLeast(m[1], alloyDBJavaMetricsFrom) {
				javaOn = true
			}
		}
	}

	for _, f := range files {
		src := srcs[f]
		// Shell, Dockerfile and docs command lines (continuations joined).
		for _, c := range commandLines(src) {
			if alloyDBProxyInvocation.MatchString(c.text) && !versionOnly(c.text) {
				seen["AlloyDB Auth Proxy invocations"]++
				if !strings.Contains(c.text, alloyDBProxyOptOut) {
					problems = append(problems, fmt.Sprintf("%s:%d: the AlloyDB Auth Proxy runs without %s: %s",
						f, c.line, alloyDBProxyOptOut, strings.TrimSpace(c.text)))
				}
			}
			if cloudSQLProxyInvocation.MatchString(c.text) && !versionOnly(c.text) {
				seen["Cloud SQL Auth Proxy invocations"]++
				if cloudSQLProxyOn && !strings.Contains(c.text, cloudSQLProxyOptOut) {
					problems = append(problems, fmt.Sprintf("%s:%d: a Cloud SQL Auth Proxy from v2.27.0 exports built-in metrics; "+
						"this one runs without %s: %s", f, c.line, cloudSQLProxyOptOut, strings.TrimSpace(c.text)))
				}
			}
		}
		// Go code that runs the Cloud SQL Auth Proxy from its image (the
		// Cloud Run sidecar) or the pinned binary (the compat tests).
		if strings.HasSuffix(f, ".go") && cloudSQLProxyOn && !strings.Contains(src, cloudSQLProxyOptOut) &&
			(strings.Contains(src, "Image:   CloudSQLProxyImage") || strings.Contains(src, "Image: CloudSQLProxyImage") ||
				strings.Contains(src, "EnvCloudSQLProxy")) && !strings.HasSuffix(f, "_test.go") {
			problems = append(problems, fmt.Sprintf("%s: starts the Cloud SQL Auth Proxy without %s", f, cloudSQLProxyOptOut))
		}
		// The Python AlloyDB connector.
		if strings.HasSuffix(f, ".py") && strings.Contains(src, "google.cloud.alloydbconnector") {
			for _, loc := range pythonAlloyDBConnectorUse.FindAllStringIndex(src, -1) {
				call := balanced(src[loc[1]-1:])
				seen["AlloyDB Python connectors"]++
				if pythonOn && !strings.Contains(call, alloyDBPythonOptOut) {
					problems = append(problems, fmt.Sprintf("%s:%d: google-cloud-alloydb-connector from 1.16.0 exports built-in "+
						"telemetry; this Connector has no %s", f, lineOf(src, loc[0]), alloyDBPythonOptOut))
				}
			}
		}
		// The Java AlloyDB connector.
		if strings.HasSuffix(f, ".java") && strings.Contains(src, "com.google.cloud.alloydb") {
			if strings.Contains(src, `"alloydbInstanceName"`) && !strings.Contains(src, alloyDBJavaOptOutProp) {
				problems = append(problems, fmt.Sprintf("%s: an alloydb-jdbc-connector connection without the property %s",
					f, alloyDBJavaOptOutProp))
			}
			if javaOn && strings.Contains(src, "ConnectorConfig.Builder()") && !strings.Contains(src, alloyDBJavaOptOutCfg) {
				problems = append(problems, fmt.Sprintf("%s: alloydb-jdbc-connector from 1.5.0 exports built-in metrics; "+
					"its ConnectorConfig.Builder needs %s", f, alloyDBJavaOptOutCfg))
			}
		}
	}
	return problems, seen
}

type commandLine struct {
	line int
	text string
}

// commandLines joins backslash-continued lines, so a command's flags are
// read with the command.
func commandLines(src string) []commandLine {
	var out []commandLine
	lines := strings.Split(src, "\n")
	for i := 0; i < len(lines); i++ {
		start, text := i+1, lines[i]
		for strings.HasSuffix(strings.TrimRight(text, " \t"), `\`) && i+1 < len(lines) {
			i++
			text = strings.TrimSuffix(strings.TrimRight(text, " \t"), `\`) + " " + lines[i]
		}
		out = append(out, commandLine{start, text})
	}
	return out
}

// versionOnly reports whether a command only prints the proxy's version or
// help, which starts no dialer.
func versionOnly(c string) bool {
	return regexp.MustCompile(`(?:alloydb-auth-proxy|cloud-sql-proxy)[ \t]+(?:--version|-v|--help|-h)\b`).MatchString(c)
}

// balanced returns s, which starts at "(", up to its matching ")".
func balanced(s string) string {
	depth := 0
	for i, r := range s {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
		}
	}
	return s
}

func lineOf(src string, off int) int { return strings.Count(src[:off], "\n") + 1 }

// versionAtLeast reports whether v ("1.2.3") is at least min.
func versionAtLeast(v string, min []int) bool {
	parts := strings.Split(strings.TrimPrefix(v, "v"), ".")
	for i, m := range min {
		n := 0
		if i < len(parts) {
			n, _ = strconv.Atoi(parts[i])
		}
		if n != m {
			return n > m
		}
	}
	return true
}

// TestProxyTelemetryProblemsCatches: the check flags a proxy started without
// its opt-out, and a bump past each release that turns telemetry on.
func TestProxyTelemetryProblemsCatches(t *testing.T) {
	srcs := map[string]string{
		"a/run.sh": "alloydb-auth-proxy \"$I\" --token x \\\n  --port 5000 > log &\n" +
			"alloydb-auth-proxy \"$I\" --disable-built-in-telemetry &\n" +
			"/usr/local/bin/alloydb-auth-proxy --version\n" +
			"cloud-sql-proxy --token x p:r:i &\n",
		"a/Makefile":         "CLOUD_SQL_PROXY_VERSION := v2.27.0\n",
		"a/requirements.txt": "google-cloud-alloydb-connector[pg8000]==1.16.0 \\\n    --hash=sha256:00\n",
		"a/pom.xml":          "<artifactId>alloydb-jdbc-connector</artifactId>\n      <version>1.5.0</version>",
		"a/probe.py": "from google.cloud.alloydbconnector import Connector\n" +
			"with Connector(credentials=c) as c1:\n  pass\n" +
			"with Connector(credentials=c, enable_builtin_telemetry=False) as c2:\n  pass\n",
		"a/Probe.java": "import com.google.cloud.alloydb.ConnectorConfig;\n new ConnectorConfig.Builder().build();\n" +
			`p.setProperty("alloydbInstanceName", i);`,
	}
	got, _ := proxyTelemetryProblems(srcs)
	want := []string{
		"a/Probe.java: an alloydb-jdbc-connector connection",
		"a/Probe.java: alloydb-jdbc-connector from 1.5.0",
		"a/probe.py:2: google-cloud-alloydb-connector from 1.16.0",
		"a/run.sh:1: the AlloyDB Auth Proxy runs without",
		"a/run.sh:5: a Cloud SQL Auth Proxy from v2.27.0",
	}
	if len(got) != len(want) {
		t.Fatalf("problems:\n%s\nwant %d", strings.Join(got, "\n"), len(want))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) {
			t.Errorf("problem %d: %s\nwant it to start %q", i, got[i], want[i])
		}
	}
	// At the pinned releases, only the AlloyDB Auth Proxy's flag and the Java
	// property are asked for.
	srcs["a/Makefile"] = "CLOUD_SQL_PROXY_VERSION := v2.19.0\n"
	srcs["a/requirements.txt"] = "google-cloud-alloydb-connector[pg8000]==1.15.0 \\\n"
	srcs["a/pom.xml"] = "<artifactId>alloydb-jdbc-connector</artifactId>\n      <version>1.4.1</version>"
	got, _ = proxyTelemetryProblems(srcs)
	if len(got) != 2 || !strings.HasPrefix(got[0], "a/Probe.java: an alloydb-jdbc") || !strings.HasPrefix(got[1], "a/run.sh:1:") {
		t.Errorf("at the pinned releases, problems:\n%s", strings.Join(got, "\n"))
	}
}
