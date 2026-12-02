package spannerfront

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// The REST bindings of fine-grained access control (#2343, fgac.go):
// gcloud spanner databases execute-sql --database-role and the REST client
// libraries create a session with a creatorRole and then call its methods
// over REST. The front answers a REST session creation (to keep the
// session's role, which the emulator does not), and every REST call on a
// session with a role, through the same methods as gRPC.

var (
	restCreateSession = regexp.MustCompile(`^/v1/(` + pDB + `)/sessions(:batchCreate)?$`)
	restSessionCall   = regexp.MustCompile(`^/v1/(` + pDB + `/sessions/[^/:]+)(?::([A-Za-z]+))?$`)
)

// claimsRESTFGAC says whether r is a REST call fgac.go answers: a session's
// creation in a database with roles, or a call on a session with a
// database role.
func (s *Instances) claimsRESTFGAC(r *http.Request) bool {
	if m := restCreateSession.FindStringSubmatch(r.URL.Path); m != nil && r.Method == http.MethodPost {
		return len(s.roleDDL(m[1])) > 0
	}
	if m := restSessionCall.FindStringSubmatch(r.URL.Path); m != nil && r.Method != http.MethodDelete {
		return s.sessionRole(m[1]) != ""
	}
	return false
}

// serveRESTFGAC answers a call claimsRESTFGAC claimed.
func (s *Instances) serveRESTFGAC(w http.ResponseWriter, r *http.Request) {
	defer s.persist()
	d := cacheData{s: s}
	ctx := r.Context()
	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeError(w, status.Errorf(codes.InvalidArgument, "Invalid JSON payload received. %v", err))
		return
	}
	u := protojson.UnmarshalOptions{DiscardUnknown: true}
	parse := func(m proto.Message) bool {
		if len(body) == 0 {
			return true
		}
		if err := u.Unmarshal(body, m); err != nil {
			writeError(w, status.Errorf(codes.InvalidArgument, "Invalid JSON payload received. %v", err))
			return false
		}
		return true
	}
	var resp proto.Message
	if m := restCreateSession.FindStringSubmatch(r.URL.Path); m != nil {
		if m[2] == "" {
			req := &spannerpb.CreateSessionRequest{}
			if !parse(req) {
				return
			}
			req.Database = m[1]
			resp, err = d.CreateSession(ctx, req)
		} else {
			req := &spannerpb.BatchCreateSessionsRequest{}
			if !parse(req) {
				return
			}
			req.Database = m[1]
			resp, err = d.BatchCreateSessions(ctx, req)
		}
		finishREST(w, resp, err)
		return
	}
	m := restSessionCall.FindStringSubmatch(r.URL.Path)
	session, verb := m[1], m[2]
	switch verb {
	case "":
		resp, err = d.GetSession(ctx, &spannerpb.GetSessionRequest{Name: session})
	case "executeSql", "executeStreamingSql":
		req := &spannerpb.ExecuteSqlRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		if verb == "executeSql" {
			resp, err = d.ExecuteSql(ctx, req)
			break
		}
		var parts []json.RawMessage
		err = d.ExecuteStreamingSql(req, &restStream[spannerpb.PartialResultSet]{ctx: r, out: &parts})
		finishRESTArray(w, parts, err)
		return
	case "executeBatchDml":
		req := &spannerpb.ExecuteBatchDmlRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		resp, err = d.ExecuteBatchDml(ctx, req)
	case "read", "streamingRead":
		req := &spannerpb.ReadRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		if verb == "read" {
			resp, err = d.Read(ctx, req)
			break
		}
		var parts []json.RawMessage
		err = d.StreamingRead(req, &restStream[spannerpb.PartialResultSet]{ctx: r, out: &parts})
		finishRESTArray(w, parts, err)
		return
	case "beginTransaction":
		req := &spannerpb.BeginTransactionRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		resp, err = d.BeginTransaction(ctx, req)
	case "commit":
		req := &spannerpb.CommitRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		resp, err = d.Commit(ctx, req)
	case "rollback":
		req := &spannerpb.RollbackRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		resp, err = d.Rollback(ctx, req)
	case "partitionQuery":
		req := &spannerpb.PartitionQueryRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		resp, err = d.PartitionQuery(ctx, req)
	case "partitionRead":
		req := &spannerpb.PartitionReadRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		resp, err = d.PartitionRead(ctx, req)
	case "batchWrite":
		req := &spannerpb.BatchWriteRequest{}
		if !parse(req) {
			return
		}
		req.Session = session
		var parts []json.RawMessage
		err = d.BatchWrite(req, &restStream[spannerpb.BatchWriteResponse]{ctx: r, out: &parts})
		finishRESTArray(w, parts, err)
		return
	default:
		err = status.Errorf(codes.Unimplemented, "the REST method %s is not served on a session with a database role", verb)
	}
	finishREST(w, resp, err)
}

func finishREST(w http.ResponseWriter, resp proto.Message, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	out, err := protojson.Marshal(resp)
	if err != nil {
		writeError(w, status.Errorf(codes.Internal, "encoding the response: %v", err))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_, _ = w.Write(out)
}

func finishRESTArray(w http.ResponseWriter, parts []json.RawMessage, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	if parts == nil {
		parts = []json.RawMessage{}
	}
	out, _ := json.Marshal(parts)
	w.Header().Set("Content-Type", "application/json; charset=UTF-8")
	_, _ = w.Write(out)
}

// restStream is a server stream whose messages become a REST JSON array.
// Only Send and Context are called by the methods it is given to.
type restStream[T any] struct {
	grpc.ServerStream
	ctx *http.Request
	out *[]json.RawMessage
}

func (s *restStream[T]) Context() context.Context { return s.ctx.Context() }

func (s *restStream[T]) Send(m *T) error {
	j, err := protojson.Marshal(any(m).(proto.Message))
	if err != nil {
		return status.Errorf(codes.Internal, "encoding the response: %v", err)
	}
	*s.out = append(*s.out, j)
	return nil
}
