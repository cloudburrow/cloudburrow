#!/usr/bin/env bash
# dataflow-part-templates.sh: puts the builds of the DataflowTemplates
# modules a nightly dataflow part's tests need (#2276) into ROOT, the
# instance's state directory's dataflow-templates, where it reads them and
# builds nothing.
#
#   dataflow-part-templates.sh ROOT SLUG...
#
# SLUG is a module with / as - (compat_dataflow_modules' output). Each is
# this run's artifact dataflow-templates-SLUG-<16 hex>, from the
# dataflow-templates job (dataflow-stage.sh key), fetched with
# fetch-artifact.sh (parallel ranges), unpacked and deleted. It then checks
# that each module's build finished: its directory (beamrun.Provided.Dir:
# the release, then -SLUG past v1) holds ok.
#
# The dataflow job runs it in the background while the instance starts:
# all 22 modules' builds (23.7 GB) took 4 to 6 minutes of a part's 13 in
# run 49036253171, before the instance started; a part's one to three
# modules are 1 to 3 GB.
set -euo pipefail

root=${1:?usage: dataflow-part-templates.sh ROOT SLUG...}
shift
[ "$#" -gt 0 ] || exit 0
dl=$root.download
mkdir -p "$root" "$dl"
start=$(date +%s)
globs=()
for slug in "$@"; do
  globs+=("dataflow-templates-$slug-????????????????")
done
bash .github/scripts/fetch-artifact.sh "$dl" "${globs[@]}"
for f in "$dl"/dataflow-templates-*.tar; do
  [ -e "$f" ] || continue
  tar -C "$root" -xf "$f"
  rm -f "$f"
done
bad=0
for slug in "$@"; do
  if [ "$slug" = v1 ]; then
    ok=("$root"/*_RC[0-9][0-9]/ok)
  else
    ok=("$root"/*_RC[0-9][0-9]-"$slug"/ok)
  fi
  [ -e "${ok[0]}" ] || { echo "dataflow-part-templates.sh: no finished build of $slug in $root"; bad=1; }
done
ls -la "$root"
echo "dataflow-part-templates.sh: $(du -sh "$root" | cut -f1) in $(( $(date +%s) - start )) s"
exit "$bad"
