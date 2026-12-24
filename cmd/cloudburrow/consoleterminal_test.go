package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// The terminal pod's gcloud is gcloud-setup's configuration at the
// addresses a pod reaches (#781): every verified override whose service
// has an in-cluster address, with the same path gcloud-setup writes, and
// credentials disabled. A host address is left out, since a pod cannot
// reach it, and no credential of any kind is included.
func TestTerminalEnvIsGcloudSetupAtInClusterAddresses(t *testing.T) {
	t.Parallel()
	addrs := map[string]string{
		"storage":         "storage.cloudburrow.svc.cluster.local:4443",
		"pubsub":          "pubsub.cloudburrow.svc.cluster.local:8085",
		"kms":             "cloudburrow-host.cloudburrow.svc.cluster.local:9005",
		"secretmanager":   "cloudburrow-host.cloudburrow.svc.cluster.local:9004",
		"tasks":           "cloudburrow-host.cloudburrow.svc.cluster.local:9003",
		"scheduler":       "cloudburrow-host.cloudburrow.svc.cluster.local:9006",
		"logging":         "cloudburrow-host.cloudburrow.svc.cluster.local:9007",
		"resourcemanager": "cloudburrow-host.cloudburrow.svc.cluster.local:9008",
		"metadata":        "cloudburrow-host.cloudburrow.svc.cluster.local:9009",
		"run":             "cloudburrow-host.cloudburrow.svc.cluster.local:9010",
		"sqladmin":        "cloudburrow-host.cloudburrow.svc.cluster.local:9020",
		// The Memorystore admin API (#1302), not the RESP server.
		"memorystore":       "memorystore.cloudburrow.svc.cluster.local:6379",
		"memorystore-admin": "cloudburrow-host.cloudburrow.svc.cluster.local:9021",
		"serviceusage":      "cloudburrow-host.cloudburrow.svc.cluster.local:9023",
		"apikeys":           "cloudburrow-host.cloudburrow.svc.cluster.local:9029",
		// The Cloud Storage companion APIs (#1957).
		"storagebatchoperations": "cloudburrow-host.cloudburrow.svc.cluster.local:9035",
		"storageinsights":        "cloudburrow-host.cloudburrow.svc.cluster.local:9036",
		"storagetransfer":        "cloudburrow-host.cloudburrow.svc.cluster.local:9037",
		"backupdr":               "cloudburrow-host.cloudburrow.svc.cluster.local:9024",
		"privateca":              "cloudburrow-host.cloudburrow.svc.cluster.local:9025",
		"gke":                    "cloudburrow-host.cloudburrow.svc.cluster.local:9026",
		"monitoring":             "cloudburrow-host.cloudburrow.svc.cluster.local:9033",
		"compute":                "cloudburrow-host.cloudburrow.svc.cluster.local:9031",
		"servicedirectory":       "cloudburrow-host.cloudburrow.svc.cluster.local:9079",
		"workflows":              "cloudburrow-host.cloudburrow.svc.cluster.local:9038",
		"parametermanager":       "cloudburrow-host.cloudburrow.svc.cluster.local:9047",
		"apphub":                 "cloudburrow-host.cloudburrow.svc.cluster.local:9048",
		"dataproc":               "cloudburrow-host.cloudburrow.svc.cluster.local:9066",
		"dataflow":               "cloudburrow-host.cloudburrow.svc.cluster.local:9074",
		"datamigration":          "cloudburrow-host.cloudburrow.svc.cluster.local:9076",
		"managedkafka":           "cloudburrow-host.cloudburrow.svc.cluster.local:9078",
		"datastream":             "cloudburrow-host.cloudburrow.svc.cluster.local:9082",
		"workstations":           "cloudburrow-host.cloudburrow.svc.cluster.local:9083",
		"alloydb":                "cloudburrow-host.cloudburrow.svc.cluster.local:9063",
		"filestore":              "cloudburrow-host.cloudburrow.svc.cluster.local:9071",
		// The Bigtable front, which serves the admin REST API (#1440).
		"bigtable": "bigtable.cloudburrow.svc.cluster.local:8086",
		// Spanner's REST port and Firestore, with the admin APIs (#1461).
		"spanner-rest": "spanner.cloudburrow.svc.cluster.local:9020",
		"firestore":    "firestore.cloudburrow.svc.cluster.local:8080",
		// Datastore, with the Datastore Admin API (#1884).
		"datastore": "datastore.cloudburrow.svc.cluster.local:8081",
	}
	env := terminalEnv(addrs)
	for name, want := range map[string]string{
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE":              "http://storage.cloudburrow.svc.cluster.local:4443/storage/v1/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_PUBSUB":               "http://pubsub.cloudburrow.svc.cluster.local:8085/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDKMS":             "http://cloudburrow-host.cloudburrow.svc.cluster.local:9005/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDRESOURCEMANAGER": "http://cloudburrow-host.cloudburrow.svc.cluster.local:9008/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_RUN":                  "http://cloudburrow-host.cloudburrow.svc.cluster.local:9010/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_REDIS":                "http://cloudburrow-host.cloudburrow.svc.cluster.local:9021/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_BIGTABLEADMIN":        "http://bigtable.cloudburrow.svc.cluster.local:8086/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_SPANNER":              "http://spanner.cloudburrow.svc.cluster.local:9020/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_FIRESTORE":            "http://firestore.cloudburrow.svc.cluster.local:8080/",
		"CLOUDSDK_API_ENDPOINT_OVERRIDES_DATASTORE":            "http://datastore.cloudburrow.svc.cluster.local:8081/",
		"STORAGE_EMULATOR_HOST":                                "http://storage.cloudburrow.svc.cluster.local:4443",
		"PUBSUB_EMULATOR_HOST":                                 "pubsub.cloudburrow.svc.cluster.local:8085",
		// gcloud signs in as the pod's account, through the node's
		// metadata relay (#3388), which cloudburrow-host's port does not
		// mint for (#3413).
		"GCE_METADATA_HOST":                "metadata.google.internal",
		"GCE_METADATA_ROOT":                "metadata.google.internal",
		"GCE_METADATA_IP":                  "169.254.169.254",
		"CLOUDSDK_METRICS_ENVIRONMENT":     "cloudburrow",
		"CLOUDSDK_CORE_CHECK_GCE_METADATA": "true",
	} {
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
	overrides := 0
	for name, value := range env {
		if strings.HasPrefix(name, "CLOUDSDK_API_ENDPOINT_OVERRIDES_") {
			overrides++
		}
		if strings.Contains(name, "CREDENTIALS") {
			t.Errorf("the terminal is given %s=%s", name, value)
		}
		if strings.Contains(value, "127.0.0.1") || strings.Contains(value, "localhost") {
			t.Errorf("%s=%s is a host address a pod cannot reach", name, value)
		}
	}
	// The local AI endpoint, which serves Vertex AI's Model Registry and
	// Endpoints (#1940), is the CLI's and has no in-cluster address, so
	// its override is not given to a pod.
	if overrides != len(gcloudVerified)-1 {
		t.Errorf("%d overrides; gcloud-setup writes %d, one of them (aiplatform) host-only", overrides, len(gcloudVerified))
	}

	// Without cloudburrow-host (no Cloud Run), only what is in the cluster.
	hostOnly := terminalEnv(map[string]string{
		"storage": "storage.cloudburrow.svc.cluster.local:4443",
		"kms":     "127.0.0.1:9005",
	})
	if _, ok := hostOnly["CLOUDSDK_API_ENDPOINT_OVERRIDES_CLOUDKMS"]; ok {
		t.Error("a host address was given to the pod as an override")
	}
	if hostOnly["CLOUDSDK_API_ENDPOINT_OVERRIDES_STORAGE"] == "" {
		t.Error("storage lost its override")
	}
	// Without the instance's metadata server in the cluster, gcloud takes
	// nothing from a metadata server.
	if got := hostOnly["CLOUDSDK_CORE_CHECK_GCE_METADATA"]; got != "false" {
		t.Errorf("without a metadata server CLOUDSDK_CORE_CHECK_GCE_METADATA = %q, want false", got)
	}
}

// The terminal waits for `up`'s background import of its image from the
// offline cache, reporting it, rather than racing it with a pull; with no
// import started it does not wait at all, and a failed import is left to
// the kubelet's pull (#824).
func TestTerminalWaitsForTheBackgroundImport(t *testing.T) {
	var none *terminalWarm
	if err := none.wait(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if err := (&terminalWarm{}).wait(context.Background(), func(string) { t.Error("waited with no import") }); err != nil {
		t.Fatal(err)
	}

	w := &terminalWarm{}
	release := make(chan struct{})
	var out bytes.Buffer
	w.start(context.Background(), func(context.Context) error { <-release; return errors.New("disk full") }, &out)
	reported := make(chan string, 16)
	waited := make(chan error, 1)
	go func() { waited <- w.wait(context.Background(), func(s string) { reported <- s }) }()
	if msg := <-reported; !strings.Contains(msg, "Importing the terminal image from the offline cache") {
		t.Errorf("progress = %q", msg)
	}
	select {
	case err := <-waited:
		t.Fatalf("wait returned %v before the import finished", err)
	default:
	}
	close(release)
	if err := <-waited; err != nil {
		t.Errorf("a failed import failed the terminal: %v", err)
	}
	// The warning is written before the import is marked done.
	if !strings.Contains(out.String(), "disk full") {
		t.Errorf("the failed import was not reported: %q", out.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	w2 := &terminalWarm{}
	w2.start(context.Background(), func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, io.Discard)
	cancel()
	if err := w2.wait(ctx, func(string) {}); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled wait = %v", err)
	}
}
