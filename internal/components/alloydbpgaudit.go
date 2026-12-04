package components

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// AlloyDB's pgAudit (#2278). Google ships the pgaudit extension on every
// AlloyDB version (docs.cloud.google.com/alloydb/docs/reference/extensions,
// read 2026-11-29: "1.6.1 (PostgreSQL 14) 1.7 (PostgreSQL 15) 16.0
// (PostgreSQL 16) 17.0 (PostgreSQL 17)") and loads it once the instance's
// alloydb.enable_pgaudit flag is on, which restarts the instance
// (pgaudit/enable-audit). The PostgreSQL images CloudSQLVersionImages
// names have no pgaudit, so a server with the flag on runs an image built
// here from that image, pinned by digest, with pgAudit's source release of
// the same version, pinned by hash, compiled into it. pgAudit is under the
// PostgreSQL licence (its LICENSE file), as the server is.

// PgAuditRelease is the pgAudit source release one PostgreSQL major
// version is built with.
type PgAuditRelease struct {
	// Version is pgAudit's release tag, which is also the extension's
	// default_version (pgaudit.control) but for 1.7.0's, "1.7".
	Version string
	// SHA256 is the hash of GitHub's archive of the tag.
	SHA256 string
}

// AlloyDBPgAuditReleases are the releases, by database version: the
// versions Google lists for AlloyDB.
var AlloyDBPgAuditReleases = map[string]PgAuditRelease{
	"POSTGRES_14": {"1.6.1", "fa5f453876ff94ff03ade88f3239ba1104e0e3bb05b41442b01a66a38175a2ea"},
	"POSTGRES_15": {"1.7.0", "8f4a73e451c88c567e516e6cba7dc1e23bc91686bb6f1f77f8f3126d428a8bd8"},
	"POSTGRES_16": {"16.0", "d53ef985f2d0b15ba25c512c4ce967dce07b94fd4422c95bd04c4c1a055fe738"},
	"POSTGRES_17": {"17.0", "7d0d08d030275d525f36cd48b38c6455f1023da863385badff0cec44965bfd8c"},
	// PostgreSQL 18's pgAudit (#2286): 18.0, the release for 18.
	"POSTGRES_18": {"18.0", "988e8afeda320ebe0a3e632ef6b6bce5d3a08346c2e100a173a585c9521d1fa5"},
}

// PgAuditDockerfile builds pgAudit into a PostgreSQL image: BASE is the
// image, PGAUDIT_VERSION and PGAUDIT_SHA256 the release. The source is
// checked against its hash before it is built; the build tools are
// removed after, so the image adds pgaudit.so and its extension files.
// LLVM bitcode is not built (with_llvm=no): JIT inlining of pgAudit's
// functions is all that leaves out. pgaudit is marked trusted, so that
// alloydbsuperuser's members create it, as the extensions image's are
// (#2311).
const PgAuditDockerfile = `ARG BASE=postgres
FROM ${BASE}
ARG PGAUDIT_VERSION
ARG PGAUDIT_SHA256
RUN set -eux; \
    apk add --no-cache --virtual .pgaudit-build build-base openssl-dev krb5-dev; \
    for i in 1 2 3; do wget -q -T 60 -O /tmp/pgaudit.tar.gz "https://github.com/pgaudit/pgaudit/archive/refs/tags/${PGAUDIT_VERSION}.tar.gz" && break; rm -f /tmp/pgaudit.tar.gz; sleep $((i * 10)); done; \
    echo "${PGAUDIT_SHA256}  /tmp/pgaudit.tar.gz" | sha256sum -c -; \
    mkdir /tmp/pgaudit; \
    tar -xzf /tmp/pgaudit.tar.gz -C /tmp/pgaudit --strip-components=1; \
    make -C /tmp/pgaudit USE_PGXS=1 with_llvm=no install; \
    ctl="$(pg_config --sharedir)/extension/pgaudit.control"; sed -i '/^ *trusted *=/d' "$ctl"; echo "trusted = true" >> "$ctl"; \
    rm -rf /tmp/pgaudit /tmp/pgaudit.tar.gz; \
    apk del --no-network .pgaudit-build
`

// AlloyDBPgAuditBuild is what builds version's pgAudit image from the
// version's image: its tag, base image and build arguments; ok is false
// for a version with none.
func AlloyDBPgAuditBuild(version string) (tag, base string, args []string, ok bool) {
	return AlloyDBPgAuditBuildFrom(version, CloudSQLVersionImages[version])
}

// AlloyDBPgAuditBuildFrom is AlloyDBPgAuditBuild's over base, the
// version's image or its extensions image (AlloyDBExtBuild, #2302).
func AlloyDBPgAuditBuildFrom(version, base string) (tag, _ string, args []string, ok bool) {
	rel, ok := AlloyDBPgAuditReleases[version]
	if !ok || base == "" || CloudSQLVersionImages[version] == "" {
		return "", "", nil, false
	}
	args = []string{"BASE=" + base, "PGAUDIT_VERSION=" + rel.Version, "PGAUDIT_SHA256=" + rel.SHA256}
	h := sha256.New()
	h.Write([]byte(PgAuditDockerfile))
	for _, a := range args {
		h.Write([]byte{0})
		h.Write([]byte(a))
	}
	major := strings.TrimPrefix(version, "POSTGRES_")
	// dev.local/, which the cluster's nodes take from the images loaded
	// into them, as Knative does (images.LocalPrefix).
	tag = "dev.local/cloudburrow-alloydb-postgres:" + major + "-pgaudit" + rel.Version + "-" + hex.EncodeToString(h.Sum(nil))[:12]
	return tag, base, args, true
}

// AlloyDBPgAuditSet is whether an instance's flags set
// alloydb.enable_pgaudit, on or off: its server then preloads pgaudit
// either way. Turned off, "audit logging stops immediately, while the
// applied pgAudit settings ... are saved" (pgaudit/disable-audit): a
// database that made the extension keeps its event triggers, which need
// the library loaded, so the server keeps it, and the collector drops its
// records (alloydb's audit sink) while the flag is off.
func AlloyDBPgAuditSet(flags []SQLInstanceFlag) bool {
	for _, f := range flags {
		if f.Name == "alloydb.enable_pgaudit" {
			return true
		}
	}
	return false
}

// WithAlloyDBPgAudit runs b, a PostgreSQL server, from image, a build of
// AlloyDBPgAuditBuild's, with pgaudit preloaded after whatever its
// arguments preload (Google sets shared_preload_libraries itself:
// "you don't need to set shared_preload_libraries", reference/extensions).
// image "" keeps b's image: an AlloyDB Omni server's, which has pgaudit.
func WithAlloyDBPgAudit(b Backend, image string) Backend {
	if image != "" {
		b.Image, b.PullPolicy = image, "Never"
	}
	preload := []string{}
	var args []string
	for i := 0; i < len(b.Args); i++ {
		if b.Args[i] == "-c" && i+1 < len(b.Args) {
			if v, ok := strings.CutPrefix(b.Args[i+1], "shared_preload_libraries="); ok {
				preload = preload[:0]
				for _, l := range strings.Split(strings.Trim(v, `'"`), ",") {
					if l = strings.TrimSpace(l); l != "" {
						preload = append(preload, l)
					}
				}
				i++
				continue
			}
		}
		args = append(args, b.Args[i])
	}
	have := false
	for _, l := range preload {
		have = have || l == "pgaudit"
	}
	if !have {
		preload = append(preload, "pgaudit")
	}
	if len(args) == 0 {
		args = []string{"postgres"}
	}
	b.Args = append(args, "-c", "shared_preload_libraries="+strings.Join(preload, ","))
	return b
}
