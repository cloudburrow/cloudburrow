package mavenflags

import (
	"strings"
	"testing"
)

func TestFlags(t *testing.T) {
	for _, want := range []string{
		"-Daether.connector.requestTimeout=30000", // Maven 3.9 native transport's read timeout
		"-Daether.connector.connectTimeout=20000",
		"-Dmaven.wagon.rto=30000", // Maven 3.8 / Wagon's read timeout
		"-Dorg.slf4j.simpleLogger.defaultLogLevel=warn",
		"-Dorg.slf4j.simpleLogger.log.org.apache.maven.cli.transfer.Slf4jMavenTransferListener=info",
	} {
		if !strings.Contains(Flags, " "+want) {
			t.Errorf("Flags = %q, want %s", Flags, want)
		}
	}
	if strings.Contains(Flags, " -q") || strings.Contains(Flags, "-ntp") {
		t.Errorf("Flags = %q: -q and -ntp hide the transfers", Flags)
	}
}

// The output is what Maven 3.9.9 printed with Flags in the sealed
// reproduction (a server that accepts and never answers), under BuildKit's
// line prefix, and two downloads that finished.
func TestUnfinished(t *testing.T) {
	out := strings.Join([]string{
		"#18 1.2 [INFO] Downloading from central: https://repo.maven.apache.org/maven2/a/a/1/a-1.pom",
		"#18 1.3 [INFO] Downloading from central: https://repo.maven.apache.org/maven2/b/b/1/b-1.pom",
		"#18 1.4 [INFO] Downloaded from central: https://repo.maven.apache.org/maven2/a/a/1/a-1.pom (2.1 kB at 12 kB/s)",
		"#18 1.5 [INFO] Downloading from central: https://repo.maven.apache.org/maven2/c/c/1/c-1.jar",
		"[INFO] Downloading from stall: http://stall:8080/maven2/org/apache/maven/plugins/maven-deploy-plugin/3.1.4/maven-deploy-plugin-3.1.4.pom",
		"[ERROR] ... Could not transfer artifact org.apache.maven.plugins:maven-deploy-plugin:pom:3.1.4 from/to stall (http://stall:8080/maven2): Read timed out",
		// A retry that finished c.
		"[INFO] Downloading from central: https://repo.maven.apache.org/maven2/c/c/1/c-1.jar",
		"[INFO] Downloaded from central: https://repo.maven.apache.org/maven2/c/c/1/c-1.jar (10 MB at 1 MB/s)",
	}, "\n")
	got := Unfinished(out)
	want := []string{
		"https://repo.maven.apache.org/maven2/b/b/1/b-1.pom",
		"http://stall:8080/maven2/org/apache/maven/plugins/maven-deploy-plugin/3.1.4/maven-deploy-plugin-3.1.4.pom",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("Unfinished = %q, want %q", got, want)
	}
	if d := Describe(out); d != "Maven downloads not finished: "+strings.Join(want, ", ") {
		t.Errorf("Describe = %q", d)
	}
	if d := Describe("[ERROR] compilation failed"); d != "" {
		t.Errorf("Describe with no transfers = %q, want empty", d)
	}
	var many []string
	for _, c := range "abcdefg" {
		many = append(many, "[INFO] Downloading from central: https://x/"+string(c))
	}
	if d := Describe(strings.Join(many, "\n")); !strings.HasSuffix(d, "https://x/e and 2 more") {
		t.Errorf("Describe of 7 = %q", d)
	}
}
