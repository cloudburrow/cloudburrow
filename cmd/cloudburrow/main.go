// Command cloudburrow runs a local Google Cloud emulator for development and
// testing.
//
// This entry point deliberately contains no behavior beyond argument dispatch.
// Configuration, validation, and process lifecycle belong to internal/config
// and internal/lifecycle; see docs/architecture.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/debugpprof"
	"github.com/cloudburrow/cloudburrow/internal/version"
)

const usage = `cloudburrow - a local Google Cloud emulator for development and testing

Usage:
  cloudburrow <command> [flags]

Commands:
  doctor      Check workstation prerequisites without changing anything
  env         Print the environment that points Google tooling at this instance
  up          Create the environment and run in the foreground; --detach
              runs it in the background and returns once it is ready;
              --offline uses only what prefetch stored
  prefetch    Store the node image, backend images and Knative YAMLs up
              downloads in the state directory, for offline use
  trust       Trust this directory's ./cloudburrow.json and hooks, which up
              otherwise refuses to use until you have (up --trust does both)
  wait        Wait for an instance to be ready (exit 0 ready, 1 failed, 2 timed out)
  logs        Print emulator, component and Cloud Run logs (--service, --follow)
  diagnose    Collect a redacted bundle for a bug report (diagnose -o bundle.tar.gz)
  gcloud-setup
              Write a gcloud configuration for this instance and print the
              export that selects it: eval "$(cloudburrow gcloud-setup)"
  gcloud-teardown
              Remove that configuration and print the unset
  state       Save or load the instance's state (state save|load <file>)
  storage-server
              Run the builtin Cloud Storage server alone: the one up runs, with unbuilt methods answering 501 (#485)
  terraform   Run terraform (or --binary tofu) with the google provider pointed here
  node        Run node (or --binary npm, npx...) with its hard-coded token exchange
              (oauth2.googleapis.com) answered here, nothing else let out
  cloud       Run the instance's compute on a VM in your own AWS account or
              Azure subscription (cloud connect|disconnect|create|status|
              scale|start|stop|delete|resources)
  status      Report the configured instance and its state
  stop        End a running up, then stop the cluster, preserving state a backend persists
  reset       Destroy CloudBurrow-managed state, keeping the cluster; with an
              up running, through its admin API (--service, --project, --reseed)
  seed        Create resources from a seed document in a running up
              (seed <file> [--if-not-exists])
  onprem      Manage on-premises sites Cloud VPN reaches on this machine
              (onprem list|get|apply -f <file>|delete)
  events      Print a running up's recent admin events, newest first
              (--service, --kind, --since, --limit, --format json)
  signin      Sign your browser in to a running up's OAuth consent screen
              (--no-browser prints the one-time link)
  console     Open a running up's console in your browser, signed in
              (--no-browser prints the one-time link)
  delete      Destroy the cluster CloudBurrow created
  gc          List, and with --yes remove, Docker images and volumes past
              CloudBurrow builds left behind (stop and delete remove an
              instance's own)
  version     Print version information
  help        Print this message

stop, reset and delete are distinct: none implies another.

Flags:
  -h, --help  Print this message

Configuration precedence, highest first:
  flags  >  environment (CLOUDBURROW_*)  >  config file  >  defaults

The config file is located by --config, then CLOUDBURROW_CONFIG, then
./cloudburrow.json when present.

` + "`up`" + ` creates a local Kubernetes cluster and serves Cloud Storage, Pub/Sub,
Cloud Tasks, Cloud Run and Secret Manager, with more behind --services, plus a
local web console. What is supported is recorded per operation in
docs/compatibility.md, each Verified row naming the official-SDK test behind it;
docs/status.md is the one-page version.

Project: https://github.com/cloudburrow/cloudburrow
`

// errUsage signals that usage should be printed and a non-zero status returned.
var errUsage = errors.New("usage")

func main() {
	// A repository's pre-receive hook runs this executable to check the
	// CODEOWNERS files a push brings (#1928).
	runadapter.RunSourceManagerPresubmitIfAsked()
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, errUsage) {
			os.Exit(2)
		}
		// A command with documented exit statuses, such as `wait`, chooses
		// its own; the message is still printed.
		var exit *exitError
		if errors.As(err, &exit) {
			if !exit.quiet {
				fmt.Fprintf(os.Stderr, "cloudburrow: %v\n", err)
			}
			os.Exit(exit.code)
		}
		fmt.Fprintf(os.Stderr, "cloudburrow: %v\n", err)
		os.Exit(1)
	}
}

// run dispatches a command. It takes its output streams as arguments so that
// tests can exercise it without touching the process globals.
func run(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errUsage
	}

	switch cmd := args[0]; cmd {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil

	case "version", "-v", "--version":
		return runVersion(args[1:], stdout, stderr)

	case "status":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "status")
		}
		return runStatus(args[1:], stdout, stderr)

	case "stop":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "stop")
		}
		return runStop(args[1:], stdout, stderr)

	case "reset":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "reset")
		}
		return runReset(args[1:], stdout, stderr)

	case "seed":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "seed")
		}
		return runSeed(args[1:], stdout, stderr)

	case "onprem":
		return runOnPrem(args[1:], stdout, stderr)

	case "events":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "events")
		}
		return runEvents(args[1:], stdout, stderr)

	case "signin":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "signin")
		}
		return runSignIn(args[1:], stdout, stderr)

	case "console":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "console")
		}
		return runConsoleCmd(args[1:], stdout, stderr)

	case "delete":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "delete")
		}
		return runDelete(args[1:], stdout, stderr)

	case "gc":
		if hasHelpFlag(args[1:]) {
			fmt.Fprint(stdout, "Usage: cloudburrow gc [--yes]\n\n"+gcHelp)
			return nil
		}
		return runGC(context.Background(), args[1:], stdout, stderr)

	case "env":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "env")
		}
		return runEnv(context.Background(), args[1:], stdout, stderr)

	case "gcloud-setup":
		if hasHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: eval \"$(cloudburrow gcloud-setup [flags])\"\n\n"+
				"Write a gcloud configuration named cloudburrow-<name>, with credentials disabled and these\n"+
				"API endpoint overrides pointing at this instance:\n  "+gcloudFamilies()+"\n"+
				"and print the export that selects it in this shell. Your default configuration is never\n"+
				"changed.")
			return nil
		}
		return runGcloudSetup(args[1:], stdout, stderr)

	case "storage-server":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "storage-server")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runStorageServer(ctx, args[1:], stdout, stderr)

	case "gcloud-teardown":
		if hasHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: eval \"$(cloudburrow gcloud-teardown [flags])\"\n\n"+
				"Remove the cloudburrow-<name> gcloud configuration and print the unset. Harmless to repeat.")
			return nil
		}
		return runGcloudTeardown(args[1:], stdout, stderr)

	case "doctor":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "doctor")
		}
		// doctor changes nothing, so it needs no signal handling beyond the
		// bound each probe applies to itself.
		return runDoctor(context.Background(), args[1:], stdout, stderr)

	case "up":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "up")
		}
		// SIGINT/SIGTERM cancel the context, which unblocks runUp and begins a
		// bounded drain. A second signal is left to the Go default, so an
		// operator can always force an exit.
		trusted, rest, err := trustFlag(args[1:])
		if err != nil {
			fmt.Fprintln(stderr, err)
			return errUsage
		}
		detach, timeout, rest, err := upFlags(rest)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return errUsage
		}
		// runUp takes -offline itself; the trust gate and the detached
		// parent read the configuration without it.
		offline, plain, err := offlineFlag(rest)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return errUsage
		}
		// Before anything is created: an untrusted directory's config and
		// hooks are named and refused (#598).
		if err := gateUp(plain, trusted, stdout, stderr); err != nil {
			return err
		}
		if detach {
			return runDetached(plain, timeout, offline, stdout, stderr)
		}
		// Off unless CLOUDBURROW_DEBUG_PPROF names a loopback address
		// (#1609); the detached parent above never listens. A debug aid
		// that cannot listen is named, and up goes on without it.
		if _, err := debugpprof.Start(os.Getenv, stderr); err != nil {
			fmt.Fprintln(stderr, "cloudburrow: warning:", err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runUp(ctx, rest, stdout, stderr)

	case "prefetch":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "prefetch")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runPrefetch(ctx, args[1:], stdout, stderr)

	case "trust":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "trust")
		}
		return runTrust(args[1:], stdout, stderr)

	case "wait":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "wait")
		}
		return runWait(args[1:], stdout, stderr)

	case "state":
		if hasHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: cloudburrow state save|load <file> [flags]\n\n"+
				"save writes the running instance's state to <file>; load replaces the state of the\n"+
				"services in <file> with it. See docs/configuration.md.")
			return nil
		}
		return runState(args[1:], stdout, stderr)

	case "diagnose":
		if hasHelpFlag(args[1:]) {
			fmt.Fprintln(stdout, "Usage: cloudburrow diagnose [-o bundle.tar.gz] [flags]\n\n"+
				"Collect version, configuration, doctor output, readiness, status, pods, events and\n"+
				"redacted logs into a bundle for a bug report. It never reads the kubeconfig's\n"+
				"contents, Kubernetes Secrets, the ADC key or Secret Manager payloads.")
			return nil
		}
		return runDiagnose(context.Background(), args[1:], stdout, stderr)

	case "terraform":
		// No help flag of our own: `terraform --help` is terraform's.
		return runTerraform(args[1:], stdout, stderr)

	case "node":
		// No help flag of our own either: `node --help` is node's.
		return runNode(args[1:], stdout, stderr)

	case "cloud":
		return runCloud(args[1:], stdout, stderr)

	case "selftest":
		// A release check, deliberately not in the usage (selftest.go).
		return runSelfTest(args[1:], stdout, stderr)

	case "logs":
		if hasHelpFlag(args[1:]) {
			return printCommandHelp(stdout, "logs")
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return runLogs(ctx, args[1:], stdout, stderr)

	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", cmd)
		fmt.Fprint(stderr, usage)
		return errUsage
	}
}

func runVersion(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("version", flag.ContinueOnError)
	fs.SetOutput(stderr)
	short := fs.Bool("short", false, "print only the version string")
	if err := fs.Parse(args); err != nil {
		return errUsage
	}

	info := version.Get()
	if *short {
		fmt.Fprintln(stdout, info.Version)
		return nil
	}
	fmt.Fprintln(stdout, info.String())
	return nil
}

// hasHelpFlag reports whether the arguments request help.
func hasHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "-help" {
			return true
		}
	}
	return false
}

// printCommandHelp prints the shared flag documentation for a subcommand.
func printCommandHelp(w io.Writer, cmd string) error {
	if cmd == "seed" {
		fmt.Fprint(w, "Usage: cloudburrow seed <file> [flags]\n\n")
	} else {
		fmt.Fprintf(w, "Usage: cloudburrow %s [flags]\n\n", cmd)
	}
	switch cmd {
	case "status":
		fmt.Fprint(w, `Flags of status:
  -format text|json
    	text (default), or json: one versioned object a script can read, and the
    	exit status 0 ready, 3 not running, 4 not ready (2 is a usage error)

`)
	case "up":
		fmt.Fprint(w, `Flags of up:
  -detach
    	run in the background and return once /readyz is 200; the log is
    	up.log in the instance directory, and `+"`stop`"+` ends the process
  -detach-timeout duration
    	how long -detach waits for readiness (default 10m)
  -offline
    	use only the artifacts `+"`cloudburrow prefetch`"+` stored in the state
    	directory; refuse before creating anything, naming the first that is
    	missing, rather than download it
  -trust
    	trust this directory's ./cloudburrow.json and the hooks you did not name
    	with --hooks-dir, as they are now, and start; without it, up refuses
    	them until you have (see `+"`cloudburrow trust`"+`)

`)
	case "env":
		fmt.Fprint(w, `Print the environment that points Google client libraries and tools at a running
instance: eval "$(cloudburrow env)". It takes the flags up was started with, so
it names the same instance, and prints the ports that instance actually bound.

An instance that is not running has no endpoints, so env fails and prints
nothing on stdout rather than guessing ports another instance may hold.

Flags of env:
  -format string
    	shell (default), plain (the docker --env-file format), json, terraform,
    	docker-compose, or kubernetes (a container's env: list of the in-cluster
    	addresses, which Cloud Run revisions are given already)
  -offline
    	print the endpoints the configuration names without a running instance,
    	for generating files before up; creates the instance's credentials.
    	Refused with -format kubernetes

`)
	case "prefetch":
		fmt.Fprint(w, `Store in <state dir>/cache everything up with the same flags downloads: the kind
node image, the builtin storage image this CLI builds, every enabled backend's
image (by the digest CloudBurrow pins), Knative's release YAMLs (checked against
their pinned sha256) and the images those YAMLs name. up prefers the cached copies;
up --offline uses nothing else. Run it where the network is reachable, then copy
the state directory. See "Offline and air-gapped use" in docs/install.md.

Flags of prefetch, besides up's:
  -on-demand GROUP,...
    	the images a resource asks for to store, which up imports only when a
    	node or a cluster asks: postgres and mysql (Cloud SQL's other versions,
    	about 2 and 1.5 GB), gke (Kubernetes Engine's previous version),
    	dataflow and dataform (their Docker images, about 5 GB and 0.4 GB),
    	compute (the public images' VM containers, built), and buildpacks,
    	dataproc, modelgarden and gpu (source builds' builders, run images and
    	lifecycle; Dataproc's images, downloads and built images; Model
    	Garden's engines and CUDA builds; GBs to tens of GB); or all, none, or
    	default (all but buildpacks, dataproc, modelgarden and gpu, the
    	default), each for the enabled services
  -dataproc-versions VERSION,...
    	with --on-demand's dataproc, store only these Dataproc runtime and image
    	versions' Spark images, built images and downloads (or all, the
    	default), with every optional component's: the whole group needs about
    	70 GB while it is stored
  -dataflow-templates MODULE,...
    	also build the DataflowTemplates modules (or all) whose Google-provided
    	templates you will launch, with Maven, into the state directory: up
    	--offline cannot build one, and refuses a template that is not built
  -keep-images
    	keep in Docker the images prefetch pulls or builds; by default each one
    	is removed from Docker, by its ID, once its archive is in the cache, and
    	up loads it from there (an image Docker held before is always kept)
  -tensorflow-converter
    	also build BigQuery ML's TensorFlow converter image (2.3 GB) into the
    	host's Docker, which CREATE MODEL ... MODEL_TYPE='TENSORFLOW' otherwise
    	builds on its first use and cannot build offline
  -vulnerability-scanning[=ECOSYSTEM,...]
    	also download OSV-Scanner and the pinned OSV database (Alpine, Debian,
    	Ubuntu, Go, Maven, npm, PyPI: 1.2 GB; or only the ecosystems named),
    	which Artifact Registry's vulnerability scanning runs offline

`)
	case "trust":
		fmt.Fprint(w, `List the files up would act on without your naming them, ./cloudburrow.json and
the scripts in the default .cloudburrow/hooks (or a hooksDir the discovered file
sets), and record that you trust them as they are now. The record is a hash in
trust.json in the state directory; a change to any of them asks again.

`)
	case "storage-server":
		fmt.Fprint(w, `Run CloudBurrow's own Cloud Storage server, built to Google's spec (#485). Methods
not built answer 501 notImplemented.

Flags of storage-server:
  -listen address
    	address to serve on (default 127.0.0.1:4443)
  -host names
    	comma-separated host names clients use, for virtual-hosted XML requests
    	(<bucket>.<host>)
  -allow-remote
    	permit a non-loopback listen address, which exposes an unauthenticated server
  -data-dir directory
    	keep state there, durably (default: memory only)
  -mode persistent|ephemeral
    	persistent (the default) keeps -data-dir across restarts; ephemeral
    	deletes what an earlier run left there before serving
  -signing-cert email=path.pem
    	verify that service account's signed URLs against this public
    	certificate or key (repeatable); any other signed URL is refused
  -cors-allow-origin scheme://host[:port]
    	answer browser requests from this origin as well as loopback ones
    	(repeatable or comma-separated); any other Origin is refused with 403
  -pubsub-emulator host:port
    	deliver notifications to this Pub/Sub emulator; without it,
    	notificationConfigs cannot be created (501)
  -credentials directory
    	make this server its own credential issuer: it keeps a key there and
    	writes an ADC fixture, credentials.json, whose tokens every method
    	needs (#3413; default: every caller is refused)
  -credentials-project id
    	with -credentials: the project of the issuer's own account (default
    	cloudburrow-local)

`)
	case "wait":
		fmt.Fprint(w, `Flags of wait:
  -timeout duration
    	how long to wait for readiness (default 5m)

Exit status: 0 ready, 1 a component failed or the process exited, 2 timed out.

`)
	case "reset":
		fmt.Fprint(w, `With an up running, reset goes through its admin API: each service clears
its own state and the cluster, pods and port-forwards are untouched. With none
running, it deletes the managed namespace, which carries the ownership label.

Flags of reset (only with an up running):
  -service name
    	reset only these services (repeatable or comma-separated): tasks,
    	storage, pubsub, secretmanager, ...
  -project id
    	reset only this project, for the services that can honour it
  -reseed
    	re-apply the seed file up was started with after resetting

`)
	case "seed":
		fmt.Fprint(w, `Create the resources in a seed document (docs/seed.schema.json) in the running
up, through each service's own API. Every component is validated before any is
seeded.

Flags of seed:
  -if-not-exists
    	skip resources that already exist instead of failing with a conflict

`)
	case "events":
		fmt.Fprint(w, `Print the running up's recent admin events, newest first. Changes nothing.

Flags of events:
  -service name
    	only this service's events, such as tasks
  -kind kind
    	only events of this kind, such as request
  -since duration|time
    	only events newer than this: a duration such as 10m, or an RFC 3339 time
  -limit n
    	at most n events (default 100)
  -format text|json
    	one JSON object per line with json

`)
	case "signin":
		fmt.Fprint(w, `Sign your browser in to the running up's OAuth consent screen (Google Auth
Platform's authorization endpoint). An app's sign-in shows its consent screen,
and issues a code on Allow, only in a signed-in browser; the session lasts 12
hours or until up ends. The link is minted with the instance's admin token and
works once, within 5 minutes.

Flags of signin:
  -no-browser
    	print the link instead of opening it in the default browser

`)
	case "console":
		fmt.Fprint(w, `Open the running up's console in your default browser, signed in. The console
is served only to a browser signed in to the instance, as Google's console is
only to one signed in to your account; the session lasts 12 hours or until up
ends, and also signs the browser in to the OAuth consent screen. The link is
minted with the instance's admin token and works once, within 5 minutes.

Flags of console:
  -no-browser
    	print the link instead of opening it in the default browser

`)
	case "logs":
		fmt.Fprint(w, `Flags of logs:
  -service name
    	one service: storage, pubsub, an opt-in emulator, or one served by up
    	itself (tasks, secretmanager, kms, scheduler, logging, resourcemanager,
    	metadata), whose request lines are read from up.log; run is both its
    	adapter's lines in up.log and its services' pods; cloudburrow is all
    	of up.log; default all of this instance's
  -resource name
    	with -service run, one Cloud Run service
  -follow
    	stream until interrupted (exit 130)
  -since duration
    	only lines newer than this, such as 10m
  -tail n
    	lines per container, and of the in-process log, before following (default 100)
  -format text|json
    	one JSON object per line with json

Reads only this instance's cluster, through its own kubeconfig, and only
CloudBurrow's resources in it. Credentials in a line are redacted.

`)
	}
	fmt.Fprintln(w, "Flags:")
	config.Usage(w)
	return nil
}
