package beamrun

// Google Cloud Pipeline Components' DataflowPythonJobOp (#2362). Its
// launcher (google_cloud_pipeline_components.container.v1.dataflow.
// dataflow_launcher, GCPC 2.23.0) stages the program's file from Cloud
// Storage, pip-installs its requirements file, and runs
//
//	python3 -u FILE --runner DataflowRunner --project P --region L --temp_location T ARGS...
//
// reading the program's output until a line names the job's console URL
// (console.cloud.google.com/dataflow/jobs/LOCATION/JOB_ID), which the
// Python SDK's DataflowRunner logs once the job is created. Here the
// program runs in the pinned Beam Python SDK image, which has Apache Beam
// with its GCP extras, on a network whose one route is the instance's
// APIs, as a Flex Template's launcher does (flex.go): its DataflowRunner
// submits the job to the instance's Dataflow.

import (
	"bufio"
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
)

// Program is one run of a Beam Python program, as GCPC's Dataflow launcher
// runs it.
type Program struct {
	// Project is the job's project, for the program's clients.
	Project string
	// Files is a host directory, mounted read-only at /gcpc, that holds
	// the staged files the command names.
	Files string
	// Requirements is the container path of a pip requirements file
	// installed before the command runs, or "".
	Requirements string
	// Command is the program's command line (python3 -u /gcpc/...).
	Command []string
	// IndexHosts are Artifact Registry Python repository hosts
	// ({location}-python.pkg.dev) the requirements name as pip indexes:
	// the program's container resolves each to the relay, which answers
	// its TLS with the instance's Artifact Registry.
	IndexHosts []string
}

// RequirementsError is a failed pip install of a Program's requirements
// file: pip's exit status.
type RequirementsError struct{ Status int }

func (e *RequirementsError) Error() string {
	return "pip install exited " + strconv.Itoa(e.Status)
}

// gcpcPipMarker is the line the launcher's script prints when pip fails.
const gcpcPipMarker = "cloudburrow-gcpc-pip-exit "

// gcpcTimeout bounds a program's run: it ends once its job is created.
const gcpcTimeout = 30 * time.Minute

// RunProgram runs p, passing each line it prints (stdout and stderr) to
// line; once line answers true the program is stopped and RunProgram
// returns nil. It also returns nil when the program ends by itself, with
// any exit status, as GCPC's launcher reads its output and not its status;
// an error says why the program could not be run, or is a
// *RequirementsError.
func (d *Docker) RunProgram(ctx context.Context, p Program, line func(string) bool) error {
	if _, err := exec.LookPath("docker"); err != nil {
		return errors.New("docker is not on PATH: the Dataflow launcher runs its program in Docker")
	}
	live := map[string]string{}
	if d.Live != nil {
		live = maps.Clone(d.Live())
	}
	if live["storage"] == "" || live["dataflow"] == "" {
		return errors.New("the program's DataflowRunner stages its job in Cloud Storage and submits it to Dataflow, which this instance does not both serve")
	}
	if d.Registry != nil {
		live["registry"] = d.Registry()
	}
	if live["registry"] != "" {
		for _, h := range p.IndexHosts {
			if pyIndexHost.MatchString(h) {
				live[pyIndexHostKey+h] = live["registry"]
			}
		}
	}
	ctx, cancel := context.WithTimeout(ctx, gcpcTimeout)
	defer cancel()
	dir, err := os.MkdirTemp(d.Tmp, "cb-dataflow-gcpc-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := writeAssets(dir); err != nil {
		return err
	}
	suffix := strconv.FormatInt(time.Now().UnixNano()%1e12, 36)
	network, relay, launch := "cb-df-net-gcpc-"+suffix, "cb-df-relay-gcpc-"+suffix, "cb-df-gcpc-"+suffix
	label := InstanceLabel + "=" + d.Instance
	image := PythonImages["3.12"]
	// The program runs as its project's Compute Engine default service
	// account, as on the launcher VM it is given.
	cred, err := d.credential(p.Project, "")
	if err != nil {
		return err
	}
	relayIP, stop, err := d.jobNetwork(ctx, network, relay, dir, image, label, live, cred, "")
	defer stop()
	if err != nil {
		return err
	}
	args := append([]string{"run", "--rm", "--name", launch, "--label", label, "--network", network}, googleHostArgs(live, relayIP)...)
	args = append(args, "-v", dir+":/cb:ro", "-v", p.Files+":/gcpc:ro")
	args = append(args, d.clientEnv(Job{Project: p.Project}, dir, relayIP)...)
	args = append(args, "-e", "CB_GCPC_REQUIREMENTS="+p.Requirements, "-e", "PYTHONUNBUFFERED=1")
	// pip install -r, as the launcher's install_requirements runs it,
	// before the program; its failure is the launcher's error.
	script := `if [ -n "$CB_GCPC_REQUIREMENTS" ]; then pip install -r "$CB_GCPC_REQUIREMENTS" || { s=$?; echo "` + gcpcPipMarker + `$s"; exit $s; }; fi; exec "$@"`
	args = append(args, "--entrypoint", "sh", image, "-c", script, "launch")
	args = append(args, p.Command...)
	// The program's DataflowRunner submits the job to the instance's
	// Dataflow, through the relay, as a Flex Template's does (flex.go).
	args = append(args, "--dataflow_endpoint=http://"+relayName)
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		_, _ = d.docker(c, "rm", "-f", "-v", launch)
	}()
	cmd := hostdocker.CommandContext(ctx, "docker", args...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	var tail []string
	var pipErr error
	for sc.Scan() {
		l := sc.Text()
		if s, ok := strings.CutPrefix(l, gcpcPipMarker); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(s))
			pipErr = &RequirementsError{Status: n}
			continue
		}
		tail = append(tail, l)
		if len(tail) > 20 {
			tail = tail[1:]
		}
		if line(l) {
			// The launcher stops reading once it has the job, and its
			// container ends with it.
			c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			_, _ = d.docker(c, "rm", "-f", "-v", launch)
			cancel()
			_ = cmd.Wait()
			return nil
		}
	}
	werr := cmd.Wait()
	if pipErr != nil {
		d.logf("dataflow: GCPC's Dataflow launcher's pip install failed: %s", strings.Join(tail, "\n"))
		return pipErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) && ee.ExitCode() == 125 {
		// docker run's own failure: the program never ran.
		return errors.New("run the launcher's container: " + strings.Join(tail, "\n"))
	}
	if werr != nil {
		d.logf("dataflow: GCPC's Dataflow launcher's program exited (%v): %s", werr, strings.Join(tail, "\n"))
	}
	return nil
}
