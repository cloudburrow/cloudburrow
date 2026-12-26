// Package bigtablefront is the front the Bigtable pod runs beside Google's
// emulator (#1206), as `cloudburrow-storage bigtable-front`.
//
// The emulator (cbtemulator, bttest) embeds a nil server interface for the
// RPCs it does not implement, so any of them panics it: the pod restarts and
// every table, all in memory, is lost. The front serves what the emulator
// lacks itself: the instance admin API (instances.go), table IAM
// (tableiam.go), backups and snapshots (backups.go), authorized views and
// the data calls through them (authviews.go), logical and materialized views
// (sqlviews.go), schema bundles (schemabundles.go), memory layers and hot
// tablets (memlayers.go), SQL (query.go), change streams
// (changestreams.go) and the session data plane (sessions.go). It answers the Refused methods UNIMPLEMENTED, and
// forwards every other call to the emulator, each message passed through
// undecoded but the writes to a table with a change stream, which it
// decodes to log them.
//
// It serves gRPC and, on the same port, the admin REST API (rest.go) and the readiness path the emulator's
// container is probed through (internal/frontready), since the emulator
// listens on the pod's loopback alone (#1114).
package bigtablefront

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	btapb "cloud.google.com/go/bigtable/admin/apiv2/adminpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
	"github.com/cloudburrow/cloudburrow/internal/calllog"
	"github.com/cloudburrow/cloudburrow/internal/faultgate"
	"github.com/cloudburrow/cloudburrow/internal/frontready"
	"github.com/cloudburrow/cloudburrow/internal/frontstate"
	"github.com/cloudburrow/cloudburrow/internal/hostguard"
	"github.com/cloudburrow/cloudburrow/internal/iamcheck"
	"github.com/cloudburrow/cloudburrow/internal/iamgate"
	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
	"github.com/cloudburrow/cloudburrow/internal/pubsubfront"
	"github.com/cloudburrow/cloudburrow/internal/sysparams"
)

const (
	admin = "/google.bigtable.admin.v2.BigtableTableAdmin/"
	data  = "/google.bigtable.v2.Bigtable/"
)

// Refused are the methods the emulator has no implementation of and would
// panic on, measured one by one (#1206), that the front does not serve
// either (#1499), each with the message the front answers it UNIMPLEMENTED
// with, worded as the emulator's own refusals are ("the emulator does not
// currently support authorized views"). The change stream reads, the last
// of them, are served since #1523 (changestreams.go).
var Refused = map[string]string{}

// Front forwards Bigtable calls to the emulator, refusing the Refused ones.
type Front struct {
	upstream *grpc.ClientConn
	addr     string
	logf     func(format string, args ...any)
	// calls is the call log the CLI reads into its metrics, request log
	// and traces (internal/calllog, #1267).
	calls calllog.Ring
	// instances serves the instance admin API the emulator does not
	// (#1331), and served is its methods.
	instances *instances
	tableIAM  *tableIAM
	// gate checks each call's caller with `up --iam-enforcement=on`
	// (#1879, internal/iamgate); nil checks nothing.
	gate *iamgate.Gate
	// copies is the backups and snapshots, views the authorized views
	// (#1499).
	copies   *copies
	views    *authViews
	sqlViews *sqlViews
	bundles  *schemaBundles
	served   map[string]method
	// changes is the change logs (changestreams.go, #1523), streams the
	// server-streaming methods the front serves.
	changes *changeStreams
	streams map[string]func(grpc.ServerStream) error
	// persist is the state directory (state.go, #1514), when there is one.
	persist persister
	// seen is every instance a call has named (seen.go, #1550).
	seen seenInstances
	// keys is the tables' row key schemas (rowkeyschema.go, #1900).
	keys *rowKeySchemas
	// aggs serialises the writes to the aggregate families the front
	// computes (aggregates.go, #1893).
	aggs aggWrites
}

// New returns a front for the emulator at upstream (host:port). The
// connection is lazy: nothing is dialled until the first call.
func New(upstream string, logf func(format string, args ...any)) (*Front, error) {
	conn, err := grpc.NewClient(upstream,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32), grpc.MaxCallSendMsgSize(math.MaxInt32)))
	if err != nil {
		return nil, fmt.Errorf("the emulator at %s: %w", upstream, err)
	}
	if logf == nil {
		logf = log.Printf
	}
	f := &Front{upstream: conn, addr: upstream, logf: logf, changes: newChangeStreams(), keys: newRowKeySchemas()}
	f.streams = f.streamMethods()
	f.instances = newInstances(f.dropTables)
	f.served = f.instances.methods()
	for name, m := range f.instances.memoryLayerMethods() {
		f.served[name] = m
	}
	f.copies = newCopies(conn, f.instances)
	f.copies.keys = f.keys
	f.views = &authViews{upstream: conn, byName: map[string]*btapb.AuthorizedView{}}
	f.sqlViews = &sqlViews{instances: f.instances, byName: map[string]*sqlView{}}
	sql := &sqlFront{upstream: conn, views: f.sqlViews, keys: f.keys, now: time.Now}
	f.sqlViews.checkQuery = func(instance, query string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return sql.checkViewQuery(ctx, instance, query)
	}
	f.bundles = &schemaBundles{upstream: conn, byName: map[string]*btapb.SchemaBundle{}}
	sql.bundles = f.bundles
	f.bundles.usedBy = f.sqlViews.usingBundle
	f.tableIAM = &tableIAM{upstream: conn, policies: map[string]*iampolicy.Stored{}, views: f.views, copies: f.copies, bundles: f.bundles}
	for _, ms := range []map[string]method{f.tableIAM.methods(), f.copies.methods(), f.viewMethods(),
		f.sqlViews.methods(f.copies.op), f.bundles.methods(f.copies.op),
		sql.methods(), f.changeStreamMethods()} {
		for name, m := range ms {
			f.served[name] = m
		}
	}
	sessionUnary, sessionStreams := f.sessionMethods()
	for name, m := range sessionUnary {
		f.served[name] = m
	}
	for name, serve := range sessionStreams {
		f.streams[name] = serve
	}
	// A deleted table's change log goes with it.
	deleteTable := f.served[admin+"DeleteTable"]
	f.served[admin+"DeleteTable"] = func(ctx context.Context, in []byte) (proto.Message, error) {
		resp, err := deleteTable(ctx, in)
		if err == nil {
			var req btapb.DeleteTableRequest
			if proto.Unmarshal(in, &req) == nil {
				f.changes.drop(req.GetName())
				f.keys.drop(req.GetName())
			}
		}
		return resp, err
	}
	// Custom organization policy constraints (custom.go, #1895).
	f.wrapCustom()
	return f, nil
}

// viewMethods are the authorized view admin methods, whose operations are
// kept with the instance admin's.
func (f *Front) viewMethods() map[string]method {
	op := f.copies.op
	return map[string]method{
		admin + "CreateAuthorizedView": unary(func() *btapb.CreateAuthorizedViewRequest { return &btapb.CreateAuthorizedViewRequest{} },
			func(ctx context.Context, req *btapb.CreateAuthorizedViewRequest) (proto.Message, error) {
				return f.views.create(ctx, req, op)
			}),
		admin + "GetAuthorizedView":   unary(func() *btapb.GetAuthorizedViewRequest { return &btapb.GetAuthorizedViewRequest{} }, f.views.get),
		admin + "ListAuthorizedViews": unary(func() *btapb.ListAuthorizedViewsRequest { return &btapb.ListAuthorizedViewsRequest{} }, f.views.list),
		admin + "UpdateAuthorizedView": unary(func() *btapb.UpdateAuthorizedViewRequest { return &btapb.UpdateAuthorizedViewRequest{} },
			func(ctx context.Context, req *btapb.UpdateAuthorizedViewRequest) (proto.Message, error) {
				return f.views.update(ctx, req, op)
			}),
		admin + "DeleteAuthorizedView": unary(func() *btapb.DeleteAuthorizedViewRequest { return &btapb.DeleteAuthorizedViewRequest{} }, f.views.delete),
	}
}

// Close releases the connection to the emulator.
func (f *Front) Close() error { return f.upstream.Close() }

// Server returns the gRPC server of the front: every method is forwarded,
// with no size limit of its own, but the Refused ones.
func (f *Front) Server() *grpc.Server {
	return grpc.NewServer(
		grpc.ForceServerCodec(rawCodec{}),
		grpc.UnknownServiceHandler(f.handle),
		grpc.ChainStreamInterceptor(calllog.StreamInterceptor(&f.calls, firstName, streaming),
			// Every call needs a credential the instance issued (#3413):
			// the host's tunnel to this port is raw, so the check is here.
			apiauth.StreamInterceptor("", nil),
			// Disabled APIs (#1914), by the call's routing headers.
			apienable.StreamInterceptorFor(nil, func(m string) string {
				if strings.HasPrefix(m, "/google.bigtable.v2.") {
					return "bigtable.googleapis.com"
				}
				return "bigtableadmin.googleapis.com"
			}),
			// Fault rules (#2113), the host's.
			faultgate.StreamInterceptor("bigtable"),
			// IAM enforcement (#1879), on the call's first request.
			f.gate.StreamInterceptor(func() any { return new(frame) },
				func(v any) []byte { return *v.(*frame) },
				func(b []byte, v any) error { return rawCodec{}.Unmarshal(b, v) })),
		grpc.MaxRecvMsgSize(math.MaxInt32), grpc.MaxSendMsgSize(math.MaxInt32),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	)
}

// Serve serves the front on l until ctx ends: gRPC through grpc-go's own
// transport, and any other connection (the kubelet's readiness probe) by
// net/http, which answers frontready.Path alone.
func (f *Front) Serve(ctx context.Context, l net.Listener) error {
	grpcSrv := f.Server()
	// The REST admin API and the reset are HTTP/1.1, which a browser can
	// send, and the host's tunnel to this port is raw (gRPC only, #725),
	// so the Host and Origin checks are here (#1587). Pods name the
	// Service; a kubelet probe the pod's address.
	srv := &http.Server{
		Handler:           hostguard.WrapService(frontready.Wrap(apiauth.Wrap(apienable.Gate(nil, "bigtableadmin.googleapis.com", sysparams.Wrap(f.gate.Wrap(f.httpHandler()), sysparams.Options{}), apienable.Options{ServiceOf: bigtableAPI}), apiauth.Options{}), f.addr), "bigtable"), // #3413
		ReadHeaderTimeout: 10 * time.Second,
	}
	grpcL, httpL := pubsubfront.Split(l)
	errc := make(chan error, 2)
	go func() { errc <- grpcSrv.Serve(grpcL) }()
	go func() { errc <- srv.Serve(httpL) }()
	gcCtx, gcStop := context.WithCancel(ctx)
	defer gcStop()
	go f.watchGarbage(gcCtx)
	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	// Not a graceful stop: an open ReadRows stream could hold it forever.
	_ = srv.Close()
	grpcSrv.Stop()
	_ = l.Close()
	if err == nil || errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

// handle refuses a Refused method and forwards any other.
func (f *Front) handle(_ any, ss grpc.ServerStream) error {
	method, ok := grpc.MethodFromServerStream(ss)
	if !ok {
		return status.Error(codes.Internal, "no method on the stream")
	}
	if md, ok := metadata.FromIncomingContext(ss.Context()); ok {
		f.sawIf(f.seen.seeMetadata(md))
	}
	if m, ok := f.served[method]; ok {
		// The state is written as the call returns (state.go).
		defer f.flush()
		return serveUnary(ss, m)
	}
	if serve, ok := f.streams[method]; ok {
		return serve(ss)
	}
	if strings.HasPrefix(method, instanceAdmin) || strings.HasPrefix(method, operations) {
		f.logf("bigtable front: refused %s, which neither the emulator nor the front implements", method)
		return status.Errorf(codes.Unimplemented, "the emulator does not currently support %s", strings.TrimPrefix(method[strings.LastIndexByte(method, '/'):], "/"))
	}
	if msg, refused := Refused[method]; refused {
		f.logf("bigtable front: refused %s, which the emulator does not implement", method)
		return status.Error(codes.Unimplemented, msg)
	}
	var first *frame
	if viewMethods[method] {
		// A data call naming an authorized view is served on its
		// table, limited to the view (authviews.go).
		var in frame
		if err := ss.RecvMsg(&in); err != nil {
			return err
		}
		f.sawIf(f.seen.seeFrame(in))
		out, err := f.views.rewrite(method, in)
		if err != nil {
			return err
		}
		first = &out
	}
	var change *pendingChange
	if first != nil {
		out, p, err := f.prepareChange(ss.Context(), method, *first)
		if err != nil {
			return err
		}
		if p != nil {
			defer p.release()
			first, change = &out, p
		}
		// After the change log has decoded the write as the client sent
		// it: the Min, Max and HLL++ families' merges (aggregates.go).
		out, release, err := f.prepareAggregates(ss.Context(), method, *first)
		if err != nil {
			return err
		}
		if release != nil {
			defer release()
			first = &out
		}
	}
	ctx, cancel := context.WithCancel(ss.Context())
	defer cancel()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		ctx = metadata.NewOutgoingContext(ctx, forwardable(md))
	}
	cs, err := f.upstream.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method,
		grpc.ForceCodec(rawCodec{}))
	if err != nil {
		return err
	}
	reqErr := make(chan error, 1)
	go func() {
		if first != nil {
			if err := cs.SendMsg(first); err != nil && !errors.Is(err, io.EOF) {
				reqErr <- err
				return
			}
		}
		reqErr <- pumpRequests(ss, cs, func(b []byte) bool { return f.sawIf(f.seen.seeFrame(b)) })
	}()
	respErr := make(chan error, 1)
	var observe func(frame)
	if change != nil {
		observe = change.observe
	}
	go func() { respErr <- pumpResponses(ss, cs, observe) }()
	for {
		select {
		case err := <-reqErr:
			if err != nil {
				cancel()
				<-respErr
				return err
			}
			reqErr = nil
		case err := <-respErr:
			if err == nil && change != nil {
				// The record is written as the call returns, as
				// the front's other state is (state.go).
				change.commit()
				f.flush()
			}
			return err
		}
	}
}

// forwardable is the incoming metadata without the pseudo and transport
// headers the client connection sets for itself.
func forwardable(md metadata.MD) metadata.MD {
	out := metadata.MD{}
	for k, v := range md {
		switch {
		case len(k) > 0 && k[0] == ':', k == "content-type", k == "te", k == "user-agent",
			len(k) > 5 && k[:5] == "grpc-":
			continue
		}
		out[k] = v
	}
	return out
}

// pumpRequests copies the client's requests to the emulator, the first
// one shown to first.
func pumpRequests(ss grpc.ServerStream, cs grpc.ClientStream, first func([]byte) bool) error {
	for {
		var fr frame
		if err := ss.RecvMsg(&fr); err != nil {
			if errors.Is(err, io.EOF) {
				return cs.CloseSend()
			}
			return err
		}
		if first != nil {
			first(fr)
			first = nil
		}
		if err := cs.SendMsg(&fr); err != nil {
			if errors.Is(err, io.EOF) {
				// The emulator ended the call; its status is
				// pumpResponses'.
				return nil
			}
			return err
		}
	}
}

// pumpResponses copies the emulator's answer to the client: headers, every
// message and the trailer, and returns its status (nil for OK). observe,
// when not nil, sees each message.
func pumpResponses(ss grpc.ServerStream, cs grpc.ClientStream, observe func(frame)) error {
	sentHeader := false
	for {
		var fr frame
		err := cs.RecvMsg(&fr)
		if !sentHeader {
			if h, herr := cs.Header(); herr == nil && len(h) > 0 {
				_ = ss.SendHeader(h)
			}
			sentHeader = true
		}
		if err != nil {
			ss.SetTrailer(cs.Trailer())
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if observe != nil {
			observe(fr)
		}
		if err := ss.SendMsg(&fr); err != nil {
			return err
		}
	}
}

// frame is one message as it travels: its encoded bytes, never decoded.
type frame []byte

// rawCodec passes frames through unchanged. Its name is "proto", so the
// content type on both sides is what the clients and the emulator expect.
type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error) {
	switch m := v.(type) {
	case *frame:
		return *m, nil
	case proto.Message:
		return proto.Marshal(m)
	}
	return nil, fmt.Errorf("bigtablefront: cannot encode %T", v)
}

func (rawCodec) Unmarshal(data []byte, v any) error {
	switch m := v.(type) {
	case *frame:
		*m = append((*m)[:0], data...)
		return nil
	case proto.Message:
		return proto.Unmarshal(data, m)
	}
	return fmt.Errorf("bigtablefront: cannot decode into %T", v)
}

func (rawCodec) Name() string { return "proto" }

// Calls returns the calls numbered after seq, oldest first.
func (f *Front) Calls(after uint64) []calllog.Call { return f.calls.After(after) }

// httpHandler answers calllog.Path and the admin REST API (rest.go, #1440),
// and nothing else, on the connections that are not gRPC.
func (f *Front) httpHandler() http.Handler {
	api := f.restHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == calllog.Path && r.Method == http.MethodGet {
			f.calls.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, restPrefix) {
			defer f.flush()
			api.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == frontstate.ResetPath {
			f.serveReset(w, r)
			return
		}
		if r.URL.Path == iampolicy.RewriteMemberPath {
			iampolicy.ServeRewriteMember(w, r, f.RewriteIAMMember)
			return
		}
		http.NotFound(w, r)
	})
}

// dropTables deletes every table of the instance in the emulator.
func (f *Front) dropTables(ctx context.Context, instance string) error {
	f.tableIAM.drop(instance)
	f.views.drop(instance)
	f.copies.drop(instance)
	f.copies.dropDeleted(instance)
	f.sqlViews.drop(instance)
	f.bundles.drop(instance)
	f.changes.drop(instance)
	f.keys.drop(instance)
	c := btapb.NewBigtableTableAdminClient(f.upstream)
	var token string
	for {
		resp, err := c.ListTables(ctx, &btapb.ListTablesRequest{Parent: instance, View: btapb.Table_NAME_ONLY, PageToken: token})
		if err != nil {
			return err
		}
		for _, t := range resp.GetTables() {
			if _, err := c.DeleteTable(ctx, &btapb.DeleteTableRequest{Name: t.GetName()}); err != nil && status.Code(err) != codes.NotFound {
				return err
			}
		}
		if token = resp.GetNextPageToken(); token == "" {
			return nil
		}
	}
}

// firstName reads the table, instance or parent a request names.
func firstName(m any) string {
	if fr, ok := m.(*frame); ok {
		return calllog.FirstName(*fr)
	}
	return ""
}

// streaming reports Bigtable's streaming methods: the server-streaming
// ones and the sessions (sessions.go).
func streaming(method string) bool {
	switch method {
	case data + "ReadRows", data + "MutateRows", data + "SampleRowKeys", data + "ReadChangeStream",
		data + "GenerateInitialChangeStreamPartitions", data + "ExecuteQuery",
		openTable, openAuthorizedView, openMaterializedView:
		return true
	}
	return false
}

// bigtableAPI is the API a call is to (#1914): the data API's gRPC
// service is bigtable.googleapis.com, everything else the admin API.
func bigtableAPI(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/google.bigtable.v2.") {
		return "bigtable.googleapis.com"
	}
	return ""
}

// UseIAMCheck makes the front check each call's caller with the host's
// evaluator (#1879): the permission Bigtable's references name, on the
// resource the request names (iamgate.Bigtable), with the table's, view's
// or backup's own policy and its instance's.
func (f *Front) UseIAMCheck(c *iamcheck.Client) {
	if !c.Enabled() {
		f.gate = nil
		return
	}
	f.gate = &iamgate.Gate{Client: c, Services: []*iamgate.Service{iamgate.Bigtable}, Own: f.ownPolicies}
}

// ownPolicies are resource's own policy and its instance's.
func (f *Front) ownPolicies(resource string) []iamcheck.Policy {
	const svc = "//bigtableadmin.googleapis.com/"
	var out []iamcheck.Policy
	inst := iamgate.Prefix(resource, 2)
	if resource != inst && f.tableIAM != nil {
		f.tableIAM.mu.Lock()
		p := f.tableIAM.policies[resource]
		if p == nil {
			// An authorized view's or a backup's table: its policy too.
			if t := iamgate.Prefix(resource, 3); t != resource && strings.Contains(t, "/tables/") {
				out = append(out, iamcheck.Policy{Resource: svc + resource})
				resource, p = t, f.tableIAM.policies[t]
			}
		}
		f.tableIAM.mu.Unlock()
		out = append(out, iamcheck.Policy{Resource: svc + resource, Policy: p})
	}
	if inst != "" && f.instances != nil {
		f.instances.mu.Lock()
		var p *iampolicy.Stored
		if in, ok := f.instances.byNm[inst]; ok {
			p = in.policy
		}
		f.instances.mu.Unlock()
		out = append(out, iamcheck.Policy{Resource: svc + inst, Policy: p})
	}
	return out
}
