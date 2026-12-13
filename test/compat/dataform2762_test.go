//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	b1pb "cloud.google.com/go/dataform/apiv1beta1/dataformpb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
)

// covers: google.cloud.dataform.v1.Dataform/CreateWorkspaceLongRunning, google.cloud.dataform.v1beta1.Dataform/CreateWorkspaceLongRunning
//
// TestDataformCreateWorkspaceLongRunning2762 (#2762): CreateWorkspaceLongRunning,
// new in cloud.google.com/go/dataform v1.10.0, through the official v1 and
// v1beta1 clients over gRPC and REST: the operation's Wait gives the
// workspace GetWorkspace then reads, its metadata is CreateWorkspaceMetadata
// (SUCCEEDED, the workspace as target), and a workspace ID already taken is
// ALREADY_EXISTS, as CreateWorkspace answers it.
func TestDataformCreateWorkspaceLongRunning2762(t *testing.T) {
	h := New(t)
	v1 := dataformClients(t, h)
	beta := dataformBetaClients(t, h)
	ctx := h.Context()
	parent := fmt.Sprintf("projects/%s/locations/us-central1", h.Project())
	for transport, c := range v1 {
		t.Run("v1/"+transport, func(t *testing.T) {
			id := "l" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
			repo, err := c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: &dfpb.Repository{}})
			if err != nil {
				t.Fatalf("CreateRepository: %v", err)
			}
			t.Cleanup(func() {
				_ = c.DeleteRepository(context.Background(), &dfpb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
			})
			req := &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "ws", Workspace: &dfpb.Workspace{}}
			op, err := c.CreateWorkspaceLongRunning(ctx, req)
			if err != nil {
				t.Fatalf("CreateWorkspaceLongRunning: %v", err)
			}
			ws, err := op.Wait(ctx)
			if err != nil || ws.GetName() != repo.GetName()+"/workspaces/ws" {
				t.Fatalf("Wait = %v, %v", ws, err)
			}
			md, err := op.Metadata()
			if err != nil || md.GetState() != dfpb.CreateWorkspaceMetadata_SUCCEEDED || md.GetTarget() != ws.GetName() {
				t.Errorf("Metadata = %v, %v; want SUCCEEDED with target %s", md, err, ws.GetName())
			}
			if got, err := c.GetWorkspace(ctx, &dfpb.GetWorkspaceRequest{Name: ws.GetName()}); err != nil || got.GetName() != ws.GetName() {
				t.Errorf("GetWorkspace = %v, %v", got, err)
			}
			if _, err := c.CreateWorkspaceLongRunning(ctx, req); betaCode(err) != codes.AlreadyExists {
				t.Errorf("CreateWorkspaceLongRunning of a taken ID: %v; want ALREADY_EXISTS", err)
			}
		})
	}
	for transport, c := range beta {
		t.Run("v1beta1/"+transport, func(t *testing.T) {
			id := "l" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
			repo, err := c.CreateRepository(ctx, &b1pb.CreateRepositoryRequest{Parent: parent, RepositoryId: id, Repository: &b1pb.Repository{}})
			if err != nil {
				t.Fatalf("CreateRepository: %v", err)
			}
			t.Cleanup(func() {
				_ = c.DeleteRepository(context.Background(), &b1pb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
			})
			req := &b1pb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "ws", Workspace: &b1pb.Workspace{}}
			op, err := c.CreateWorkspaceLongRunning(ctx, req)
			if err != nil {
				t.Fatalf("CreateWorkspaceLongRunning: %v", err)
			}
			ws, err := op.Wait(ctx)
			if err != nil || ws.GetName() != repo.GetName()+"/workspaces/ws" {
				t.Fatalf("Wait = %v, %v", ws, err)
			}
			md, err := op.Metadata()
			if err != nil || md.GetState() != b1pb.CreateWorkspaceMetadata_SUCCEEDED || md.GetTarget() != ws.GetName() {
				t.Errorf("Metadata = %v, %v; want SUCCEEDED with target %s", md, err, ws.GetName())
			}
			if _, err := c.CreateWorkspaceLongRunning(ctx, req); betaCode(err) != codes.AlreadyExists {
				t.Errorf("CreateWorkspaceLongRunning of a taken ID: %v; want ALREADY_EXISTS", err)
			}
		})
	}
}
