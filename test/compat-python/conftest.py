"""Official Python SDK compatibility suite for CloudBurrow (#287).

Configuration comes from the running instance itself: `cloudburrow env
--format json` for every variable a developer would export, and nothing
else. Two guards hold for the whole run:

* ADC: GOOGLE_APPLICATION_CREDENTIALS must be the fixture `cloudburrow env`
  generated, and google.auth.default() must resolve to it. Otherwise a
  misconfigured endpoint could succeed against real Google.
* Loopback: every connection made through Python sockets must be to a
  loopback address. That covers the HTTP clients, such as Cloud Storage. The
  gRPC clients connect from C, where Python cannot see, so for those the
  guard checks every channel target instead: channel_target() refuses
  anything that is not loopback, and each gRPC test builds its channel through
  it. The emulator variables the clients build their own channels from
  (GRPC_EMULATOR_VARIABLES) are checked the same way.

A violation fails the session even if the test that caused it caught the
exception.

Every service API call needs a credential the instance issued (#3413), as
every Google API does. The suite's clients present the access token the
fixture is exchanged for at the instance's token endpoint (its token_uri):
instance_credentials() for an HTTP client, instance_channel() for a gRPC one.
The clients that read an emulator variable dial a plaintext channel of their
own, with no credential (or Firestore's "Bearer owner", which is none), so
while tests run every grpc.insecure_channel to a loopback target presents the
token too, where a call sets no authorization of its own (_present_on_channels).
A test that checks what a caller without a credential is answered uses
anonymous_channel(); the docs/examples blocks run with the token off
(no_instance_token()), so a block that sends no credential fails.
"""

import collections
import contextlib
import ipaddress
import json
import os
import shlex
import socket
import subprocess

import grpc
import pytest

VIOLATIONS = []

# Read by the official clients themselves, each of which then dials a
# plaintext gRPC channel no Python socket sees. Checked at session start.
GRPC_EMULATOR_VARIABLES = (
    "PUBSUB_EMULATOR_HOST",
    "FIRESTORE_EMULATOR_HOST",
    "DATASTORE_EMULATOR_HOST",
    "BIGTABLE_EMULATOR_HOST",
    "SPANNER_EMULATOR_HOST",
)


class GuardError(RuntimeError):
    """A request would have left loopback, or real credentials were in use."""


def is_loopback(host):
    host = host.strip("[]")
    if host == "localhost":
        return True
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return False


def refuse(what):
    VIOLATIONS.append(what)
    raise GuardError(what)


def channel_target(addr):
    """Return addr for a gRPC channel, refusing any non-loopback target."""
    host = addr.rsplit(":", 1)[0]
    if not is_loopback(host):
        refuse(f"gRPC channel target {addr!r} is not loopback")
    return addr


_real_connect = socket.socket.connect
_real_getaddrinfo = socket.getaddrinfo


def _guarded_connect(self, address):
    if self.family in (socket.AF_INET, socket.AF_INET6) and not is_loopback(str(address[0])):
        refuse(f"connection to {address!r} is not loopback")
    return _real_connect(self, address)


def _guarded_getaddrinfo(host, *args, **kwargs):
    # Refused before any lookup: resolving www.googleapis.com is already a
    # request that left the machine.
    if host is not None and not is_loopback(str(host)):
        refuse(f"name lookup for {host!r} is not loopback")
    return _real_getaddrinfo(host, *args, **kwargs)


def load_instance_env():
    """The instance's variables, from `cloudburrow env --format json`, or
    from CLOUDBURROW_ENV_JSON, a file in that same format, for a server run
    without an instance (the builtin `cloudburrow storage-server` in CI)."""
    if os.environ.get("CLOUDBURROW_ENV_JSON"):
        with open(os.environ["CLOUDBURROW_ENV_JSON"]) as f:
            return json.load(f)
    binary = os.environ.get("CLOUDBURROW_BIN", "cloudburrow")
    args = shlex.split(os.environ.get("CLOUDBURROW_ARGS", ""))
    out = subprocess.run([binary, "env", "--format", "json", *args], check=True, capture_output=True, text=True).stdout
    return json.loads(out)


CLOUD_PLATFORM = "https://www.googleapis.com/auth/cloud-platform"
_instance_creds = None
_presenting = True


def instance_credentials():
    """The fixture's credentials, which refresh at the instance's token
    endpoint: what application default credentials resolve to."""
    global _instance_creds
    if _instance_creds is None:
        import google.auth

        _instance_creds, _ = google.auth.default(scopes=[CLOUD_PLATFORM])
    return _instance_creds


def instance_token():
    """An access token the instance minted for the fixture's account."""
    import google.auth.transport.requests

    creds = instance_credentials()
    if not creds.valid:
        creds.refresh(google.auth.transport.requests.Request())
    return creds.token


class _CallDetails(collections.namedtuple("_CallDetails", ("method", "timeout", "metadata", "credentials",
                                                           "wait_for_ready", "compression")),
                   grpc.ClientCallDetails):
    pass


class _InstanceToken(grpc.UnaryUnaryClientInterceptor, grpc.UnaryStreamClientInterceptor,
                     grpc.StreamUnaryClientInterceptor, grpc.StreamStreamClientInterceptor):
    """Sets the instance's token on a call that carries no authorization of
    its own. "Bearer owner", which Firestore's client sends under
    FIRESTORE_EMULATOR_HOST, is no credential, so it is replaced."""

    def _details(self, details):
        md = [(k, v) for k, v in (details.metadata or ()) if not (k.lower() == "authorization" and v == "Bearer owner")]
        if not any(k.lower() == "authorization" for k, _ in md):
            md.append(("authorization", f"Bearer {instance_token()}"))
        return _CallDetails(details.method, details.timeout, md, details.credentials,
                            getattr(details, "wait_for_ready", None), getattr(details, "compression", None))

    def intercept_unary_unary(self, continuation, details, request):
        return continuation(self._details(details), request)

    def intercept_unary_stream(self, continuation, details, request):
        return continuation(self._details(details), request)

    def intercept_stream_unary(self, continuation, details, requests):
        return continuation(self._details(details), requests)

    def intercept_stream_stream(self, continuation, details, requests):
        return continuation(self._details(details), requests)


def instance_channel(addr, **kwargs):
    """A plaintext gRPC channel to addr, refusing any non-loopback target, on
    which every call presents the instance's token."""
    return grpc.intercept_channel(_real_insecure_channel(channel_target(addr), **kwargs), _InstanceToken())


def anonymous_channel(addr, **kwargs):
    """A plaintext gRPC channel to addr that presents no credential, for a
    test that checks what such a caller is answered."""
    return _real_insecure_channel(channel_target(addr), **kwargs)


@contextlib.contextmanager
def no_instance_token():
    """Channels made inside present no credential of their own."""
    global _presenting
    was, _presenting = _presenting, False
    try:
        yield
    finally:
        _presenting = was


_real_insecure_channel = grpc.insecure_channel


def _presenting_insecure_channel(target, options=None, compression=None):
    channel = _real_insecure_channel(target, options=options, compression=compression)
    host = target.split("///")[-1].rsplit(":", 1)[0]
    if _presenting and is_loopback(host):
        channel = grpc.intercept_channel(channel, _InstanceToken())
    return channel


def _present_on_channels():
    """Make the plaintext channels the emulator-variable clients dial
    present the instance's token: grpc.insecure_channel, and the modules that
    bound it by name at import."""
    import importlib

    grpc.insecure_channel = _presenting_insecure_channel
    for module in ("google.cloud.datastore._gapic", "google.cloud.bigtable.data._sync_autogen.client"):
        try:
            mod = importlib.import_module(module)
        except ImportError:
            continue
        if getattr(mod, "insecure_channel", None) is _real_insecure_channel:
            mod.insecure_channel = _presenting_insecure_channel


def pytest_sessionstart(session):
    try:
        env = load_instance_env()
    except (OSError, subprocess.CalledProcessError) as err:
        pytest.exit(f"cannot read the instance's environment from `cloudburrow env`: {err}", returncode=2)

    fixture = env.get("GOOGLE_APPLICATION_CREDENTIALS", "")
    # Empty is unset: CI clears it deliberately. Anything else must be the
    # fixture itself.
    given = os.environ.get("GOOGLE_APPLICATION_CREDENTIALS", "")
    if given and given != fixture:
        pytest.exit(
            f"GOOGLE_APPLICATION_CREDENTIALS is {given!r}, not the fixture {fixture!r}: "
            "refusing to run where real credentials could be used",
            returncode=3,
        )
    for key, value in env.items():
        os.environ[key] = value
    # The default-credentials lookup must land on the fixture and nowhere
    # else, such as a gcloud login in the home directory.
    import google.auth

    creds, _ = google.auth.default()
    with open(fixture) as f:
        email = json.load(f).get("client_email")
    if getattr(creds, "service_account_email", None) != email:
        pytest.exit(f"application default credentials resolved to {creds!r}, not the fixture", returncode=3)

    for name in GRPC_EMULATOR_VARIABLES:
        if name in os.environ:
            channel_target(os.environ[name])
    socket.socket.connect = _guarded_connect
    socket.getaddrinfo = _guarded_getaddrinfo
    _present_on_channels()


def pytest_sessionfinish(session, exitstatus):
    if VIOLATIONS:
        print("\nloopback or credentials guard violations:\n  " + "\n  ".join(VIOLATIONS))
        session.exitstatus = 4


@pytest.fixture
def project():
    return os.environ["GOOGLE_CLOUD_PROJECT"]


@pytest.fixture
def suffix(request):
    """A per-test suffix, so reruns against one instance never collide."""
    import time

    return f"{os.getpid()}-{int(time.time() * 1000) % 10**9}"


def require(name):
    """The value of an instance variable, or a skip when the instance does not
    export it: the opt-in services are tested only where they are enabled,
    as the Go suite's harness does."""
    value = os.environ.get(name, "")
    if not value:
        pytest.skip(f"{name} is not exported by this instance: its service is not enabled")
    return value
