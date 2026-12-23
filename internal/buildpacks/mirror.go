package buildpacks

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// The offline download mirror (#2775, #2776). Past the language runtimes
// (OfflineEnv), two of Google's buildpacks download from fixed HTTPS URLs
// that no builder setting moves (GoogleCloudPlatform/buildpacks):
//
//   - google.ruby.rubygems, for any source with a Gemfile, fetches
//     https://rubygems.org/rubygems/rubygems-3.3.15.tgz (cmd/ruby/rubygems),
//     and Bundler then installs the lockfile's gems, and the lockfile's own
//     Bundler when it differs, from rubygems.org;
//   - google.php.composer-install, for a PHP function or a composer.json,
//     fetches https://getcomposer.org/installer and its hash from
//     https://composer.github.io/installer.sig, and the installer fetches
//     Composer 2.2.24 from getcomposer.org (cmd/php/composer_install);
//     the functions builder then `composer install`s the Functions
//     Framework's lockfile (cmd/php/functions_framework/converter), whose
//     packages come from api.github.com.
//
// An offline build answers those URLs itself: the build's containers
// share the build registry's network namespace and its /etc/hosts, where
// `up --offline` names MirrorHosts as 127.0.0.1, and the mirror (nginx,
// MirrorImage) listens on 443 in that namespace with a certificate for
// them that a CA made for the one build signs. The build trusts that CA
// through SSL_CERT_FILE, which Go (the buildpacks), Ruby's OpenSSL
// (RubyGems, Bundler) and PHP (the Composer installer, Composer) all
// honour. The mirror serves only the files below, each pinned by sha256
// and stored by prefetch's buildpacks group as part of MirrorImage; any
// other request is a 404 in the build's log.

// MirrorBaseImage is the server: nginx (BSD-2-Clause) on Alpine, pinned
// by its index digest.
const MirrorBaseImage = "nginx:1.30.1-alpine@sha256:c819f83c54b0361f5557601bf5eb4943d09360e7a7fdf426afc466570f45874d"

// MirrorCADir is where the build's containers find the build's CA
// (MirrorCAFile), mounted read-only.
const MirrorCADir = "/cloudburrow-mirror"

// MirrorCAFile is the CA file SSL_CERT_FILE names in an offline build.
const MirrorCAFile = MirrorCADir + "/ca.pem"

// MirrorTLSDir is where the mirror's container holds its certificate
// (tls.crt) and key (tls.key).
const MirrorTLSDir = "/etc/cloudburrow-mirror"

// MirrorFile is one file the mirror serves at https://Host/Path, taken
// at prefetch from URL and checked against SHA256.
type MirrorFile struct {
	Host, Path, URL, SHA256 string
}

// MirrorGem is a gem the mirror serves from rubygems.org, with the
// compact index entries Bundler reads it through.
type MirrorGem struct {
	Name, Version, SHA256 string
}

// MirrorGems are the gems an offline Ruby build can install: Bundler
// 2.6.9, Ruby 3.4.13's own, which Bundler 2.3.15 (RubyGems 3.3.15's)
// switches to for a lockfile BUNDLED WITH it; and Rack, the gem a Ruby
// web app most often names (the offline build test's, #2776). The sha256
// is rubygems.org's.
var MirrorGems = []MirrorGem{
	{Name: "bundler", Version: "2.6.9", SHA256: "a25675ffbd055ae1186766cc1e120b4cf62588e88abb59b99c57e22b1c55c9eb"},
	{Name: "rack", Version: "3.2.8", SHA256: "1fecc85e463ebc7a2a945fff829ffcd549babeb1556384796fad946c28dc4ec7"},
}

// composerInstallerCommit is the composer/getcomposer.org commit whose
// web/installer the mirror serves as https://getcomposer.org/installer:
// the installer as getcomposer.org served it on 2026-12-13, pinned, as
// the live URL's content changes with each installer release.
const composerInstallerCommit = "3f9479eece0e10bdbb1c173a6376cbda79b56d15"

// composerInstallerSHA384 is that installer's sha384, which
// composer.github.io/installer.sig holds and the buildpack compares.
const composerInstallerSHA384 = "c8c37e2f8c0204c6b378c28a7894181507c6fd0d4b2d84eea3afa2c0d53b5da2443a7b202cc6134ae01e73d1a32b93a4"

// mirrorDownloads are the mirror's files taken from the network at
// prefetch, sorted by host and path.
var mirrorDownloads = []MirrorFile{
	{Host: "getcomposer.org", Path: "/download/2.2.24/composer.phar", URL: "https://getcomposer.org/download/2.2.24/composer.phar",
		SHA256: "b0c383b1f430a80a74c006f20199d1e0226848a0a90afa5c0a7d01fb90ee9075"},
	// The installer asks for the brotli copy first when its curl can
	// decode it, then the plain one.
	{Host: "getcomposer.org", Path: "/download/2.2.24/composer.phar.br", URL: "https://getcomposer.org/download/2.2.24/composer.phar.br",
		SHA256: "ccc32e580542a00faf30fde8a840c8b99c0c3cd17dfc56c10eb3eae71f5d7889"},
	{Host: "getcomposer.org", Path: "/download/2.2.24/composer.phar.sig", URL: "https://getcomposer.org/download/2.2.24/composer.phar.sig",
		SHA256: "766a001c4838cabde91cf2d4d6ea6ea629af7644ac6a58f9724c8587e30034e6"},
	{Host: "getcomposer.org", Path: "/installer", URL: "https://raw.githubusercontent.com/composer/getcomposer.org/" + composerInstallerCommit + "/web/installer",
		SHA256: "1f5d74f9e58c9cbc2f03c191fffe90ce6db8365e89f5524b5d84e1c0131e2e5a"},
	{Host: "rubygems.org", Path: "/rubygems/rubygems-3.3.15.tgz", URL: "https://rubygems.org/rubygems/rubygems-3.3.15.tgz",
		SHA256: "2a9671b9d26ffcb49ad3bc3f57fd2c99923bbf650e3cfac41ce1f85ab79152ba"},
}

// functionsFrameworkPHP are the packages of the PHP Functions Framework's
// lockfile in the pinned functions builder (google.php.functions-framework's
// converter/composer.lock, 0.9.6), at the api.github.com zipball URLs it
// names. The lockfile gives no checksum; these are the archives' as
// GitHub served them on 2026-12-13.
var functionsFrameworkPHP = []struct{ Repo, Ref, SHA256 string }{
	{Repo: "GoogleCloudPlatform/functions-framework-php", Ref: "7e84ad415d7bc4bf7cc060ee22ba76eefd685bf3", SHA256: "0be7c0c2355639b5a908d0037ac7ef42795a0aa7fea8b342ddf0cd075a8dc4f7"},
	{Repo: "cloudevents/sdk-php", Ref: "f2e22c624bd1380e50b6a5c1a9526e29bcce6317", SHA256: "b926f88eba1fe57ff43c217d57270de77e42afc8f6c0cc074f1b1ec4052bed44"},
	{Repo: "guzzle/psr7", Ref: "b635f279edd83fc275f822a1188157ffea568ff6", SHA256: "41fa3379e3d4b5882ba7333cbcbfa37b4ad8d7d1283fe51c8306ac86f280641c"},
	{Repo: "php-fig/http-factory", Ref: "e616d01114759c4c489f93b099585439f795fe35", SHA256: "a8cff2adbd84c58c0fe02ed401026c7364c893670352d025f88e060087adf1ef"},
	{Repo: "php-fig/http-message", Ref: "cb6ce4845ce34a8ad9e68117c10ee90a29919eba", SHA256: "10a0ba4904056813e7c176694dd41e26aa2b72dca0438f23038376dda5d207e9"},
	{Repo: "ralouphie/getallheaders", Ref: "120b605dfeb996808c31b6477290a714d356e822", SHA256: "ef0165da5690da666ab4cb88bb4cec0d50372e3e7c922532c5795a3567b367af"},
	{Repo: "symfony/polyfill-php80", Ref: "7a6ff3f1959bb01aefccb463a0f2cd3d3d2fd936", SHA256: "8db38ad9c85c94ad664b89ff9ec9dd5b232dc922f6107bb356d44e9dcf6cde9b"},
}

// MirrorFiles are every file the mirror serves: the downloads, and the
// files it makes itself (rubygems.org's compact index for MirrorGems,
// composer.github.io/installer.sig).
func MirrorFiles() []MirrorFile {
	out := append([]MirrorFile(nil), mirrorDownloads...)
	for _, g := range MirrorGems {
		out = append(out, MirrorFile{Host: "rubygems.org", Path: "/gems/" + g.Name + "-" + g.Version + ".gem",
			URL: "https://rubygems.org/gems/" + g.Name + "-" + g.Version + ".gem", SHA256: g.SHA256})
	}
	for _, p := range functionsFrameworkPHP {
		u := "https://api.github.com/repos/" + p.Repo + "/zipball/" + p.Ref
		out = append(out, MirrorFile{Host: "api.github.com", Path: "/repos/" + p.Repo + "/zipball/" + p.Ref, URL: u, SHA256: p.SHA256})
	}
	for p, content := range mirrorGenerated() {
		host, file, _ := strings.Cut(p, "/")
		sum := sha256.Sum256([]byte(content))
		out = append(out, MirrorFile{Host: host, Path: "/" + file, SHA256: hex.EncodeToString(sum[:])})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Host != out[j].Host {
			return out[i].Host < out[j].Host
		}
		return out[i].Path < out[j].Path
	})
	return out
}

// MirrorHosts are the host names an offline build resolves to its mirror:
// each file's, and index.rubygems.org, which Bundler reads rubygems.org's
// index and gems from.
func MirrorHosts() []string {
	set := map[string]bool{"index.rubygems.org": true}
	for _, f := range MirrorFiles() {
		set[f.Host] = true
	}
	out := make([]string, 0, len(set))
	for h := range set {
		out = append(out, h)
	}
	sort.Strings(out)
	return out
}

// mirrorGenerated are the files the mirror makes, by HOST/PATH: Bundler's
// compact index of MirrorGems (/versions, /info/NAME: each version with
// its checksum, and the info file's MD5 in /versions) and the Composer
// installer's hash file.
func mirrorGenerated() map[string]string {
	out := map[string]string{"composer.github.io/installer.sig": composerInstallerSHA384}
	byName := map[string][]MirrorGem{}
	var names []string
	for _, g := range MirrorGems {
		if _, ok := byName[g.Name]; !ok {
			names = append(names, g.Name)
		}
		byName[g.Name] = append(byName[g.Name], g)
	}
	sort.Strings(names)
	versions := "created_at: 2026-12-13T00:00:00Z\n---\n"
	for _, n := range names {
		info := "---\n"
		var vs []string
		for _, g := range byName[n] {
			info += g.Version + " |checksum:" + g.SHA256 + "\n"
			vs = append(vs, g.Version)
		}
		out["rubygems.org/info/"+n] = info
		versions += fmt.Sprintf("%s %s %x\n", n, strings.Join(vs, ","), md5.Sum([]byte(info)))
	}
	out["rubygems.org/versions"] = versions
	return out
}

// mirrorNginxConf serves /srv/HOST for each host (index.rubygems.org from
// rubygems.org's tree) over TLS, with no ETag, and logs each request
// with its status.
const mirrorNginxConf = `worker_processes 1;
error_log /dev/stderr warn;
pid /tmp/nginx.pid;
events { worker_connections 256; }
http {
  default_type application/octet-stream;
  log_format mirror 'mirror: $status $request_method https://$host$request_uri';
  access_log /dev/stdout mirror;
  # Bundler takes an ETag for the MD5 of the body (rubygems.org's), and
  # refuses the compact index when it is not: nginx's is mtime and size.
  etag off;
  map $host $mirror_root {
    index.rubygems.org rubygems.org;
    default $host;
  }
  server {
    listen 443 ssl default_server;
    ssl_certificate ` + MirrorTLSDir + `/tls.crt;
    ssl_certificate_key ` + MirrorTLSDir + `/tls.key;
    root /srv/$mirror_root;
    location / { try_files $uri =404; }
  }
}
`

// MirrorDockerfile builds MirrorImage: the base, the generated files from
// the context, and each download added with its checksum (Docker
// refuses a file whose sha256 differs), readable by nginx's workers.
func MirrorDockerfile() string {
	var b strings.Builder
	b.WriteString("FROM " + MirrorBaseImage + "\n")
	b.WriteString("COPY nginx.conf /etc/nginx/nginx.conf\n")
	b.WriteString("COPY srv/ /srv/\n")
	for _, f := range MirrorFiles() {
		if f.URL == "" {
			continue
		}
		fmt.Fprintf(&b, "ADD --checksum=sha256:%s %s /srv/%s%s\n", f.SHA256, f.URL, f.Host, f.Path)
	}
	// ADD makes a file it downloads 0600:
	// nginx's workers read the tree as the nginx user.
	b.WriteString("RUN chmod -R a+rX /srv\n")
	return b.String()
}

// MirrorContext is MirrorImage's build context, a tarball: the
// Dockerfile, nginx.conf and the generated files under srv/.
func MirrorContext() ([]byte, error) {
	files := map[string]string{"Dockerfile": MirrorDockerfile(), "nginx.conf": mirrorNginxConf}
	for p, content := range mirrorGenerated() {
		files["srv/"+p] = content
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, n := range names {
		for d := path.Dir(n); d != "."; d = path.Dir(d) {
			if dirs[d] {
				break
			}
			dirs[d] = true
		}
	}
	var dirList []string
	for d := range dirs {
		dirList = append(dirList, d)
	}
	sort.Strings(dirList)
	for _, d := range dirList {
		if err := tw.WriteHeader(&tar.Header{Name: d + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			return nil, err
		}
	}
	for _, n := range names {
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n]))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write([]byte(files[n])); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// MirrorImage is the tag of the mirror's image, which prefetch builds:
// named after its build context's content, so a changed pin is a new
// image.
func MirrorImage() string {
	h := sha256.New()
	io.WriteString(h, MirrorDockerfile())
	io.WriteString(h, mirrorNginxConf)
	gen := mirrorGenerated()
	keys := make([]string, 0, len(gen))
	for k := range gen {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		io.WriteString(h, k+"\x00"+gen[k]+"\x00")
	}
	return "cloudburrow-buildpacks-mirror:" + hex.EncodeToString(h.Sum(nil))[:12]
}

// BuildMirror builds MirrorImage for Docker's own platform: it runs
// beside the build, not in it.
func BuildMirror(ctx context.Context, out io.Writer) error {
	tarball, err := MirrorContext()
	if err != nil {
		return err
	}
	cmd := hostdocker.CommandContext(ctx, "docker", "build", "-t", MirrorImage(), "-")
	cmd.Stdin = bytes.NewReader(tarball)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build %s: %w", MirrorImage(), err)
	}
	return nil
}

// MirrorLanguages are the languages whose builds download past their
// runtimes, and so use the mirror offline.
var MirrorLanguages = []string{"ruby", "php"}

// UsesMirror reports whether an offline build of language uses the
// mirror: Ruby's and PHP's, and a build whose language Detect cannot
// tell.
func UsesMirror(language string) bool {
	if language == "" {
		return true
	}
	for _, l := range MirrorLanguages {
		if l == language {
			return true
		}
	}
	return false
}

// MirrorTLS makes one build's CA and the mirror's certificate for
// MirrorHosts, signed by it, valid for a day from now: PEM CA
// certificate, certificate and key. The CA's key is discarded, so it
// signs nothing else.
func MirrorTLS(now time.Time) (caPEM, certPEM, keyPEM []byte, err error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	serial := func() *big.Int {
		n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
		return n
	}
	ca := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "CloudBurrow offline build mirror CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		// It may sign certificates for the mirror's hosts alone.
		PermittedDNSDomainsCritical: true, PermittedDNSDomains: MirrorHosts(),
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	if ca, err = x509.ParseCertificate(caDER); err != nil {
		return nil, nil, nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: "rubygems.org"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames: MirrorHosts(),
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), nil
}
