# The Jupyter optional component of a Dataproc cluster (#2162), built by
# the CLI on the cluster's own Spark image (the official apache/spark image
# of its image version, pinned by digest), so a notebook's Python is the
# executors'. JupyterLab and ipykernel (BSD-3-Clause), installed here and
# never part of the CLI, from the full hashed lock (requirements.txt):
# every dependency pinned by SHA-256, nothing outside the lock installed
# (--no-deps), nothing built (--only-binary). Two kernels, as the Jupyter component
# page lists them: "Python 3" and "PySpark", whose `spark` and `sc` are a
# session on the cluster's master.
# BASE is the cluster's Spark image, passed by the CLI; its default is
# image 2.2's, so the Dockerfile builds from a pinned base on its own.
ARG BASE=apache/spark:3.5.9-scala2.12-java17-python3-r-ubuntu@sha256:2442368ef4a5ca60e81604cf48d22d847344d009237cd21a1943b060278898bb
FROM ${BASE}
USER root
# requirements.txt locks it for Python 3.10 and later; image 2.1's Spark
# image's Python 3.8, where none of the releases with the lock's security
# fixes installs, has requirements-py38.txt (#2490).
COPY requirements.txt requirements-py38.txt /opt/cloudburrow/
RUN set -e; lock=/opt/cloudburrow/requirements.txt; \
    if ! python3 -c 'import sys; sys.exit(sys.version_info < (3, 10))'; then lock=/opt/cloudburrow/requirements-py38.txt; fi; \
    pip3 install --no-cache-dir --require-hashes --no-deps --only-binary :all: -r "$lock"
COPY pyspark-startup.py jupyter.sh /opt/cloudburrow/
RUN set -e; py4j="$(ls /opt/spark/python/lib/py4j-*-src.zip | head -1)"; \
    mkdir -p /usr/local/share/jupyter/kernels/pyspark; \
    printf '{"argv": ["python3", "-m", "ipykernel_launcher", "-f", "{connection_file}", "--IPKernelApp.exec_files=[\\"/opt/cloudburrow/pyspark-startup.py\\"]"], "display_name": "PySpark", "language": "python", "env": {"SPARK_HOME": "/opt/spark", "PYTHONPATH": "/opt/spark/python:%s", "PYSPARK_PYTHON": "python3"}}\n' "$py4j" \
      > /usr/local/share/jupyter/kernels/pyspark/kernel.json
USER 185
ENV HOME=/tmp
ENTRYPOINT ["/bin/bash", "/opt/cloudburrow/jupyter.sh"]
