package beamrun

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMavenResolveFailed: a build whose Maven could not resolve an
// artifact from a repository is tried again (forcing the update check);
// any other failure is not (nightly runs 47065743335 and 47539155241: the
// templates' Artifact Registry wagon extension reported missing from Maven
// Central in one module of 21).
func TestMavenResolveFailed(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want bool
	}{
		{"[ERROR] Error executing Maven. | [ERROR] Extension com.google.cloud.artifactregistry:artifactregistry-maven-wagon:2.2.5 or one of its dependencies could not be resolved: Plugin com.google.cloud.artifactregistry:artifactregistry-maven-wagon:2.2.5 or one of its dependencies could not be resolved: | Could not find artifact com.google.cloud.artifactregistry:artifactregistry-maven-wagon:jar:2.2.5 in central (https://repo.maven.apache.org/maven2)", true},
		{"[ERROR] Failed to execute goal on project x: Could not transfer artifact a:b:jar:1 from/to central: status code: 429", true},
		{"[ERROR] Failed to read artifact descriptor for a:b:jar:1", true},
		{"[ERROR] COMPILATION ERROR : | Foo.java:[10,5] cannot find symbol", false},
		{"[ERROR] Failed to execute goal org.apache.maven.plugins:maven-enforcer-plugin:3.5.0:enforce", false},
		{"", false},
	} {
		if got := mavenResolveFailed(tc.out); got != tc.want {
			t.Errorf("mavenResolveFailed(%q) = %v, want %v", tc.out, got, tc.want)
		}
	}
}

// TestDropPublishWagon: the release's .mvn/extensions.xml, which loads only
// the Artifact Registry wagon that publishing uses, is removed before the
// build; one that loads anything else stays.
func TestDropPublishWagon(t *testing.T) {
	const wagon = `<extensions xmlns="http://maven.apache.org/EXTENSIONS/1.0.0">
    <extension>
        <groupId>com.google.cloud.artifactregistry</groupId>
        <artifactId>artifactregistry-maven-wagon</artifactId>
        <version>2.2.5</version>
    </extension>
</extensions>
`
	const other = `<extensions>
    <extension>
        <groupId>com.google.cloud.artifactregistry</groupId>
        <artifactId>artifactregistry-maven-wagon</artifactId>
        <version>2.2.5</version>
    </extension>
    <extension>
        <groupId>kr.motd.maven</groupId>
        <artifactId>os-maven-plugin</artifactId>
        <version>1.7.1</version>
    </extension>
</extensions>
`
	for _, tc := range []struct {
		body string
		gone bool
	}{{wagon, true}, {other, false}} {
		src := t.TempDir()
		p := filepath.Join(src, ".mvn", "extensions.xml")
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(tc.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := dropPublishWagon(src); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p); (err != nil) != tc.gone {
			t.Errorf("extensions.xml removed = %v, want %v:\n%s", err != nil, tc.gone, tc.body)
		}
	}
	if err := dropPublishWagon(t.TempDir()); err != nil {
		t.Errorf("no extensions.xml: %v", err)
	}
}
