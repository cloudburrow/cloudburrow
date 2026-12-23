// Command hostprobe exercises the services the CLI serves from inside a
// pod, through the official clients, at the cloudburrow-host addresses
// (#575): what a Cloud Run container does when it reads a secret and
// enqueues a task. Secret Manager serves the payload only to a credential
// the instance issued (#3385): the probe checks it is refused without one,
// then reads it with the token the instance's metadata server gives it, as a
// workload's client library does.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"time"

	cloudtasks "cloud.google.com/go/cloudtasks/apiv2"
	"cloud.google.com/go/cloudtasks/apiv2/cloudtaskspb"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// bearer is a per-call access token over a plaintext channel.
type bearer string

func (b bearer) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}

func (bearer) RequireTransportSecurity() bool { return false }

// metadataToken is the access token the metadata server at addr mints.
func metadataToken(ctx context.Context, addr string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/computeMetadata/v1/instance/service-accounts/default/token", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body.AccessToken == "" {
		return "", fmt.Errorf("metadata server token: %v (status %d)", err, resp.StatusCode)
	}
	return body.AccessToken, nil
}

func opts(addr string) []option.ClientOption {
	return []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
}

func main() {
	if err := run(); err != nil {
		fmt.Printf("HOST PROBE: FAIL %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	project, secretsAddr, tasksAddr := os.Getenv("PROJECT"), os.Getenv("SECRETS_ADDR"), os.Getenv("TASKS_ADDR")
	id := os.Getenv("PROBE_ID")

	name := "projects/" + project + "/secrets/" + id
	access := &secretmanagerpb.AccessSecretVersionRequest{Name: name + "/versions/latest"}
	anon, err := secretmanager.NewClient(ctx, opts(secretsAddr)...)
	if err != nil {
		return err
	}
	defer anon.Close()
	if _, err := anon.AccessSecretVersion(ctx, access); status.Code(err) != codes.Unauthenticated {
		return fmt.Errorf("read the secret without a token = %v; want UNAUTHENTICATED", err)
	}
	tok, err := metadataToken(ctx, os.Getenv("METADATA_ADDR"))
	if err != nil {
		return err
	}
	sm, err := secretmanager.NewClient(ctx, append(opts(secretsAddr), option.WithGRPCDialOption(grpc.WithPerRPCCredentials(bearer(tok))))...)
	if err != nil {
		return err
	}
	defer sm.Close()
	payload, err := sm.AccessSecretVersion(ctx, access)
	if err != nil {
		return fmt.Errorf("read the secret the host wrote: %w", err)
	}

	tc, err := cloudtasks.NewClient(ctx, opts(tasksAddr)...)
	if err != nil {
		return err
	}
	defer tc.Close()
	queue := "projects/" + project + "/locations/us-central1/queues/" + id
	task, err := tc.CreateTask(ctx, &cloudtaskspb.CreateTaskRequest{Parent: queue, Task: &cloudtaskspb.Task{
		ScheduleTime: nil,
		MessageType: &cloudtaskspb.Task_HttpRequest{HttpRequest: &cloudtaskspb.HttpRequest{
			Url: "http://127.0.0.1:1/never", HttpMethod: cloudtaskspb.HttpMethod_POST, Body: payload.GetPayload().GetData()}},
	}})
	if err != nil {
		return fmt.Errorf("create a task: %w", err)
	}
	fmt.Printf("HOST PROBE: OK secret=%s via %s (refused without a token) task=%s via %s\n", payload.GetName(), secretsAddr, task.GetName(), tasksAddr)
	return nil
}
