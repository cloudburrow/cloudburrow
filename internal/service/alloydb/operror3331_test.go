package alloydb

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// startFails is an engine whose servers do not start, with err.
type startFails struct {
	*fakeEngine
	err error
}

func (e startFails) Start(context.Context, ServerSpec) error { return e.err }

// TestOperationErrorsSayWhatFailed3331: an operation whose server does not
// start ends with a status that says why (#3331: main run 50855942941's
// pgAudit tests got a bare "internal error" when the pgAudit image's
// build failed): an engine's own status keeps its code and message,
// wrapped or not, and an error with none is Internal with its text.
func TestOperationErrorsSayWhatFailed3331(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		code codes.Code
		want string
	}{
		{"a plain error", errors.New("alloydb.enable_pgaudit: the pgAudit image of POSTGRES_16: docker build: exit status 1"),
			codes.Internal, "alloydb.enable_pgaudit: the pgAudit image of POSTGRES_16: docker build: exit status 1"},
		{"an engine's Unavailable, wrapped", fmt.Errorf("starting: %w", &apierror.Error{Code: codes.Unavailable, Reason: "backendError",
			Message: "the pgAudit image of POSTGRES_16 could not be built: apk add found no packages"}),
			codes.Unavailable, "the pgAudit image of POSTGRES_16 could not be built: apk add found no packages"},
		{"an engine's FailedPrecondition", apierror.FailedPrecondition("the pgAudit image of POSTGRES_18: not loaded"),
			codes.FailedPrecondition, "the pgAudit image of POSTGRES_18: not loaded"},
		{"an Internal with a message", apierror.Internal(errors.New("disk full"), "saving the state"),
			codes.Internal, "saving the state: disk full"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := NewServer(filepath.Join(dir, "alloydb.json"), filepath.Join(dir, "ca.json"), Options{
				Engine:     startFails{&fakeEngine{pg: newFakePG(t), pool: newFakePG(t), running: map[string]ServerSpec{}}, c.err},
				BackupsDir: filepath.Join(dir, "backups"), ConnectorHost: "127.0.0.1"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Wait)
			ctx := context.Background()
			op, err := s.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: "c1", Cluster: &alloydbpb.Cluster{
				NetworkConfig: &alloydbpb.Cluster_NetworkConfig{Network: network},
				InitialUser:   &alloydbpb.UserPassword{User: "postgres", Password: "pw"}}})
			wait(t, s, op, err)
			op, err = s.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
				Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2},
					DatabaseFlags: map[string]string{"alloydb.enable_pgaudit": "on"}}})
			if err != nil {
				t.Fatal(err)
			}
			s.Wait()
			got, err := s.Operation(op.GetName())
			if err != nil {
				t.Fatal(err)
			}
			st := got.GetError()
			if !got.GetDone() || st == nil {
				t.Fatalf("the operation: done %v, error %v; want it failed", got.GetDone(), st)
			}
			if codes.Code(st.GetCode()) != c.code || st.GetMessage() != c.want {
				t.Errorf("the operation's error: %s %q, want %s %q", codes.Code(st.GetCode()), st.GetMessage(), c.code, c.want)
			}
			if strings.TrimSpace(st.GetMessage()) == "internal error" {
				t.Error("a bare internal error")
			}
		})
	}
}
