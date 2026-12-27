package k8s

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// A kubectl call can fail without the request being wrong: etcd behind the
// API server timed out ("etcdserver: request timed out"), the API server
// is restarting or not yet serving an API group ("the server is currently
// unable to handle the request", "connection refused"), or it shed load.
// On a busy CI runner one such answer to a single kubectl call used to fail
// a whole `up` (#3101; main run 50040287564, localai 10/10: CoreDNS's
// restart for the metadata server got "etcdserver: request timed out").
// kubectl's own client and client-go retry these; a one-shot kubectl
// during `up` now does too (RetryTransient), a few times with a growing
// wait, while any other failure is returned at once.

// transientMarks are what kubectl prints for an API server or etcd that
// could not answer this time, lower-cased.
var transientMarks = []string{
	"etcdserver: request timed out",
	"etcdserver: leader changed",
	"etcdserver: too many requests",
	"etcdserver: no leader",
	"the server is currently unable to handle the request",
	"(serviceunavailable)",
	"the server was unable to return a response in the time allotted",
	"error from server (timeout)",
	"(toomanyrequests)",
	"the server has received too many requests",
	"connection refused",
	"was refused - did you specify the right host or port",
	"connection reset by peer",
	"tls handshake timeout",
	"http2: client connection lost",
	"http2: server sent goaway",
	"unexpected eof",
	// The connection ended before the API server answered, as it stops:
	// `Get "https://127.0.0.1:29400/api/v1/...": EOF`, or kubectl's own
	// `Unable to connect to the server: EOF` (#3450).
	"\": eof",
	"unable to connect to the server: eof",
	"client.timeout exceeded while awaiting headers",
}

// IsTransient reports whether a kubectl failure, its error text with what
// kubectl printed, is the API server or etcd failing to answer this time,
// which a later attempt of the same call can get past. A request the
// server answered (NotFound, Forbidden, Invalid, a conflict, a webhook's
// denial, a rollout that did not finish in its --timeout) is not. Nor is
// an admission webhook that did not answer ("failed calling webhook"): the
// API server answered, and the callers that wait for a webhook (Knative's,
// components.patchKnative) bound that wait themselves.
func IsTransient(msg string) bool {
	m := strings.ToLower(msg)
	if strings.Contains(m, "failed calling webhook") {
		return false
	}
	for _, t := range transientMarks {
		if strings.Contains(m, t) {
			return true
		}
	}
	return false
}

// globalValueFlags are kubectl's global flags that take their value as the
// next argument, which Verb skips.
var globalValueFlags = map[string]bool{
	"--kubeconfig": true, "--context": true, "-n": true, "--namespace": true,
	"--cluster": true, "--user": true, "-s": true, "--server": true,
	"--request-timeout": true, "--as": true, "--token": true,
}

// Verb is kubectl's subcommand in args (global flags first or not), and
// the word after it for rollout and auth; empty when there is none.
func Verb(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			if globalValueFlags[a] {
				i++
			}
			continue
		}
		if (a == "rollout" || a == "auth") && i+1 < len(args) {
			return a + " " + args[i+1]
		}
		return a
	}
	return ""
}

// RetrySafe reports whether running kubectl with args again, after an
// attempt whose answer was lost, leaves the cluster as one run would and
// answers as one run would: reads, apply, a merge or strategic patch,
// labels and annotations that overwrite, deletes that ignore a missing
// object, and waits. create, replace, a JSON patch, rollout restart (which
// kubectl refuses twice in a second), exec and the like are not.
func RetrySafe(args []string) bool {
	switch Verb(args) {
	case "get", "describe", "version", "api-resources", "api-versions", "cluster-info", "explain",
		"apply", "wait", "rollout status", "rollout history", "auth can-i", "scale":
		return true
	case "patch":
		return !hasFlag(args, "--type", "json") && !hasFlag(args, "--type=json", "")
	case "annotate", "label":
		return slices.Contains(args, "--overwrite")
	case "delete":
		return slices.Contains(args, "--ignore-not-found") || slices.Contains(args, "--ignore-not-found=true")
	}
	return false
}

// hasFlag reports whether args has flag followed by value (or flag alone
// when value is empty).
func hasFlag(args []string, flag, value string) bool {
	for i, a := range args {
		if a != flag {
			continue
		}
		if value == "" || (i+1 < len(args) && args[i+1] == value) {
			return true
		}
	}
	return false
}

// Backoff bounds RetryTransient: at most Attempts runs, the first wait
// First, each next one doubled up to Max.
type Backoff struct {
	Attempts int
	First    time.Duration
	Max      time.Duration
}

// UpBackoff is the retry of a one-shot kubectl during `up`: six runs over
// some 23 s of waits (1, 2, 4, 8, 8 s), enough for an etcd election or an
// API server restart on a loaded machine, short against up's own budget.
var UpBackoff = Backoff{Attempts: 6, First: time.Second, Max: 8 * time.Second}

// untilAnswered marks a context UntilAnswered made.
type untilAnswered struct{}

// UntilAnswered returns a context in which a Runner's RetrySafe calls run
// again, for as long as the context lasts, until the API server gives a
// verdict on them (IsVerdict), rather than as the Runner's WithRetry says.
// It is for work in the background that takes several calls and must not
// stop between two of them, as when `up` restarts the API server under it
// (#3450); give it a deadline.
func UntilAnswered(ctx context.Context) context.Context {
	return context.WithValue(ctx, untilAnswered{}, true)
}

// untilAnsweredBackoff is the retry of a call in an UntilAnswered context.
var untilAnsweredBackoff = Backoff{Attempts: math.MaxInt, First: time.Second, Max: 5 * time.Second}

// verdictMarks are the reasons of an API server that read a request and
// answered it, lower-cased.
var verdictMarks = []string{"(notfound)", "(alreadyexists)", "(conflict)", "(invalid)", "(badrequest)", " is invalid", "denied the request"}

// IsVerdict reports whether a kubectl failure is the API server's answer to
// the request, which asking again would not change. Everything else can be
// an API server on its way down or up, whose failures are too many to list
// as IsTransient does: "failed to download openapi: unknown" while it
// stops, and even Forbidden for the cluster's own admin, before its RBAC
// rules are loaded (Upgrade run 52022897184, #3450).
func IsVerdict(msg string) bool {
	m := strings.ToLower(msg)
	return slices.ContainsFunc(verdictMarks, func(t string) bool { return strings.Contains(m, t) })
}

// IsUntilAnswered reports whether ctx is one UntilAnswered made, for a
// caller with a wait of its own.
func IsUntilAnswered(ctx context.Context) bool { return ctx.Value(untilAnswered{}) != nil }

// backoffFor is the retry of a call in ctx through a Runner whose own is b.
func backoffFor(ctx context.Context, b Backoff) Backoff {
	if IsUntilAnswered(ctx) {
		return untilAnsweredBackoff
	}
	return b
}

// RetryTransient runs run, the kubectl call with args, and runs it again
// while it fails transiently (IsTransient of the error and what it
// printed; in an UntilAnswered context, anything but IsVerdict) and the call is RetrySafe, waiting b's backoff between runs, up
// to b.Attempts runs or ctx's end. Any other failure, and every failure of
// a call that is not RetrySafe, is returned at once. The last failure is
// returned, saying how many runs it took when there was more than one.
func RetryTransient(ctx context.Context, b Backoff, args []string, run func() (string, error)) (string, error) {
	out, err := run()
	if err == nil || b.Attempts <= 1 || !RetrySafe(args) {
		return out, err
	}
	wait := b.First
	for n := 1; ; n++ {
		if err == nil {
			return out, nil
		}
		msg := err.Error() + " " + out
		again := IsTransient(msg) || IsUntilAnswered(ctx) && !IsVerdict(msg)
		if !again || ctx.Err() != nil {
			return out, err
		}
		if n >= b.Attempts {
			return out, &retriedError{runs: n, err: err}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return out, &retriedError{runs: n, err: err}
		case <-t.C:
		}
		if wait *= 2; b.Max > 0 && wait > b.Max {
			wait = b.Max
		}
		out, err = run()
	}
}

// retriedError is a transient failure that lasted every run allowed.
type retriedError struct {
	runs int
	err  error
}

func (e *retriedError) Error() string {
	return fmt.Sprintf("%v (failed %d times)", e.err, e.runs)
}

func (e *retriedError) Unwrap() error { return e.err }
