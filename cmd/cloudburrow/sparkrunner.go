package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/egress"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/portrange"
	"github.com/cloudburrow/cloudburrow/internal/sparkproc"
)

// sparkRuntime is one runtime version of BigQuery's stored procedures for
// Apache Spark (#2104), pinned in dependencies.json
// (components.bigqueryml.spark*): the official apache/spark image of the
// Spark and Java of that Managed Service for Apache Spark runtime, and
// Google's BigQuery connector for that Spark from Maven Central.
type sparkRuntime struct {
	image string
	// rImage is the same Spark's official -python3-r- image, which
	// SparkR workloads and Dataproc clusters run in (#2162): R runs in it
	// at runtime only, never in the CLI or the repository, as the MySQL
	// images' GPL server does.
	rImage                      string
	connectorURL, connectorSHA  string
	connectorFile, sparkVersion string
	// kernel builds a Jupyter session's kernel image on image (#2162):
	// Almond for the Spark's Scala, and Spark's Scala Connect client of
	// that Spark (dependencies.json's components.bigqueryml.dataprocKernels).
	kernel *sparkproc.KernelRuntime
	// connectServer is the Spark Connect server jar on Maven Central
	// (path, SHA-256) when the image's Spark has none (Spark 3.5:
	// dependencies.json's components.bigqueryml.dataprocConnectServer35).
	connectServer *lakeJar
	// python is the Python a Dataproc cluster image version ships, which
	// its nodes run (#2490); nil runs the Spark image's own.
	python *nodePython
}

// nodePython is a python-build-standalone release build (CPython, PSF
// licence; the build scripts MPL-2.0) of one Python, for each Docker
// architecture: its file name in the GitHub release and SHA-256, pinned in
// dependencies.json (components.bigqueryml.dataprocNodePython*).
type nodePython struct {
	version, release string
	files, sha256    map[string]string
}

const pythonBuildStandalone = "https://github.com/astral-sh/python-build-standalone/releases/download/"

// pbsRelease is the python-build-standalone release the clusters' Pythons
// come from: its newest with a Python 3.10 build (3.10.22), with 3.11.17
// and 3.12.15.
const pbsRelease = "20261009"

func pbsPython(version, full string, amd64, arm64 string) *nodePython {
	name := func(arch string) string {
		return "cpython-" + full + "+" + pbsRelease + "-" + arch + "-unknown-linux-gnu-install_only_stripped.tar.gz"
	}
	return &nodePython{version: version, release: pbsRelease,
		files:  map[string]string{"amd64": name("x86_64"), "arm64": name("aarch64")},
		sha256: map[string]string{"amd64": amd64, "arm64": arm64}}
}

// The Pythons of Dataproc's image versions, as their pages list them
// (re-read 2026-12-03:
// https://docs.cloud.google.com/dataproc/docs/concepts/versioning/dataproc-release-2.1
// and its 2.2, 2.3 and 3.0 pages): 2.1 Python 3.10, 2.2 and 2.3 Python
// 3.11, 3.0 Python 3.12.
var (
	nodePython310 = pbsPython("3.10", "3.10.22",
		"caa66b308e10f35b8114054df7d927903f971f631cfa3237b84c40d5d5f35549",
		"ecbe978a7ecbeb3a9aed67bb5d161180701513b4fa8101037b2a3f1ac11e96be")
	nodePython311 = pbsPython("3.11", "3.11.17",
		"89db7607ebadb77a64709d159b86555d995368ec385a2ab33b00477790c543b0",
		"7e7e24eee3467dd666aff379c34c4ef3e6bc7142aec7d5ba783765df7da999a6")
	nodePython312 = pbsPython("3.12", "3.12.15",
		"ffa8f85f1b56e88b687f08d743d817015524b86a9365fd921243132b80f1a36d",
		"2e1ba0e7f22e01c534caebf7f09e7820322bc0d055271d3434af671e8400f96f")
)

// withPython is rt with the cluster image version's Python.
func withPython(rt sparkRuntime, py *nodePython) sparkRuntime {
	rt.python = py
	return rt
}

// fetch is py's build for arch in dir, fetched from its GitHub release
// and checked against its pin on the first use (fetchPinned).
func (py *nodePython) fetch(ctx context.Context, dir, arch string, out io.Writer) (string, error) {
	file, ok := py.files[arch]
	if !ok {
		return "", fmt.Errorf("no Python %s build is pinned for %q", py.version, arch)
	}
	return fetchPinned(ctx, filepath.Join(dir, file), pythonBuildStandalone+py.release+"/"+strings.ReplaceAll(file, "+", "%2B"),
		py.sha256[arch], "Python "+py.version+" for Dataproc clusters' nodes", out)
}

// sparkRuntimes are the runtime versions, as Managed Service for Apache
// Spark's runtime pages list their components (re-read 2026-11-21:
// https://docs.cloud.google.com/managed-spark/docs/concepts/versions/spark-runtime-2.3
// and its 1.2, 2.2, 3.0 and 4.0 pages): 1.2, 2.2 (the default) and 2.3 run
// Spark 3.5 on Java 17; 3.0 Spark 4.0.1 on Java 21; 4.0 Spark 4.2.0 on
// Java 25.
var (
	spark35Runtime = sparkRuntime{
		image:         components.DataprocGKESparkImage,
		rImage:        "apache/spark@sha256:2442368ef4a5ca60e81604cf48d22d847344d009237cd21a1943b060278898bb", // 3.5.9-scala2.12-java17-python3-r-ubuntu
		connectorURL:  "https://repo1.maven.org/maven2/com/google/cloud/spark/spark-3.5-bigquery/0.46.2/spark-3.5-bigquery-0.46.2.jar",
		connectorSHA:  "817aafccd47b4756f7ae5bb51b509d5642140ead0fb3da06f1a20c24e9baa0ac",
		connectorFile: "spark-3.5-bigquery-0.46.2.jar", sparkVersion: "3.5",
		kernel: &sparkproc.KernelRuntime{Scala: "2.12.18", Spark: "3.5.9", Python: "3.5"},
		connectServer: &lakeJar{"org/apache/spark/spark-connect_2.12/3.5.9/spark-connect_2.12-3.5.9.jar",
			"cd2342517d42bc02c14ac92e4676e51e948ea4fc1995ed9df6c016dc02b02b98"},
	}
	spark40Runtime = sparkRuntime{
		image:         "apache/spark@sha256:fb5c5e61e7bb1be94b7f3a31afe1f73c5b4d20b6008f4ffa7278fc085da08a9e", // 4.0.1-scala2.13-java21-python3-ubuntu
		rImage:        "apache/spark@sha256:b374a4f28ed5852cbe036c14fd41e29a02fdb7e4fd7cf0e233bcc22f0272b967", // 4.0.1-scala2.13-java21-python3-r-ubuntu
		connectorURL:  "https://repo1.maven.org/maven2/com/google/cloud/spark/spark-4.0-bigquery/0.46.2/spark-4.0-bigquery-0.46.2.jar",
		connectorSHA:  "b09c4455875d7811971796091371d4dda646029b349c35ef95f578f133607e0e",
		connectorFile: "spark-4.0-bigquery-0.46.2.jar", sparkVersion: "4.0",
		kernel: &sparkproc.KernelRuntime{Scala: "2.13.16", Spark: "4.0.1", Python: "4"},
	}
	spark42Runtime = sparkRuntime{
		image:         "apache/spark@sha256:0a8fa37711b6afe90a1bfe4427a6415b0f315f51f6957ca1bee77d255ebb9e86", // 4.2.0-scala2.13-java25-python3-ubuntu
		rImage:        "apache/spark@sha256:0686eefef011f8c2bd272f255e30adf911731c574582116c8d8dc9182c7c9565", // 4.2.0-scala2.13-java25-python3-r-ubuntu
		connectorURL:  "https://repo1.maven.org/maven2/com/google/cloud/spark/spark-4.2-bigquery/0.46.2/spark-4.2-bigquery-0.46.2.jar",
		connectorSHA:  "45778166a2ebdf1a0e2d758fc0970ff65673f026bc3cb9014dcc242fcba00977",
		connectorFile: "spark-4.2-bigquery-0.46.2.jar", sparkVersion: "4.2",
		kernel: &sparkproc.KernelRuntime{Scala: "2.13.18", Spark: "4.2.0", Python: "4"},
	}
	sparkRuntimes = map[string]sparkRuntime{"1.2": spark35Runtime, "2.2": spark35Runtime, "2.3": spark35Runtime,
		"3.0": spark40Runtime, "4.0": spark42Runtime}

	// Dataproc clusters' image versions (#2162), as the image version
	// list has their Spark (re-read 2026-11-22:
	// https://docs.cloud.google.com/dataproc/docs/concepts/versioning/dataproc-version-clusters):
	// 2.1 Spark 3.3.2, 2.2 and 2.3 Spark 3.5.3, 3.0 Spark 4.1.2. Each runs
	// the official image of its Spark with Python and R, Google's
	// connector for that Spark on its class path.
	spark33Cluster = sparkRuntime{
		rImage:        "apache/spark@sha256:563f9fdb447a9238c50bdb79301368f26df186cbae197f57eb1da0e6efcb7287", // 3.3.3-scala2.12-java11-python3-r-ubuntu
		connectorURL:  "https://repo1.maven.org/maven2/com/google/cloud/spark/spark-3.3-bigquery/0.46.2/spark-3.3-bigquery-0.46.2.jar",
		connectorSHA:  "fb700b2d4899ea4823b6f3650273301913323ca0752fc53e8e83e02cee7d1e0a",
		connectorFile: "spark-3.3-bigquery-0.46.2.jar", sparkVersion: "3.3",
	}
	spark41Cluster = sparkRuntime{
		rImage:        "apache/spark@sha256:4db9a9d28c9fb0a386e224d4201a79e07df825761574b5fd8873c78a2d5b60ea", // 4.1.2-scala2.13-java21-python3-r-ubuntu
		connectorURL:  "https://repo1.maven.org/maven2/com/google/cloud/spark/spark-4.1-bigquery/0.46.2/spark-4.1-bigquery-0.46.2.jar",
		connectorSHA:  "4bcfadd6898f98141a44d696824f807bb3d0565e7ec590854ef9d7a7b294b6da",
		connectorFile: "spark-4.1-bigquery-0.46.2.jar", sparkVersion: "4.1",
	}
	sparkClusters = map[string]sparkRuntime{"2.1": withPython(spark33Cluster, nodePython310),
		"2.2": withPython(spark35Runtime, nodePython311), "2.3": withPython(spark35Runtime, nodePython311),
		"3.0": withPython(spark41Cluster, nodePython312)}
)

// sparkDefaultRuntime is the runtime a procedure with no runtime_version
// runs on: the default version.
const sparkDefaultRuntime = "2.2"

// sparkRunnerEnabled is whether `up` serves the Spark procedure runner:
// with BigQuery enabled, whose front runs the procedures on it.
func sparkRunnerEnabled(cfg config.Config) bool {
	return serviceEnabled(cfg, config.ServiceBigQuery) && cfg.Endpoints.Spark >= 0
}

// sparkRunnerService serves internal/sparkproc on --port-spark: on
// loopback, and to the BigQuery front through cloudburrow-host.
type sparkRunnerService struct {
	// docker is the runner's engine, which the Dataproc API's batches and
	// sessions (#2156) run on too.
	docker *sparkproc.Docker
	addr   string
	srv    *http.Server
	ln     net.Listener
	h      http.Handler
}

// newSparkRunner is the runner, or nil when sparkRunnerEnabled is false.
// live is the instance's bound addresses (BigQuery's, its Storage API's,
// Cloud Logging's and the Artifact Registry's, the Run port), read at each
// run. mint mints the instance's token for a service account, for an
// invoker's @@spark_proc_properties.service_account. keyCheck checks a
// job's customer-managed key on the instance's Cloud KMS (cmekKeys' Usable).
func newSparkRunner(cfg config.Config, out io.Writer, live func() map[string]string, mint func(email string) (string, error),
	keyCheck func(ctx context.Context, project, agent, key string) error, registryToken func() string) *sparkRunnerService {
	if !sparkRunnerEnabled(cfg) {
		return nil
	}
	d := newSparkDocker(cfg, out, live, mint, keyCheck, registryToken)
	if cfg.Mode != config.ModePersistent {
		d.RemoveDisks("")
	}
	return &sparkRunnerService{docker: d, addr: net.JoinHostPort(cfg.BindAddress, strconv.Itoa(cfg.Endpoints.Spark)), h: sparkproc.NewServer(d)}
}

// newSparkDocker is the runner's engine, its downloads cached in the
// state directory's models/spark; prefetch fills them (#2696).
func newSparkDocker(cfg config.Config, out io.Writer, live func() map[string]string, mint func(email string) (string, error),
	keyCheck func(ctx context.Context, project, agent, key string) error, registryToken func() string) *sparkproc.Docker {
	cache := filepath.Join(cfg.StateDir, "models", "spark")
	var mu sync.Mutex
	addr := func(name string) func() string {
		return func() string { return live()[name] }
	}
	runtime := func(rt sparkRuntime) sparkproc.Runtime {
		r := sparkproc.Runtime{Image: rt.image, RImage: rt.rImage, Kernel: rt.kernel, Connector: func(ctx context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			return fetchSparkConnector(ctx, cache, rt, out)
		}}
		if j := rt.connectServer; j != nil {
			r.ConnectServer = func(ctx context.Context) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				return fetchPinned(ctx, filepath.Join(cache, j.file()), mavenCentral+j.path, j.sha256, j.file(), out)
			}
		}
		return r
	}
	runtimes, clusters := map[string]sparkproc.Runtime{}, map[string]sparkproc.Runtime{}
	for v, rt := range sparkRuntimes {
		runtimes[v] = runtime(rt)
	}
	for v, rt := range sparkClusters {
		r := runtime(rt)
		if py := rt.python; py != nil {
			r.Python = &sparkproc.NodePython{Version: py.version, Fetch: func(ctx context.Context, arch string) (string, error) {
				mu.Lock()
				defer mu.Unlock()
				return py.fetch(ctx, filepath.Join(cache, "python"), arch, out)
			}}
		}
		clusters[v] = r
	}
	// The batches' and sessions' Spark event logs, which the instance's
	// History Server reads (their Spark UI, #2162).
	history := filepath.Join(cfg.InstanceDir(), "spark-history")
	if err := os.MkdirAll(history, 0o777); err == nil {
		_ = os.Chmod(history, 0o777)
	} else {
		history = ""
	}
	// The Dataproc clusters' nodes' disks (#2188), which outlive the
	// instance's restart in persistent mode, as the clusters do; an
	// ephemeral instance's clusters start afresh, and so do their disks.
	disks := filepath.Join(cfg.InstanceDir(), "dataproc-disks")
	d := &sparkproc.Docker{
		Runtimes: runtimes,
		Clusters: clusters,
		History:  history,
		Disks:    disks,
		Default:  sparkDefaultRuntime,
		BigQuery: addr("bigquery"),
		Storage:  addr("bigquery-storage"),
		Registry: addr("run"),
		// A Dataproc cluster's Hadoop, Hive and Pig reach the instance's
		// Cloud Storage (#2162).
		GCS:       addr("storage"),
		Ecosystem: dataprocEcosystem(filepath.Join(cache, "dataproc"), cfg.Name, cfg.AllowUnconfinedContainers, out),
		IPython:   ipythonHome(filepath.Join(cache, "dataproc"), out),
		Mint:      mint,
		// The registry reads a container_image as the instance's account.
		RegistryToken: registryToken,
		KeyCheck:      keyCheck,
		Instance:      cfg.Name,
		Cache:         cache,
		Logf:          func(format string, args ...any) { fmt.Fprintf(out, "cloudburrow: "+format+"\n", args...) },
		Log:           sparkLogger(func() string { return live()["logging"] }),
	}
	return d
}

// fetchSparkConnector is rt's connector jar in dir, fetched from Maven
// Central and checked against its pin on the first use (fetchPinned).
func fetchSparkConnector(ctx context.Context, dir string, rt sparkRuntime, out io.Writer) (string, error) {
	return fetchPinned(ctx, filepath.Join(dir, rt.connectorFile), rt.connectorURL, rt.connectorSHA,
		"the BigQuery connector for Spark "+rt.sparkVersion, out)
}

// sparkLogger writes each line of a Spark procedure's output to the
// instance's Cloud Logging, when it serves it, as the
// bigquery.googleapis.com/SparkJob resource the page documents: labels
// resource_container (the project), location and spark_job_id, and the
// entry's labels.component DRIVER or EXECUTOR
// (https://docs.cloud.google.com/bigquery/docs/spark-procedures).
func sparkLogger(logging func() string) func(sparkproc.LogEntry) {
	// The instance's own Cloud Logging, the one URL this client is given,
	// with the owner's token (#3413).
	client := ownerHTTPWith(egress.Client(&http.Client{Timeout: 10 * time.Second}))
	return func(e sparkproc.LogEntry) {
		base := logging()
		if base == "" {
			return
		}
		var entry map[string]any
		if t := e.Job.Log; t != nil {
			// A Dataproc workload's (#2156): the driver's output in
			// dataproc.googleapis.com/output, Spark's own log4j lines in
			// dataproc.googleapis.com/spark with their component, as the
			// batch monitoring page names those logs
			// (https://docs.cloud.google.com/dataproc-serverless/docs/guides/monitor-troubleshoot-batches,
			// read 2026-11-22).
			logID, labels := t.Output, map[string]string{}
			if e.Spark {
				logID, labels["component"] = t.Spark, strings.ToLower(e.Component)
			}
			entry = map[string]any{"logName": "projects/" + e.Job.Project + "/logs/" + logID, "severity": e.Severity,
				"timestamp": e.Time.UTC().Format(time.RFC3339Nano), "textPayload": e.Text,
				"resource": map[string]any{"type": t.Type, "labels": t.Labels}, "labels": labels}
		} else {
			entry = map[string]any{
				"logName":     "projects/" + e.Job.Project + "/logs/" + sparkLogID,
				"severity":    e.Severity,
				"timestamp":   e.Time.UTC().Format(time.RFC3339Nano),
				"textPayload": e.Text,
				"resource": map[string]any{"type": "bigquery.googleapis.com/SparkJob", "labels": map[string]string{
					"resource_container": e.Job.Project, "location": e.Job.Location, "spark_job_id": e.Job.SparkJobID}},
				"labels": map[string]string{"component": e.Component},
			}
		}
		b, err := json.Marshal(map[string]any{"entries": []any{entry}})
		if err != nil {
			return
		}
		resp, err := client.Post("http://"+base+"/v2/entries:write", "application/json", bytes.NewReader(b))
		if err != nil {
			slog.Warn("spark: a log entry to Cloud Logging failed", "err", err)
			return
		}
		resp.Body.Close()
	}
}

// sparkLogID is the log the entries are written to. UNVERIFIED (docs
// re-read 2026-11-21: https://docs.cloud.google.com/bigquery/docs/spark-procedures
// names the resource and labels to filter by, not the log's ID).
const sparkLogID = "bigquery.googleapis.com%2Fspark"

func (s *sparkRunnerService) Name() string { return "spark-runner" }

func (s *sparkRunnerService) Start(context.Context) error {
	ln := takeHeldPort(s.addr) // pinEarlyPorts's (#2399)
	if ln == nil {
		var err error
		if ln, err = portrange.Listen("tcp", s.addr); err != nil {
			return fmt.Errorf("spark runner: listen on %s: %w", s.addr, err)
		}
	}
	s.ln = ln
	// Loopback-only, but a rebound or cross-site page reaches loopback
	// too (#676); the front names cloudburrow-host, which Wrap accepts.
	s.srv = &http.Server{Handler: hostguard.Wrap(runnerAuth(s.h, nil)), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return nil
}

func (s *sparkRunnerService) Stop(ctx context.Context) error {
	if s.srv == nil {
		return nil
	}
	err := s.srv.Shutdown(ctx)
	// A workload's containers whose cleanup the shutdown cut short go
	// with the runner (#2162); `cloudburrow stop` sweeps them again
	// after `up` has exited.
	sparkproc.RemoveInstance(context.Background(), s.docker.Instance)
	return err
}

// Addr is the bound address, "" before Start or for a nil runner.
func (s *sparkRunnerService) Addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}
