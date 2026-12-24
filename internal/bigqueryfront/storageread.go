package bigqueryfront

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/bigquery/storage/apiv1/storagepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apiauth"
	"github.com/cloudburrow/cloudburrow/internal/apienable"
)

// The Storage Read API (#1032, #1046, #1095, #1098).
//
// The front serves the Storage Read port (the Service's 9060; the
// emulator's is the pod's own). CreateReadSession is sent to the emulator,
// which reads the session's table and schema by project, dataset and
// table; ReadRows the front answers itself (storagerows.go), from a query
// of the table's whole name; SplitReadStream the front answers too
// (storagereadstate.go, #1460); every other call (the
// Storage Write API, which writes by the whole name: the emulator's
// AddTableData, read in its source) is passed through as raw frames.
//
// Why the front writes the rows. The emulator's ReadRows (server/
// storage_handler.go, v0.8.1, read in its source) fails in three ways,
// each measured against the pinned image with the official Storage Read
// client (cloud.google.com/go/bigquery/storage/apiv1):
//
//   - It reads a session's rows with "SELECT <columns> FROM `<tableId>`"
//     (buildQuery), the bare table ID, which its engine resolves to the
//     first table of that ID made in any dataset (qualify.go): with m1.t
//     (s STRING) made first and m2.t (a INT64) after, ReadRows of m2.t
//     failed "strconv.ParseInt: parsing \"one\": invalid syntax", reading
//     m1.t's rows (#1032).
//   - Arrow: it appends each element of a REPEATED value to the list's
//     builder as a list of its own (internal/types/types.go,
//     TableCell.AppendValueToARROWBuilder calls ListBuilder.Append for
//     every element), so the column has more rows than the batch, and
//     arrow's RecordBuilder.NewRecordBatch panics. A panic in a gRPC
//     handler ends the process: ReadRows of a table (i INT64, r ARRAY<INT64>)
//     with rows (1, [7,8]) and (2, [9]) killed the emulator ("panic:
//     arrow/array: field 1 has 3 rows. want=2", storage_handler.go:349),
//     the client got UNAVAILABLE "error reading from server: EOF",
//     Kubernetes restarted the container, and every dataset, table and job
//     of the instance was gone, as the emulator keeps them in memory
//     (#1095). A DATETIME column failed too, "invalid timestamp string
//     \"2024-01-02T03:04:05.123456\"" (it parses a DATETIME as a TIMESTAMP).
//   - Avro: it names the schema's record by the namespace
//     "<project>.<dataset>" (types/avro.go, TableToAVRO), and goavro, which
//     it writes the rows with, refuses a name with a hyphen, which every
//     CloudBurrow project ID has: ReadRows failed "Record ought to have
//     valid name: schema name ought to have second and remaining
//     characters contain only [A-Za-z0-9_]: w1095-local" (#1098).
//
// So the emulator's ReadRows is never called, and no request reaches the
// code that panics. The session's schema is the emulator's (Arrow framed as
// BigQuery's, arrowframes.go, with a DATETIME's type BigQuery's,
// storagerows.go; Avro with valid names, avrorows.go), and the rows are
// written in it. The front keeps the streams it sees made in its state
// directory, so a session made before it last started reads on
// (storagereadstate.go, #1460); a stream it never saw made, or whose
// session has expired, is NOT_FOUND (UNIMPLEMENTED with no state
// directory, as the front cannot tell its table or schema). CreateReadSession without a session, a
// table name or a data format of ARROW or AVRO is INVALID_ARGUMENT before
// the emulator sees it: its handler reads req.ReadSession.Table without
// looking for the session, which would panic too. So is a table the REST
// API does not find (NOT_FOUND): measured, CreateReadSession of a table in
// a project the emulator does not have panicked it too (getTableMetadata
// calls Dataset on the nil project, storage_handler.go:919), and the
// client's retries kept it restarting (#1102).

const (
	readService       = "/google.cloud.bigquery.storage.v1.BigQueryRead/"
	createReadSession = readService + "CreateReadSession"
	readRows          = readService + "ReadRows"
	// maxStreams bounds the streams the front remembers; the oldest half
	// is forgotten when it is reached.
	maxStreams = 100000
)

// storageRead is the Storage Read front.
type storageRead struct {
	upstream *grpc.ClientConn
	// rest is the emulator's REST API, which the rows are read through.
	rest http.Handler
	// records are the REST front's job records, so that the front's own
	// queries are left out of jobs.list (jobrecords.go), or nil.
	records *jobRecords
	// write serves the Storage Write API (storagewrite.go).
	write *storageWrite
	// policies are the REST front's row access policies (#1218), or nil.
	policies *rowPolicies
	// hubs are the REST front's Analytics Hub linked datasets
	// (hublinks.go, #1989), or nil.
	hubs *hubLinks

	mu      sync.Mutex
	streams map[string]*readStream
	order   []string
	// statePath is where the streams are kept (storagereadstate.go), ""
	// in memory alone; logf logs a failure to keep one.
	statePath string
	logf      func(string, ...any)
}

// readTable is the table a read stream reads.
type readTable struct{ project, dataset, table string }

// readStream is what the front knows of a read stream it saw made.
type readStream struct {
	// table is the client's table.
	table readTable
	// restriction is the session's read_options.row_restriction.
	restriction string
	// arrowSchema is the session's Arrow schema (its IPC message), or
	// avroSchema its Avro schema, as the client was given it.
	arrowSchema []byte
	avroSchema  string
	// expires is the session's expire_time, zero when it gave none.
	expires time.Time
	// split is whether SplitReadStream made the stream, of rows [from,
	// to) of a read of the table (storagereadstate.go).
	split    bool
	from, to int64
}

// ServeStorageRead serves the Storage Read front on l until ctx ends:
// sessions are made by the emulator's gRPC port at upstream (host:port),
// and rows read through its REST API, rest. The Storage Write API is
// UNIMPLEMENTED here; Run serves it too (storagewrite.go).
func ServeStorageRead(ctx context.Context, l net.Listener, upstream string, rest http.Handler) error {
	return serveStorageRead(ctx, l, upstream, rest, nil, nil, nil)
}

// writeOptions are the Storage Write front's: where it keeps its streams
// (storagewritestate.go), empty for memory alone, and its log.
type writeOptions struct {
	stateDir string
	logf     func(string, ...any)
	// policies are the REST front's row access policies (#1218).
	policies *rowPolicies
	// hubs are the REST front's Analytics Hub linked datasets (#1989).
	hubs *hubLinks
	// cdcStreams are the tables receiving change data capture, shared
	// with the REST front (#2003).
	cdcStreams *cdcStreams
}

// serveStorageRead is ServeStorageRead, with the REST front's job records
// (records), or nil, and the REST front itself (front), which the Storage
// Write API writes through; nil leaves the Write API UNIMPLEMENTED; and
// the Write API's options, or nil.
func serveStorageRead(ctx context.Context, l net.Listener, upstream string, rest http.Handler, records *jobRecords, front http.Handler, wo *writeOptions) error {
	s, err := newStorageRead(upstream, rest, records)
	if err != nil {
		return err
	}
	defer s.upstream.Close()
	if wo != nil {
		s.policies, s.hubs = wo.policies, wo.hubs
		if wo.stateDir != "" {
			s.keepStreams(readStreamsStateFile(wo.stateDir), wo.logf) // storagereadstate.go, #1460
		}
	}
	if front != nil {
		s.write = newStorageWrite(front)
		if records != nil {
			s.write.now = records.nowTime // the instance's clock, #1487
		}
		if wo != nil && wo.logf != nil {
			s.write.logf = wo.logf
		}
		if wo != nil {
			s.write.active = wo.cdcStreams
		}
		if wo != nil && wo.stateDir != "" {
			if wo.cdcStreams != nil {
				wo.cdcStreams.mu.Lock()
				wo.cdcStreams.dir = wo.stateDir // upsert_stream_apply_watermark, #2104
				wo.cdcStreams.mu.Unlock()
			}
			if err := s.write.keepStreams(wo.stateDir); err != nil {
				return err
			}
		}
	}
	srv := s.server()
	go func() {
		<-ctx.Done()
		srv.Stop()
	}()
	if err := srv.Serve(l); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return err
	}
	return nil
}

func newStorageRead(upstream string, rest http.Handler, records *jobRecords) (*storageRead, error) {
	conn, err := grpc.NewClient(upstream,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(math.MaxInt32), grpc.MaxCallSendMsgSize(math.MaxInt32)))
	if err != nil {
		return nil, fmt.Errorf("the emulator's Storage Read API at %s: %w", upstream, err)
	}
	return &storageRead{upstream: conn, rest: rest, records: records, streams: map[string]*readStream{}}, nil
}

func (s *storageRead) server() *grpc.Server {
	return grpc.NewServer(
		grpc.ForceServerCodec(frameCodec{}),
		grpc.UnknownServiceHandler(s.handle),
		// Disabled APIs (#1914), by the call's routing headers.
		// Every call needs a credential the instance issued (#3413),
		// before whether the API is enabled.
		grpc.ChainStreamInterceptor(apiauth.StreamInterceptor("bigquerystorage.googleapis.com", nil),
			apienable.StreamInterceptor(nil, "bigquerystorage.googleapis.com")),
		grpc.MaxRecvMsgSize(math.MaxInt32), grpc.MaxSendMsgSize(math.MaxInt32),
	)
}

// handle serves one call of any method (above).
func (s *storageRead) handle(_ any, ss grpc.ServerStream) error {
	method, ok := grpc.MethodFromServerStream(ss)
	if !ok {
		return status.Error(codes.Internal, "no method on the stream")
	}
	if strings.HasPrefix(method, writeService) {
		return s.write.handle(ss, method) // storagewrite.go: never the emulator's
	}
	if strings.HasPrefix(method, connectionService) {
		return s.connection(ss, method) // connectiongrpc.go, #1766
	}
	if strings.HasPrefix(method, reservationService) {
		return s.reservation(ss, method) // reservationgrpc.go, #2193
	}
	ctx, cancel := context.WithCancel(ss.Context())
	defer cancel()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		ctx = metadata.NewOutgoingContext(ctx, outgoing(md))
	}
	open := func() (grpc.ClientStream, error) {
		return s.upstream.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, method,
			grpc.ForceCodec(frameCodec{}))
	}
	if strings.HasPrefix(method, betaService) {
		// v1beta1 (storagev1beta1.go): its session is made by v1's.
		return s.beta(ss, method, func() (grpc.ClientStream, error) {
			return s.upstream.NewStream(ctx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, createReadSession,
				grpc.ForceCodec(frameCodec{}))
		})
	}
	switch method {
	case createReadSession:
		return s.createSession(ss, open)
	case splitReadStream:
		return s.splitStream(ctx, ss) // storagereadstate.go
	case readRows:
		var in rawFrame
		if err := ss.RecvMsg(&in); err != nil {
			return err
		}
		var req storagepb.ReadRowsRequest
		if err := proto.Unmarshal(in, &req); err != nil {
			return status.Errorf(codes.InvalidArgument, "decode ReadRowsRequest: %v", err)
		}
		st, err := s.streamOf(req.GetReadStream())
		if err != nil {
			return err
		}
		return s.serveRows(ss.Context(), ss, st, req.GetOffset()) // storagerows.go
	}
	cs, err := open()
	if err != nil {
		return err
	}
	errc := make(chan error, 1)
	go func() {
		for {
			var fr rawFrame
			if err := ss.RecvMsg(&fr); err != nil {
				if errors.Is(err, io.EOF) {
					errc <- cs.CloseSend()
				} else {
					errc <- err
				}
				return
			}
			if err := cs.SendMsg(&fr); err != nil {
				errc <- nil // the answer's status says why
				return
			}
		}
	}()
	respErr := make(chan error, 1)
	go func() { respErr <- relay(ss, cs, nil) }()
	for {
		select {
		case err := <-errc:
			if err != nil {
				cancel()
				<-respErr
				return err
			}
			errc = nil
		case err := <-respErr:
			return err
		}
	}
}

// createSession serves CreateReadSession: checked (above), sent to the
// emulator as it is, and its answer's schema made BigQuery's; its streams
// are remembered with the session's table and schema.
func (s *storageRead) createSession(ss grpc.ServerStream, open func() (grpc.ClientStream, error)) error {
	var in rawFrame
	if err := ss.RecvMsg(&in); err != nil {
		return err
	}
	var req storagepb.CreateReadSessionRequest
	if err := proto.Unmarshal(in, &req); err != nil {
		return status.Errorf(codes.InvalidArgument, "decode CreateReadSessionRequest: %v", err)
	}
	if req.GetReadSession() == nil {
		return status.Error(codes.InvalidArgument, "read_session is required")
	}
	t, ok := parseReadTable(req.GetReadSession().GetTable())
	if !ok {
		return status.Errorf(codes.InvalidArgument, "read_session.table %q is not projects/{project}/datasets/{dataset}/tables/{table}",
			req.GetReadSession().GetTable())
	}
	switch f := req.GetReadSession().GetDataFormat(); f {
	case storagepb.DataFormat_ARROW, storagepb.DataFormat_AVRO:
	default:
		return status.Errorf(codes.InvalidArgument, "read_session.data_format %s: give ARROW or AVRO", f)
	}
	if req.GetMaxStreamCount() > 1 || req.GetPreferredMinStreamCount() > 0 {
		// max_stream_count is an upper bound: "the server will choose ... a
		// number of streams up to the maximum" (storage.proto); the session
		// has one stream, which the emulator refuses to be asked more than
		// ("currently supported only one stream", measured: Google's
		// BigQuery connector for Spark asks for its parallelism, #2104).
		// preferred_min_stream_count is a preference, "not guaranteed".
		req.MaxStreamCount, req.PreferredMinStreamCount = 1, 0
		b, err := proto.Marshal(&req)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		in = b
	}
	asked := req.GetReadSession().GetTable()
	in, t, err := s.hubSession(&req, in, t) // hublinks.go, #1989
	if err != nil {
		return err
	}
	if err := s.tableExists(ss.Context(), t); err != nil {
		return err
	}
	if s.policies != nil { // rowpolicies.go, #1218
		r, err := http.NewRequestWithContext(ss.Context(), http.MethodGet, "http://bigquery/", nil)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		f := front{next: s.rest, base: "/bigquery/v2/projects/" + url.PathEscape(t.project), policies: s.policies}
		if why := f.protectedRead(r, t.project, t.dataset, t.table, "a Storage Read session"); why != "" {
			return status.Error(codes.Unimplemented, why)
		}
	}
	restriction := req.GetReadSession().GetReadOptions().GetRowRestriction()
	cs, err := open()
	if err != nil {
		return err
	}
	if err := sendAndClose(cs, in); err != nil {
		return err
	}
	return relay(ss, cs, func(fr rawFrame) rawFrame {
		var sess storagepb.ReadSession
		if proto.Unmarshal(fr, &sess) != nil {
			return fr
		}
		rs := &readStream{table: t, restriction: restriction}
		if sess.GetTable() != "" {
			sess.Table = asked // a linked table's session names it, not the shared one
		}
		if e := sess.GetExpireTime(); e != nil {
			rs.expires = e.AsTime()
		}
		if a := sess.GetArrowSchema(); a != nil {
			a.SerializedSchema = bigQueryArrowSchema(arrowSchemaMessage(a.SerializedSchema)) // arrowframes.go, storagerows.go
			rs.arrowSchema = a.SerializedSchema
		}
		if a := sess.GetAvroSchema(); a != nil {
			a.Schema = bigQueryAvroSchema(a.Schema) // avrorows.go
			rs.avroSchema = a.Schema
		}
		out, err := proto.Marshal(&sess)
		if err != nil {
			return fr
		}
		for _, st := range sess.GetStreams() {
			s.remember(st.GetName(), rs)
		}
		return out
	})
}

// tableExists reads t with tables.get of the REST API: NOT_FOUND, or the
// REST answer's error, when it is not there (above).
func (s *storageRead) tableExists(ctx context.Context, t readTable) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://bigquery/", nil)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	f := front{next: s.rest, base: "/bigquery/v2/projects/" + url.PathEscape(t.project)}
	code, got := f.get(r, "/datasets/"+url.PathEscape(t.dataset)+"/tables/"+url.PathEscape(t.table))
	if code == http.StatusOK || code == 0 {
		return nil
	}
	return restStatus(code, got, "read_session.table "+t.path())
}

// streamOf returns what the front knows of the stream name for ReadRows,
// refused when the front did not see it made.
func (s *storageRead) streamOf(name string) (*readStream, error) {
	s.mu.Lock()
	st, ok := s.streams[name]
	s.mu.Unlock()
	if !ok && s.statePath == "" {
		return nil, status.Errorf(codes.Unimplemented, "Not implemented here: ReadRows of the stream %q, which "+
			"CloudBurrow did not see made, so it cannot tell which table it reads or its schema (the front keeps no "+
			"state directory, so a session made before it last started is not kept). Nothing was read. Create the read session again.", name)
	}
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Not found: the read stream %q, which CloudBurrow did not see made "+
			"or whose session has expired. Create the read session again.", name) // wording UNVERIFIED; docs re-read 2026-10-17: https://raw.githubusercontent.com/googleapis/googleapis/master/google/cloud/bigquery/storage/v1/storage.proto
	}
	return st, nil
}

func (s *storageRead) remember(stream string, st *readStream) {
	if stream == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rememberLocked(stream, st)
	s.saveLocked(stream, st)
}

func (s *storageRead) rememberLocked(stream string, st *readStream) {
	if _, ok := s.streams[stream]; !ok {
		s.order = append(s.order, stream)
	}
	s.streams[stream] = st
	if len(s.order) >= maxStreams {
		drop := s.order[:len(s.order)/2]
		for _, n := range drop {
			delete(s.streams, n)
		}
		s.order = append([]string(nil), s.order[len(drop):]...)
	}
}

// parseReadTable reads projects/{project}/datasets/{dataset}/tables/{table}.
func parseReadTable(path string) (readTable, bool) {
	parts := strings.Split(path, "/")
	if len(parts) != 6 || parts[0] != "projects" || parts[2] != "datasets" || parts[4] != "tables" ||
		parts[1] == "" || parts[3] == "" || parts[5] == "" {
		return readTable{}, false
	}
	return readTable{project: parts[1], dataset: parts[3], table: parts[5]}, true
}

// sendAndClose sends the one request of a unary or server-streaming call.
func sendAndClose(cs grpc.ClientStream, in rawFrame) error {
	if err := cs.SendMsg(&in); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return cs.CloseSend()
}

// relay copies the emulator's answer to the client: its header, each
// message (as see returns it, when see is not nil) and its trailer, and
// returns its status, nil for OK.
func relay(ss grpc.ServerStream, cs grpc.ClientStream, see func(rawFrame) rawFrame) error {
	sentHeader := false
	for {
		var fr rawFrame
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
		if see != nil {
			fr = see(fr)
		}
		if err := ss.SendMsg(&fr); err != nil {
			return err
		}
	}
}

// outgoing is the incoming metadata without the pseudo and transport
// headers the client connection sets itself.
func outgoing(md metadata.MD) metadata.MD {
	out := metadata.MD{}
	for k, v := range md {
		if strings.HasPrefix(k, ":") || strings.HasPrefix(k, "grpc-") || k == "content-type" || k == "te" || k == "user-agent" {
			continue
		}
		out[k] = v
	}
	return out
}

// rawFrame is one message as it travels, never decoded on the way through.
type rawFrame []byte

// frameCodec passes frames through. Its name is "proto", so the content
// type on both sides is what the clients and the emulator expect.
type frameCodec struct{}

func (frameCodec) Marshal(v any) ([]byte, error) {
	if m, ok := v.(*rawFrame); ok {
		return *m, nil
	}
	if m, ok := v.(proto.Message); ok {
		return proto.Marshal(m)
	}
	return nil, fmt.Errorf("bigqueryfront: cannot encode %T", v)
}

func (frameCodec) Unmarshal(data []byte, v any) error {
	if m, ok := v.(*rawFrame); ok {
		*m = append((*m)[:0], data...)
		return nil
	}
	if m, ok := v.(proto.Message); ok {
		return proto.Unmarshal(data, m)
	}
	return fmt.Errorf("bigqueryfront: cannot decode into %T", v)
}

func (frameCodec) Name() string { return "proto" }

// storageReadTimeout bounds the query a ReadRows reads its rows with.
var storageReadTimeout = 10 * time.Minute
