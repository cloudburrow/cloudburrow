#!/bin/bash
# The SDK box's entrypoint (test/tools/sdkbox, #2174). The container is on
# an internal Docker network, with no route out. It starts as root, blocks
# egress as the tools container does (test/compat/testdata/tools/init.sh),
# then runs the suite as the caller's uid:
#
#   - a TCP connection to a loopback address goes to the sink's carrier on
#     :9997, which takes it to the relay, and so to the same port on the
#     host's loopback, where the instance listens;
#   - a DNS query, to any server, gets the sink's answer, 198.18.0.1 for any
#     name (routed nowhere), *.localhost's 127.0.0.1 excepted, and is logged;
#   - any other TCP connection or UDP datagram, a real Google host's
#     included, is logged and refused by the sink (test/compat/testdata/
#     egress/sink);
#   - only root, the sink, may reach the relay; IPv6 is refused.
#
# Each attempt is an EGRESS line in /cblog/egress.log, which sdkbox reads
# after the suite and fails the run on. Before the suite, a control
# connection to 192.0.2.1 is made as the suite's uid: sdkbox requires it in
# the log, or an empty log would prove nothing.
#
# Arguments: the command to run, in /work/$CB_SDK_WORKDIR. /repo is the
# repository, read-only; the paths in $CB_SDK_COPY are copied from it to
# /work, the suite's writable tree, without node_modules or caches.
set -u
relay=$(getent hosts relay | awk '{print $1}')
if [ -z "$relay" ]; then echo "sdkbox: FAIL setup: no relay" >&2; exit 125; fi
ip route add default dev eth0 || { echo "sdkbox: FAIL setup: route" >&2; exit 125; }
set -e
iptables -t nat -A OUTPUT -d 127.0.0.0/8 -p tcp -m multiport --dports 53,9997,9998,9999 -j RETURN
iptables -t nat -A OUTPUT -d 127.0.0.0/8 -p tcp -m owner --uid-owner 0 -j RETURN
# Port 1 is refused at once, as on the host: the tests' closed port.
iptables -t nat -A OUTPUT -d 127.0.0.0/8 -p tcp --dport 1 -j RETURN
iptables -t nat -A OUTPUT -d 127.0.0.0/8 -p tcp -j REDIRECT --to-ports 9997
iptables -t nat -A OUTPUT -d 127.0.0.0/8 -j RETURN
iptables -t nat -A OUTPUT -d "$relay" -p tcp --dport 7000 -m owner --uid-owner 0 -j RETURN
iptables -t nat -A OUTPUT -p tcp -j REDIRECT --to-ports 9999
iptables -t nat -A OUTPUT -p udp --dport 53 -j REDIRECT --to-ports 53
iptables -t nat -A OUTPUT -p udp -j REDIRECT --to-ports 9998
# Refused at once rather than dropped, so a client that tries ::1 first
# falls back to 127.0.0.1 without waiting out a timeout; the refusals' own
# RST and ICMPv6 error pass (tools init.sh, TestGsutilJSONAndHMACXML).
ip6tables -A OUTPUT -o lo -p tcp --tcp-flags RST RST -j ACCEPT 2>/dev/null || true
ip6tables -A OUTPUT -o lo -p ipv6-icmp -j ACCEPT 2>/dev/null || true
ip6tables -A OUTPUT -p tcp -j REJECT --reject-with tcp-reset 2>/dev/null || true
ip6tables -A OUTPUT -j REJECT 2>/dev/null || true
echo "nameserver 127.0.0.1" > /etc/resolv.conf

/cbsdk/sink -loopback "127.0.0.1:9997=$relay:7000" -token-env CB_SDK_TOKEN \
  -log /cblog/egress.log -ready /cblog/ready >/dev/null 2>&1 &
for _ in $(seq 1 150); do [ -e /cblog/ready ] && break; sleep 0.2; done
[ -e /cblog/ready ] || { echo "sdkbox: FAIL setup: the sink did not start" >&2; exit 125; }
unset CB_SDK_TOKEN

as_user() { setpriv --reuid="$CB_SDK_UID" --regid="$CB_SDK_GID" --clear-groups "$@"; }

# The control, as the suite's uid: counted, or the count proves nothing.
as_user timeout 5 bash -c 'exec 3<>/dev/tcp/192.0.2.1/443' 2>/dev/null || true

mkdir -p /work /tmp/home
chown "$CB_SDK_UID:$CB_SDK_GID" /work /tmp/home
for p in ${CB_SDK_COPY:-}; do
  (cd /repo && tar -cf - --exclude=node_modules --exclude=__pycache__ --exclude='.venv*' "$p") |
    (cd /work && as_user tar -xf -)
done
if [ -d /opt/sdk/node_modules ] && [ -d "/work/$CB_SDK_WORKDIR" ] && [ ! -e "/work/$CB_SDK_WORKDIR/node_modules" ]; then
  as_user ln -s /opt/sdk/node_modules "/work/$CB_SDK_WORKDIR/node_modules"
fi
cd "/work/$CB_SDK_WORKDIR"
unset CB_SDK_COPY CB_SDK_WORKDIR
set +e
HOME=/tmp/home as_user "$@"
rc=$?
# The sink logs an attempt as it sees it; a moment for the last one.
sleep 1
exit $rc
