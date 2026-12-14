#!/usr/bin/env bash
# kafka-connect-downloads.sh: Managed Kafka Connect's plugin downloads
# (internal/kafkaconnectimage's Downloads: the connector plugins and the
# Cloud SQL socket factory's jars, most of them from Maven Central), which
# an instance-images job's `cloudburrow prefetch` stores in the state
# directory's cache for a shard serving managedkafka, fetched once a pin
# rather than once a run (#2907). Main run 49198198654's iam shard sent
# every jar's request to Maven Central, got no answer, and its prefetch ran
# into its 6-minute timeout twice.
#
#   kafka-connect-downloads.sh <shard> <dir>
#
# For a shard that serves managedkafka (scripts/compat-shards.sh), prints
# name=kafka-connect-plugins-<hash of kafkaconnectimage.go, the pins>, for
# $GITHUB_OUTPUT, and fetches into <dir> (the cache's kafka-connect-plugins)
# the newest artifact of that name an earlier run on main kept
# (fetch-artifact.sh --from-main); prefetch checks each file against its
# pin and fetches only what is missing or other. Prints nothing for a shard
# that does not serve it. Never fails for want of a copy: prefetch then
# fetches them all, as before.
set -uo pipefail

[ $# -eq 2 ] || { echo "usage: kafka-connect-downloads.sh <shard> <dir>" >&2; exit 2; }
shard=$1 dir=$2
# shellcheck source=/dev/null # scripts/compat-shards.sh, checked on its own
. scripts/compat-shards.sh
compat_shard "$shard" >/dev/null || exit 1
case ",$SERVICES," in
  *,managedkafka,*) ;;
  *) echo "the $shard shard serves no Managed Kafka: no Kafka Connect plugin downloads" >&2; exit 0 ;;
esac
name=kafka-connect-plugins-$(sha256sum internal/kafkaconnectimage/kafkaconnectimage.go | cut -c1-32)
echo "name=$name"
FETCH_ARTIFACT_SECONDS=${FETCH_ARTIFACT_SECONDS:-120} bash .github/scripts/fetch-artifact.sh --from-main "$dir" "$name" >&2
case $? in
  0) echo "== $name: an earlier run's copy, in $dir" >&2 ;;
  3) echo "== $name: no earlier run on main kept one; prefetch fetches them" >&2 ;;
  *) echo "::warning title=kafka-connect-downloads::$name: the earlier run's artifact did not download; prefetch fetches them" >&2 ;;
esac
exit 0
