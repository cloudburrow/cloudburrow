package components

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// plv8 and RDKit's cartridge on AlloyDB's PostgreSQL engine (#2315).
// Google's extensions page (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-12-01) lists "plv8 | 3.2.3 | Provides a
// procedural language for enabling JavaScript" and "rdkit | 4.8.0 |
// Provides functions for comparing, manipulating, and identifying
// molecular structures", one version each, with no flag, on every
// instance, created by alloydbsuperuser's members as the page's others
// are. So every PostgreSQL-engine server's PostGIS image
// (AlloyDBPostGISBuild) has an image built over it with both, which the
// server runs.
//
// plv8 is upstream's 3.2.3 release, pinned by hash. Its own build
// compiles V8 from source (deps/v8-cmake), which takes hours and does not
// build on musl; the images are alpine. So it is compiled against the V8
// alpine's nodejs-libs package ships as libnode (V8 13.6, built with
// pointer compression and the sandbox off, as V8's headers default to),
// with -lnode for V8's libraries: the same V8 API, a few releases past the
// 11.x 3.2.3 vendors. The changes that takes are made by sed in the
// Dockerfile, each of them a later V8's or PostgreSQL's rename, not a
// change of behaviour: GetInternalField returns a Local<Data> since V8 12
// (.As<v8::Value>()); ScriptOrigin takes no isolate since V8 12;
// ArrayBuffer::Allocator::Reallocate, which V8 never called, is gone since
// V8 13; and PostgreSQL 18's TupleDesc has no attrs array, read with
// TupleDescAttr as plv8's own commit b468dd7 (3.2.4) does. PostgreSQL 14's
// and 15's numeric.h define DatumGetNumeric as a cast to Numeric, which
// after plv8_type.cc's "using namespace v8" is ambiguous with V8's
// v8::Numeric, so the macro is redefined there to cast to ::Numeric
// (PostgreSQL 16 makes it an inline function). The
// v8-version-string.h node does not install is written from
// v8-version.h. plv8 3.2.3's own regression suite on PostgreSQL 18 built
// this way passed 26 of 27 on its first run (show's expected output
// differed) and 27 of 27 on the next.
//
// rdkit is RDKit's cartridge from RDKit's Release_2025_09_6, the last
// release of the series whose rdkit.control is 4.8.0 first, pinned by
// hash, built with InChI (1.07.3, which RDKit's CMake downloads and checks
// by MD5), the Avalon toolkit and CommonChem JSON as RDKit's own cartridge
// builds are, and statically linked (RDK_PGSQL_STATIC). Only the cartridge
// target and the libraries it links are compiled; Cairo, FreeType,
// CoordGen, MAEParser, the 3D descriptors and the other optional parts the
// cartridge does not link are off.
//
// Licences: plv8 is under the PostgreSQL licence, V8 BSD-3-Clause, node's
// libnode MIT (with the ICU, OpenSSL, c-ares, nghttp2, brotli, zstd,
// simdjson, simdutf and ada libraries it links, each permissive), RDKit
// and the Avalon toolkit BSD-3-Clause, InChI MIT, RingDecomposerLib
// BSD-3-Clause, better-enums BSD-2-Clause and Boost the Boost licence. No
// GPL, LGPL or AGPL code is compiled or installed by this image's build.
// The sources are downloaded and compiled into a local image on the
// machine, as alpine's packages are installed into it; none of them is in
// this repository.
//
// RDKit's libraries do not depend on the PostgreSQL version, and compiling
// them takes longer than anything else here (5.5 minutes with 4 jobs on an
// M-series Mac, more on a CI runner, whose 15-minute jobs also load and
// save images), so they are an image of their own, built once a
// machine (AlloyDBRDKitBuild): RDKit's build tree at /opt/rdkit, its
// libraries built and its object files removed. CI builds it in steps
// that each continue the last for a time budget (AlloyDBRDKitStepBuild),
// each a job under 15 minutes; an instance builds it in one step. Each
// version's image then compiles only the cartridge's 13 sources against
// that version's headers, with the tree mounted for the build and not
// copied into the image, and plv8.
//
// That build is an image of its own over the PostGIS image, so that a
// failed one leaves the server on the PostGIS image with the others, and
// it is reused, by its tag's hash, wherever it is built.

var (
	plv8Release  = ExtRelease{"plv8/plv8", "v3.2.3", "48d86c27148a1d13998d6ebcf850d9153622cc0481efd379560ea8a243be1d1c"}
	rdkitRelease = ExtRelease{"rdkit/rdkit", "Release_2025_09_6", "57b92e8f47d9dbd559bd808d5cf6c48a628bc36118bc35b832a35e2ca8a0c7a1"}
)

// AlloyDBPLV8RDKitVersions are the extension versions (pg_extension's
// extversion after CREATE EXTENSION) the plv8 and rdkit image adds, the
// same on every version Google lists.
var AlloyDBPLV8RDKitVersions = map[string]string{"plv8": "3.2.3", "rdkit": "4.8.0"}

// rdkitCMake configures RDKit's build of the cartridge and the libraries it
// links: InChI, Avalon and CommonChem JSON as RDKit's own cartridge builds
// have them, the optional parts the cartridge does not link off.
const rdkitCMake = `cmake -DCMAKE_BUILD_TYPE=Release -DRDK_BUILD_PGSQL=ON -DRDK_PGSQL_STATIC=ON -DRDK_INSTALL_INTREE=OFF \
          -DRDK_BUILD_PYTHON_WRAPPERS=OFF -DRDK_BUILD_CPP_TESTS=OFF -DRDK_TEST_MULTITHREADED=OFF -DRDK_BUILD_CONTRIB=OFF \
          -DRDK_BUILD_INCHI_SUPPORT=ON -DRDK_BUILD_AVALON_SUPPORT=ON -DRDK_BUILD_MOLINTERCHANGE_SUPPORT=ON \
          -DRDK_BUILD_CAIRO_SUPPORT=OFF -DRDK_BUILD_FREETYPE_SUPPORT=OFF -DRDK_BUILD_COORDGEN_SUPPORT=OFF -DRDK_BUILD_MAEPARSER_SUPPORT=OFF \
          -DRDK_BUILD_DESCRIPTORS3D=OFF -DRDK_BUILD_CHEMDRAW_SUPPORT=OFF -DRDK_BUILD_PUBCHEMSHAPE_SUPPORT=OFF -DRDK_BUILD_YAEHMOP_SUPPORT=OFF \
          -DRDK_BUILD_XYZ2MOL_SUPPORT=OFF -DRDK_BUILD_FREESASA_SUPPORT=OFF -DRDK_BUILD_SLN_SUPPORT=OFF -DRDK_OPTIMIZE_POPCNT=OFF \
          -DRDK_USE_BOOST_STACKTRACE=OFF -DRDK_INSTALL_STATIC_LIBS=OFF -DRDK_INSTALL_DEV_COMPONENT=OFF ..`

// rdkitBuildDeps are the alpine packages RDKit's build needs, in the
// libraries' image and in each version's cartridge build alike, so that
// both compile against the same headers.
const rdkitBuildDeps = "build-base cmake git bash boost-dev catch2-3 zlib-dev linux-headers"

// AlloyDBRDKitStepDockerfile builds RDKit's libraries into BASE, a
// PostgreSQL image (whose pg_config the configuration reads; the
// libraries do not use it), or continues the build in BASE, an image this
// built before, for BUDGET seconds, or to the end when BUDGET is 0. The
// release is checked against its hash and its cartridge's version before
// it is configured. make runs in a session of its own that the budget's
// end terminates (SIGTERM: a non-interactive shell starts background jobs
// with SIGINT ignored), which stops the compilers too and makes make
// delete the targets it was making, so the next step's make
// continues from the files built. Once make has built every library and
// the cartridge (it exits 0 within the budget, or BUDGET is 0 and it does
// not fail, which fails the build), the object files are removed and
// /opt/rdkit/build/.complete marks it. make runs at most 4 jobs: each of
// RDKit's compilers takes up to about 1.5 GB, and 8 of them pushed a
// 24 GB Docker VM shared with other work into swap.
const AlloyDBRDKitStepDockerfile = `ARG BASE=postgres
FROM ${BASE}
ARG RDKIT_URL
ARG RDKIT_SHA256
ARG BUDGET=0
RUN set -eux; \
    if [ ! -d /opt/rdkit/build ]; then \
      apk add --no-cache ` + rdkitBuildDeps + `; \
      for i in 1 2 3; do wget -q -T 60 -O /tmp/rdkit.tar.gz "$RDKIT_URL" && break; rm -f /tmp/rdkit.tar.gz; sleep $((i * 10)); done; echo "$RDKIT_SHA256  /tmp/rdkit.tar.gz" | sha256sum -c -; \
      mkdir /opt/rdkit; tar -xzf /tmp/rdkit.tar.gz -C /opt/rdkit --strip-components=1; rm /tmp/rdkit.tar.gz; \
      grep -q "^default_version = '4.8.0'" /opt/rdkit/Code/PgSQL/rdkit/rdkit.control; \
      mkdir /opt/rdkit/build; cd /opt/rdkit/build; \
      ` + rdkitCMake + `; \
    fi; \
    cd /opt/rdkit/build; \
    jobs="$(nproc)"; if [ "$jobs" -gt 4 ]; then jobs=4; fi; \
    done=0; \
    if [ "$BUDGET" -gt 0 ]; then \
      setsid make -j"$jobs" rdkit & pid=$!; \
      ( sleep "$BUDGET"; kill -TERM -"$pid" 2>/dev/null ) & timer=$!; \
      if wait "$pid"; then done=1; fi; \
      kill "$timer" 2>/dev/null || true; \
    else \
      make -j"$jobs" rdkit; done=1; \
    fi; \
    if [ "$done" = 1 ]; then \
      find /opt/rdkit/build -name '*.o' -delete; \
      rm -rf /opt/rdkit/Docs /opt/rdkit/rdkit /opt/rdkit/Contrib /opt/rdkit/Regress; \
      touch /opt/rdkit/build/.complete; \
    fi
`

// AlloyDBRDKitDockerfile is RDKit's libraries' image: STEP's /opt/rdkit,
// complete, alone.
const AlloyDBRDKitDockerfile = `ARG STEP=scratch
FROM ${STEP} AS step
RUN test -f /opt/rdkit/build/.complete
FROM scratch
COPY --from=step /opt/rdkit /opt/rdkit
`

// alloyDBRDKitArgs are the step builds' arguments but the budget.
func alloyDBRDKitArgs() []string {
	return []string{"BASE=" + CloudSQLImage, "RDKIT_URL=" + rdkitRelease.URL(), "RDKIT_SHA256=" + rdkitRelease.SHA256}
}

func alloyDBRDKitHash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// AlloyDBRDKitStepBuild is what builds or continues RDKit's libraries'
// build: its tag, the same for every step, and its arguments, given the
// image to continue ("" to start) and the budget in seconds (0: to the
// end).
func AlloyDBRDKitStepBuild(from string, budget int) (tag string, args []string) {
	args = alloyDBRDKitArgs()
	tag = "dev.local/cloudburrow-alloydb-rdkit-step:" + alloyDBRDKitHash(append([]string{AlloyDBRDKitStepDockerfile}, args...)...)
	if from != "" {
		args[0] = "BASE=" + from
	}
	return tag, append(args, "BUDGET="+strconv.Itoa(budget))
}

// AlloyDBRDKitBuild is what builds RDKit's libraries' image from step, the
// step image that completed them (AlloyDBRDKitStepBuild): its tag, which
// names the release, and its arguments. The tag does not depend on step,
// so that the image built in CI's steps and an instance's one are the
// same.
func AlloyDBRDKitBuild(step string) (tag string, args []string) {
	stepTag, _ := AlloyDBRDKitStepBuild("", 0)
	rel := strings.ReplaceAll(strings.TrimPrefix(rdkitRelease.Tag, "Release_"), "_", ".")
	return "dev.local/cloudburrow-alloydb-rdkit:" + rel + "-" + alloyDBRDKitHash(AlloyDBRDKitDockerfile, stepTag), []string{"STEP=" + step}
}

// AlloyDBPLV8RDKitDockerfile builds plv8 and RDKit's cartridge into BASE,
// a PostGIS image, with RDKIT, RDKit's libraries' image
// (AlloyDBRDKitBuild), mounted at /opt/rdkit for the build: the
// cartridge's object files are compiled against BASE's PostgreSQL headers
// (at the same paths in every version's image, as the build tree's
// makefiles name them) and linked with the libraries (make's rdkit/fast,
// which does not rebuild them), then installed. plv8's release is checked
// against its hash before it is built. Nothing is built with LLVM bitcode
// (with_llvm=no). After the build the shared libraries the installed
// modules link (scanelf), libnode among them, are kept as alpine packages
// and the build tools removed. Both control files are marked trusted, as
// the extensions image marks the page's others (#2311), so that
// alloydbsuperuser's members create them; plv8's language is a trusted
// one.
const AlloyDBPLV8RDKitDockerfile = `ARG BASE=postgres
ARG RDKIT=scratch
FROM ${RDKIT} AS rdkit
FROM ${BASE}
ARG PLV8_URL
ARG PLV8_SHA256
RUN --mount=type=bind,from=rdkit,source=/opt/rdkit,target=/opt/rdkit,rw set -eux; \
    apk add --no-cache --virtual .alloydb-plv8rdkit-build nodejs-dev ` + rdkitBuildDeps + `; \
    fetch() { for i in 1 2 3; do wget -q -T 60 -O "/tmp/$1.tar.gz" "$2" && break; rm -f "/tmp/$1.tar.gz"; sleep $((i * 10)); done; echo "$3  /tmp/$1.tar.gz" | sha256sum -c -; mkdir "/tmp/$1"; tar -xzf "/tmp/$1.tar.gz" -C "/tmp/$1" --strip-components=1; rm "/tmp/$1.tar.gz"; }; \
    fetch plv8 "$PLV8_URL" "$PLV8_SHA256"; \
    cd /tmp/plv8; \
    grep -q '^PLV8_VERSION = 3.2.3$' Makefile; \
    sed -i -e 's/^all: v8 \$(OBJS)/all: $(OBJS)/' -e 's/^plv8_config.h plv8.so: v8$//' \
      -e 's/^SHLIB_LINK += -lv8_base_without_compiler.*/SHLIB_LINK += -lnode/' \
      -e 's|^CCFLAGS += -Ideps/v8-cmake/v8/include -std=c++17|CCFLAGS += -I/usr/include/node -I/tmp/plv8/v8inc|' \
      -e 's/-std=c++17/-std=c++20/g' Makefile; \
    mkdir v8inc; \
    printf '%s\n' '#include <v8-version.h>' '#define PLV8_S(x) #x' '#define PLV8_SX(x) PLV8_S(x)' \
      '#define V8_VERSION_STRING PLV8_SX(V8_MAJOR_VERSION) "." PLV8_SX(V8_MINOR_VERSION) "." PLV8_SX(V8_BUILD_NUMBER) "." PLV8_SX(V8_PATCH_LEVEL)' \
      > v8inc/v8-version-string.h; \
    sed -i 's/GetInternalField(\([^()]*\))/GetInternalField(\1).As<v8::Value>()/g' plv8.h plv8.cc plv8_func.cc plv8_type.cc; \
    sed -i '/Reallocate(void \*data, size_t old_length, size_t new_length) final;/d' plv8_allocator.h; \
    sed -i '/^void\* ArrayAllocator::Reallocate/,/^}/d' plv8_allocator.cc; \
    sed -i 's/v8::ScriptOrigin origin(isolate, name);/v8::ScriptOrigin origin(name);/' plv8.cc; \
    sed -i 's/m_tupdesc->attrs\[c\]\./TupleDescAttr(m_tupdesc, c)->/g' plv8.cc; \
    printf '%s\n' '#ifdef DatumGetNumeric' '#undef DatumGetNumeric' '#define DatumGetNumeric(X) ((::Numeric) PG_DETOAST_DATUM(X))' '#endif' > /tmp/plv8-numeric.h; \
    sed -i '/^using namespace v8;$/r /tmp/plv8-numeric.h' plv8_type.cc; \
    grep -q '(::Numeric)' plv8_type.cc; \
    make -j"$(nproc)" with_llvm=no; \
    make install with_llvm=no; \
    cd /; rm -rf /tmp/plv8; \
    test -f /opt/rdkit/build/.complete; \
    rm -f /opt/rdkit/build/Code/PgSQL/rdkit/librdkit.so; \
    find /opt/rdkit/build/Code/PgSQL/rdkit -name '*.o' -delete; \
    make -C /opt/rdkit/build/Code/PgSQL/rdkit -j"$(nproc)" rdkit/fast; \
    sh /opt/rdkit/build/Code/PgSQL/rdkit/pgsql_install.sh; \
    runDeps="$(scanelf --needed --nobanner --format '%n#p' --recursive "$(pg_config --pkglibdir)" "$(pg_config --bindir)" | tr ',' '\n' | sort -u | awk 'system("[ -e /usr/local/lib/" $1 " ]") == 0 { next } { print "so:" $1 }')"; \
    apk add --no-cache --virtual .alloydb-plv8rdkit-run $runDeps; \
    apk del --no-network .alloydb-plv8rdkit-build; \
    ext="$(pg_config --sharedir)/extension"; \
    grep -q "^default_version = '3.2.3'" "$ext/plv8.control"; \
    grep -q "^default_version = '4.8.0'" "$ext/rdkit.control"; \
    for e in plv8 rdkit; do \
      ctl="$ext/$e.control"; sed -i '/^ *trusted *=/d' "$ctl"; echo "trusted = true" >> "$ctl"; \
    done
`

// AlloyDBPLV8RDKitBuild is what builds version's plv8 and rdkit image over
// base, its PostGIS image (AlloyDBPostGISBuild), with rdkit, RDKit's
// libraries' image (AlloyDBRDKitBuild): its tag and build arguments; ok is
// false for a version with none. The tag keeps base's ":<major>-ext-",
// which images built over it name (AlloyDBMLBuild).
func AlloyDBPLV8RDKitBuild(version, base, rdkit string) (tag string, args []string, ok bool) {
	if _, ok := AlloyDBPgRoutingReleases[version]; !ok || base == "" || rdkit == "" {
		return "", nil, false
	}
	args = []string{"BASE=" + base, "RDKIT=" + rdkit, "PLV8_URL=" + plv8Release.URL(), "PLV8_SHA256=" + plv8Release.SHA256}
	major := strings.TrimPrefix(version, "POSTGRES_")
	tag = "dev.local/cloudburrow-alloydb-postgres:" + major + "-ext-plv8rdkit-" + alloyDBRDKitHash(append([]string{AlloyDBPLV8RDKitDockerfile}, args...)...)
	return tag, args, true
}
