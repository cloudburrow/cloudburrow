//go:build compat

package compat

import (
	"io"
	"net/http"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// TestEveryServicePortNeedsTheInstanceCredential (#3413): on every service
// API port the instance serves, a call without a credential, or with one
// the instance did not issue, is Google's 401 UNAUTHENTICATED, over JSON
// and over gRPC, and the instance's own token is let through to the API
// (whatever the API then answers a path it does not serve). Ports not
// exported to this run are skipped one by one.
func TestEveryServicePortNeedsTheInstanceCredential(t *testing.T) {
	h := New(t)
	ctx := h.Context()
	tok, err := theInstanceToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type port struct {
		env  string
		grpc bool
	}
	ports := []port{
		{EnvAPIKeys, false}, {EnvAppHub, true}, {EnvAnalyticsHub, true}, {EnvBackupDR, false},
		{EnvBigQuery, false}, {EnvBigQueryStorage, true}, {EnvDataTransfer, true}, {EnvCompute, false},
		{EnvDataflow, true}, {EnvDataLineage, true}, {EnvDataform, true}, {EnvDataMigration, true},
		{EnvDataproc, true}, {EnvDatastream, true}, {EnvCloudDNS, false}, {EnvFilestore, true},
		{EnvFirebaseRules, false}, {EnvFunctions, true}, {EnvLocalAI, true}, {EnvGKE, true},
		{EnvStorage, false}, {EnvPubSub, true}, {EnvTasks, true}, {EnvRun, true}, {EnvKMS, true},
		{EnvLogging, true}, {EnvManagedKafka, true}, {EnvMemorystoreAdmin, true}, {EnvMonitoring, true},
		{EnvFirestore, true}, {EnvDatastore, true}, {EnvBigtable, true}, {EnvSpanner, true},
		{EnvSpannerREST, false}, {EnvParameterManager, true}, {EnvPrivateCA, true},
		{EnvResourceManager, true}, {EnvScheduler, true}, {EnvSecrets, true}, {EnvServiceDirectory, false},
		{EnvServiceUsage, false}, {EnvSQLAdmin, false}, {EnvStorageBatch, false}, {EnvStorageInsights, false},
		{EnvStorageTransfer, false}, {EnvTrace, true}, {EnvWorkflows, true}, {EnvWorkstations, true},
	}
	project := h.Project()
	for _, p := range ports {
		p := p
		t.Run(p.env, func(t *testing.T) {
			addr := strings.TrimSpace(os.Getenv(p.env))
			if addr == "" {
				t.Skipf("%s is not exported", p.env)
			}
			h.For(t).requireLocal(addr)
			base := addr
			if !strings.Contains(base, "://") {
				base = "http://" + base
			}
			base = strings.TrimRight(base, "/")
			get := func(auth string) (int, string) {
				t.Helper()
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v1/projects/"+project+"/locations/us-central1/cloudburrow3413probes", nil)
				if auth != "" {
					req.Header.Set("Authorization", auth)
				}
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatalf("GET: %v", err)
				}
				defer resp.Body.Close()
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				return resp.StatusCode, string(b)
			}
			if code, body := get(""); code != http.StatusUnauthorized || !strings.Contains(body, "UNAUTHENTICATED") && !strings.Contains(body, "required") {
				t.Errorf("JSON without a credential = %d %s; want Google's 401", code, body)
			}
			if code, body := get("Bearer ya29.not-this-instances"); code != http.StatusUnauthorized {
				t.Errorf("JSON with a foreign token = %d %s; want 401", code, body)
			}
			if code, body := get("Bearer " + tok); code == http.StatusUnauthorized {
				t.Errorf("JSON with the instance's token = %d %s; want it past the check", code, body)
			}
			if !p.grpc {
				return
			}
			conn, err := grpc.NewClient(strings.TrimPrefix(strings.TrimPrefix(addr, "http://"), "https://"),
				grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			call := func(auth string) error {
				c := ctx
				if auth != "" {
					c = metadata.AppendToOutgoingContext(ctx, "authorization", auth)
				}
				return conn.Invoke(c, "/google.longrunning.Operations/GetOperation", &emptypb.Empty{}, &emptypb.Empty{})
			}
			if err := call(""); status.Code(err) != codes.Unauthenticated {
				t.Errorf("gRPC without a credential = %v; want UNAUTHENTICATED", err)
			}
			if err := call("Bearer ya29.not-this-instances"); status.Code(err) != codes.Unauthenticated {
				t.Errorf("gRPC with a foreign token = %v; want UNAUTHENTICATED", err)
			}
			if err := call("Bearer " + tok); status.Code(err) == codes.Unauthenticated {
				t.Errorf("gRPC with the instance's token = %v; want it past the check", err)
			}
		})
	}
}
