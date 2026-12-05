package components

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// PostGIS and pgRouting on AlloyDB's PostgreSQL engine (#2310). Google's
// extensions page (docs.cloud.google.com/alloydb/docs/reference/extensions,
// re-read 2026-11-30) lists PostGIS 3.6.4, "PostGIS includes additional
// extensions" postgis, postgis_raster, postgis_sfcgal,
// postgis_tiger_geocoder, postgis_topology, address_standardizer and
// address_standardizer_data_us, and pgRouting "3.3.0 (PostgreSQL 14)
// 3.6.2 (PostgreSQL 15 and later)", with no flag, on every instance. So
// every PostgreSQL-engine server's extensions image (AlloyDBExtBuild) has
// a PostGIS image built over it, which the server runs.
//
// PostGIS is 3.6.4 from OSGeo's release tarball and pgRouting Google's
// release from its GitHub archive, each pinned by hash. Alpine's own
// postgis package is not used: it is 3.6.3 and built for alpine's
// PostgreSQL, not the images' (/usr/local). The libraries PostGIS is
// built with (GEOS, PROJ, GDAL for raster, SFCGAL, JSON-C, protobuf-c,
// PCRE2, libxml2) and Boost for pgRouting are alpine's packages; only the
// shared libraries the built modules link are kept in the image.
//
// Both are under the GPL (PostGIS GPL-2.0-or-later; pgRouting mostly
// GPL-2.0-or-later, partly Boost and MIT), as are alpine's SFCGAL package
// (GPL/LGPL) and the CGAL it links. Their sources are downloaded and
// compiled into a local image on the machine, as alpine's packages are
// installed into it; none of their source or binaries is in this
// repository, which has only this Dockerfile and the releases' addresses
// and hashes.
//
// The build is a separate image so that a PostGIS build that fails
// leaves the server on its extensions image with the others (the build
// takes about 1.5 minutes on an M-series Mac), and it is reused, by its
// tag's hash, wherever it is built.

var (
	postgisRelease = ExtRelease{"postgis/postgis", "3.6.4", "ed8dc6679f1e06f7b113592b04cde2a7e00f1b1e681294c8ca2204058990cec6"}
	// postgisURL is OSGeo's release tarball, which has the generated
	// configure script GitHub's archive of the tag lacks.
	postgisURL = "https://download.osgeo.org/postgis/source/postgis-3.6.4.tar.gz"
)

// AlloyDBPgRoutingReleases are pgRouting's releases by database version:
// the versions Google lists.
var AlloyDBPgRoutingReleases = map[string]ExtRelease{
	"POSTGRES_14": {"pgRouting/pgrouting", "v3.3.0", "a0953d98a2ce7d7162448bc31f17eba1950ce252f7f292a4953e6291237a16dd"},
	"POSTGRES_15": {"pgRouting/pgrouting", "v3.6.2", "f4a1ed79d6f714e52548eca3bb8e5593c6745f1bde92eb5fb858efd8984dffa2"},
	"POSTGRES_16": {"pgRouting/pgrouting", "v3.6.2", "f4a1ed79d6f714e52548eca3bb8e5593c6745f1bde92eb5fb858efd8984dffa2"},
	"POSTGRES_17": {"pgRouting/pgrouting", "v3.6.2", "f4a1ed79d6f714e52548eca3bb8e5593c6745f1bde92eb5fb858efd8984dffa2"},
	"POSTGRES_18": {"pgRouting/pgrouting", "v3.6.2", "f4a1ed79d6f714e52548eca3bb8e5593c6745f1bde92eb5fb858efd8984dffa2"},
}

// AlloyDBPostGISExtensions are the extensions PostGIS's build adds, each
// at PostGIS's version: Google's "PostGIS extensions".
var AlloyDBPostGISExtensions = []string{"postgis", "postgis_raster", "postgis_sfcgal", "postgis_tiger_geocoder", "postgis_topology",
	"address_standardizer", "address_standardizer_data_us"}

// AlloyDBPostGISVersions are the extension versions (pg_extension's
// extversion after CREATE EXTENSION) the PostGIS image of version adds:
// the versions the tests check (test/compat/alloydbpostgis2310_test.go).
func AlloyDBPostGISVersions(version string) map[string]string {
	r, ok := AlloyDBPgRoutingReleases[version]
	if !ok {
		return nil
	}
	v := map[string]string{"pgrouting": strings.TrimPrefix(r.Tag, "v")}
	for _, e := range AlloyDBPostGISExtensions {
		v[e] = postgisRelease.Tag
	}
	return v
}

// AlloyDBPostGISDockerfile builds PostGIS and pgRouting into BASE, an
// extensions image. Each release is checked against its hash before it is
// built. Nothing is built with LLVM bitcode (with_llvm=no). pgRouting's
// CMake files predate CMake 4, which needs CMAKE_POLICY_VERSION_MINIMUM,
// and its sources use int64_t without <cstdint>, which GCC 15's headers no
// longer include for them, so it is compiled with -include cstdint; its
// sources are not changed. After the build, the shared libraries the
// installed modules link (scanelf) are kept as alpine packages and the
// build tools removed. Each extension's control file is marked trusted,
// as the extensions image marks the page's others (#2311), so that
// alloydbsuperuser's members create them.
const AlloyDBPostGISDockerfile = `ARG BASE=postgres
FROM ${BASE}
ARG POSTGIS_URL
ARG POSTGIS_SHA256
ARG PGROUTING_URL
ARG PGROUTING_SHA256
RUN set -eux; \
    apk add --no-cache --virtual .alloydb-postgis-build build-base perl file pcre2-dev geos-dev proj-dev gdal-dev sfcgal-dev json-c-dev protobuf-c-dev libxml2-dev boost-dev cmake linux-headers; \
    fetch() { for i in 1 2 3; do wget -q -T 60 -O "/tmp/$1.tar.gz" "$2" && break; rm -f "/tmp/$1.tar.gz"; sleep $((i * 10)); done; echo "$3  /tmp/$1.tar.gz" | sha256sum -c -; mkdir "/tmp/$1"; tar -xzf "/tmp/$1.tar.gz" -C "/tmp/$1" --strip-components=1; rm "/tmp/$1.tar.gz"; }; \
    fetch postgis "$POSTGIS_URL" "$POSTGIS_SHA256"; \
    cd /tmp/postgis; \
    ./configure --with-pgconfig="$(command -v pg_config)" --with-sfcgal --with-raster --with-topology --with-address-standardizer --with-protobuf --without-interrupt-tests; \
    make -j"$(nproc)" with_llvm=no; \
    make install with_llvm=no; \
    fetch pgrouting "$PGROUTING_URL" "$PGROUTING_SHA256"; \
    mkdir /tmp/pgrouting/build; cd /tmp/pgrouting/build; \
    cmake -DCMAKE_BUILD_TYPE=Release -DWITH_DOC=OFF -DCMAKE_POLICY_VERSION_MINIMUM=3.5 -DCMAKE_CXX_FLAGS="-include cstdint" ..; \
    make -j"$(nproc)"; \
    make install; \
    cd /; \
    rm -rf /tmp/postgis /tmp/pgrouting; \
    runDeps="$(scanelf --needed --nobanner --format '%n#p' --recursive "$(pg_config --pkglibdir)" "$(pg_config --bindir)" | tr ',' '\n' | sort -u | awk 'system("[ -e /usr/local/lib/" $1 " ]") == 0 { next } { print "so:" $1 }')"; \
    apk add --no-cache --virtual .alloydb-postgis-run $runDeps; \
    apk del --no-network .alloydb-postgis-build; \
    ext="$(pg_config --sharedir)/extension"; \
    for e in postgis postgis_raster postgis_sfcgal postgis_tiger_geocoder postgis_topology address_standardizer address_standardizer_data_us pgrouting; do \
      ctl="$ext/$e.control"; test -f "$ctl"; sed -i '/^ *trusted *=/d' "$ctl"; echo "trusted = true" >> "$ctl"; \
    done
`

// AlloyDBPostGISBuild is what builds version's PostGIS image over base,
// its extensions image (AlloyDBExtBuild): its tag and build arguments; ok
// is false for a version with none. The tag keeps base's ":<major>-ext-",
// which images built over it name (AlloyDBMLBuild).
func AlloyDBPostGISBuild(version, base string) (tag string, args []string, ok bool) {
	r, ok := AlloyDBPgRoutingReleases[version]
	if !ok || base == "" {
		return "", nil, false
	}
	args = []string{"BASE=" + base, "POSTGIS_URL=" + postgisURL, "POSTGIS_SHA256=" + postgisRelease.SHA256,
		"PGROUTING_URL=" + r.URL(), "PGROUTING_SHA256=" + r.SHA256}
	h := sha256.New()
	h.Write([]byte(AlloyDBPostGISDockerfile))
	for _, a := range args {
		h.Write([]byte{0})
		h.Write([]byte(a))
	}
	major := strings.TrimPrefix(version, "POSTGRES_")
	tag = "dev.local/cloudburrow-alloydb-postgres:" + major + "-ext-postgis" + postgisRelease.Tag + "-" + hex.EncodeToString(h.Sum(nil))[:12]
	return tag, args, true
}
