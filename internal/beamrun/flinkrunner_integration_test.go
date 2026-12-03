//go:build integration

package beamrun

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestFlinkStatefulSideInput (#2256) runs testdata/flinkrunner's
// CbStatefulSideInputTest, a streaming pipeline whose last stage is a
// keyed stateful DoFn that reads a side input and whose output nothing
// consumes, behind Redistribute.arbitrarily() and Redistribute.byKey()
// (the shape of Google's Cdc_Data_Generator), on the job server image's
// portable Flink runner with the patched classes before its jar, as
// jobServerScript runs them. Beam 2.78.0's runner left such a stage out
// of the Flink job, so it processed nothing, and kept state in
// Redistribute.arbitrarily()'s GroupByKey for every element, so each
// checkpoint was larger than the last. The stage must process elements
// and fire its timers, and the checkpointed state stop growing. First,
// CbRedistributeBatchTest: the same transforms in a batch job, whose
// translator does not run Redistribute natively, still bring every element
// to the stateful DoFn. Then (#2396) CbSchemaSideInputTest: SpannerIO's
// streaming write's shape, a singleton view computed by an Impulse-fed
// ParDo that reads another singleton view, read by a streaming main input;
// Beam 2.78.0's runner lowered that ParDo's input watermark to the start of
// time once its bundle finished with the element waiting for the side
// input, so the view never fired and nothing was written.
//
// It runs in a container of the image on a Docker network of its own
// with no route out (--internal), with the patches and the test's source
// mounted read-only and nothing else of the host: the Java SDK harness
// runs in the same JVM (Beam's EMBEDDED environment).
func TestFlinkStatefulSideInput(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is not on PATH")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	patches, err := filepath.Abs(filepath.Join("assets", "java"))
	if err != nil {
		t.Fatal(err)
	}
	src, err := filepath.Abs(filepath.Join("testdata", "flinkrunner"))
	if err != nil {
		t.Fatal(err)
	}
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	network := "cb-beamrun-test-" + suffix
	if out, err := exec.CommandContext(ctx, "docker", "network", "create", "--internal", network).CombinedOutput(); err != nil {
		t.Fatalf("docker network create: %v: %s", err, out)
	}
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() })
	name := "cb-beamrun-test-" + suffix
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", "-v", name).Run() })
	var files []string
	for _, f := range jobServerPatches {
		files = append(files, "/cb-patch/"+f)
	}
	script := "set -e; mkdir -p /tmp/cb-patch /tmp/cb-test" +
		"; javac -nowarn -d /tmp/cb-patch -cp 'jars/*' " + strings.Join(files, " ") +
		"; javac -nowarn -d /tmp/cb-test -cp '/tmp/cb-patch:jars/*' /cb-test/*.java" +
		"; java -Xmx3g -cp '/tmp/cb-test:/tmp/cb-patch:jars/*' org.apache.beam.runners.flink.CbRedistributeBatchTest" +
		"; java -Xmx3g -cp '/tmp/cb-test:/tmp/cb-patch:jars/*' org.apache.beam.runners.flink.CbSchemaSideInputTest 120" +
		"; exec java -Xmx3g -cp '/tmp/cb-test:/tmp/cb-patch:jars/*' org.apache.beam.runners.flink.CbStatefulSideInputTest 300"
	out, err := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", name, "--network", network, "--memory", "4g",
		"-v", patches+":/cb-patch:ro", "-v", src+":/cb-test:ro", "--entrypoint", "sh", JobServerImage, "-c", script).CombinedOutput()
	var report []string
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "CBTEST ") {
			report = append(report, l)
		}
	}
	if err != nil || strings.Count(string(out), "CBTEST PASS") != 3 {
		t.Fatalf("CbRedistributeBatchTest, CbSchemaSideInputTest and CbStatefulSideInputTest: %v\n%s\n%s", err, strings.Join(report, "\n"), lastLines(string(out), 40))
	}
	t.Log(strings.Join(report, "\n"))
}
