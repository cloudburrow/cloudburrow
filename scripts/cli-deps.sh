#!/bin/sh
# cli-deps.sh [go list flags]: the packages cmd/cloudburrow needs that
# compile without the storage server and logging agent it embeds, one a
# line: every package of `go list -deps ./cmd/cloudburrow/` but
# internal/storageimage, internal/logagentimage (whose //go:embed bin/*
# holds those binaries) and every package importing either, directly or
# not, cmd/cloudburrow among them. make cli-deps and make onnx-deps compile
# them into Go's build cache, so ci.yml's build and build-onnx jobs do the
# most of their compile while the embedded job builds those binaries, then
# compile only what is left and link (#2730). The flags (-tags onnx, say)
# go to go list, as the build will be given them; GOOS, GOARCH and
# CGO_ENABLED come from the environment.
set -eu
cd "$(dirname "$0")/.."
MODULE=github.com/cloudburrow/cloudburrow
# Separate commands, so a go list failure fails the script (sh has no
# pipefail).
deps=$(go list "$@" -deps -f '{{.ImportPath}} {{join .Deps " "}}' ./cmd/cloudburrow/)
printf '%s\n' "$deps" | awk -v e="$MODULE/internal/storageimage $MODULE/internal/logagentimage" '
	BEGIN { n = split(e, a, " "); for (i = 1; i <= n; i++) embeds[a[i]] = 1 }
	NF == 0 { next }
	{
		if ($1 in embeds) next
		for (i = 2; i <= NF; i++) if ($i in embeds) next
		print $1
	}' | sort
