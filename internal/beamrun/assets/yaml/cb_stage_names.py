# Applies Apache Beam's own fix #40699 (apache/beam commit b79a172cb3d6,
# 2026-11-18, after Beam 2.78.0) to the Dataflow runner's stager in
# Yaml_Template's launcher image (internal/beamrun/yaml.go): artifacts of
# different environments that share a name but not their content (each
# Python environment's requirements.txt, in a Beam YAML pipeline with a
# Python provider's packages) are staged to distinct objects in the
# staging location, as <name>-<sha256><ext>, instead of the second
# overwriting the first; the worker-local name (the artifact's
# staged_name) is kept. Beam 2.78.0's _stage_resources wrote both under
# one name, so the provider's environment installed the main one's
# requirements. Apache-2.0 (third_party/apache-beam/PROVENANCE.md).
#
# It runs once, at the image's build, and fails the build unless the code
# it changes is Beam 2.78.0's.
import importlib.util
import sys

path = importlib.util.find_spec("apache_beam.runners.dataflow.internal.apiclient").origin
src = open(path).read()

role_rewrite = """          if is_staged_role:
            # We should not be overriding this, as dep.role_payload.staged_name
            # refers to the desired name on the worker, whereas staged_name
            # refers to its placement in a distributed filesystem.
            # TODO(heejong): Clean this up.
            dep.role_payload = beam_runner_api_pb2.ArtifactStagingToRolePayload(
                staged_name=remote_name).SerializeToString()
"""

edits = [
    ("    staged_hashes = {}\n    for _, env in sorted(",
     "    staged_hashes = {}\n"
     "    # remote_name -> sha256, to detect different content staged under one name.\n"
     "    staged_names = {}\n"
     "    for _, env in sorted(", 1),
    ("          is_staged_role = True\n", "", 1),
    ("          is_staged_role = False\n", "", 1),
    (role_rewrite, "", 2),
    ("""        else:
          resources.append(
              (type_payload.path, remote_name, type_payload.sha256))
          staged_paths[type_payload.path] = remote_name
          staged_hashes[type_payload.sha256] = remote_name
""", """        else:
          if staged_names.get(remote_name,
                              type_payload.sha256) != (type_payload.sha256):
            # Different content already staged under this name (e.g. each
            # Python environment stages its own requirements.txt).  Stage this
            # one as <name>-<sha256><ext> instead of overwriting it.  The
            # worker-local name (role_payload.staged_name) is unaffected.
            stem, ext = os.path.splitext(remote_name)
            remote_name = '%s-%s%s' % (stem, type_payload.sha256, ext)
            _LOGGER.info(
                'Artifact %s collides with a staged artifact of the same name '
                'and different content; staging it as %s.',
                type_payload.path,
                remote_name)
          resources.append(
              (type_payload.path, remote_name, type_payload.sha256))
          staged_paths[type_payload.path] = remote_name
          staged_hashes[type_payload.sha256] = remote_name
          staged_names[remote_name] = type_payload.sha256
""", 1),
]
for old, new, count in edits:
    if src.count(old) != count:
        sys.exit("%s: Beam's _stage_resources is not 2.78.0's (%d of %r)" % (path, src.count(old), old[:60]))
    src = src.replace(old, new)
open(path, "w").write(src)
print("patched", path)
