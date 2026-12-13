package buildpacks

import (
	"archive/tar"
	"bytes"
	"crypto/md5"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"
)

// The mirror serves exactly the URLs Google's Ruby and PHP buildpacks
// fetch, each download pinned by sha256 (#2775, #2776).
func TestMirrorFiles2775(t *testing.T) {
	want := []string{
		"https://composer.github.io/installer.sig",
		"https://getcomposer.org/installer",
		"https://getcomposer.org/download/2.2.24/composer.phar",
		"https://getcomposer.org/download/2.2.24/composer.phar.sig",
		"https://getcomposer.org/download/2.2.24/composer.phar.br",
		"https://rubygems.org/rubygems/rubygems-3.3.15.tgz",
		"https://rubygems.org/versions",
		"https://rubygems.org/info/bundler",
		"https://rubygems.org/info/rack",
		"https://rubygems.org/gems/bundler-2.6.9.gem",
		"https://rubygems.org/gems/rack-3.2.8.gem",
		"https://api.github.com/repos/GoogleCloudPlatform/functions-framework-php/zipball/7e84ad415d7bc4bf7cc060ee22ba76eefd685bf3",
	}
	got := map[string]MirrorFile{}
	for _, f := range MirrorFiles() {
		got["https://"+f.Host+f.Path] = f
		if len(f.SHA256) != 64 {
			t.Errorf("%s%s: sha256 %q", f.Host, f.Path, f.SHA256)
		}
		if f.URL != "" && !strings.HasPrefix(f.URL, "https://") {
			t.Errorf("%s%s: downloaded from %q", f.Host, f.Path, f.URL)
		}
		if strings.Contains(f.URL, "googleapis.com") || strings.Contains(f.URL, "google.com") {
			t.Errorf("%s%s: downloaded from a Google host: %s", f.Host, f.Path, f.URL)
		}
	}
	for _, u := range want {
		if _, ok := got[u]; !ok {
			t.Errorf("the mirror does not serve %s", u)
		}
	}
	if n := len(functionsFrameworkPHP); n != 7 {
		t.Errorf("%d Functions Framework packages, want the pinned lockfile's 7", n)
	}
	// The installer is pinned to a commit, not getcomposer.org's live one.
	if u := got["https://getcomposer.org/installer"].URL; !strings.Contains(u, composerInstallerCommit) {
		t.Errorf("the installer comes from %s", u)
	}
	if !slices.Contains(MirrorHosts(), "index.rubygems.org") || !slices.IsSorted(MirrorHosts()) {
		t.Errorf("MirrorHosts = %v", MirrorHosts())
	}
}

// Bundler's compact index lists each gem with its checksum, and /versions
// names each info file's MD5 (#2776).
func TestMirrorCompactIndex2776(t *testing.T) {
	gen := mirrorGenerated()
	versions := gen["rubygems.org/versions"]
	if !strings.HasPrefix(versions, "created_at: ") || !strings.Contains(versions, "\n---\n") {
		t.Fatalf("/versions = %q", versions)
	}
	for _, g := range MirrorGems {
		info := gen["rubygems.org/info/"+g.Name]
		if !strings.Contains(info, g.Version+" |checksum:"+g.SHA256+"\n") {
			t.Errorf("/info/%s = %q", g.Name, info)
		}
		line := fmt.Sprintf("%s %s %x\n", g.Name, g.Version, md5.Sum([]byte(info)))
		if !strings.Contains(versions, line) {
			t.Errorf("/versions lacks %q", line)
		}
	}
	if gen["composer.github.io/installer.sig"] != composerInstallerSHA384 {
		t.Error("installer.sig is not the pinned installer's sha384")
	}
}

// The image adds every download with its checksum, and is named after
// its content (#2775).
func TestMirrorImage2775(t *testing.T) {
	df := MirrorDockerfile()
	if !strings.HasPrefix(df, "FROM "+MirrorBaseImage+"\n") || !strings.Contains(MirrorBaseImage, "@sha256:") {
		t.Errorf("Dockerfile base: %q", strings.SplitN(df, "\n", 2)[0])
	}
	for _, f := range MirrorFiles() {
		if f.URL == "" {
			continue
		}
		if line := "ADD --checksum=sha256:" + f.SHA256 + " " + f.URL + " /srv/" + f.Host + f.Path + "\n"; !strings.Contains(df, line) {
			t.Errorf("the Dockerfile lacks %q", line)
		}
	}
	if !strings.HasSuffix(df, "RUN chmod -R a+rX /srv\n") {
		t.Error("the Dockerfile leaves the files unreadable to nginx's workers")
	}
	if !strings.HasPrefix(MirrorImage(), "cloudburrow-buildpacks-mirror:") || MirrorImage() != MirrorImage() {
		t.Errorf("MirrorImage = %s", MirrorImage())
	}
	ctx, err := MirrorContext()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(ctx))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = string(b)
	}
	if files["Dockerfile"] != df || !strings.Contains(files["nginx.conf"], "listen 443 ssl") || !strings.Contains(files["nginx.conf"], "etag off;") || files["srv/rubygems.org/versions"] == "" {
		t.Errorf("the build context holds %d files: %v", len(files), files["Dockerfile"] == df)
	}
	for _, l := range []string{"ruby", "php", ""} {
		if !UsesMirror(l) {
			t.Errorf("a %q build does not use the mirror", l)
		}
	}
	for _, l := range []string{"go", "nodejs", "python", "java", "dotnet"} {
		if UsesMirror(l) {
			t.Errorf("a %s build uses the mirror", l)
		}
	}
}

// The build's certificate covers every mirror host, chains to the
// build's CA alone, and that CA may sign for the mirror's hosts alone
// (#2775).
func TestMirrorTLS2775(t *testing.T) {
	caPEM, certPEM, keyPEM, err := MirrorTLS(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := pem.Decode(keyPEM); b == nil || b.Type != "EC PRIVATE KEY" {
		t.Fatal("no key")
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		t.Fatal("no CA")
	}
	b, _ := pem.Decode(certPEM)
	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range MirrorHosts() {
		if _, err := cert.Verify(x509.VerifyOptions{DNSName: h, Roots: roots}); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	if _, err := cert.Verify(x509.VerifyOptions{DNSName: "storage.googleapis.com", Roots: roots}); err == nil {
		t.Error("the certificate verifies for a host the mirror does not serve")
	}
	cb, _ := pem.Decode(caPEM)
	ca, _ := x509.ParseCertificate(cb.Bytes)
	if !ca.IsCA || !ca.PermittedDNSDomainsCritical || !slices.Equal(ca.PermittedDNSDomains, MirrorHosts()) {
		t.Errorf("CA constraints: IsCA %v, permitted %v", ca.IsCA, ca.PermittedDNSDomains)
	}
}

// An offline build mounts the mirror's CA (#2775).
func TestArgsVolumes2775(t *testing.T) {
	args, err := Args(Request{Source: "/src", Image: "r/i", Registry: "r", Volumes: []string{"/tmp/ca:" + MirrorCADir + ":ro"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(args, " "), "--volume /tmp/ca:"+MirrorCADir+":ro") {
		t.Errorf("args = %v", args)
	}
}
