# CloudBurrow build and test commands.
#
# `make check` runs what CI runs. Run it before opening a PR.

BINARY      := cloudburrow
PKG         := github.com/cloudburrow/cloudburrow
BIN_DIR     := bin
VERSION     ?= $(shell git describe --tags --match 'v*' --always --dirty 2>/dev/null || echo dev)
COMMIT      ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_DATE  ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

VERSION_PKG := $(PKG)/internal/version
LDFLAGS     := -s -w \
	-X '$(VERSION_PKG).version=$(VERSION)' \
	-X '$(VERSION_PKG).commit=$(COMMIT)' \
	-X '$(VERSION_PKG).date=$(BUILD_DATE)'

# Timeouts are explicit so a hung test fails rather than stalling CI.
TEST_TIMEOUT        ?= 5m
INTEGRATION_TIMEOUT ?= 10m
COMPAT_TIMEOUT      ?= 10m
UPSTREAM_TIMEOUT    ?= 15m
E2E_TIMEOUT         ?= 25m

.DEFAULT_GOAL := help

## help: List available targets
.PHONY: help
help:
	@echo "CloudBurrow targets:"
	@grep -E '^## [a-z-]+:' $(MAKEFILE_LIST) | sed 's/## /  /' | sort

## storage-binaries: Cross-build the Linux storage server the CLI embeds (#514)
# Reproducibly (#2152): the storage image's tag is the binary's content
# hash, so the same sources must give the same bytes whatever the commit,
# worktree or time. -buildvcs=false drops the commit and its time, and an
# empty build ID drops the hash of the flags, which held the build date: with
# them every `make build` gave `up` a new 113 MB image to build. The storage
# server does not link internal/version, so it loses no version string.
STORAGE_LDFLAGS := -s -w -buildid=
# EMBEDDED_ARCHES: the architectures storage-binaries and
# logging-agent-binaries build, both by default; ci.yml's embedded job
# builds one a job (#2730).
EMBEDDED_ARCHES ?= amd64 arm64
.PHONY: storage-binaries
storage-binaries:
	for arch in $(EMBEDDED_ARCHES); do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -buildvcs=false -ldflags "$(STORAGE_LDFLAGS)" \
			-o internal/storageimage/bin/cloudburrow-storage-linux-$$arch ./cmd/cloudburrow-storage || exit 1; \
	done

## logging-agent-binaries: Cross-build the Linux Kubernetes Engine logging agent the CLI embeds (#2100)
.PHONY: logging-agent-binaries
logging-agent-binaries:
	for arch in $(EMBEDDED_ARCHES); do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" \
			-o internal/logagentimage/bin/cloudburrow-logging-agent-linux-$$arch ./cmd/cloudburrow-logging-agent || exit 1; \
	done

## bigquery-binaries: Build the patched Linux BigQuery emulator the CLI embeds, from pinned, checksummed sources (#1061)
# goccy/bigquery-emulator v0.8.1 with CloudBurrow's patches to its SQL
# engine (third_party/bigquery-emulator). About two minutes from an empty Go
# build cache on a 16-core machine; nothing when the inputs are unchanged.
# BQENGINE_FLAGS=-prebuilt builds nothing and fails unless the binaries in
# place were built from these sources: CI builds them once per run (#1087).
BQENGINE_FLAGS ?=
.PHONY: bigquery-binaries
bigquery-binaries:
	go run ./tools/bqengine -out internal/bigqueryimage/bin $(BQENGINE_FLAGS)

## spanner-binaries: Build the patched Linux Spanner emulator the CLI embeds, from source (#2029)
# Google's emulator v1.5.58 and the GoogleSQL it builds, with the patches in
# third_party/spanner-emulator, for SPANNER_ARCH (default: the Docker
# server's), into internal/spannerimage/bin; the next go build embeds it.
# Not part of make build, which fetches the published build instead
# (make spanner-emulator): GoogleSQL alone takes over an hour on 8 Docker
# CPUs. BAZEL_JOBS
# (default 4) bounds the compilers' memory; an interrupted build resumes.
# SPANNER_PATCH_TESTS=1 also runs the patches' C++ regression tests.
SPANNER_ARCH ?= $(shell docker version --format '{{.Server.Arch}}' 2>/dev/null)
.PHONY: spanner-binaries
spanner-binaries:
	bash scripts/spanner-emulator-binaries.sh -arch $(SPANNER_ARCH) $(if $(SPANNER_PATCH_TESTS),-test)

## bigquery-patch-tests: Run the BigQuery emulator patches' regression tests and the patched modules' suites (#1132)
# In the patched copies tools/bqengine writes under
# third_party/bigquery-emulator/build/, which `go test ./...` here does not
# reach. CI runs it on pushes to main only.
BQ_PATCH_TEST_PKGS = \
	github.com/goccy/bigquery-emulator/server/... \
	github.com/goccy/bigquery-emulator/internal/... \
	github.com/goccy/bigquery-emulator/types/... \
	github.com/goccy/googlesqlite/... \
	github.com/goccy/go-googlesql
.PHONY: bigquery-patch-tests
bigquery-patch-tests:
	go run ./tools/bqengine -prepare-only
	# googlesqlite's own CLI (cmd/googlesqlite, internal/cli) is not built into
	# the emulator, and its dependencies are not in this module's go.sum.
	# TZ=UTC: googlesqlite's TestBindDateFromUnixDate and
	# TestParseTimeFormatRoundtrip/unixsec (internal/functions/date, helper)
	# expect UTC and fail in any other local zone, as on a developer's machine.
	# GOOGLESQLITE_TEST_TRACE (#2134): googlesqlite's spec runner logs each
	# case's start and end there; on a failure the cases that never ended are
	# printed, which names a case hung where its own watchdog cannot run.
	cd third_party/bigquery-emulator && : > build/googlesqlite-test-trace.txt && \
		TZ=UTC GOOGLESQLITE_TEST_TRACE=$(CURDIR)/third_party/bigquery-emulator/build/googlesqlite-test-trace.txt \
		GOFLAGS=-mod=readonly GOWORK=off go test -tags http2legacy \
		$$(GOFLAGS=-mod=readonly GOWORK=off go list -e -tags http2legacy $(BQ_PATCH_TEST_PKGS) | grep -v -e '/googlesqlite/cmd/googlesqlite$$' -e '/googlesqlite/internal/cli$$') || { \
		echo "googlesqlite spec cases started and never ended:"; \
		awk '$$1 == "start" { s[$$2] = 1 } $$1 == "end" { delete s[$$2] } END { for (n in s) print "\t" n }' build/googlesqlite-test-trace.txt; \
		exit 1; }

## spanner-emulator: Put the pinned patched Spanner emulator the CLI embeds in place, fetching it (#2392)
# make build's step: without the archive in internal/spannerimage/bin, `up`
# runs Google's stock emulator, so make build fetches the build
# third_party/spanner-emulator/prebuilt.json pins for SPANNER_ARCH
# (scripts/spanner-emulator-fetch.sh, needs gh signed in) or fails naming
# the command. SPANNER_EMULATOR=optional builds without it, with a warning;
# it is the default in GitHub Actions, whose jobs put the archive in place
# themselves (ci.yml's build job, release.yml) or run without it.
SPANNER_EMULATOR ?= $(if $(GITHUB_ACTIONS),optional,fetch)
SPANNER_REPO     ?= cloudburrow/cloudburrow
.PHONY: spanner-emulator
spanner-emulator:
	sh scripts/spanner-emulator-ensure.sh -arch "$(SPANNER_ARCH)" -mode $(SPANNER_EMULATOR) -repo $(SPANNER_REPO)

## build: Build the binary into bin/, with the Linux storage server, the BigQuery emulator and the patched Spanner emulator embedded
.PHONY: build
build: storage-binaries logging-agent-binaries bigquery-binaries spanner-emulator
	@mkdir -p $(BIN_DIR)
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BINARY) ./cmd/$(BINARY)
	@echo "built $(BIN_DIR)/$(BINARY) ($(VERSION))"

## cli-deps: Compile the CLI's packages into Go's build cache, but those that embed the storage server or logging agent and their importers (ci.yml's build job, #2730)
# As make build compiles them (go build -trimpath; -ldflags is the link's
# alone), so make build then compiles only scripts/cli-deps.sh's leftovers
# and links. ci.yml's build job runs this while the embedded job builds
# those binaries.
.PHONY: cli-deps
cli-deps:
	@mkdir -p $(BIN_DIR)
	sh scripts/cli-deps.sh > $(BIN_DIR)/cli-deps.txt
	go build -trimpath $$(cat $(BIN_DIR)/cli-deps.txt)

## cross: Build and vet every package for all four release targets (#713)
# `make build` compiles only the host target, so a GOOS- or GOARCH-specific
# break would otherwise surface only when release.yml builds a tag.
CROSS_TARGETS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64
.PHONY: cross
cross:
	@for t in $(CROSS_TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; \
		echo "cross: $$os/$$arch"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build ./... || exit 1; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go vet ./... || exit 1; \
	done
	@echo "cross ok: $(CROSS_TARGETS)"

## build-onnx: Build bin/cloudburrow-onnx with -tags onnx (local embeddings, #41): cgo, the pinned libtokenizers.a, and the embedded binaries
# The onnx build serves the community ONNX EmbeddingGemma conversion
# (docs/embeddings.md). It links Hugging Face's tokenizers through
# github.com/daulet/tokenizers, whose static library is fetched from that
# module's release at the version go.mod pins and checked against the
# SHA-256 below; ONNX Runtime itself is loaded when the binary runs
# (ONNXRUNTIME_LIB), so nothing else is needed to build. No model is
# fetched: `up -local-ai-embeddings` does that at run time.
TOKENIZERS_VERSION := v1.27.0
TOKENIZERS_PLATFORM := $(shell go env GOOS)-$(shell go env GOARCH)
# The release's asset names, and their SHA-256, by GOOS-GOARCH.
TOKENIZERS_ASSET_darwin-arm64 := darwin-arm64
TOKENIZERS_ASSET_darwin-amd64 := darwin-x86_64
TOKENIZERS_ASSET_linux-amd64 := linux-amd64
TOKENIZERS_ASSET_linux-arm64 := linux-arm64
TOKENIZERS_SHA256_darwin-arm64 := fb84b8b2e349a5952767ffe80ccd862fc44084de47f3b0cc3f0b7c9d4e649cf7
TOKENIZERS_SHA256_darwin-amd64 := 6239efe5a81fde8089ef2df8ae710366542b4e5deab6d8ecb74d7d1862db2ddb
TOKENIZERS_SHA256_linux-amd64 := 72556cdca798dd4ea7cdaba308e5f0d68a8cb93b67c96edf485b7a0edd7b07f4
TOKENIZERS_SHA256_linux-arm64 := e96545ad05930c26f51f63d932ee6d3bbd32bbed149e102c5290d587a2293067
TOKENIZERS_LIB_DIR ?= $(BIN_DIR)/tokenizers/$(TOKENIZERS_VERSION)/$(TOKENIZERS_PLATFORM)
.PHONY: build-onnx
build-onnx: storage-binaries logging-agent-binaries bigquery-binaries spanner-emulator onnx-compile
	@echo "built $(BIN_DIR)/$(BINARY)-onnx ($(VERSION)); run it with ONNXRUNTIME_LIB=/path/to/libonnxruntime"

# ONNX_PKGS are the packages the onnx tag changes: those with a file under
# an onnx build constraint, and the internal/ packages importing one, whose
# behaviour follows it (speechconfig's Unserved follows speaker.Available).
# test/repo's TestONNXPackages keeps the list complete.
ONNX_PKGS := ./internal/admin/ ./internal/bigqueryfront/ ./internal/console/ ./internal/embedding/ \
	./internal/localai/ ./internal/onnxmodel/... ./internal/onnxrunner/ ./internal/service/vertexai/ \
	./internal/speaker/ ./internal/speech/ ./internal/speechconfig/ ./internal/videodecode/

## onnx-compile: Build and vet the onnx-tagged CLI alone, without making the embedded binaries
.PHONY: onnx-compile
onnx-compile: onnx-binary onnx-vet

## onnx-vet: Vet ONNX_PKGS and the CLI with -tags onnx, without building the binary (onnx.yml's vet job)
.PHONY: onnx-vet
onnx-vet: $(TOKENIZERS_LIB_DIR)/libtokenizers.a
	CGO_ENABLED=1 CGO_LDFLAGS="-L$(abspath $(TOKENIZERS_LIB_DIR)) $(CGO_LDFLAGS)" \
		go vet -tags onnx $(ONNX_PKGS) ./cmd/$(BINARY)/

## onnx-binary: Build bin/cloudburrow-onnx alone, without vetting or making the embedded binaries (ci.yml's build-onnx job, onnx.yml's build job)
.PHONY: onnx-binary
onnx-binary: $(TOKENIZERS_LIB_DIR)/libtokenizers.a
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=1 CGO_LDFLAGS="-L$(abspath $(TOKENIZERS_LIB_DIR)) $(CGO_LDFLAGS)" \
		go build -tags onnx -trimpath -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BINARY)-onnx ./cmd/$(BINARY)

## onnx-deps: cli-deps for the onnx-tagged CLI (ci.yml's build-onnx job, #2730)
.PHONY: onnx-deps
onnx-deps: $(TOKENIZERS_LIB_DIR)/libtokenizers.a
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=1 sh scripts/cli-deps.sh -tags onnx > $(BIN_DIR)/onnx-deps.txt
	CGO_ENABLED=1 CGO_LDFLAGS="-L$(abspath $(TOKENIZERS_LIB_DIR)) $(CGO_LDFLAGS)" \
		go build -tags onnx -trimpath $$(cat $(BIN_DIR)/onnx-deps.txt)

## onnx-test: Run the unit tests of ONNX_PKGS with -tags onnx (CI's onnx job); needs ONNXRUNTIME_LIB (scripts/localai-models.sh --onnx-runtime-only on Linux amd64, Homebrew's onnxruntime on macOS)
.PHONY: onnx-test
onnx-test: $(TOKENIZERS_LIB_DIR)/libtokenizers.a
	@test -n "$(ONNXRUNTIME_LIB)" || { echo "onnx-test: set ONNXRUNTIME_LIB to libonnxruntime"; exit 1; }
	CGO_ENABLED=1 CGO_LDFLAGS="-L$(abspath $(TOKENIZERS_LIB_DIR)) $(CGO_LDFLAGS)" \
		go test -tags onnx -p 4 $(ONNX_PKGS)

$(BIN_DIR)/tokenizers/$(TOKENIZERS_VERSION)/%/libtokenizers.a:
	@test -n "$(TOKENIZERS_ASSET_$*)" -a -n "$(TOKENIZERS_SHA256_$*)" || { echo "build-onnx: no pinned libtokenizers for $$(go env GOOS)/$$(go env GOARCH); set TOKENIZERS_LIB_DIR to a directory holding libtokenizers.a"; exit 1; }
	@mkdir -p $(@D)
	curl --retry 3 --retry-all-errors --connect-timeout 20 --speed-limit 1024 --speed-time 60 --max-time 300 -fsSL -o $(@D)/libtokenizers.tar.gz \
		https://github.com/daulet/tokenizers/releases/download/$(TOKENIZERS_VERSION)/libtokenizers.$(TOKENIZERS_ASSET_$*).tar.gz
	echo "$(TOKENIZERS_SHA256_$*)  $(@D)/libtokenizers.tar.gz" | shasum -a 256 -c -
	tar -xzf $(@D)/libtokenizers.tar.gz -C $(@D) libtokenizers.a
	@rm -f $(@D)/libtokenizers.tar.gz

## install: Install the binary into GOBIN
.PHONY: install
install: storage-binaries logging-agent-binaries bigquery-binaries spanner-emulator
	go install -trimpath -ldflags "$(LDFLAGS)" ./cmd/$(BINARY)

## compat-python: Run the official Python SDK suite against a running instance (CLOUDBURROW_ARGS names it), in its box
# Both suites run only in their box (test/tools/sdkbox, #2174): a container
# on an internal Docker network with no route out, whose nat table sends
# loopback connections to the instance on the host and logs and refuses
# every other attempt, which fails the run. Never on the host: the suites'
# own guards patch sockets in the process, which Python's gRPC (C) and any
# subprocess get round. The image holds the clients from the committed
# lock; SDKBOX is ci.yml's prebuilt runner (test-binaries).
.PHONY: compat-python
SDKBOX ?= go run ./test/tools/sdkbox
COMPAT_PY_TESTS ?= test/compat-python
compat-python: build
	CLOUDBURROW_BIN=$(abspath $(BIN_DIR)/$(BINARY)) CLOUDBURROW_ARGS="$(CLOUDBURROW_ARGS)" \
		$(SDKBOX) -suite python -- python -m pytest -p no:cacheprovider -v $(COMPAT_PY_TESTS)

## compat-node: Run the official Node.js client suite against a running instance (CLOUDBURROW_ARGS names it), in its box
.PHONY: compat-node
COMPAT_NODE_TESTS ?= *.test.mjs
# Extra node --test flags, such as --test-name-pattern or --test-skip-pattern.
COMPAT_NODE_FLAGS ?=
# --test-force-exit: a test that times out leaves its SDK's streams open and
# retrying, which kept the emulators shard's test file running until the
# job's 90-minute limit (main run 44645694075); the file now ends with it.
# The command runs in the box's copy of test/compat-node, through bash so
# COMPAT_NODE_TESTS's globs expand there.
compat-node: build
	CLOUDBURROW_BIN=$(abspath $(BIN_DIR)/$(BINARY)) CLOUDBURROW_ARGS="$(CLOUDBURROW_ARGS)" \
		$(SDKBOX) -suite node -- bash -c 'exec node --import ./guard.mjs --test --test-concurrency=1 --test-timeout=300000 --test-force-exit --test-reporter=spec $(COMPAT_NODE_FLAGS) $(COMPAT_NODE_TESTS)'

## cloud-sql-proxy: Fetch Google's pinned Cloud SQL Auth Proxy binary, checked against its SHA-256, for the compat test (#1421)
# The release the Cloud Run adapter's sidecar image is (internal/adapter/run
# /cloudsql.go), from Google's release bucket; the SHA-256 of each asset is
# the one Google's release page lists
# (github.com/GoogleCloudPlatform/cloud-sql-proxy/releases/tag/v2.19.0).
# Downloaded once, checked before it is made executable, and kept under bin/.
# TestCloudSQLAuthProxyBinary runs it when CLOUDBURROW_TEST_CLOUD_SQL_PROXY
# names it: export CLOUDBURROW_TEST_CLOUD_SQL_PROXY=$$(make -s cloud-sql-proxy).
# The linux/amd64 release on every host: the test runs it in the compat
# tools container (linux/amd64), on an internal Docker network whose one
# route is the relay to the instance, never on the host (#2280).
CLOUD_SQL_PROXY_VERSION := v2.19.0
CLOUD_SQL_PROXY_PLATFORM := linux.amd64
CLOUD_SQL_PROXY_SHA256_linux.amd64 := 218ae2a18ef8295c48809b73962f326caca1270aad4623f16c4ff5fa1e9f7d3e
CLOUD_SQL_PROXY_SHA256_linux.arm64 := a58e9e0d4f10f368dbe2e24079597eb005dd9352b43fb18726f7983f913e6c1f
CLOUD_SQL_PROXY_SHA256_darwin.arm64 := 0b8d095a3808a50253c31825b24e30c63d34a9122977de2244749b8da49ad7f7
CLOUD_SQL_PROXY_BIN := $(BIN_DIR)/cloud-sql-proxy/$(CLOUD_SQL_PROXY_VERSION)/$(CLOUD_SQL_PROXY_PLATFORM)/cloud-sql-proxy
.PHONY: cloud-sql-proxy
cloud-sql-proxy: $(CLOUD_SQL_PROXY_BIN)
	@echo $(abspath $(CLOUD_SQL_PROXY_BIN))

$(BIN_DIR)/cloud-sql-proxy/$(CLOUD_SQL_PROXY_VERSION)/%/cloud-sql-proxy:
	@test -n "$(CLOUD_SQL_PROXY_SHA256_$*)" || { echo "cloud-sql-proxy: no pinned binary for $*" >&2; exit 1; }
	@mkdir -p $(@D)
	@curl --retry 5 --retry-all-errors --connect-timeout 20 --speed-limit 1024 --speed-time 60 --max-time 180 -fsSL -o $@.download \
		https://storage.googleapis.com/cloud-sql-connectors/cloud-sql-proxy/$(CLOUD_SQL_PROXY_VERSION)/cloud-sql-proxy.$*
	@echo "$(CLOUD_SQL_PROXY_SHA256_$*)  $@.download" | shasum -a 256 -c - >&2 || { rm -f $@.download; exit 1; }
	@chmod +x $@.download && mv $@.download $@

## fmt: Format all Go source
.PHONY: fmt
fmt:
	gofmt -s -w .

## fmt-check: Fail if any file is not formatted
# The files git tracks or would add, so an ignored directory, such as the
# BigQuery engine's build tree (third_party/bigquery-emulator/build), is not
# scanned on a developer's machine when CI's clean checkout has none.
.PHONY: fmt-check
fmt-check:
	@unformatted=$$(git ls-files -z --cached --others --exclude-standard -- '*.go' | xargs -0 gofmt -s -l); \
	if [ -n "$$unformatted" ]; then \
		echo "not gofmt-ed:"; echo "$$unformatted"; exit 1; \
	fi
	@echo "formatting ok"

## vet: Run go vet
.PHONY: vet
vet:
	go vet ./...

## test: Run unit tests
.PHONY: test
test:
	go test -timeout $(TEST_TIMEOUT) ./...

## test-race: Run unit tests with the race detector (RACE_PKGS=./internal/x/ for one package)
# Every package runs with checkptr, -race's default: since #1811 the Opus
# decoder is pure Go without unsafe, so no exemption is needed (#1808 had
# turned checkptr off for the transpiled github.com/kazzmir/opus-go).
RACE_PKGS ?= ./...
# The packages that run WebAssembly on wazero get WASM_TEST_TIMEOUT
# instead, after the rest, on their own; every check stays.
#  - internal/speech (#1841): TestTranscribe runs whisper.cpp's encoder
#    three times (English with word offsets, then language detection, which
#    encodes the window again before transcribing it), single-threaded wasm.
#    That is 70 s on an M-series Mac with or without -race (97% of it in
#    compiled wasm, which -race does not instrument), and 165 to over 300 s
#    on CI's macos-latest runner beside the other packages' tests.
#  - internal/embedding and internal/service/vertexai (#1896): each process
#    compiles PDFium's and Tesseract's wasm with wazero's compiler, which is
#    Go and so is instrumented by -race: on an M-series Mac the embedding
#    package takes 9 s without -race and 77 s with it (its four PDF tests
#    wait 28 s on the compile, 8x; CPU profile: tsan and the compiler's
#    register allocator), vertexai 35 s and 97 s; on macos-latest beside the
#    other packages, 236 s and 261 s, and TestDecodePDFOCRSixPages past the
#    5 m timeout on macOS and Linux.
#    On macos-latest in main runs 44875166859 and 44891736706 (Landings
#    162-163, then #2116) the three took 340, 306 and 472 s, then 400, 383
#    and over 600 s: vertexai reached the 10m timeout while no test hung
#    (three goroutines, TestSpeechRecognizers 0 s in), and all three grew
#    18 to 27% on the slower runner. Its slowest tests are the wasm ones:
#    TestSpeechBatchRecognize, TestDocumentAIBatchShards and TestRecognize,
#    151 of its 226 s under -race on an M-series Mac.
# The timeout is twice the worst measured time. They run one package at a
# time (-p 1): together, three race-instrumented wazero compiles were
# terminated on CI's ubuntu-latest runner two and a half minutes in
# (Landing 152, run on 14c33a7f), which looks like memory pressure.
WASM_PKGS         := ./internal/speech/ ./internal/embedding/ ./internal/service/vertexai/
WASM_TEST_TIMEOUT ?= 20m
# The rest run under RACE_TEST_TIMEOUT. cmd/cloudburrow is their long pole:
# about 990 serial tests, 141 s under -race on an M-series Mac (2026-11-23,
# no test over 17 s; the slowest compile the OCR wasm, as above), and on
# macos-latest beside the other packages 274, 295, then 302 s in main's
# last three runs, the last past 5 m (run 45171873407): growth with the
# test count, not a hang. 10m is twice the worst measured time.
RACE_TEST_TIMEOUT ?= 10m
.PHONY: test-race
test-race:
ifeq ($(RACE_PKGS),./...)
	go test -race -timeout $(RACE_TEST_TIMEOUT) $$(go list ./... | grep -vxF -e "$$(go list $(WASM_PKGS))")
	go test -race -p 1 -timeout $(WASM_TEST_TIMEOUT) $(WASM_PKGS)
else
	go test -race -timeout $(RACE_TEST_TIMEOUT) $(RACE_PKGS)
endif

## test-race-part: Run one part of test-race, as ci.yml's unit job does (RACE_PART=rest-1; scripts/race-shards.sh list names them)
# The same go test -race, timeouts and -p 1 for WASM_PKGS as test-race,
# split so no job passes 15 minutes (docs/ci.md); every package is in
# exactly one part.
.PHONY: test-race-part
test-race-part:
	@test -n "$(RACE_PART)" || { echo "test-race-part: set RACE_PART to one of: $$(sh scripts/race-shards.sh list | paste -sd' ' -)"; exit 2; }
	sh scripts/race-shards.sh run $(RACE_PART) $(RACE_TEST_TIMEOUT) $(WASM_TEST_TIMEOUT) $(WASM_PKGS)

## test-race-shard: test-race's packages in parts, for CI jobs under 15 minutes (RACE_SHARD=0..RACE_SHARDS-1, RACE_SHARD=wasm-N)
# The linux/arm64 nightly took 19 minutes on the packages without wasm and
# was cancelled at 30 in the wasm ones (#2273), so arm64.yml runs test-race
# as RACE_SHARDS jobs plus one per WASM_PKGS entry. Shard i is every
# RACE_SHARDS-th package of the same list test-race runs, from the i-th;
# wasm-N is the N-th of WASM_PKGS (from 1), under WASM_TEST_TIMEOUT.
# WASM_SHARDS is how many wasm-N jobs the caller runs, so a package added to
# WASM_PKGS cannot go untested there.
RACE_SHARD  ?=
RACE_SHARDS ?= 4
WASM_SHARDS ?=
.PHONY: test-race-shard
test-race-shard:
ifneq ($(filter wasm-%,$(RACE_SHARD)),)
	@[ "$(WASM_SHARDS)" = "$(words $(WASM_PKGS))" ] || { echo "WASM_SHARDS=$(WASM_SHARDS), but WASM_PKGS has $(words $(WASM_PKGS)): $(WASM_PKGS)"; exit 1; }
	@[ -n "$(word $(patsubst wasm-%,%,$(RACE_SHARD)),$(WASM_PKGS))" ] || { echo "no WASM_PKGS entry $(RACE_SHARD)"; exit 1; }
	go test -race -p 1 -timeout $(WASM_TEST_TIMEOUT) $(word $(patsubst wasm-%,%,$(RACE_SHARD)),$(WASM_PKGS))
else
	@case "$(RACE_SHARD)" in ''|*[!0-9]*) echo "RACE_SHARD must be 0..$$(($(RACE_SHARDS)-1)) or wasm-N"; exit 1;; esac
	@[ "$(RACE_SHARD)" -lt "$(RACE_SHARDS)" ] || { echo "RACE_SHARD=$(RACE_SHARD) is not below RACE_SHARDS=$(RACE_SHARDS)"; exit 1; }
	go test -race -timeout $(RACE_TEST_TIMEOUT) $$(go list ./... | grep -vxF -e "$$(go list $(WASM_PKGS))" | awk -v n=$(RACE_SHARDS) -v i=$(RACE_SHARD) '(NR-1) % n == i')
endif

## test-cover: Run unit tests and report coverage
.PHONY: test-cover
test-cover:
	go test -timeout $(TEST_TIMEOUT) -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

## test-integration: Run tests requiring Docker (build tag: integration)
.PHONY: test-integration
test-integration:
	go test -tags=integration -timeout $(INTEGRATION_TIMEOUT) ./...

## test-upstream: Run upstream-component probes for the reuse audit (build tag: upstream)
.PHONY: test-upstream
test-upstream:
	go test -tags=upstream -timeout $(UPSTREAM_TIMEOUT) ./test/upstream/...

## gocage: Build the cage the compat, browser and e2e test binaries run in (test/tools/gocage, #2389)
# The test binaries build Google's official Go clients in process, on the
# host. go test -exec $(GOCAGE) runs each in a cgroup whose sockets reach
# only the loopback and the private ranges, every other attempt logged by
# the sink and refused, and counted against the run (Linux with cgroup v2
# and sudo -n; GOCAGE_MODE=require fails without it). On macOS, which has no
# per-process filter, it says so and runs the binary as it is.
.PHONY: gocage
GOCAGE ?= $(abspath $(BIN_DIR)/gocage)
gocage:
	go build -o $(BIN_DIR)/gocage ./test/tools/gocage

## test-e2e: Run the acceptance workflow against a running instance (build tag: e2e), through $(GOCAGE)
.PHONY: test-e2e
test-e2e: gocage
	go test -tags=e2e -exec $(GOCAGE) -timeout $(E2E_TIMEOUT) -v ./test/e2e/...

## test-compat: Run official-SDK compatibility tests (build tag: compat), through $(GOCAGE)
.PHONY: test-compat
test-compat: gocage
	go test -tags=compat -exec $(GOCAGE) -timeout $(COMPAT_TIMEOUT) ./test/...

## test-browser: Run the console's browser tests against a running instance (build tag: browser), through $(GOCAGE)
.PHONY: test-browser
BROWSER_TIMEOUT ?= 60m
test-browser: gocage
	go test -tags=browser -exec $(GOCAGE) -timeout $(BROWSER_TIMEOUT) -v ./test/browser/

## oracle-kms: Compare Cloud KMS against a SHA-pinned fakekms, in its own module (#419; not part of check)
.PHONY: oracle-kms
oracle-kms:
	cd test/oracle/fakekms && go test -count=1 -v ./...

## footprint: Measure cold/warm start and memory for the default and all-services profiles (#312)
.PHONY: footprint
footprint: build
	scripts/footprint.sh footprint.json

## verify-local: Run CI's compat shards on this machine at --port-base 41000 and write a dated JSON result (VERIFY_ARGS: script flags; #705)
.PHONY: verify-local
VERIFY_ARGS ?=
verify-local:
	scripts/verify-local.sh $(VERIFY_ARGS)

## deps-check: Report newer upstream versions (discovery only; changes nothing)
.PHONY: deps-check
deps-check:
	go run ./tools/depcheck --inventory dependencies.json

## tidy: Tidy and verify module dependencies
.PHONY: tidy
tidy:
	go mod tidy
	go mod verify
	cd test/oracle/fakekms && go mod tidy && go mod verify
	cd testdata/worker && go mod tidy && go mod verify
	cd testdata/function && go mod tidy && go mod verify
	cd testdata/sourcebuild && go mod tidy && go mod verify
	cd testdata/dataflowgo && go mod tidy && go mod verify

## docs-check: Fail if a generated doc is stale, a relative Markdown link is broken, or the module map or Console table drifts
.PHONY: docs-check
docs-check:
	go run ./tools/coverage -check
	go run ./tools/surface -check
	go run ./tools/doclinks
	go run ./tools/docsmap

## check: Everything CI runs (fmt-check, vet, test-race)
.PHONY: check
check: fmt-check vet test-race
	@echo "all checks passed"

## clean: Remove build and coverage output
.PHONY: clean
clean:
	rm -rf $(BIN_DIR) coverage.out

## test-localai: Run the local generation suite against the real runtime and a
## real model, driven by the official Google Gen AI SDK (build tag: localai).
## Needs `make litert-lm` and a model artifact; skips when CLOUDBURROW_TEST_MODEL
## is unset.
.PHONY: test-localai
test-localai:
	go test -tags=localai -count=1 -timeout 30m ./test/localai/...

## litert-lm: build the local AI runtime image from Google's source.
##
## No LiteRT-LM release publishes a Linux artifact, so CloudBurrow builds one.
## It is a Bazel C++ build. Measured at 6m17s wall clock from a cold Docker
## cache on an Apple M4 Max with 16 CPUs allocated to the daemon, of which the
## Bazel step is 4m41s; a machine with fewer cores will take proportionally
## longer, so treat this as a floor rather than an estimate. Deliberately not
## part of `make build` — nobody should pay that cost unless they are going to
## use local AI.
litert-lm:
	docker build -t cloudburrow/litert-lm:local deploy/litert-lm
