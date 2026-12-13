# The no-egress container of TestServedClientsSendNothingOffTheMachine
# (test/compat/egresscontainer_test.go): Python and Node with Google's
# client libraries at the versions docs/security.md measured, plus
# iptables to count connection attempts. The Go probe and the sink are
# mounted at /egress when it runs.
FROM node:24.11.1-bookworm-slim@sha256:48abc13a19400ca3985071e287bd405a1d99306770eb81d61202fb6b65cf0b57
# The Debian archive at one fixed time through snapshot.debian.org (#2258), so
# a rebuild installs the same package versions and no build depends on a live
# mirror's health; the snapshot's Release files are past their Valid-Until,
# their signatures still checked against the base's keyring. Retried, and a
# stalled connection given up after 30 s (apt's default is 120 s).
RUN printf '%s\n' 'Acquire::Retries "5";' 'Acquire::http::Timeout "30";' > /etc/apt/apt.conf.d/80cloudburrow-snapshot \
 && printf '%s\n' \
      'Types: deb' 'URIs: http://snapshot.debian.org/archive/debian/20261120T000000Z' \
      'Suites: bookworm bookworm-updates' 'Components: main' \
      'Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg' 'Check-Valid-Until: no' '' \
      'Types: deb' 'URIs: http://snapshot.debian.org/archive/debian-security/20261120T000000Z' \
      'Suites: bookworm-security' 'Components: main' \
      'Signed-By: /usr/share/keyrings/debian-archive-keyring.gpg' 'Check-Valid-Until: no' \
      > /etc/apt/sources.list.d/debian.sources \
 && rm -f /etc/apt/sources.list
RUN apt-get update && apt-get install -y --no-install-recommends python3 python3-venv iptables iproute2 ca-certificates \
 && rm -rf /var/lib/apt/lists/*
# The Python and Node.js packages from lockfiles with every package's hash
# (#2806), as testdata/sqlpscconnectors installs its own: requirements.txt
# (from requirements.in) under --require-hashes, which refuses any
# distribution not hashed there, and package-lock.json under npm ci, which
# installs exactly the lock and checks each package's integrity.
COPY requirements.txt /py-requirements.txt
RUN python3 -m venv /py && /py/bin/pip install --no-cache-dir --require-hashes --no-deps --only-binary=:all: \
      --timeout 60 --retries 5 -r /py-requirements.txt \
 && rm /py-requirements.txt
COPY package.json package-lock.json /node/
RUN cd /node && npm ci --omit=dev --no-audit --no-fund --fetch-timeout=60000 --fetch-retries=5 && npm cache clean --force
