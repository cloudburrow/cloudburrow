#!/bin/sh
# race-warm.sh: the groups ci.yml's race-warm jobs compile under -race, so
# the race-binaries job, which compiles cmd/cloudburrow's race test binary,
# fits in 15 minutes from a cold build cache (docs/ci.md, "No job over 15
# minutes"). Cold, that one build ran past 12 minutes on macos-latest (run
# 46267197759, cut at 12 and 13.1 in all) and past 14 before (run
# 46219642980). About 63% of its compile time is the packages outside this
# module (an M-series Mac, cold: 449 of 710 CPU seconds), which do not
# depend on this module's: race-warm compiles those in RACE_WARM_PARTS
# jobs from a cold cache (218 to 256 CPU seconds a group there), and
# race-binaries merges their caches (Go's build cache is content-addressed:
# the same file from two caches is the same file) and compiles only this
# module's packages and links (259 CPU seconds there).
#
#   race-warm.sh parts          the number of groups
#   race-warm.sh pkgs <i>       the packages of group i (1-based), one a line
#   race-warm.sh vet-pkgs <i>   the same for make vet (ci.yml's vet-warm
#                               jobs, macOS): the dependencies outside this
#                               module of every package and its tests
#                               (./...), compiled without -race, as go vet
#                               compiles them. make vet took 5.6 to 14.8
#                               minutes on macos-latest, 450 of its 670 CPU
#                               seconds cold on an M-series Mac these
#                               dependencies; once they are in the build
#                               cache, go vet compiles only this module's
#                               packages and a few of the standard library's.
#   race-warm.sh mod-pkgs       this module's packages that cmd/cloudburrow's
#                               race test binary needs, but cmd/cloudburrow
#                               itself, one a line (ci.yml's race-warm-mod
#                               job, macOS, #2621): on macos-latest the
#                               race-binaries job's go test -c still ran
#                               4.6 to 12.9 minutes after race-warm's
#                               groups (main runs of 2026-12-06), and on
#                               an M-series Mac about 80 of its 240 CPU
#                               seconds are these packages, which race-warm-mod
#                               compiles from race-warm's caches, leaving
#                               race-binaries cmd/cloudburrow's compile and
#                               the link.
#
# The units are the dependencies' modules. A package compiles its own
# dependencies too, so a group's cost is the Go files of the union of its
# packages' transitive dependencies outside this module (the standard
# library included): each module, the largest first, goes to the group it
# adds the least to, which keeps modules that share dependencies (k8s.io's,
# say) together. Every package of a dependency module is in exactly one
# group (test/repo's TestRaceWarmGroupsCoverEveryDependencyOnce); the
# standard library's are compiled where they are needed.
set -eu

RACE_WARM_PARTS=3
MODULE=github.com/cloudburrow/cloudburrow

case "${1:-}" in
parts)
	echo "$RACE_WARM_PARTS"
	exit 0
	;;
pkgs)
	i=${2:?race-warm.sh pkgs <i>}
	root=./cmd/cloudburrow/
	;;
vet-pkgs)
	i=${2:?race-warm.sh vet-pkgs <i>}
	root=./...
	;;
mod-pkgs)
	cd "$(dirname "$0")/.."
	# Separate commands, so a go list failure fails the script (sh has no
	# pipefail).
	deps=$(go list -deps -test -f '{{if .Module}}{{if eq .Module.Path "'"$MODULE"'"}}{{.ImportPath}}{{end}}{{end}}' ./cmd/cloudburrow/)
	printf '%s\n' "$deps" | grep -v -e ' \[' -e '\.test$' -e "^$MODULE/cmd/cloudburrow\$" | grep . | sort -u
	exit 0
	;;
*)
	echo "usage: race-warm.sh parts | pkgs <i> | vet-pkgs <i> | mod-pkgs" >&2
	exit 2
	;;
esac

cd "$(dirname "$0")/.."
# ImportPath, module ("" for the standard library), Go and cgo files, and
# its transitive dependencies; the test variants ("p [q.test]") are this
# module's and left out with it.
go list -deps -test -f '{{.ImportPath}}	{{if .Module}}{{.Module.Path}}{{end}}	{{len .GoFiles}} {{len .CgoFiles}}	{{join .Deps " "}}' "$root" |
	awk -F'\t' -v n="$RACE_WARM_PARTS" -v want="$i" -v self="$MODULE" '
	$1 ~ / \[/ || $2 == self || $1 ~ /\.test$/ { next }
	{
		split($3, f, " ")
		cost[$1] = f[1] + f[2] + 1
		deps[$1] = $4
		if ($2 != "") { mod[$1] = $2; mods[$2] = 1 }
	}
	END {
		# Each module'"'"'s closure, a list: its packages and their
		# dependencies outside this module.
		for (p in mod) {
			m = mod[p]
			if (!((m, p) in seen)) { seen[m, p] = 1; cl[m] = cl[m] " " p; size[m] += cost[p] }
			k = split(deps[p], d, " ")
			for (j = 1; j <= k; j++) if ((d[j] in cost) && !((m, d[j]) in seen)) {
				seen[m, d[j]] = 1; cl[m] = cl[m] " " d[j]; size[m] += cost[d[j]]
			}
		}
		# The modules, largest closure first; ties by path, so every
		# runner of one OS splits alike.
		nm = 0
		for (m in mods) order[++nm] = m
		for (a = 2; a <= nm; a++) {
			v = order[a]
			for (b = a - 1; b >= 1 && (size[order[b]] < size[v] || (size[order[b]] == size[v] && order[b] > v)); b--) order[b + 1] = order[b]
			order[b + 1] = v
		}
		for (a = 1; a <= nm; a++) {
			m = order[a]
			k = split(cl[m], c, " ")
			best = 0
			for (g = 1; g <= n; g++) {
				add = 0
				for (j = 1; j <= k; j++) if (!((g, c[j]) in in_g)) add += cost[c[j]]
				if (best == 0 || load[g] + add < bestload) { best = g; bestload = load[g] + add }
			}
			group[m] = best
			load[best] = bestload
			for (j = 1; j <= k; j++) in_g[best, c[j]] = 1
		}
		for (g = 1; g <= n; g++) printf "group %d: %d Go files to compile\n", g, load[g] > "/dev/stderr"
		for (p in mod) if (group[mod[p]] == want) print p
	}' | sort
