#!/bin/bash
# The entrypoint of TestEnvResolvesNoGoogleName's container
# (test/compat/envdns_test.go). The network setup is testdata/egress's
# run.sh: the container is on an internal network, with no route out; the
# nat table sends every DNS query to the sink's resolver, which logs the
# name ("EGRESS dns NAME type N"), and every connection off the machine to
# the sink, which logs and closes it. Only the sink's forwarders reach the
# relay, which forwards the instance's ports: EGRESS_PORTS, served on the
# container's loopback where `cloudburrow env` names them.
set -u
relay=$(getent hosts relay | awk '{print $1}')
if [ -z "$relay" ]; then echo "FAIL setup: no relay"; exit 1; fi
ip route add default dev eth0 || { echo "FAIL setup: route"; exit 1; }
iptables -t nat -A OUTPUT -d 127.0.0.0/8 -j RETURN
iptables -t nat -A OUTPUT -d "$relay" -p tcp -j RETURN
iptables -t nat -A OUTPUT -p tcp -j REDIRECT --to-ports 9999 || { echo "FAIL setup: iptables"; exit 1; }
iptables -t nat -A OUTPUT -p udp --dport 53 -j REDIRECT --to-ports 53
iptables -t nat -A OUTPUT -p udp -j REDIRECT --to-ports 9998
ip6tables -P OUTPUT DROP 2>/dev/null
echo "nameserver 127.0.0.1" > /etc/resolv.conf
args=()
for p in $EGRESS_PORTS; do args+=(-forward "127.0.0.1:$p=$relay:$p"); done
/egress/sink "${args[@]}" &
sleep 1
gcloud=/opt/google-cloud-sdk/bin/gcloud
# gcloud prints OK only when the command succeeded; its output follows.
g() {
  local name=$1; shift
  if out=$("$@" 2>&1); then echo "OK gcloud $name"; else echo "RAN gcloud $name (failed)"; fi
  printf '%s\n' "$out" | sed 's/^/  | /' | tail -n 15
}
for client in "$@"; do
  case "$client" in
    # The control: a lookup of a Google name must be logged, or the log is
    # broken and an empty one proves nothing.
    self) getent hosts control.googleapis.com >/dev/null; echo "OK self" ;;
    # Under `cloudburrow env` alone: a fresh configuration, nothing else.
    gcloud-env)
      CLOUDSDK_CONFIG=$(mktemp -d) || { echo "FAIL setup: mktemp"; exit 1; }
      export CLOUDSDK_CONFIG
      g version "$gcloud" version
      g config-list "$gcloud" config list
      g auth-list "$gcloud" auth list
      g storage-ls-no-account "$gcloud" storage ls
      # gcloud's credential is the one `env` names
      # (CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE): every API call needs the
      # instance's (#3413).
      g storage-ls "$gcloud" storage ls
      g pubsub-topics "$gcloud" pubsub topics list
      ;;
    # The second control: the variables before #2038, which must show the
    # lookup of metadata.google.internal this test exists to catch.
    gcloud-before)
      unset GCE_METADATA_ROOT GCE_METADATA_IP CLOUDSDK_METRICS_ENVIRONMENT CLOUDSDK_CORE_CHECK_GCE_METADATA
      CLOUDSDK_CONFIG=$(mktemp -d) || { echo "FAIL setup: mktemp"; exit 1; }
      export CLOUDSDK_CONFIG
      CLOUDSDK_AUTH_DISABLE_CREDENTIALS=true g pubsub-topics "$gcloud" pubsub topics list
      ;;
    # gcloud's credential (auth/credential_file_override) as `env` names
    # it (#3413), in a fresh configuration: an authorized_user refreshed at
    # the instance's token endpoint, never the service-account fixture,
    # whose Regional Access Boundary google-auth would look up at
    # iamcredentials.googleapis.com (#1981, #2040).
    gcloud-fixture)
      [ -n "${CLOUDSDK_AUTH_CREDENTIAL_FILE_OVERRIDE:-}" ] || { echo "FAIL setup: env named no gcloud credential"; exit 1; }
      CLOUDSDK_CONFIG=$(mktemp -d) || { echo "FAIL setup: mktemp"; exit 1; }
      export CLOUDSDK_CONFIG
      g storage-ls "$gcloud" storage ls
      ;;
    # Under gcloud-setup's configuration alone (EGRESS_GCLOUD_CONFIG, as
    # the test wrote it, mounted read-only), with no `cloudburrow env`
    # variable. gcloud writes logs and caches into its configuration
    # directory, so it runs on a copy inside the container: as root on a
    # Linux host's mount, they could not be removed after the test.
    gcloud-setup)
      CLOUDSDK_CONFIG=$(mktemp -d)
      cp -R "$EGRESS_GCLOUD_CONFIG/." "$CLOUDSDK_CONFIG" || { echo "FAIL setup: copy the gcloud configuration"; exit 1; }
      export CLOUDSDK_CONFIG CLOUDSDK_ACTIVE_CONFIG_NAME=$EGRESS_GCLOUD_NAME
      g version "$gcloud" version
      g storage-ls "$gcloud" storage ls
      g pubsub-topics "$gcloud" pubsub topics list
      ;;
    go) /egress/goprobe ;;
    python) /py/bin/python -I /egress/probe.py ;;
    node) NODE_PATH=/node/node_modules node /egress/probe.js ;;
    # The program's own token exchange for the fixture (#2040), under
    # `cloudburrow node` (the CLI mounted at /cloudburrow, its state in the
    # container, pointed at the metadata port the variables name), whose
    # report must say it served the exchange locally and refused nothing.
    node-token)
      out=$(CLOUDBURROW_STATE_DIR=$(mktemp -d) NODE_PATH=/node/node_modules \
        /cloudburrow/cloudburrow node --port-metadata "$EGRESS_METADATA_PORT" -- /egress/probe.js token 2>&1)
      printf '%s\n' "$out"
      if printf '%s\n' "$out" | grep -Eq '^cloudburrow node served [1-9][0-9]* request\(s\) to oauth2\.googleapis\.com locally$' &&
        ! printf '%s\n' "$out" | grep -q '^cloudburrow node refused'; then
        echo "OK cloudburrow node served-locally"
      fi
      ;;
    # The control: the same program without it, which still posts to the
    # hard-coded host (stopped in the container).
    node-token-bare) NODE_PATH=/node/node_modules node /egress/probe.js token ;;
    java) java -cp '/java:/java/lib/*' Probe ;;
  esac
done
sleep 1
echo "DONE"
