package beamrun

import (
	"os"
	"path/filepath"
	"testing"
)

// TestDropPublishWagon: the release's .mvn/extensions.xml, which loads only
// the Artifact Registry wagon that publishing uses, is removed before the
// build (Maven Central answered its descriptor as missing in three
// nightlies); one that loads anything else stays, and no file is no error.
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
