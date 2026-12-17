package logging

// ConfigServiceV2.CopyLogEntries (#1394), `gcloud logging copy`, to
// docs.cloud.google.com/logging/docs/routing/copy-logs: the entries of a log
// bucket that filter matches, stored when the call is made, are copied to a
// storage.googleapis.com/BUCKET destination on the instance's Cloud Storage,
// through a long-running operation.
//
//   - The source is {parent}/locations/L/buckets/B, the parent a project, a
//     folder, an organization or a billing account (#1411: `gcloud logging
//     copy --folder|--organization|--billing-account`). It copies what the
//     bucket holds (Store.bucketEntries): a parent's global _Default its own
//     entries and what other parents' sinks routed there, and any other
//     bucket, an aggregated sink's included, what sinks routed to it. The
//     bucket must exist and be active; a missing one is NOT_FOUND.
//   - The objects are named as a Cloud Storage sink names them
//     (docs.cloud.google.com/logging/docs/export/storage): LOG_ID/YYYY/MM/DD/
//     then the hour's window in UTC, HH:00:00_HH:59:59, and a shard suffix,
//     _S0.json for entries received in the hour of their timestamp, and
//     _A0:UNIX.json, UNIX the copy's start in seconds, for those received in
//     another. Each holds its entries as LogEntry JSON, one per line, in
//     timestamp order (Google: "neither uniform nor otherwise guaranteed").
//   - The Operation is {parent}/locations/L/operations/ID, under the
//     source's parent (folders/F/locations/L/operations/ID). Its metadata is
//     a CopyLogEntriesMetadata: the request, start and end time, state
//     (SCHEDULED, RUNNING, then SUCCEEDED, FAILED or CANCELLED), progress
//     0-100, cancellation_requested and writer_identity, the parent's
//     Logging service agent (links.go). Its response is a
//     CopyLogEntriesResponse with log_entries_copied_count.
//   - Google's copy takes at least an hour; this one starts copyDelay after
//     the call, SCHEDULED until then, so `gcloud logging operations cancel`
//     has a window, then writes one object at a time.
//   - google.longrunning.Operations is served for these operations:
//     GetOperation, ListOperations (a filter of request_type=CopyLogEntries,
//     as gcloud sends, or none) and CancelOperation. A cancel sets
//     cancellation_requested; a copy not yet finished stops before its next
//     object and ends CANCELLED with the Operation's error CANCELLED, keeping
//     what was written, as Google's docs say. Operations are kept in memory,
//     and not across a restart.
//   - A failed write ends the operation FAILED with PERMISSION_DENIED
//     "Failed to write export data", the error Google's troubleshooting
//     names (code 7), with the reason; a missing destination bucket is one.
//   - Without Cloud Storage on the instance the call is FAILED_PRECONDITION.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/logging/apiv2/loggingpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	spb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/paging"
)

// copyDelay is how long a copy stays SCHEDULED before it starts.
const copyDelay = 2 * time.Second

// ObjectWriter writes one object to the instance's Cloud Storage.
type ObjectWriter interface {
	WriteObject(ctx context.Context, bucket, name, contentType string, data []byte) error
}

// ObjectStreamWriter is an ObjectWriter that also writes an object of size
// bytes from a reader, so a copy's object is never whole in memory
// (#2895). CopyLogEntries uses it when its ObjectWriter has it.
type ObjectStreamWriter interface {
	ObjectWriter
	WriteObjectFrom(ctx context.Context, bucket, name, contentType string, body io.Reader, size int64) error
}

// copyOp is one CopyLogEntries operation.
type copyOp struct {
	name string
	md   *loggingpb.CopyLogEntriesMetadata
	done bool
	err  *spb.Status
	resp *loggingpb.CopyLogEntriesResponse
	stop chan struct{} // closed by a cancel
}

// copies holds the Admin's operations and what a copy needs.
type copies struct {
	mu      sync.Mutex
	ops     map[string]*copyOp
	order   []string
	storage ObjectWriter
	// entries snapshots a bucket's entries, to stream them
	// (Server.streamBucket).
	entries func(bucketRef) (entryStream, func(), error)
	delay   time.Duration
	// pace is waited between objects, for tests that cancel mid-copy.
	pace time.Duration
	// spoolDir is where a copy spools its objects (the store's spill
	// directory), "" for the system's temporary directory.
	spoolDir func() string
}

// UseStorage sets where CopyLogEntries writes: the instance's Cloud Storage.
func (a *Admin) UseStorage(w ObjectWriter) {
	a.copies.mu.Lock()
	a.copies.storage = w
	a.copies.mu.Unlock()
}

func (a *Admin) useEntries(fn func(bucketRef) (entryStream, func(), error)) {
	a.copies.mu.Lock()
	a.copies.entries = fn
	a.copies.mu.Unlock()
}

// operation is op as a google.longrunning.Operation. The caller holds
// copies.mu.
func (op *copyOp) operation() (*longrunningpb.Operation, error) {
	md, err := anypb.New(proto.Clone(op.md))
	if err != nil {
		return nil, apierror.Wrap(apierror.Internal(err, "operation metadata"))
	}
	out := &longrunningpb.Operation{Name: op.name, Metadata: md, Done: op.done}
	switch {
	case op.err != nil:
		out.Result = &longrunningpb.Operation_Error{Error: op.err}
	case op.done:
		resp, err := anypb.New(op.resp)
		if err != nil {
			return nil, apierror.Wrap(apierror.Internal(err, "operation response"))
		}
		out.Result = &longrunningpb.Operation_Response{Response: resp}
	}
	return out, nil
}

// A copy's objects are spooled (#2895): as CopyLogEntries reads the
// bucket, one entry at a time (Server.streamBucket), each entry the filter
// matches is written to an unlinked temporary file as its JSON line, and
// only where that line is stays in memory. runCopy then writes each
// object from the file, its lines in timestamp order. So a copy of a
// bucket of any size holds neither the bucket's entries nor, with an
// ObjectStreamWriter, a whole object in memory, and it copies the entries
// stored when it started, whatever is deleted or aged out after.

// copySpool is a copy's spool file and its objects.
type copySpool struct {
	f     *os.File
	files []copyFile
}

// copyFile is one object a copy writes: its entries' lines in the spool,
// in order.
type copyFile struct {
	name  string
	lines []copyLine
	size  int64
}

// copyLine is one entry's JSON line in the spool, newline included.
type copyLine struct {
	at  cursor
	off int64
	n   int
}

// objectName is the object a Cloud Storage sink writes e to, for a copy
// started at start, and false for an entry outside any log.
func objectName(e *loggingpb.LogEntry, start time.Time) (string, bool) {
	// Any parent's log: {parent}/logs/LOG_ID.
	_, logID, ok := strings.Cut(e.GetLogName(), "/logs/")
	if !ok || logID == "" {
		return "", false
	}
	if u, err := url.PathUnescape(logID); err == nil {
		logID = u
	}
	ts := e.GetTimestamp().AsTime().UTC()
	hour := ts.Truncate(time.Hour)
	shard := "S0"
	if rt := e.GetReceiveTimestamp(); rt != nil && !rt.AsTime().UTC().Truncate(time.Hour).Equal(hour) {
		shard = fmt.Sprintf("A0:%d", start.Unix())
	}
	return fmt.Sprintf("%s/%s/%s_%s_%s.json", logID, hour.Format("2006/01/02"),
		hour.Format("15:04:05"), hour.Add(time.Hour-time.Second).Format("15:04:05"), shard), true
}

// sinkFile is one object a Cloud Storage sink writes (deliver.go).
type sinkFile struct {
	name    string
	entries []*loggingpb.LogEntry
}

// sinkFiles lays an hour's batch of a Cloud Storage sink out as objects,
// each its entries in timestamp order.
func sinkFiles(entries []*loggingpb.LogEntry, start time.Time) ([]sinkFile, error) {
	byName := map[string]*sinkFile{}
	for _, e := range entries {
		name, ok := objectName(e, start)
		if !ok {
			continue
		}
		f := byName[name]
		if f == nil {
			f = &sinkFile{name: name}
			byName[name] = f
		}
		f.entries = append(f.entries, e)
	}
	out := make([]sinkFile, 0, len(byName))
	for _, f := range byName {
		sort.SliceStable(f.entries, func(i, j int) bool { return cursorOf(f.entries[i]).compare(cursorOf(f.entries[j])) < 0 })
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func (f sinkFile) body() ([]byte, error) {
	var b bytes.Buffer
	for _, e := range f.entries {
		j, err := protojson.Marshal(e)
		if err != nil {
			return nil, err
		}
		b.Write(j)
		b.WriteByte('\n')
	}
	return b.Bytes(), nil
}

// spoolCopy reads each entry of a bucket's stream that match matches into
// a new spool in dir, laid out as a Cloud Storage sink names its objects.
// A nil stream copies nothing. On an error the spool is closed.
func spoolCopy(each entryStream, match pred, start time.Time, dir string) (*copySpool, error) {
	sp := &copySpool{}
	if each == nil {
		return sp, nil
	}
	byName := map[string]*copyFile{}
	logs := map[string]string{} // log names, interned
	var end int64
	err := each(func(e *loggingpb.LogEntry) error {
		if !match(e) {
			return nil
		}
		name, ok := objectName(e, start)
		if !ok {
			return nil
		}
		j, err := protojson.Marshal(e)
		if err != nil {
			return err
		}
		if sp.f == nil {
			f, err := os.CreateTemp(dir, "cloudburrow-logging-copy-*")
			if err != nil {
				return err
			}
			// Unlinked at once: the space goes with the open file.
			if err := os.Remove(f.Name()); err != nil {
				_ = f.Close()
				return err
			}
			sp.f = f
		}
		j = append(j, '\n')
		if _, err := sp.f.WriteAt(j, end); err != nil {
			return err
		}
		f := byName[name]
		if f == nil {
			f = &copyFile{name: name}
			byName[name] = f
		}
		at := cursorOf(e)
		if l, ok := logs[at.Log]; ok {
			at.Log = l
		} else {
			logs[at.Log] = at.Log
		}
		f.lines = append(f.lines, copyLine{at: at, off: end, n: len(j)})
		f.size += int64(len(j))
		end += int64(len(j))
		return nil
	})
	if err != nil {
		sp.close()
		return nil, err
	}
	sp.files = make([]copyFile, 0, len(byName))
	for _, f := range byName {
		sort.SliceStable(f.lines, func(i, j int) bool { return f.lines[i].at.compare(f.lines[j].at) < 0 })
		sp.files = append(sp.files, *f)
	}
	sort.Slice(sp.files, func(i, j int) bool { return sp.files[i].name < sp.files[j].name })
	return sp, nil
}

func (sp *copySpool) close() {
	if sp.f != nil {
		_ = sp.f.Close()
	}
}

// body reads f's lines from the spool, in order.
func (sp *copySpool) body(f copyFile) io.Reader {
	rs := make([]io.Reader, len(f.lines))
	for i, l := range f.lines {
		rs[i] = io.NewSectionReader(sp.f, l.off, int64(l.n))
	}
	return io.MultiReader(rs...)
}

// write writes f to the bucket: streamed from the spool to an
// ObjectStreamWriter, else read whole first.
func (sp *copySpool) write(ctx context.Context, w ObjectWriter, bucket string, f copyFile) error {
	if sw, ok := w.(ObjectStreamWriter); ok {
		return sw.WriteObjectFrom(ctx, bucket, f.name, "application/json", sp.body(f), f.size)
	}
	data := make([]byte, 0, f.size)
	b := bytes.NewBuffer(data)
	if _, err := b.ReadFrom(sp.body(f)); err != nil {
		return err
	}
	return w.WriteObject(ctx, bucket, f.name, "application/json", b.Bytes())
}

// CopyLogEntries starts a copy and answers its operation, not yet done.
func (s configServer) CopyLogEntries(_ context.Context, req *loggingpb.CopyLogEntriesRequest) (*longrunningpb.Operation, error) {
	a := s.a
	ref, err := parseBucket("name", req.GetName())
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	dest := req.GetDestination()
	bucket, ok := strings.CutPrefix(dest, "storage.googleapis.com/")
	if !ok || bucket == "" || strings.Contains(bucket, "/") {
		return nil, apierror.Wrap(apierror.InvalidArgument("destination %q is not storage.googleapis.com/[BUCKET]: "+
			"a copy's destination is a Cloud Storage bucket", dest))
	}
	match, err := compile(req.GetFilter())
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	a.mu.Lock()
	err = a.activeBucket(ref)
	a.mu.Unlock()
	if err != nil {
		return nil, apierror.Wrap(err)
	}
	c := &a.copies
	c.mu.Lock()
	storage, entriesOf, spoolDir, delay, pace := c.storage, c.entries, c.spoolDir, c.delay, c.pace
	c.mu.Unlock()
	if storage == nil {
		return nil, apierror.Wrap(apierror.FailedPrecondition("CopyLogEntries writes to this instance's Cloud Storage, which is not served: start it with storage"))
	}
	// Only entries stored when the copy starts are copied: they are
	// spooled now, one at a time.
	var each entryStream
	if entriesOf != nil {
		var release func()
		if each, release, err = entriesOf(ref); err != nil {
			return nil, apierror.Wrap(err)
		}
		defer release()
	}
	dir := ""
	if spoolDir != nil {
		dir = spoolDir()
	}
	now := a.now()
	sp, err := spoolCopy(each, match, now, dir)
	if err != nil {
		return nil, apierror.Wrap(apierror.Internal(err, "laying out the copy"))
	}
	a.mu.Lock()
	a.ops++
	n := a.ops
	a.mu.Unlock()
	op := &copyOp{
		name: fmt.Sprintf("%s/locations/%s/operations/copy-%d-%d", ref.parent, ref.location, now.UnixNano(), n),
		md: &loggingpb.CopyLogEntriesMetadata{StartTime: timestamppb.New(now), State: loggingpb.OperationState_OPERATION_STATE_SCHEDULED,
			Request:        proto.Clone(req).(*loggingpb.CopyLogEntriesRequest),
			WriterIdentity: "serviceAccount:" + serviceAccount(ref.parent)},
		stop: make(chan struct{}),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ops == nil {
		c.ops = map[string]*copyOp{}
	}
	c.ops[op.name] = op
	c.order = append(c.order, op.name)
	if delay == 0 {
		delay = copyDelay
	}
	go a.runCopy(op, bucket, sp, delay, pace)
	return op.operation()
}

// runCopy writes files, one at a time, until done, cancelled or failed.
func (a *Admin) runCopy(op *copyOp, bucket string, sp *copySpool, delay, pace time.Duration) {
	defer sp.close()
	files := sp.files
	c := &a.copies
	finish := func(st loggingpb.OperationState, copied int64, fail *spb.Status) {
		c.mu.Lock()
		defer c.mu.Unlock()
		op.md.State, op.md.EndTime, op.done = st, timestamppb.New(a.now()), true
		op.err = fail
		if fail == nil {
			op.md.Progress = 100
		}
		op.resp = &loggingpb.CopyLogEntriesResponse{LogEntriesCopiedCount: copied}
	}
	cancelled := func(copied int64) {
		finish(loggingpb.OperationState_OPERATION_STATE_CANCELLED, copied,
			&spb.Status{Code: int32(codes.Canceled), Message: "Operation was cancelled."})
	}
	select {
	case <-op.stop:
		cancelled(0)
		return
	case <-time.After(delay):
	}
	c.mu.Lock()
	op.md.State = loggingpb.OperationState_OPERATION_STATE_RUNNING
	storage := c.storage
	c.mu.Unlock()
	total := 0
	for _, f := range files {
		total += len(f.lines)
	}
	var copied int64
	for i, f := range files {
		if i > 0 && pace > 0 {
			select {
			case <-op.stop:
			case <-time.After(pace):
			}
		}
		select {
		case <-op.stop:
			cancelled(copied)
			return
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := sp.write(ctx, storage, bucket, f)
		cancel()
		if err != nil {
			finish(loggingpb.OperationState_OPERATION_STATE_FAILED, copied,
				&spb.Status{Code: int32(codes.PermissionDenied), Message: "Failed to write export data: " + err.Error()})
			return
		}
		copied += int64(len(f.lines))
		c.mu.Lock()
		op.md.Progress = int32(copied * 100 / int64(max(total, 1)))
		c.mu.Unlock()
	}
	finish(loggingpb.OperationState_OPERATION_STATE_SUCCEEDED, copied, nil)
}

// operationsServer is google.longrunning.Operations for copy operations.
type operationsServer struct {
	longrunningpb.UnimplementedOperationsServer
	a *Admin
}

func (s operationsServer) find(name string) (*copyOp, error) {
	op := s.a.copies.ops[name]
	if op == nil {
		return nil, apierror.Wrap(apierror.NotFound("operation %q not found", name))
	}
	return op, nil
}

func (s operationsServer) GetOperation(_ context.Context, req *longrunningpb.GetOperationRequest) (*longrunningpb.Operation, error) {
	// A bucket's or link's operation, answered done (links.go), is read
	// back as it was answered, as gcloud polls it (#1423).
	if op := s.a.doneOperation(req.GetName()); op != nil {
		return op, nil
	}
	c := &s.a.copies
	c.mu.Lock()
	defer c.mu.Unlock()
	op, err := s.find(req.GetName())
	if err != nil {
		return nil, err
	}
	return op.operation()
}

func (s operationsServer) CancelOperation(_ context.Context, req *longrunningpb.CancelOperationRequest) (*emptypb.Empty, error) {
	c := &s.a.copies
	c.mu.Lock()
	defer c.mu.Unlock()
	op, err := s.find(req.GetName())
	if err != nil {
		return nil, err
	}
	if op.done {
		return nil, apierror.Wrap(apierror.FailedPrecondition("operation %q has already finished", req.GetName()))
	}
	if !op.md.CancellationRequested {
		op.md.CancellationRequested = true
		close(op.stop)
	}
	return &emptypb.Empty{}, nil
}

// ListOperations lists a location's copy operations, oldest first. The
// filter may be empty or request_type=CopyLogEntries, as `gcloud logging
// operations list` sends; any other request_type matches none.
func (s operationsServer) ListOperations(_ context.Context, req *longrunningpb.ListOperationsRequest) (*longrunningpb.ListOperationsResponse, error) {
	parent := req.GetName()
	if _, err := splitName("name", parent); err != nil {
		return nil, apierror.Wrap(err)
	}
	f := strings.TrimSpace(req.GetFilter())
	if f != "" {
		k, v, ok := strings.Cut(strings.ReplaceAll(f, " ", ""), "=")
		if !ok || (k != "request_type" && k != "requestType") {
			return nil, apierror.Wrap(apierror.InvalidArgument("filter %q: only request_type=CopyLogEntries is supported", f))
		}
		if strings.Trim(v, `"`) != "CopyLogEntries" {
			return &longrunningpb.ListOperationsResponse{}, nil
		}
	}
	c := &s.a.copies
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for _, n := range c.order {
		if strings.HasPrefix(n, parent+"/operations/") {
			names = append(names, n)
		}
	}
	scope := "logging-operations|" + parent + "|" + f
	after, err := paging.DecodeToken(scope, req.GetPageToken())
	if err != nil {
		return nil, apierror.Wrap(apierror.InvalidArgument("page_token: %v", err))
	}
	start := 0
	if after != "" {
		start = len(names)
		for i, n := range names {
			if n == after {
				start = i + 1
				break
			}
		}
	}
	size := int(req.GetPageSize())
	if size <= 0 || size > 100 {
		size = 100
	}
	end := min(start+size, len(names))
	resp := &longrunningpb.ListOperationsResponse{}
	for _, n := range names[start:end] {
		o, err := c.ops[n].operation()
		if err != nil {
			return nil, err
		}
		resp.Operations = append(resp.Operations, o)
	}
	if end < len(names) {
		resp.NextPageToken = paging.EncodeToken(scope, names[end-1])
	}
	return resp, nil
}

// registerOperations adds google.longrunning.Operations.
func (a *Admin) registerOperations(g grpc.ServiceRegistrar) {
	longrunningpb.RegisterOperationsServer(g, operationsServer{a: a})
}

// OperationsServer is the google.longrunning.Operations server for copy
// operations, for the console.
func (a *Admin) OperationsServer() longrunningpb.OperationsServer { return operationsServer{a: a} }

// CanCopy reports whether CopyLogEntries has a Cloud Storage to write to.
func (a *Admin) CanCopy() bool {
	a.copies.mu.Lock()
	defer a.copies.mu.Unlock()
	return a.copies.storage != nil
}
