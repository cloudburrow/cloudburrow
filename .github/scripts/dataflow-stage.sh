#!/bin/sh
# dataflow-stage.sh: the shared steps of nightly-sql-ephemeral.yml's
# Dataflow templates jobs (#2256, #2276), which build each module of
# Google's DataflowTemplates in stages, so that none takes longer than its
# 10-minute budget (scripts/ci-job-budgets.tsv; docs/ci.md, "No job over 15
# minutes"): each stage goes on from the files the earlier ones left.
#
#   dataflow-stage.sh key MODULE
#       prints slug=, the module with / as -, and key=, the name of its build's
#       artifact, carried night to night: the pins and the Maven commands of
#       internal/beamrun/provided.go (its const blocks and mvn lines), plus
#       yaml.go's packages for python
#   dataflow-stage.sh unpack ROOT DIR
#       unpacks into ROOT (the cache's dataflow-templates) every earlier
#       stage's files found in DIR (stage-*.tar, the run's
#       dataflow-stage-SLUG-* artifacts), and lists what ROOT then holds in
#       ROOT.before
#   dataflow-stage.sh pack ROOT OUT
#       writes OUT, a tar of the files ROOT holds that ROOT.before does not
#       list: what this stage added (the libraries Maven fetched into m2,
#       and the build, when it finished), for the next stages
#
# The files go from stage to stage as artifacts of the run, not
# actions/cache: the repository's 10 GB cache kept a night's builds for a
# few hours (2026-12-02: 6 of 11 v2 builds and none of the libraries were
# left by 07:15 UTC), so a module's 1 to 1.5 GB of libraries there would
# be evicted between one stage and the next, and push the builds out.
set -eu

usage="usage: dataflow-stage.sh key MODULE | unpack ROOT DIR | pack ROOT OUT"
cmd=${1:?$usage}
case "$cmd" in
key)
  module=${2:?$usage}
  slug=$(echo "$module" | tr '/' '-')
  pins=$( {
    sed -n '/^const (/,/^)/p' internal/beamrun/provided.go
    grep -F 'mvn -B' internal/beamrun/provided.go
    if [ "$module" = python ]; then cat internal/beamrun/yaml.go; fi
  } | sha256sum | cut -c1-16)
  echo "slug=$slug"
  echo "key=dataflow-templates-$slug-$pins"
  ;;
unpack)
  root=${2:?$usage}
  dir=${3:?$usage}
  mkdir -p "$root"
  n=0
  for f in "$dir"/stage-*.tar; do
    [ -e "$f" ] || continue
    tar -C "$root" -xf "$f"
    rm -f "$f"
    n=$((n + 1))
  done
  (cd "$root" && find . -type f | LC_ALL=C sort) >"$root.before"
  echo "unpacked $n earlier stage(s): $(wc -l <"$root.before" | tr -d ' ') files, $(du -sh "$root" | cut -f1)"
  ;;
pack)
  root=${2:?$usage}
  out=${3:?$usage}
  [ -r "$root.before" ] || : >"$root.before"
  (cd "$root" && find . -type f | LC_ALL=C sort) >"$root.after"
  LC_ALL=C comm -13 "$root.before" "$root.after" >"$root.new"
  tar -C "$root" -cf "$out" -T "$root.new"
  echo "packed the $(wc -l <"$root.new" | tr -d ' ') files this stage added: $(du -sh "$out" | cut -f1)"
  ;;
*)
  echo "$usage" >&2
  exit 2
  ;;
esac
