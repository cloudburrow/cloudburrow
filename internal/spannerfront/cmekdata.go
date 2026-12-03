package spannerfront

import (
	"context"
	"io"
	"strings"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// A customer-managed database's data calls (#1950, cmek.go): while any
// database has a customer-managed key, the front claims the Spanner data
// calls that name a database or one of its sessions, refuses them with
// Google's FAILED_PRECONDITION while the database's key version cannot
// unwrap its data key, and passes them to the emulator otherwise. With no
// such database nothing is claimed, and every data call goes to the
// emulator as before.

const dataService = "/google.spanner.v1.Spanner/"

// keyedDataMethods are the data calls the front checks.
var keyedDataMethods = map[string]bool{
	"CreateSession": true, "BatchCreateSessions": true, "GetSession": true, "DeleteSession": true,
	"ListSessions": true, "ExecuteSql": true, "ExecuteStreamingSql": true, "ExecuteBatchDml": true, "Read": true, "StreamingRead": true,
	"BeginTransaction": true, "Commit": true, "Rollback": true, "PartitionQuery": true, "PartitionRead": true,
	"BatchWrite": true,
}

// databaseOfSession is the database a session's name is under.
func databaseOfSession(session string) string {
	if i := strings.Index(session, "/sessions/"); i >= 0 {
		return session[:i]
	}
	return session
}

func (d cacheData) check(ctx context.Context, name string) error {
	return d.s.databaseAccessible(ctx, databaseOfSession(name))
}

func (d cacheData) CreateSession(ctx context.Context, req *spannerpb.CreateSessionRequest) (*spannerpb.Session, error) {
	if err := d.check(ctx, req.GetDatabase()); err != nil {
		return nil, err
	}
	role := req.GetSession().GetCreatorRole()
	if err := d.s.checkCreatorRole(ctx, req.GetDatabase(), role); err != nil {
		return nil, err
	}
	sess, err := d.s.data.CreateSession(ctx, req)
	if err != nil {
		return nil, err
	}
	d.s.keepSessionRole(sess.GetName(), role)
	return d.s.withRole(sess), nil
}

func (d cacheData) BatchCreateSessions(ctx context.Context, req *spannerpb.BatchCreateSessionsRequest) (*spannerpb.BatchCreateSessionsResponse, error) {
	if err := d.check(ctx, req.GetDatabase()); err != nil {
		return nil, err
	}
	role := req.GetSessionTemplate().GetCreatorRole()
	if err := d.s.checkCreatorRole(ctx, req.GetDatabase(), role); err != nil {
		return nil, err
	}
	resp, err := d.s.data.BatchCreateSessions(ctx, req)
	if err != nil {
		return nil, err
	}
	for _, sess := range resp.GetSession() {
		d.s.keepSessionRole(sess.GetName(), role)
		d.s.withRole(sess)
	}
	return resp, nil
}

func (d cacheData) GetSession(ctx context.Context, req *spannerpb.GetSessionRequest) (*spannerpb.Session, error) {
	if err := d.check(ctx, req.GetName()); err != nil {
		return nil, err
	}
	sess, err := d.s.data.GetSession(ctx, req)
	if err != nil {
		return nil, err
	}
	return d.s.withRole(sess), nil
}

// ListSessions is claimed while a session has a database role, for the
// sessions' creator_role (fgac.go).
func (d cacheData) ListSessions(ctx context.Context, req *spannerpb.ListSessionsRequest) (*spannerpb.ListSessionsResponse, error) {
	resp, err := d.s.data.ListSessions(ctx, req)
	if err != nil {
		return nil, err
	}
	for _, sess := range resp.GetSessions() {
		d.s.withRole(sess)
	}
	return resp, nil
}

// DeleteSession is never refused: a client closing its sessions is not
// reading the database.
func (d cacheData) DeleteSession(ctx context.Context, req *spannerpb.DeleteSessionRequest) (*emptypb.Empty, error) {
	out, err := d.s.data.DeleteSession(ctx, req)
	if err == nil || status.Code(err) == codes.NotFound {
		d.s.forgetSession(req.GetName())
	}
	return out, err
}

// ExecuteSql and ExecuteStreamingSql are in querymode.go: the front
// claims them always, for their query mode (#2017).

func (d cacheData) ExecuteBatchDml(ctx context.Context, req *spannerpb.ExecuteBatchDmlRequest) (*spannerpb.ExecuteBatchDmlResponse, error) {
	if err := d.check(ctx, req.GetSession()); err != nil {
		return nil, err
	}
	// each statement's optimizer hints (optimizer2369.go), and the
	// session's database role (fgac.go)
	var out *spannerpb.ExecuteBatchDmlRequest
	for k, st := range req.GetStatements() {
		if err := d.s.authorizeSQL(ctx, req.GetSession(), st.GetSql(), st.GetParams(), st.GetParamTypes()); err != nil {
			return nil, err
		}
		r, _, err := d.s.prepareQuery(ctx, &spannerpb.ExecuteSqlRequest{Session: req.GetSession(), Sql: st.GetSql()})
		if err != nil {
			return nil, err
		}
		if r.GetSql() != st.GetSql() {
			if out == nil {
				out = proto.Clone(req).(*spannerpb.ExecuteBatchDmlRequest)
			}
			out.Statements[k].Sql = r.GetSql()
		}
	}
	if out != nil {
		req = out
	}
	// the placement table rules (placementdml2346.go)
	sqls := make([]string, 0, len(req.GetStatements()))
	for _, st := range req.GetStatements() {
		sqls = append(sqls, st.GetSql())
	}
	note, err := d.s.checkPlacementStatements(ctx, req.GetSession(), req.GetTransaction(), sqls)
	if err != nil {
		return nil, err
	}
	// measured for the statistics tables (sysstatsdata2388.go)
	resp, err := d.executeBatchDml(ctx, req, func(r *spannerpb.ExecuteBatchDmlRequest) (*spannerpb.ExecuteBatchDmlResponse, error) {
		return d.s.data.ExecuteBatchDml(ctx, r)
	})
	if err == nil && len(resp.GetResultSets()) > 0 {
		note(resp.GetResultSets()[0].GetMetadata().GetTransaction().GetId())
	}
	return resp, err
}

func (d cacheData) Read(ctx context.Context, req *spannerpb.ReadRequest) (*spannerpb.ResultSet, error) {
	if err := d.check(ctx, req.GetSession()); err != nil {
		return nil, err
	}
	if err := d.s.authorizeRead(ctx, req.GetSession(), req.GetTable(), req.GetColumns()); err != nil {
		return nil, err
	}
	// measured for the statistics tables (sysstatsdata2388.go)
	e, t, _, start := d.s.startRead(req)
	// the time it waits for another transaction's locks is its locking
	// delay (sysstatslocks2388.go)
	rctx, locks := withLockSink(ctx)
	rs, err := d.s.data.Read(rctx, req)
	if err == nil {
		e.rows, e.bytes = rowsBytes(rs.GetRows(), rs.GetMetadata())
		// a read-write transaction its inline begin began, for the placement
		// table rules (placementdml2346.go)
		d.s.noteReadBegin(req.GetTransaction(), rs.GetMetadata().GetTransaction())
	}
	e.lockWait = locks.total()
	d.s.doneRead(req, e, t, start, rs.GetMetadata().GetTransaction(), err, 0)
	return rs, err
}

func (d cacheData) BeginTransaction(ctx context.Context, req *spannerpb.BeginTransactionRequest) (*spannerpb.Transaction, error) {
	if err := d.check(ctx, req.GetSession()); err != nil {
		return nil, err
	}
	at := d.s.now()
	tx, err := d.s.data.BeginTransaction(ctx, req)
	if err == nil {
		// followed for the transaction statistics (sysstatsdata2388.go)
		d.s.beginTxn(req, tx, at)
		// its mode, for the placement table rules (placementdml2346.go)
		d.s.noteBegin(req.GetOptions(), tx)
	}
	return tx, err
}

func (d cacheData) Commit(ctx context.Context, req *spannerpb.CommitRequest) (*spannerpb.CommitResponse, error) {
	if err := d.check(ctx, req.GetSession()); err != nil {
		return nil, err
	}
	if err := d.s.authorizeMutations(ctx, req.GetSession(), req.GetMutations()); err != nil {
		return nil, err
	}
	return d.s.commit(ctx, req, func() (*spannerpb.CommitResponse, error) { return d.s.data.Commit(ctx, req) })
}

func (d cacheData) Rollback(ctx context.Context, req *spannerpb.RollbackRequest) (*emptypb.Empty, error) {
	if err := d.check(ctx, req.GetSession()); err != nil {
		return nil, err
	}
	out, err := d.s.data.Rollback(ctx, req)
	if err == nil {
		d.s.rollback(req)
	}
	return out, err
}

func (d cacheData) PartitionQuery(ctx context.Context, req *spannerpb.PartitionQueryRequest) (*spannerpb.PartitionResponse, error) {
	if err := d.check(ctx, req.GetSession()); err != nil {
		return nil, err
	}
	if err := d.s.authorizeSQL(ctx, req.GetSession(), req.GetSql(), req.GetParams(), req.GetParamTypes()); err != nil {
		return nil, err
	}
	// the optimizer hints (optimizer2369.go)
	r, _, err := d.s.prepareQuery(ctx, &spannerpb.ExecuteSqlRequest{Session: req.GetSession(), Sql: req.GetSql()})
	if err != nil {
		return nil, err
	}
	if r.GetSql() != req.GetSql() {
		req = proto.Clone(req).(*spannerpb.PartitionQueryRequest)
		req.Sql = r.GetSql()
	}
	return d.s.data.PartitionQuery(ctx, req)
}

func (d cacheData) PartitionRead(ctx context.Context, req *spannerpb.PartitionReadRequest) (*spannerpb.PartitionResponse, error) {
	if err := d.check(ctx, req.GetSession()); err != nil {
		return nil, err
	}
	if err := d.s.authorizeRead(ctx, req.GetSession(), req.GetTable(), req.GetColumns()); err != nil {
		return nil, err
	}
	return d.s.data.PartitionRead(ctx, req)
}

// relay sends every message of a server stream on to out.
func relay[T any](in interface{ Recv() (*T, error) }, out interface{ Send(*T) error }) error {
	for {
		m, err := in.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := out.Send(m); err != nil {
			return err
		}
	}
}

func (d cacheData) StreamingRead(req *spannerpb.ReadRequest, stream spannerpb.Spanner_StreamingReadServer) error {
	if err := d.check(stream.Context(), req.GetSession()); err != nil {
		return err
	}
	if err := d.s.authorizeRead(stream.Context(), req.GetSession(), req.GetTable(), req.GetColumns()); err != nil {
		return err
	}
	return d.streamingRead(stream.Context(), req, stream.Send)
}

// streamingRead answers StreamingRead once its caller is checked, measured
// for the statistics tables (sysstatsdata2388.go): the time the front
// waits on the client to take its rows is the read's client wait.
func (d cacheData) streamingRead(ctx context.Context, req *spannerpb.ReadRequest, send func(*spannerpb.PartialResultSet) error) error {
	e, t, _, start := d.s.startRead(req)
	var wait time.Duration
	var tx *spannerpb.Transaction
	count := &streamCount{}
	rctx, locks := withLockSink(ctx)
	err := func() error {
		in, err := d.s.data.StreamingRead(rctx, req)
		if err != nil {
			return err
		}
		for first := true; ; first = false {
			m, err := in.Recv()
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
			if first {
				tx = m.GetMetadata().GetTransaction()
				if req.GetTransaction().GetBegin().GetReadWrite() != nil {
					// a read-write transaction its inline begin began, for the
					// placement table rules (placementdml2346.go)
					d.s.noteReadBegin(req.GetTransaction(), tx)
				}
			}
			count.add(m)
			sent := time.Now()
			err = send(m)
			wait += time.Since(sent)
			if err != nil {
				return err
			}
		}
	}()
	e.rows, e.bytes = count.rows(), count.bytes
	e.lockWait = locks.total()
	d.s.doneRead(req, e, t, start, tx, err, wait)
	return err
}

func (d cacheData) BatchWrite(req *spannerpb.BatchWriteRequest, stream spannerpb.Spanner_BatchWriteServer) error {
	if err := d.check(stream.Context(), req.GetSession()); err != nil {
		return err
	}
	for _, g := range req.GetMutationGroups() {
		if err := d.s.authorizeMutations(stream.Context(), req.GetSession(), g.GetMutations()); err != nil {
			return err
		}
	}
	in, err := d.s.data.BatchWrite(stream.Context(), req)
	if err != nil {
		return err
	}
	return relay[spannerpb.BatchWriteResponse](in, stream)
}
