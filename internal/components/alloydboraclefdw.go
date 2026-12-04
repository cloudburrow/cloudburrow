package components

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// oracle_fdw 1.2 on AlloyDB's PostgreSQL engine, opt-in (#2316).
//
// Google's extensions page (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-12-01) lists oracle_fdw at version 1.2, with no
// database flag, and says "Clusters running on N2 machine types use an
// Oracle 21c client" and that the C4A machine series "utilizes a stable
// Oracle 19c client". oracle_fdw's 2.x releases all make extension version
// 1.2 (oracle_fdw.control's default_version); the image builds the latest,
// 2.9.0, from its GitHub archive pinned by hash (PostgreSQL licence).
//
// oracle_fdw compiles against Oracle Instant Client's SDK headers and links
// its libclntsh, which is under Oracle's licence terms
// (OracleInstantClientTermsURL). Only the end user may accept them, so
// this image is built only for a cluster whose record says who accepted
// (internal/service/alloydb's oracle.go): the Dockerfile downloads Instant
// Client's Basic and SDK ZIPs from Oracle, each pinned by version and the
// SHA256 Oracle's download page lists, at build time on the user's
// machine. Nothing of Instant Client is in this repository, which has only
// the archives' addresses and hashes, and CloudBurrow's tests and CI never
// build this image. As Google's clients, x86-64 servers get Instant Client
// 21 (N2's) and Arm servers 19 (C4A's; Oracle publishes no 21 for
// linux/arm64).
//
// Instant Client is built for glibc; the server images are alpine's (musl).
// The image adds alpine's gcompat (glibc's ABI over musl) and libc6-compat
// (glibc's library names), libaio and libnsl, which Instant Client needs,
// and links oracle_fdw against libgcompat ahead of libclntsh, so the
// glibc-only symbols libclntsh names resolve when PostgreSQL loads
// oracle_fdw. musl's ldd resolves the installed library's dependencies at
// build time: a missing library, or a symbol of Instant Client's that does
// not resolve, fails the build (the server's own symbols, which every
// extension library leaves to the postgres executable, are passed over),
// and the server keeps its image without oracle_fdw. The library path is musl's
// path file, so the server needs no LD_LIBRARY_PATH. UNVERIFIED
// (docs/gaps.md): no build of this image has been run, as that would
// download Instant Client; the behaviour of oracle_fdw against an Oracle
// database is therefore not tested here.

// InstantClientZip is one of Oracle's Instant Client ZIPs: its address and
// the SHA256 Oracle's download page lists.
type InstantClientZip struct {
	URL, SHA256 string
}

// InstantClientRelease is an Instant Client release's Basic and SDK ZIPs.
type InstantClientRelease struct {
	Version    string
	Basic, SDK InstantClientZip
}

// AlloyDBInstantClient are the Instant Client releases the oracle_fdw
// image downloads, by Docker architecture: 21 on amd64 (Google's N2
// client), 19 on arm64 (its C4A client). Addresses and SHA256 from
// Oracle's pages (oracle.com/database/technologies/instant-client/
// linux-x86-64-downloads.html and linux-arm-aarch64-downloads.html, read
// 2026-12-01).
var AlloyDBInstantClient = map[string]InstantClientRelease{
	"amd64": {"21.24.0.0.0",
		InstantClientZip{"https://download.oracle.com/otn_software/linux/instantclient/2124000/instantclient-basic-linux.x64-21.24.0.0.0dbru.zip",
			"e384447b08e8242b80b3f225703312e66c8fd522e1450c93f774b9545744d87e"},
		InstantClientZip{"https://download.oracle.com/otn_software/linux/instantclient/2124000/instantclient-sdk-linux.x64-21.24.0.0.0dbru.zip",
			"47224bbdc42c120528079a08e5463f3b9ab53d6dfa2626ab01fde309969ff44a"}},
	"arm64": {"19.33.0.0.0",
		InstantClientZip{"https://download.oracle.com/otn_software/linux/instantclient/1933000/instantclient-basic-linux.arm64-19.33.0.0.0dbru.zip",
			"38d2151b5201630f1eb357a75f3f62e20b4de8407ec2e95d9c9a7be4257ce056"},
		InstantClientZip{"https://download.oracle.com/otn_software/linux/instantclient/1933000/instantclient-sdk-linux.arm64-19.33.0.0.0dbru.zip",
			"1a54db2d04da848d130cb6e6c2a56d6f79638838b44bddf3adc43fc364b7b0a8"}},
}

// OracleInstantClientTermsURL is Oracle's licence terms for Instant
// Client, as its download pages link them.
const OracleInstantClientTermsURL = "https://www.oracle.com/downloads/licenses/instant-client-lic.html"

var oracleFDWRelease = ExtRelease{"laurenz/oracle_fdw", "ORACLE_FDW_2_9_0", "e4392ad019994461d4278d6580398890aeb5250488815b97feca5e51e2523d97"}

// AlloyDBOracleFDWVersion is oracle_fdw's extversion after CREATE
// EXTENSION: Google's.
const AlloyDBOracleFDWVersion = "1.2"

// AlloyDBOracleFDWDockerfile builds oracle_fdw into BASE, a server image
// (an extensions, PostGIS, pgAudit or google_ml_integration image, or the
// version's own). Instant Client's ZIPs for the build's architecture
// (ORACLE_IC_AMD64 or ORACLE_IC_ARM64, "basic=URL@SHA256 sdk=URL@SHA256")
// are each checked against their hash, unpacked into /opt/oracle, and the
// SDK removed after oracle_fdw is built; the library's path is added to
// musl's path file; ldd checks that the installed oracle_fdw links
// libclntsh with every Instant Client symbol resolved; its control file is
// marked trusted, as the page's other extensions are (#2311), so
// alloydbsuperuser's members create it.
const AlloyDBOracleFDWDockerfile = `ARG BASE=postgres
FROM ${BASE}
ARG ORACLE_IC_AMD64
ARG ORACLE_IC_ARM64
ARG ORACLE_FDW_URL
ARG ORACLE_FDW_SHA256
RUN set -eux; \
    arch="$(apk --print-arch)"; \
    case "$arch" in x86_64) ic="$ORACLE_IC_AMD64" ;; aarch64) ic="$ORACLE_IC_ARM64" ;; *) echo "no Oracle Instant Client for $arch" >&2; exit 1 ;; esac; \
    test -n "$ic"; \
    apk add --no-cache gcompat libc6-compat libaio libnsl; \
    [ -e /usr/lib/libnsl.so.1 ] || ln -s "$(basename "$(ls /usr/lib/libnsl.so.* | head -n 1)")" /usr/lib/libnsl.so.1; \
    apk add --no-cache --virtual .alloydb-oraclefdw-build build-base unzip openssl-dev krb5-dev zlib-dev readline-dev lz4-dev zstd-dev libxml2-dev libxslt-dev icu-dev linux-headers; \
    mkdir -p /opt/oracle; \
    for z in $ic; do \
      n="${z%%=*}"; r="${z#*=}"; u="${r%@*}"; h="${r##*@}"; \
      for i in 1 2 3; do wget -q -T 60 -O "/tmp/ic-$n.zip" "$u" && break; rm -f "/tmp/ic-$n.zip"; sleep $((i * 10)); done; echo "$h  /tmp/ic-$n.zip" | sha256sum -c -; \
      unzip -q -o "/tmp/ic-$n.zip" -d /opt/oracle; rm "/tmp/ic-$n.zip"; \
    done; \
    home="$(ls -d /opt/oracle/instantclient_*)"; test -f "$home/sdk/include/oci.h"; \
    [ -e "$home/libclntsh.so" ] || ln -s "$(basename "$(ls "$home"/libclntsh.so.* | sort -V | tail -n 1)")" "$home/libclntsh.so"; \
    path="/etc/ld-musl-$arch.path"; [ -f "$path" ] || printf '/lib\n/usr/local/lib\n/usr/lib\n' > "$path"; echo "$home" >> "$path"; \
    for i in 1 2 3; do wget -q -T 60 -O /tmp/oracle_fdw.tar.gz "$ORACLE_FDW_URL" && break; rm -f /tmp/oracle_fdw.tar.gz; sleep $((i * 10)); done; echo "$ORACLE_FDW_SHA256  /tmp/oracle_fdw.tar.gz" | sha256sum -c -; \
    mkdir /tmp/oracle_fdw; tar -xzf /tmp/oracle_fdw.tar.gz -C /tmp/oracle_fdw --strip-components=1; rm /tmp/oracle_fdw.tar.gz; \
    make -C /tmp/oracle_fdw -j"$(nproc)" ORACLE_HOME="$home" with_llvm=no SHLIB_LINK="-L$home -Wl,--no-as-needed -lgcompat -lclntsh -Wl,-rpath,$home"; \
    make -C /tmp/oracle_fdw ORACLE_HOME="$home" with_llvm=no install; \
    lib="$(pg_config --pkglibdir)/oracle_fdw.so"; out="$(ldd "$lib" 2>&1 || true)"; echo "$out"; \
    echo "$out" | grep -q 'libclntsh'; \
    if echo "$out" | grep -E 'Error (loading|relocating)|not found' | grep -v -F "Error relocating $lib: "; then exit 1; fi; \
    ctl="$(pg_config --sharedir)/extension/oracle_fdw.control"; \
    grep -q "^default_version = '1.2'$" "$ctl"; sed -i '/^ *trusted *=/d' "$ctl"; echo "trusted = true" >> "$ctl"; \
    rm -rf /tmp/oracle_fdw "$home/sdk"; \
    apk del --no-network .alloydb-oraclefdw-build
`

// instantClientArg is ORACLE_IC_*'s value for r.
func instantClientArg(r InstantClientRelease) string {
	return "basic=" + r.Basic.URL + "@" + r.Basic.SHA256 + " sdk=" + r.SDK.URL + "@" + r.SDK.SHA256
}

// AlloyDBOracleFDWBuild is what builds version's oracle_fdw image over
// base, the image the server would run without it: its tag and build
// arguments; ok is false without a base or a version AlloyDB serves. Only
// a cluster under the user's acceptance of Oracle Instant Client's terms
// is ever built with it (cmd/cloudburrow's alloydboracle.go).
func AlloyDBOracleFDWBuild(version, base string) (tag string, args []string, ok bool) {
	if base == "" || CloudSQLVersionImages[version] == "" || !strings.HasPrefix(version, "POSTGRES_") {
		return "", nil, false
	}
	args = []string{"BASE=" + base,
		"ORACLE_IC_AMD64=" + instantClientArg(AlloyDBInstantClient["amd64"]),
		"ORACLE_IC_ARM64=" + instantClientArg(AlloyDBInstantClient["arm64"]),
		"ORACLE_FDW_URL=" + oracleFDWRelease.URL(), "ORACLE_FDW_SHA256=" + oracleFDWRelease.SHA256}
	h := sha256.New()
	h.Write([]byte(AlloyDBOracleFDWDockerfile))
	for _, a := range args {
		h.Write([]byte{0})
		h.Write([]byte(a))
	}
	major := strings.TrimPrefix(version, "POSTGRES_")
	tag = "dev.local/cloudburrow-alloydb-postgres:" + major + "-oraclefdw" + AlloyDBOracleFDWVersion + "-" + hex.EncodeToString(h.Sum(nil))[:12]
	return tag, args, true
}
