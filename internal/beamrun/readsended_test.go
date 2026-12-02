package beamrun

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestReadsEndedPastGlobalWindow: cblaunch.py's reads_ended, which stops
// a streaming job whose reads have ended so that it ends DONE, counts an
// operator's output watermark past the end of Beam's global window as the
// end of time. Beam's Flink operators hold their output there until
// Flink's own end of time reaches them, as SpannerIO's change stream
// cleanup (Wait.OnSignal, ParDo(CleanUpReadChangeStream)) does for as
// long as the job runs, so the Spanner change streams templates' jobs ran
// forever (#2256). One held at the global window's end (the hold of a
// stateful stage's garbage-collection timer for the global window, which
// runs its @OnWindowExpiration, #2266) is the end of time too. An output
// watermark held within a window (a read fused
// with its writes, #2266) still keeps the job running.
func TestReadsEndedPastGlobalWindow(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is not on PATH: the launcher runs in Python: %v", err)
	}
	src, err := assets.ReadFile("assets/py/cblaunch.py")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	launcher := filepath.Join(dir, "cblaunch.py")
	if err := os.WriteFile(launcher, src, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(py, "-I", "-c", readsEndedScript, launcher).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("reads_ended: %v\n%s", err, out)
	}
}

const readsEndedScript = `
# Loads cblaunch.py with its Beam, gRPC and cbio imports stubbed, and
# answers its Flink REST calls from a table.
import importlib.util, sys, types

class Stub(types.ModuleType):
    def __getattr__(self, name):
        if name.startswith("__"):
            raise AttributeError(name)
        m = Stub(self.__name__ + "." + name)
        setattr(self, name, m)
        return m
    def __call__(self, *a, **k):
        return Stub(self.__name__ + "()")

for name in ["grpc", "cbio", "apache_beam", "apache_beam.io", "apache_beam.io.filesystems",
             "apache_beam.portability", "apache_beam.portability.api", "apache_beam.runners",
             "apache_beam.runners.job", "apache_beam.runners.portability"]:
    sys.modules[name] = Stub(name)
for parent, child in [("apache_beam.io", "filesystems"), ("apache_beam.runners", "job"), ("apache_beam.runners", "portability")]:
    setattr(sys.modules[parent], child, sys.modules[parent + "." + child])

spec = importlib.util.spec_from_file_location("cblaunch", sys.argv[1])
cb = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cb)

MAX = 2 ** 63 - 1
# Beam's GlobalWindow.INSTANCE.maxTimestamp() + 1 ms, as Flink reports
# CleanUpReadChangeStream's output watermark.
PAST_GLOBAL = 9223371950454776

def job(cleanup_out):
    vertices = {"v1": {"currentInputWatermark": MAX, "[4]Read.currentOutputWatermark": MAX},
                "v2": {"currentInputWatermark": MAX, "[2]CleanUp.currentInputWatermark": MAX,
                       "[2]CleanUp.currentOutputWatermark": cleanup_out}}
    def rest(method, path, body=None):
        p = path[len("http://flink"):] if path.startswith("http://flink") else path
        if p == "/jobs":
            return {"jobs": [{"id": "j", "status": "RUNNING"}]}
        if p == "/jobs/j":
            return {"vertices": [{"id": v} for v in vertices]}
        v = p.split("/")[4]
        if "?get=" not in p:
            return [{"id": k} for k in vertices[v]]
        return [{"id": k, "min": float(w)} for k, w in vertices[v].items()]
    return rest

def ended(cleanup_out):
    rest = job(cleanup_out)
    cb._rest = lambda base, method, path, body=None: rest(method, base + path, body)
    return cb.reads_ended("flink")

assert ended(MAX), "every watermark at Flink's end of time: ended"
assert ended(PAST_GLOBAL), "an output watermark past the global window's end: ended"
assert ended(PAST_GLOBAL - 1), "an output watermark at the global window's end (a GC timer's hold, #2266): ended"
assert not ended(PAST_GLOBAL - 2), "an output watermark before the global window's end: still running"
assert not ended(1795998671000), "an output watermark within a window: still running"
print("ok")
`
