#!/bin/sh
# compat-durations.sh: prints a new scripts/compat-durations.tsv, the seconds
# per test that compat_part_items (scripts/compat-shards.sh) balances ci.yml's
# compat parts and nightly-sql-ephemeral.yml's by (docs/ci.md, "No job over
# 15 minutes"), from the compat-log-* artifacts of the runs given:
#
#   scripts/compat-durations.sh <run-id>... > scripts/compat-durations.tsv
#
# Each test's longest time over the runs, from its PASS or FAIL line or
# its subtests' (a test whose subtests are parallel reports 0.00s itself,
# its subtests running after it returns: TestCloudSQLReadPools' sibling
# TestCloudSQLReadReplicasBeforePostgres12 took 49 s and had no row, main
# CI 46831933133's sqlreplicas 6/12): compat.log, probe-setup.log,
# restart.log, e2e.log and k8s.log as c (compat), browser.log as b, and a
# browser test that walk.log reports (an instance of its own) as w. Runs
# from before the compat parts uploaded no browser.log, so give runs
# since then.
# The x rows, a shard's own steps, have no test line to time them, so they
# are kept from the current file, as are the rows of a shard none of the
# runs has logs of: give ci.yml runs, nightly-sql-ephemeral.yml runs (its
# spark and dataflow shards, #2276) or both. A nightly part's sql,
# sqlreplicas and alloydb logs (compat-log-<shard>-ephemeral-<part>) are
# left out: those parts are split by ci.yml's times. Tests under 2 s are
# left out: they are spread by a hash of their name. Needs gh,
# authenticated to read the runs' artifacts.
set -eu

[ $# -ge 1 ] || { echo "usage: compat-durations.sh <run-id>..." >&2; exit 2; }
here=$(cd "$(dirname "$0")" && pwd)
current=$here/compat-durations.tsv
repo=${GITHUB_REPOSITORY:-cloudburrow/cloudburrow}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

: >"$tmp/rows"
for run in "$@"; do
  case "$run" in '' | *[!0-9]*) echo "compat-durations.sh: $run is not a run ID" >&2; exit 2 ;; esac
  mkdir "$tmp/$run"
  gh run download "$run" -R "$repo" -p 'compat-log-*' -D "$tmp/$run"
  for d in "$tmp/$run"/compat-log-*; do
    [ -d "$d" ] || continue
    # compat-log-<shard>-<part>, or compat-log-<shard> before the parts;
    # a refused part's retry's, compat-log-<shard>-<part>-retry (#2902).
    shard=$(basename "$d" | sed -e 's/^compat-log-//' -e 's/-retry$//' -e 's/-[0-9][0-9]*$//')
    case "$shard" in *-ephemeral) continue ;; esac
    walk=$( [ -f "$d/walk.log" ] && grep -oE -- '^--- (PASS|FAIL): Test[A-Za-z0-9_]+' "$d/walk.log" | awk '{print $3}' | paste -sd' ' - || true)
    for f in compat.log probe-setup.log restart.log e2e.log k8s.log browser.log; do
      [ -f "$d/$f" ] || continue
      kind=c
      [ "$f" = browser.log ] && kind=b
      grep -E -- '^ *--- (PASS|FAIL): Test[A-Za-z0-9_]+(/[^ ]+)? \([0-9.]+s\)' "$d/$f" |
        sed -E 's/^ *--- [A-Z]+: (Test[A-Za-z0-9_]+)(\/[^ ]+)? \(([0-9.]+)s\).*/\1 \3/' |
        awk -v shard="$shard" -v kind="$kind" -v walk=" $walk " '{
          k = kind
          if (k == "b" && index(walk, " " $1 " ")) k = "w"
          printf "%s\t%s\t%s\t%d\n", shard, k, $1, $2 + 0.5
        }' >>"$tmp/rows"
    done
  done
done
[ -s "$tmp/rows" ] || { echo "compat-durations.sh: the runs have no compat-log artifacts with test times" >&2; exit 1; }
if [ -r "$current" ]; then
  cut -f1 "$tmp/rows" | sort -u >"$tmp/measured"
  awk -F '\t' 'NR == FNR { m[$1] = 1; next } !/^#/ && ($2 == "x" || !($1 in m))' "$tmp/measured" "$current" >>"$tmp/rows"
fi

cat <<EOF
# compat-durations.tsv: seconds per test, by shard and kind, that
# scripts/compat-shards.sh's compat_part_items balances ci.yml's compat parts
# by (c compat, b browser, w browser on an instance of its own, x a shard's
# own step). Each test's longest time in runs $*; tests under 2 s are
# left out and spread by name. Refresh with
# scripts/compat-durations.sh <run-id>... > scripts/compat-durations.tsv.
# shard	kind	test	seconds
EOF
LC_ALL=C awk -F '\t' '{ k = $1 "\t" $2 "\t" $3; if (!(k in m) || $4 > m[k]) m[k] = $4 }
  END { for (k in m) if (m[k] >= 2) print k "\t" m[k] }' "$tmp/rows" | LC_ALL=C sort
