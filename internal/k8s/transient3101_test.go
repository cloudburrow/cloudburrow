package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// etcdTimeout is the failure of main run 50040287564 (localai 10/10, #3101).
const etcdTimeout = "kubectl: exit status 1: Error from server: etcdserver: request timed out"

var fastBackoff = Backoff{Attempts: 4, First: time.Millisecond, Max: 2 * time.Millisecond}

func TestIsTransient3101(t *testing.T) {
	t.Parallel()
	for msg, want := range map[string]bool{
		etcdTimeout: true,
		"Error from server: etcdserver: leader changed":                                                          true,
		"Error from server (ServiceUnavailable): the server is currently unable to handle the request":           true,
		"The connection to the server 127.0.0.1:24117 was refused - did you specify the right host or port?":     true,
		"Unable to connect to the server: dial tcp 127.0.0.1:24117: connect: connection refused":                 true,
		"Error from server (Timeout): the server was unable to return a response in the time allotted":           true,
		"Error from server (TooManyRequests): the server has received too many requests and has asked us to try": true,
		"Unable to connect to the server: net/http: TLS handshake timeout":                                       true,
		"Error from server (NotFound): deployments.apps \"coredns\" not found":                                   false,
		"Error from server (Forbidden): configmaps is forbidden":                                                 false,
		"Error from server (Invalid): Deployment.apps \"coredns\" is invalid":                                    false,
		"error: timed out waiting for the condition":                                                             false,
		`Error from server (InternalError): failed calling webhook "x": connection refused`:                      false,
	} {
		if got := IsTransient(msg); got != want {
			t.Errorf("IsTransient(%q) = %v, want %v", msg, got, want)
		}
	}
}

// The API server stopped before it answered (Upgrade run 52018300185).
func TestIsTransientWhenTheConnectionEnds3450(t *testing.T) {
	t.Parallel()
	for _, msg := range []string{
		`from server for: "STDIN": Get "https://127.0.0.1:29400/api/v1/namespaces/default/pods/p": EOF`,
		"Unable to connect to the server: EOF",
	} {
		if !IsTransient(msg) {
			t.Errorf("IsTransient(%q) = false", msg)
		}
	}
	if msg := "error: error parsing STDIN: unexpected end"; IsTransient(msg) {
		t.Errorf("IsTransient(%q) = true", msg)
	}
}

func TestIsVerdict3450(t *testing.T) {
	t.Parallel()
	for msg, want := range map[string]bool{
		`Error from server (NotFound): pods "p" not found`:                                                      true,
		`The Pod "p" is invalid: spec: Forbidden: pod updates may not change fields`:                            true,
		`Error from server (BadRequest): container "gcsfuse" in pod "p" is waiting to start: ContainerCreating`: true,
		`Error from server (AlreadyExists): error when creating "STDIN": pods "p" already exists`:               true,
		`error: error validating "STDIN": error validating data: failed to download openapi: unknown`:           false,
		`Error from server (Forbidden): pods is forbidden: User "kubernetes-admin" cannot list resource "pods"`: false,
		`error: the server doesn't have a resource type "pods"`:                                                 false,
		`Get "https://127.0.0.1:29400/api/v1/namespaces/default/pods/p": EOF`:                                   false,
	} {
		if got := IsVerdict(msg); got != want {
			t.Errorf("IsVerdict(%q) = %v, want %v", msg, got, want)
		}
	}
}

func TestRetrySafe3101(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]bool{
		"--kubeconfig k -n kube-system get configmap coredns -o json":               true,
		"--kubeconfig k -n kube-system patch deployment coredns --type merge -p {}": true,
		"--kubeconfig k patch x y --type json -p []":                                false,
		"--kubeconfig k -n kube-system annotate pods -l a=b --overwrite x=y":        true,
		"--kubeconfig k annotate pods p x=y":                                        false,
		"--kubeconfig k -n kube-system rollout status deployment coredns":           true,
		"--kubeconfig k -n kube-system rollout restart deployment coredns":          false,
		"--kubeconfig k apply -f -":                                                 true,
		"--kubeconfig k create configmap s":                                         false,
		"--kubeconfig k delete pod p":                                               false,
		"--kubeconfig k delete pod p --ignore-not-found":                            true,
		"--kubeconfig k exec p -- sh":                                               false,
		"--kubeconfig k replace -f -":                                               false,
		"--kubeconfig k --request-timeout 5s wait --for=condition=Ready pod/p":      true,
	} {
		if got := RetrySafe(strings.Fields(args)); got != want {
			t.Errorf("RetrySafe(%s) = %v, want %v", args, got, want)
		}
	}
}

// runs counts a fake kubectl's runs, answering each from fail.
func fakeKubectl(fail func(n int) error) (run func() (string, error), runs *int) {
	n := 0
	return func() (string, error) {
		n++
		return "", fail(n)
	}, &n
}

func TestRetryTransientRunsAgainAfterOneTimeout3101(t *testing.T) {
	t.Parallel()
	run, runs := fakeKubectl(func(n int) error {
		if n == 1 {
			return errors.New(etcdTimeout)
		}
		return nil
	})
	args := strings.Fields("-n kube-system patch deployment coredns --type merge -p {}")
	if _, err := RetryTransient(context.Background(), fastBackoff, args, run); err != nil {
		t.Fatalf("RetryTransient after one etcd timeout = %v", err)
	}
	if *runs != 2 {
		t.Errorf("%d runs, want 2", *runs)
	}
}

func TestRetryTransientGivesUpOnALastingTimeout3101(t *testing.T) {
	t.Parallel()
	run, runs := fakeKubectl(func(int) error { return errors.New(etcdTimeout) })
	args := strings.Fields("-n kube-system patch deployment coredns --type merge -p {}")
	_, err := RetryTransient(context.Background(), fastBackoff, args, run)
	if err == nil || !strings.Contains(err.Error(), "etcdserver: request timed out") || !strings.Contains(err.Error(), "failed 4 times") {
		t.Fatalf("RetryTransient of a lasting timeout = %v", err)
	}
	if *runs != fastBackoff.Attempts {
		t.Errorf("%d runs, want %d", *runs, fastBackoff.Attempts)
	}
}

func TestRetryTransientFailsFastOnARealError3101(t *testing.T) {
	t.Parallel()
	notFound := errors.New(`kubectl: exit status 1: Error from server (NotFound): deployments.apps "coredns" not found`)
	run, runs := fakeKubectl(func(int) error { return notFound })
	args := strings.Fields("-n kube-system patch deployment coredns --type merge -p {}")
	if _, err := RetryTransient(context.Background(), fastBackoff, args, run); !errors.Is(err, notFound) {
		t.Fatalf("RetryTransient = %v, want %v", err, notFound)
	}
	if *runs != 1 {
		t.Errorf("a real error ran %d times, want 1", *runs)
	}
	// A timeout first, then a real error: the real error, at once.
	run, runs = fakeKubectl(func(n int) error {
		if n == 1 {
			return errors.New(etcdTimeout)
		}
		return notFound
	})
	if _, err := RetryTransient(context.Background(), fastBackoff, args, run); !errors.Is(err, notFound) {
		t.Fatalf("RetryTransient = %v, want %v", err, notFound)
	}
	if *runs != 2 {
		t.Errorf("%d runs, want 2", *runs)
	}
}

func TestRetryTransientNeverRepeatsAnUnsafeCall3101(t *testing.T) {
	t.Parallel()
	run, runs := fakeKubectl(func(int) error { return errors.New(etcdTimeout) })
	if _, err := RetryTransient(context.Background(), fastBackoff, strings.Fields("create configmap s"), run); err == nil {
		t.Fatal("RetryTransient = nil")
	}
	if *runs != 1 {
		t.Errorf("create ran %d times, want 1", *runs)
	}
}

func TestRetryTransientStopsWithItsContext3101(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	run, runs := fakeKubectl(func(int) error { cancel(); return errors.New(etcdTimeout) })
	slow := Backoff{Attempts: 5, First: time.Hour, Max: time.Hour}
	if _, err := RetryTransient(ctx, slow, strings.Fields("get pods"), run); err == nil {
		t.Fatal("RetryTransient = nil")
	}
	if *runs != 1 {
		t.Errorf("%d runs after the context ended, want 1", *runs)
	}
}

// A Runner WithRetry runs a timed-out call again; a plain Runner does not.
func TestRunnerWithRetry3101(t *testing.T) {
	t.Parallel()
	n := 0
	inv := invokerFunc(func(context.Context, string, ...string) (string, error) {
		n++
		if n == 1 {
			return "", errors.New(etcdTimeout)
		}
		return "ok", nil
	})
	if _, err := NewWith(inv, "k", "", "kube-system").Get(context.Background(), "configmap", "coredns", "json"); err == nil {
		t.Fatal("a plain Runner retried")
	}
	n = 0
	out, err := NewWith(inv, "k", "", "kube-system").WithRetry(fastBackoff).Get(context.Background(), "configmap", "coredns", "json")
	if err != nil || out != "ok" || n != 2 {
		t.Fatalf("Get WithRetry = %q, %v after %d runs; want ok after 2", out, err, n)
	}
}

type invokerFunc func(ctx context.Context, stdin string, args ...string) (string, error)

func (f invokerFunc) Run(ctx context.Context, stdin string, args ...string) (string, error) {
	return f(ctx, stdin, args...)
}
