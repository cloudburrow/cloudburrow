package beamrun

// Flex Templates (#2215). Google's launcher runs the template's image, the
// image a `gcloud dataflow flex-template build` names, and the program in
// it submits the job: for Python, the file FLEX_TEMPLATE_PYTHON_PY_FILE
// names is run with the launch's parameters as its arguments and the
// DataflowRunner's options (docs.cloud.google.com/dataflow/docs/guides/
// templates/configuring-flex-templates, re-read 2026-11-24: "Flex
// Templates ... environment variables": FLEX_TEMPLATE_PYTHON_PY_FILE,
// FLEX_TEMPLATE_PYTHON_REQUIREMENTS_FILE, FLEX_TEMPLATE_PYTHON_SETUP_FILE,
// FLEX_TEMPLATE_PYTHON_EXTRA_PACKAGES and FLEX_TEMPLATE_JAVA_MAIN_CLASS).
// The image is read from the instance's own Artifact Registry, never from
// Google's, loaded into the local Docker, and run on a job network whose
// one route is the instance's APIs, as a job's pipeline is.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
	"github.com/cloudburrow/cloudburrow/internal/dockerload"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// Flex is one Flex Template launch.
type Flex struct {
	Project, Location, JobName string
	// Image is the template's container image, an Artifact Registry path
	// ({location}-docker.pkg.dev/{project}/{repository}/{image}).
	Image string
	// Args are the template's parameters, as --NAME=VALUE.
	Args []string
	// TempLocation, StagingLocation, MaxWorkers, Update and
	// TransformNameMapping (JSON) are the launch's environment, given to
	// the program as its SDK's runner options when set.
	TempLocation, StagingLocation string
	MaxWorkers                    int32
	Update                        bool
	TransformNameMapping          string
	// Network and Subnetwork are the workers' VPC network and
	// subnetwork, given to the program as its runner's options.
	Network, Subnetwork string
	// ServiceAccount is the launch's worker service account
	// (environment.serviceAccountEmail): given to the program as its
	// runner's option, so its job runs as it, and the account the
	// launcher runs as on the network.
	ServiceAccount string
	// MachineType, NumWorkers, WorkerZone and WorkerRegion are the
	// launch environment's, given to the program as its runner's options
	// as Google's launcher gives them (the workers here are one local
	// Flink cluster, which records them).
	MachineType, WorkerZone, WorkerRegion string
	NumWorkers                            int32
	// Provided, when set, is the Google-provided Flex Template f.Image
	// stands for (ProvidedFlexImage), and ProvidedDir its module's build:
	// the launcher runs its main class on that build, in the Java SDK
	// image, instead of reading an image from Artifact Registry.
	Provided    *ProvidedTemplate
	ProvidedDir string
	// ProvidedImage is the launcher image of a provided template whose
	// program is Python (Google's YAML template: BuildYAMLLauncher), or
	// whose Java program also runs Python (an Xlang template:
	// BuildXlangLauncher).
	ProvidedImage string
	// ProvidedJars are the Java expansion services Google's YAML
	// template's pipeline uses (Provided.YAMLJars), mounted at Beam's
	// jar cache in its launcher.
	ProvidedJars []string
}

// flexTimeout bounds a launcher's run: its program submits the job and,
// for a template that waits, until it ends.
const flexTimeout = 30 * time.Minute

// pythonOptions are f's runner options in the Python SDK's spelling.
func (f Flex) pythonOptions() []string {
	o := []string{"--job_name=" + f.JobName, "--project=" + f.Project, "--region=" + f.Location}
	if f.TempLocation != "" {
		o = append(o, "--temp_location="+f.TempLocation)
	}
	if f.StagingLocation != "" {
		o = append(o, "--staging_location="+f.StagingLocation)
	}
	if f.MaxWorkers > 0 {
		o = append(o, fmt.Sprintf("--max_num_workers=%d", f.MaxWorkers))
	}
	if f.Update {
		o = append(o, "--update")
	}
	if f.TransformNameMapping != "" {
		o = append(o, "--transform_name_mapping="+f.TransformNameMapping)
	}
	if f.Network != "" {
		o = append(o, "--network="+f.Network)
	}
	if f.Subnetwork != "" {
		o = append(o, "--subnetwork="+f.Subnetwork)
	}
	if f.ServiceAccount != "" {
		o = append(o, "--service_account_email="+f.ServiceAccount)
	}
	if f.MachineType != "" {
		o = append(o, "--machine_type="+f.MachineType)
	}
	if f.NumWorkers > 0 {
		o = append(o, fmt.Sprintf("--num_workers=%d", f.NumWorkers))
	}
	if f.WorkerZone != "" {
		o = append(o, "--worker_zone="+f.WorkerZone)
	}
	if f.WorkerRegion != "" {
		o = append(o, "--worker_region="+f.WorkerRegion)
	}
	return o
}

// javaOptions are f's runner options in the Java SDK's spelling.
func (f Flex) javaOptions() []string {
	o := []string{"--jobName=" + f.JobName, "--project=" + f.Project, "--region=" + f.Location}
	if f.TempLocation != "" {
		o = append(o, "--tempLocation="+f.TempLocation, "--gcpTempLocation="+f.TempLocation)
	}
	if f.StagingLocation != "" {
		o = append(o, "--stagingLocation="+f.StagingLocation)
	}
	if f.MaxWorkers > 0 {
		o = append(o, fmt.Sprintf("--maxNumWorkers=%d", f.MaxWorkers))
	}
	if f.Update {
		o = append(o, "--update")
	}
	if f.TransformNameMapping != "" {
		o = append(o, "--transformNameMapping="+f.TransformNameMapping)
	}
	if f.Network != "" {
		o = append(o, "--network="+f.Network)
	}
	if f.Subnetwork != "" {
		o = append(o, "--subnetwork="+f.Subnetwork)
	}
	if f.ServiceAccount != "" {
		o = append(o, "--serviceAccount="+f.ServiceAccount)
	}
	if f.MachineType != "" {
		o = append(o, "--workerMachineType="+f.MachineType)
	}
	if f.NumWorkers > 0 {
		o = append(o, fmt.Sprintf("--numWorkers=%d", f.NumWorkers))
	}
	if f.WorkerZone != "" {
		o = append(o, "--workerZone="+f.WorkerZone)
	}
	if f.WorkerRegion != "" {
		o = append(o, "--workerRegion="+f.WorkerRegion)
	}
	return o
}

// pythonPackageOptions are the Python program's options for the
// packages the image's FLEX_TEMPLATE_PYTHON_REQUIREMENTS_FILE,
// _SETUP_FILE and _EXTRA_PACKAGES name, which the SDK stages for the
// job's workers (--requirements_file, --setup_file, --extra_package).
func pythonPackageOptions(env map[string]string) []string {
	var o []string
	if f := env["FLEX_TEMPLATE_PYTHON_REQUIREMENTS_FILE"]; f != "" {
		o = append(o, "--requirements_file="+f)
	}
	if f := env["FLEX_TEMPLATE_PYTHON_SETUP_FILE"]; f != "" {
		o = append(o, "--setup_file="+f)
	}
	for _, p := range strings.Split(env["FLEX_TEMPLATE_PYTHON_EXTRA_PACKAGES"], ",") {
		if p = strings.TrimSpace(p); p != "" {
			o = append(o, "--extra_package="+p)
		}
	}
	return o
}

// pkgDevIndex matches an Artifact Registry Python repository's index URL,
// https://{location}-python.pkg.dev/{project}/{repository}/simple/.
var pkgDevIndex = regexp.MustCompile(`^https?://([a-z0-9-]+-python\.pkg\.dev)(/[^\s]*)$`)

// pipIndexEnv is the launcher's pip configuration: each index URL the
// image's PIP_INDEX_URL or PIP_EXTRA_INDEX_URL names that is an Artifact
// Registry Python repository, read from the instance's own registry
// through the relay (registryPort, the repository's host first in the
// path, as the registry answers a client that reaches it by address).
// Any other index is left as it is, and has no route: the launcher, like
// a Dataflow launcher VM without internet access, reaches only the
// instance. ok is false when the image names no index at all.
func pipIndexEnv(env map[string]string) (out []string, ok bool) {
	for _, k := range []string{"PIP_INDEX_URL", "PIP_EXTRA_INDEX_URL"} {
		v := env[k]
		if v == "" {
			continue
		}
		ok = true
		var urls []string
		for _, u := range strings.Fields(v) {
			if m := pkgDevIndex.FindStringSubmatch(u); m != nil {
				u = fmt.Sprintf("http://%s:%d/%s%s", relayName, registryPort, m[1], m[2])
			}
			urls = append(urls, u)
		}
		out = append(out, "-e", k+"="+strings.Join(urls, " "))
	}
	if ok {
		out = append(out, "-e", "PIP_TRUSTED_HOST="+relayName)
	}
	return out, ok
}

// LaunchFlex runs f's launcher: its program submits the job through the
// instance's Dataflow API. An error says why it did not.
//
// A Python template's program is the file FLEX_TEMPLATE_PYTHON_PY_FILE
// names. The packages FLEX_TEMPLATE_PYTHON_REQUIREMENTS_FILE lists are
// installed in the launcher first, and the requirements, setup file and
// extra packages are given to the program as its SDK's options, which
// stage them for the job's workers, as Google's Python launcher does. The
// launcher has no route to PyPI, so, as for a launcher without internet
// access (Google's guide to Flex Templates in a VPC Service Controls
// perimeter), the packages come from an Artifact Registry Python
// repository of the instance's, named by the image's PIP_INDEX_URL or
// PIP_EXTRA_INDEX_URL (https://{location}-python.pkg.dev/{project}/{repository}/simple/).
//
// A Java template's program is the class FLEX_TEMPLATE_JAVA_MAIN_CLASS
// names, on the image's FLEX_TEMPLATE_JAVA_CLASSPATH, run with its
// DataflowRunner's options for the instance and the instance's credentials
// (CbCredentialFactory, compiled against the template's own classpath).
func (d *Docker) LaunchFlex(ctx context.Context, f Flex) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return errors.New("docker is not on PATH: Flex Template launchers run in Docker")
	}
	live := map[string]string{}
	if d.Live != nil {
		live = maps.Clone(d.Live())
	}
	if live["storage"] == "" || live["dataflow"] == "" {
		return errors.New("a Flex Template's program stages its job in Cloud Storage, which this instance does not serve")
	}
	if d.Registry != nil {
		live["registry"] = d.Registry()
	}
	ctx, cancel := context.WithTimeout(ctx, flexTimeout)
	defer cancel()
	var local string
	var env map[string]string
	var mounts, extra []string
	if f.Provided != nil && f.Provided.Language == "YAML" {
		// Google's YAML template's launcher image (yaml.go): main.py, run
		// as Google's Python launcher runs FLEX_TEMPLATE_PYTHON_PY_FILE.
		// Its pip, and the SDK's stager's, read the packages the
		// instance's Python index is seeded with (ProvidedPythonIndex),
		// as a launcher with internet access reads PyPI.
		if f.ProvidedImage == "" {
			return fmt.Errorf("the Google-provided template %s has no launcher image", f.Provided.Name)
		}
		local = f.ProvidedImage
		env = map[string]string{"FLEX_TEMPLATE_PYTHON_PY_FILE": "main.py", "PIP_INDEX_URL": ProvidedPythonIndex}
		for _, l := range providedLabels(f.Provided.Name) {
			extra = append(extra, "--labels="+l)
		}
		for _, j := range f.ProvidedJars {
			mounts = append(mounts, "-v", j+":/root/.apache_beam/cache/jars/"+filepath.Base(j)+":ro")
		}
	} else if f.Provided != nil {
		// Google's Java launcher image, built by its templates-maven-plugin
		// with Jib, puts the module's classes and libraries under /template
		// and sets FLEX_TEMPLATE_JAVA_MAIN_CLASS; here they are the
		// module's build, mounted.
		local = JavaImages[providedJava]
		// An Xlang template's launcher also has Python and Beam
		// (BuildXlangLauncher), for its Python expansion service.
		if f.ProvidedImage != "" {
			local = f.ProvidedImage
		}
		env = map[string]string{"FLEX_TEMPLATE_JAVA_MAIN_CLASS": f.Provided.MainClass, "FLEX_TEMPLATE_JAVA_CLASSPATH": "/t/classes:/t/deps/*"}
		mounts = []string{"-v", f.ProvidedDir + ":/t:ro"}
		labels := fmt.Sprintf(`{"goog-dataflow-provided-template-name":"%s","goog-dataflow-provided-template-version":"%s","goog-dataflow-provided-template-type":"flex"}`,
			strings.ToLower(f.Provided.Name), strings.ToLower(TemplatesRelease))
		// The program validates its BigQuery datasets and Pub/Sub topics
		// before it submits the job, through the clients its options root
		// (BigQueryOptions.bigQueryEndpoint, PubsubOptions.pubsubRootUrl),
		// which default to Google's: they are the instance's, through the
		// relay. Every DataflowTemplates module has Beam's Google Cloud
		// I/O, whose options these are; an image's own program may not.
		extra = []string{fmt.Sprintf("--pubsubRootUrl=http://%s:%d", relayName, pubsubPort),
			fmt.Sprintf("--bigQueryEndpoint=http://%s:%d", relayName, bigqueryPort), "--labels=" + labels}
		if bytes.Contains(f.Provided.Metadata, []byte(`"spannerHost"`)) {
			extra = append(extra, "--spannerHost="+relaySpannerHost)
		}
	} else {
		var err error
		if local, env, err = d.registryImage(ctx, f.Image); err != nil {
			return err
		}
	}
	main, py := env["FLEX_TEMPLATE_JAVA_MAIN_CLASS"], env["FLEX_TEMPLATE_PYTHON_PY_FILE"]
	if main == "" && py == "" {
		return fmt.Errorf("the template's image %s sets neither FLEX_TEMPLATE_PYTHON_PY_FILE nor FLEX_TEMPLATE_JAVA_MAIN_CLASS, so it has no program to launch", f.Image)
	}

	dir, err := os.MkdirTemp(d.Tmp, "cb-dataflow-flex-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := writeAssets(dir); err != nil {
		return err
	}
	suffix := nameSafe.ReplaceAllString(strings.ToLower(fmt.Sprintf("%s-%d", f.JobName, time.Now().UnixNano()%1e9)), "-")
	if len(suffix) > 30 {
		suffix = suffix[len(suffix)-30:]
	}
	suffix = strings.Trim(suffix, "-")
	network, relay, launch := "cb-df-net-flex-"+suffix, "cb-df-relay-flex-"+suffix, "cb-df-flex-"+suffix
	label := InstanceLabel + "=" + d.Instance
	if main != "" && f.Provided != nil {
		if err := d.providedCredentials(ctx, f.ProvidedDir, dir, label); err != nil {
			return err
		}
	} else if main != "" {
		if err := d.flexCredentials(ctx, local, env, dir, label, "cb-df-flexcp-"+suffix); err != nil {
			return err
		}
	}
	if f.Provided != nil {
		// Google's launcher VM has its metadata server, which a template's
		// own clients' application default credentials come from, and a
		// template's client may dial a Google host at its default endpoint
		// (googleHosts): both are the instance's, through the relay.
		if a := live["metadata"]; a != "" {
			live[launcherMetadata] = a
		}
	}
	// Google's launcher VM runs on the job's network (its network and
	// subnetwork options), and a template's program may dial a server
	// there before it submits the job (#2266: Kafka_to_Kafka's KafkaIO
	// reads its topics' partitions from the broker): the launcher reaches
	// the network's private services as the job's workers do.
	var private []PrivateService
	if d.Private != nil {
		private = d.Private(f.Project, f.Network, f.Subnetwork, f.Location)
	}
	for _, p := range private {
		d.logf("dataflow: the launcher of %s reaches %s at %s:%d", f.JobName, p.Name, p.IP, p.Port)
	}
	// And the network's VMs, as the job's workers do (vpc.go), as the
	// job's service account.
	vpc := d.attachVPC(ctx, VPCRequest{Key: "launch-" + suffix, Project: f.Project, Network: f.Network, Subnetwork: f.Subnetwork,
		Region: f.Location, ServiceAccount: f.ServiceAccount})
	vpcTarget := ""
	if vpc != nil {
		defer vpc.Close()
		confCtx, stopConf := context.WithCancel(context.Background())
		defer stopConf()
		if err := vpcConf(confCtx, dir, vpc); err != nil {
			return err
		}
		vpcTarget = vpc.Target
	}
	// And the Firestore with MongoDB compatibility databases, whose
	// hosts a template's launcher may dial before it submits the job
	// (MongoDB to BigQuery reads a document for its table's schema).
	if err := d.firestoreMongo(f.Project, dir, live); err != nil {
		return err
	}
	// The launcher VM runs as the job's service account.
	cred, err := d.credential(f.Project, f.ServiceAccount)
	if err != nil {
		return err
	}
	relayIP, stop, err := d.jobNetwork(ctx, network, relay, dir, PythonImages["3.12"], label, live, cred, vpcTarget, private...)
	defer stop()
	if err != nil {
		return err
	}
	netArgs := append(append([]string{"--network", network}, googleHostArgs(live, relayIP)...), privateHostArgs(private)...)
	var metaEnv []string
	if f.Provided != nil && live[launcherMetadata] != "" {
		var metaHosts []string
		metaEnv, metaHosts = metadataHost(f.Project, f.ServiceAccount, relayIP)
		netArgs = append(netArgs, metaHosts...)
	}
	if len(private) > 0 || vpc != nil {
		// The launcher joins the network namespace of a container that
		// holds the private services addresses (privateServices), and its
		// hosts file, which names the Google hosts.
		holder, psa := "cb-df-flexns-"+suffix, "cb-df-flexpsa-"+suffix
		defer func() {
			c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			_, _ = d.docker(c, "rm", "-f", "-v", psa, holder)
		}()
		hargs := append(append([]string{"run", "-d", "--name", holder, "--label", label}, netArgs...),
			"--entrypoint", "sleep", PythonImages["3.12"], "infinity")
		if out, err := d.docker(ctx, hargs...); err != nil {
			return errors.New("start the launcher's network namespace: " + out)
		}
		if len(private) > 0 {
			if err := d.privateServices(ctx, holder, psa, dir, PythonImages["3.12"], label, relayIP, private); err != nil {
				return err
			}
		}
		if vpc != nil {
			name := "cb-df-flexvpc-" + suffix
			defer func() {
				c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				defer cancel()
				_, _ = d.docker(c, "rm", "-f", "-v", name)
			}()
			if err := d.startVPC(ctx, name, holder, dir, label, relayIP, vpc); err != nil {
				return err
			}
		}
		netArgs = []string{"--network", "container:" + holder}
	}
	cenv := d.clientEnv(Job{Project: f.Project}, dir, relayIP)
	// The image's own PYTHONPATH stays on the path, after the CLI's.
	for i := range cenv {
		if cenv[i] == "PYTHONPATH=/cb/py" && env["PYTHONPATH"] != "" {
			cenv[i] += ":" + env["PYTHONPATH"]
		}
	}
	args := append(append(append([]string{"run", "--rm", "--name", launch, "--label", label}, netArgs...), "-v", dir+":/cb:ro"), mounts...)
	args = append(args, cenv...)
	args = append(args, metaEnv...)
	program := main
	if main != "" {
		cp := env["FLEX_TEMPLATE_JAVA_CLASSPATH"]
		if cp == "" {
			cp = "/template/*"
		}
		if f.Provided != nil {
			// The launcher's JVM trusts the job's CA, whose certificate the
			// relay answers a Google host's TLS with (pool.sh's trust).
			script := `set -e; TRUST=""; if [ -f /cb/tls/ca.pem ]; then ` +
				`JH="${JAVA_HOME:-$(dirname "$(dirname "$(readlink -f "$(command -v java)")")")}"; ` +
				`cp "$JH/lib/security/cacerts" /tmp/cb-trust.jks; chmod 600 /tmp/cb-trust.jks; ` +
				`keytool -importcert -noprompt -alias cloudburrow-dataflow -file /cb/tls/ca.pem -keystore /tmp/cb-trust.jks -storepass changeit >/dev/null 2>&1; ` +
				publicCATrust +
				`TRUST="-Djavax.net.ssl.trustStore=/tmp/cb-trust.jks -Djavax.net.ssl.trustStorePassword=changeit"; fi; ` +
				`exec java $TRUST "$@"`
			args = append(args, "--entrypoint", "sh", local, "-c", script, "launch", "-cp", "/cb/cbcred:"+cp, main)
		} else {
			args = append(args, "--entrypoint", "java", local, "-cp", "/cb/cbcred:"+cp, main)
		}
		args = append(args, f.Args...)
		args = append(args, f.javaOptions()...)
		args = append(args, "--runner=DataflowRunner", "--apiRootUrl=http://"+relayName+"/",
			fmt.Sprintf("--gcsEndpoint=http://%s:%d/storage/v1/", relayName, storagePort),
			"--credentialFactoryClass=CbCredentialFactory")
		args = append(args, extra...)
	} else {
		program = py
		pip, _ := pipIndexEnv(env)
		args = append(args, pip...)
		run := []string{"python", py}
		run = append(run, f.Args...)
		run = append(run, f.pythonOptions()...)
		run = append(run, pythonPackageOptions(env)...)
		run = append(run, "--runner=DataflowRunner", "--dataflow_endpoint=http://"+relayName)
		run = append(run, extra...)
		// The requirements are installed in the launcher before its
		// program runs, so that the program can import them.
		script := pythonLauncherJavaTrust + `if [ -n "$FLEX_TEMPLATE_PYTHON_REQUIREMENTS_FILE" ]; then ` +
			`python -m pip install --disable-pip-version-check --no-cache-dir -q -r "$FLEX_TEMPLATE_PYTHON_REQUIREMENTS_FILE"; fi; exec "$@"`
		args = append(args, "--entrypoint", "sh", local, "-c", script, "launch")
		args = append(args, run...)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, _ = d.docker(c, "rm", "-f", "-v", launch)
	}()
	out, err := hostdocker.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("the template's program %s exited: %v: %s", program, err, launcherCause(string(out)))
	}
	return nil
}

// providedLabels are the labels Dataflow gives a Google-provided Flex
// Template's job, as key=value (the templates-maven-plugin's spec files'
// defaultEnvironment.additionalUserLabels, with the release).
func providedLabels(name string) []string {
	return []string{"goog-dataflow-provided-template-name=" + strings.ToLower(name),
		"goog-dataflow-provided-template-type=flex",
		"goog-dataflow-provided-template-version=" + strings.ToLower(TemplatesRelease)}
}

// launcherCause is what a launcher's failed program said: a Java stack
// trace's exception and its last cause (a trace's last lines are frames),
// else its last lines.
func launcherCause(text string) string {
	var first, cause string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimSpace(l)
		switch {
		case first == "" && (strings.HasPrefix(l, "Exception in thread ") || javaThrowRE.MatchString(l)):
			first = l
		case first != "" && strings.HasPrefix(l, "Caused by: "):
			cause = l
		}
	}
	if first == "" {
		return lastLines(text, 3)
	}
	if cause != "" {
		return first + " | " + cause
	}
	return first
}

// javaThrowRE is a stack trace's first line, a Throwable's class and
// message (java.lang.IllegalArgumentException: ...).
var javaThrowRE = regexp.MustCompile(`^([a-z][a-z0-9_]*\.)+[A-Z][A-Za-z0-9_$]*(Exception|Error)(: |$)`)

// flexCredentials compiles CbCredentialFactory into dir/cbcred against a
// Java template's own classpath (Beam's CredentialFactory and Google's
// auth library are on it, as on any Java pipeline's): the classpath's
// directories are copied out of the image local, and javac runs in the
// Java SDK harness's JDK, for Java 11.
func (d *Docker) flexCredentials(ctx context.Context, local string, env map[string]string, dir, label, name string) error {
	cp := env["FLEX_TEMPLATE_JAVA_CLASSPATH"]
	if cp == "" {
		cp = "/template/*"
	}
	if out, err := d.docker(ctx, "create", "--name", name, "--label", label, "--entrypoint", "true", local); err != nil {
		return fmt.Errorf("read the template's classpath: %s", out)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, _ = d.docker(c, "rm", "-f", "-v", name)
	}()
	var jcp []string
	for i, e := range strings.Split(cp, ":") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		src, glob := strings.TrimSuffix(e, "/*"), strings.HasSuffix(e, "/*")
		dst := filepath.Join(dir, "cp", fmt.Sprint(i))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if out, err := d.docker(ctx, "cp", "-L", name+":"+src, dst); err != nil {
			return fmt.Errorf("copy the template's classpath entry %s: %s", e, out)
		}
		in := "/cb/cp/" + fmt.Sprint(i)
		if glob {
			in += "/*"
		}
		jcp = append(jcp, in)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cbcred"), 0o777); err != nil {
		return err
	}
	args := []string{"run", "--rm", "--network", "none", "--label", label, "-v", dir + ":/cb", "--entrypoint", "javac",
		JavaImages[providedJava], "-nowarn", "--release", "11", "-d", "/cb/cbcred", "-cp", strings.Join(jcp, ":"),
		"/cb/java/CbCredentialFactory.java"}
	if out, err := hostdocker.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("compile the launcher's credentials against the template's classpath: %v: %s", err, lastLines(string(out), 3))
	}
	return os.RemoveAll(filepath.Join(dir, "cp"))
}

// providedCredentials compiles CbCredentialFactory into dir/cbcred
// against a provided template's build (build, its classes/ and deps/).
func (d *Docker) providedCredentials(ctx context.Context, build, dir, label string) error {
	if err := os.MkdirAll(filepath.Join(dir, "cbcred"), 0o777); err != nil {
		return err
	}
	args := []string{"run", "--rm", "--network", "none", "--label", label, "-v", dir + ":/cb", "-v", build + ":/t:ro", "--entrypoint", "javac",
		JavaImages[providedJava], "-nowarn", "-d", "/cb/cbcred", "-cp", "/t/classes:/t/deps/*", "/cb/java/CbCredentialFactory.java"}
	if out, err := hostdocker.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return fmt.Errorf("compile the launcher's credentials against the template's classpath: %v: %s", err, lastLines(string(out), 3))
	}
	return nil
}

// lastLines are text's last n non-empty lines, joined.
func lastLines(text string, n int) string {
	var keep []string
	for _, l := range strings.Split(text, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			keep = append(keep, l)
		}
	}
	if len(keep) > n {
		keep = keep[len(keep)-n:]
	}
	return strings.Join(keep, " | ")
}

// registryImage reads uri from the instance's Artifact Registry and loads
// it into Docker, labelled for the instance; it answers the local
// reference and the image's environment.
func (d *Docker) registryImage(ctx context.Context, uri string) (string, map[string]string, error) {
	host, rest, ok := strings.Cut(uri, "/")
	loc, isAR := strings.CutSuffix(host, "-docker.pkg.dev")
	if !ok || !isAR || loc == "" || strings.Count(rest, "/") < 2 {
		return "", nil, fmt.Errorf("the template's image %s is not an Artifact Registry image ({location}-docker.pkg.dev/{project}/{repository}/{image}): "+
			"CloudBurrow reads a Flex Template's image from the instance's Artifact Registry only", uri)
	}
	addr := ""
	if d.Registry != nil {
		addr = d.Registry()
	}
	if addr == "" {
		return "", nil, errors.New("a Flex Template's image is read from the instance's Artifact Registry, which this instance does not serve (enable Cloud Run)")
	}
	// The registry answers {location}-docker.pkg.localhost on its port,
	// as a push to it names it; the dial goes to its address.
	_, port, _ := net.SplitHostPort(addr)
	ref, err := name.ParseReference(loc+"-docker.pkg.localhost:"+port+"/"+rest, name.Insecure)
	if err != nil {
		return "", nil, fmt.Errorf("the template's image %s: %v", uri, err)
	}
	tr := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}}
	opts := []remote.Option{remote.WithContext(ctx), remote.WithTransport(tr),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: runtime.GOARCH})}
	if d.RegistryToken != nil {
		if tok := d.RegistryToken(); tok != "" {
			opts = append(opts, remote.WithAuth(&authn.Basic{Username: "oauth2accesstoken", Password: tok}))
		}
	}
	img, err := remote.Image(ref, opts...)
	if err != nil {
		return "", nil, fmt.Errorf("the template's image %s cannot be read from Artifact Registry: %v", uri, err)
	}
	digest, err := img.Digest()
	if err != nil {
		return "", nil, err
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return "", nil, fmt.Errorf("the template's image %s: %v", uri, err)
	}
	env := map[string]string{}
	for _, kv := range cf.Config.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	local := "cloudburrow.local/dataflow-flex:" + digest.Hex[:32]
	// The image is shared by every instance that runs the same template:
	// the instance references it, so another instance's stop keeps it
	// while this one uses it (#2597).
	if err := dockergc.Reference(ctx, d.docker, d.Instance, local); err != nil {
		tag, err := name.NewTag(local)
		if err != nil {
			return "", nil, err
		}
		if err := d.load(ctx, tag, img); err != nil {
			return "", nil, fmt.Errorf("load the template's image %s into Docker: %v", uri, err)
		}
		d.logf("dataflow: loaded Flex Template image %s as %s", uri, local)
		if err := dockergc.Reference(ctx, d.docker, d.Instance, local); err != nil {
			return "", nil, err
		}
	}
	return local, env, nil
}

// load writes img to `docker load` as tag, labelled for the instance so
// its stop or delete removes it.
func (d *Docker) load(ctx context.Context, tag name.Tag, img v1.Image) error {
	if d.Instance != "" {
		cf, err := img.ConfigFile()
		if err != nil {
			return err
		}
		c := cf.Config
		c.Labels = maps.Clone(c.Labels)
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		c.Labels[dockergc.InstanceLabel] = d.Instance
		if img, err = mutate.Config(img, c); err != nil {
			return err
		}
	}
	// dockerload.Load: concurrent loads of one image load it once and
	// all succeed (#3354); a docker load that ends before the image does
	// (the job cancelled, or the load failing) fails the image's write
	// instead of leaving it blocked on a pipe nothing reads (#3092).
	if err := dockerload.Load(ctx, "docker", tag.String(), func(w io.Writer) error { return tarball.Write(tag, img, w) }); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("docker load: %w", err)
		}
		return err
	}
	return nil
}

// pythonLauncherJavaTrust starts a Python launcher's script (set -e): the
// Java programs it runs (Beam's expansion services, which a Beam YAML
// pipeline's Java transforms expand with) trust the job's CA, whose
// certificate the relay answers a Google host's TLS with (#2256: an
// Iceberg read, expanded on the launcher, loads its table from Cloud
// Storage). The JVM's trust store is a copy of the JDK's with the CA, as
// pool.sh's; google-api-client's GoogleUtils trusts only its google.p12
// resource, whatever the trust store, so a google.p12 of the same
// certificates is on the boot class path, which its lookup reaches before
// the jar's own (an expansion service runs with java -jar).
const pythonLauncherJavaTrust = `set -e; if [ -f /cb/tls/ca.pem ] && command -v keytool >/dev/null 2>&1; then ` +
	`JH="${JAVA_HOME:-$(dirname "$(dirname "$(readlink -f "$(command -v java)")")")}"; ` +
	`cp "$JH/lib/security/cacerts" /tmp/cb-trust.jks; chmod 600 /tmp/cb-trust.jks; ` +
	`keytool -importcert -noprompt -alias cloudburrow-dataflow -file /cb/tls/ca.pem -keystore /tmp/cb-trust.jks -storepass changeit >/dev/null 2>&1; ` +
	publicCATrust +
	`mkdir -p /tmp/cbtrust/com/google/api/client/googleapis; ` +
	`keytool -importkeystore -noprompt -srckeystore /tmp/cb-trust.jks -srcstorepass changeit ` +
	`-destkeystore /tmp/cbtrust/com/google/api/client/googleapis/google.p12 -deststoretype PKCS12 -deststorepass notasecret >/dev/null 2>&1; ` +
	`JAVA_TOOL_OPTIONS="${JAVA_TOOL_OPTIONS:+$JAVA_TOOL_OPTIONS }-Djavax.net.ssl.trustStore=/tmp/cb-trust.jks -Djavax.net.ssl.trustStorePassword=changeit -Xbootclasspath/a:/tmp/cbtrust"; ` +
	`export JAVA_TOOL_OPTIONS; fi; `
