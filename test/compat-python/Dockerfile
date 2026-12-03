# The box the official Python suite runs in (#2174): test/tools/sdkbox runs
# `make compat-python` here, in a container on an internal Docker network
# with no route out, never on the host. The suite's own guard (conftest.py)
# watches Python sockets only, and the gRPC clients connect from C, where it
# cannot see; the box's nat table sees every connection whatever makes it.
# iptables for that table, and the clients from the hash-locked
# requirements.lock, the same install `make compat-python` made on the host
# before. The install is the only step with a network.
FROM python:3.12-slim@sha256:5e2bdb1b0d542d5039cffb8181c65930093949194a65c365dfb1b0fe13a4fa5b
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
COPY requirements.lock /opt/sdk/requirements.lock
RUN python -m venv /opt/py && /opt/py/bin/pip install --no-cache-dir --quiet --require-hashes -r /opt/sdk/requirements.lock
ENV PATH=/opt/py/bin:$PATH PYTHONDONTWRITEBYTECODE=1
