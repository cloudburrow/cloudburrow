# The Python side of testdata/relayclients (#2689): a Cloud Run service whose
# official Cloud Storage client (google-cloud-storage) is built with no
# options, as on Google Cloud, and reads CB_BUCKET/CB_OBJECT at
# storage.googleapis.com through the shared Google API relay. requests
# trusts the relay's CA through REQUESTS_CA_BUNDLE, which the pod was given.
import http.server
import os

from google.cloud import storage


def emulator_env():
    return ",".join(sorted(k for k in os.environ
                           if k.endswith("_EMULATOR_HOST") or k.startswith("CLOUDBURROW_")))


def read():
    """The object, read with the official client as on Google Cloud."""
    bad = emulator_env()
    try:
        if bad:
            raise RuntimeError("emulator variables set: " + bad)
        client = storage.Client()
        data = client.bucket(os.environ["CB_BUCKET"]).blob(os.environ["CB_OBJECT"]).download_as_bytes()
        return "OK python content=" + data.decode(), 200
    except Exception as e:  # reported to the test
        return "ERR python %s: %s" % (type(e).__name__, e), 500


class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        text, code = read()
        body = (text + "\n").encode()
        self.send_response(code)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


if os.environ.get("CB_ONCE"):
    # One read, printed, then exit (a Kubernetes Engine pod).
    text, code = read()
    print("RESULT " + text, flush=True)
    raise SystemExit(0 if code == 200 else 1)

http.server.ThreadingHTTPServer(("", int(os.environ.get("PORT", "8080"))), Handler).serve_forever()
