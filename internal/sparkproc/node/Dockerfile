# A Dataproc cluster's node image (#2490): the cluster's Spark image (the
# official apache/spark image of its image version, pinned by digest, BASE)
# with the Python its image version ships, as Google's image version pages
# list it (re-read 2026-12-03:
# https://docs.cloud.google.com/dataproc/docs/concepts/versioning/dataproc-release-2.1
# and its 2.2, 2.3 and 3.0 pages): 2.1 "conda 22.9.0 with Python 3.10", 2.2
# "conda 23.11.0 with Python 3.11", 2.3 "micromamba 2.0.5 with Python 3.11",
# 3.0 "Pixi 0.76.0 with Python 3.12". The Spark images' own python3 is
# Ubuntu's (3.8 on 20.04, 3.10 on 22.04).
#
# python.tar.gz is a python-build-standalone install_only_stripped build
# (CPython, PSF licence; the project's build scripts MPL-2.0), fetched by the
# CLI from its GitHub release and checked against its SHA-256 pin
# (dependencies.json's components.bigqueryml.dataprocNodePython*). It is
# installed in /opt/cloudburrow/python, whose bin leads the image's PATH (as
# a Dataproc node's conda environment does: the scripts pip installs, such
# as the Jupyter component's jupyter, are there), and /usr/local/bin's
# python3, python, pip3 and pip are it too, so the nodes' PySpark workers
# (PYSPARK_PYTHON=python3), the Jupyter component's server and kernels and a
# job's driver all run the image version's Python. Ubuntu's own
# /usr/bin/python3 stays, for apt.
ARG BASE=apache/spark:3.5.9-scala2.12-java17-python3-ubuntu@sha256:f3d6eaa8bab8ec2e38f3c3918a5b2f8b253c95bcb19f9e87ad0e0cdacf9df2d5
FROM ${BASE}
USER root
COPY python.tar.gz /tmp/cb-python.tar.gz
RUN set -e; mkdir -p /opt/cloudburrow; \
    tar -xzf /tmp/cb-python.tar.gz -C /opt/cloudburrow; rm -f /tmp/cb-python.tar.gz; \
    for b in python3 python pip3 pip; do ln -sf "/opt/cloudburrow/python/bin/$b" "/usr/local/bin/$b"; done; \
    python3 -I -c 'import ssl, sqlite3, ctypes, zlib, bz2, lzma, sys; print(sys.version)'
ENV PATH=/opt/cloudburrow/python/bin:$PATH
USER spark
