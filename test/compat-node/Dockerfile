# The box the official Node.js suite runs in (#2174): test/tools/sdkbox runs
# `make compat-node` here, in a container on an internal Docker network
# with no route out, never on the host. The suite's own guard (guard.mjs)
# patches net in the process; the box's nat table sees every connection,
# whatever makes it. iptables for that table, and the clients from the
# committed package-lock.json, installed as `make compat-node` installed
# them on the host before (npm ci --ignore-scripts). The install is the only
# step with a network. Node 24.21.0, CI's setup-node version.
FROM node:24.21.0-bookworm-slim@sha256:d6aa754f16b3197301076f047b5def2f02ea1dbbc2ca920407d46d7ec7f87b20
# The Debian archive at one fixed time through snapshot.debian.org (#2258),
# for the base's own release (its VERSION_CODENAME), so a rebuild installs
# the same package versions; the snapshot's Release files are past their
# Valid-Until, their signatures still checked against the base's keyring.
RUN . /etc/os-release \
 && printf '%s\n' 'Acquire::Retries "5";' > /etc/apt/apt.conf.d/80cloudburrow-snapshot \
 && printf '%s\n' \
      'Types: deb' 'URIs: http://snapshot.debian.org/archive/debian/20261120T000000Z' \
      "Suites: $VERSION_CODENAME $VERSION_CODENAME-updates" 'Components: main' \
      'Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg' 'Check-Valid-Until: no' '' \
      'Types: deb' 'URIs: http://snapshot.debian.org/archive/debian-security/20261120T000000Z' \
      "Suites: $VERSION_CODENAME-security" 'Components: main' \
      'Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg' 'Check-Valid-Until: no' \
      > /etc/apt/sources.list.d/debian.sources \
 && rm -f /etc/apt/sources.list \
 && apt-get update && apt-get install -y --no-install-recommends iptables iproute2 \
 && rm -rf /var/lib/apt/lists/*
COPY package.json package-lock.json /opt/sdk/
# The box links the suite's node_modules here; examples.test.mjs writes its
# snippets under node_modules/.cache as the suite's (unprivileged) user.
RUN cd /opt/sdk && npm ci --ignore-scripts --no-audit --no-fund \
 && mkdir -p node_modules/.cache && chmod 1777 node_modules/.cache
