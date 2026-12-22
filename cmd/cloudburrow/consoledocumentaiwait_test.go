package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/googleapis/gax-go/v2"
)

// fakeDocAIOp is an operation done at its doneAt'th poll, failing with
// fail then if set.
type fakeDocAIOp struct {
	polls, doneAt int
	fail          error
}

func (o *fakeDocAIOp) Poll(context.Context, ...gax.CallOption) (string, error) {
	o.polls++
	if o.Done() {
		if o.fail != nil {
			return "", o.fail
		}
		return "response", nil
	}
	return "", nil
}

func (o *fakeDocAIOp) Done() bool { return o.polls >= o.doneAt }

type fakeDocAIEmptyOp struct{ fakeDocAIOp }

func (o *fakeDocAIEmptyOp) Poll(ctx context.Context, opts ...gax.CallOption) error {
	_, err := o.fakeDocAIOp.Poll(ctx, opts...)
	return err
}

// TestWaitDocAIPollsAtItsInterval (#3365): the Document AI pages' wait
// asks after an operation every docAIOpPoll, not at the client library's
// doubling, jittered pauses, and answers its response or its error once it
// is done, or the context's error.
func TestWaitDocAIPollsAtItsInterval(t *testing.T) {
	ctx := context.Background()
	op := &fakeDocAIOp{doneAt: 4}
	start := time.Now()
	res, err := waitDocAI(ctx, op)
	took := time.Since(start)
	if err != nil || res != "response" || op.polls != 4 {
		t.Fatalf("waitDocAI: %q %v after %d polls", res, err, op.polls)
	}
	// Three pauses of docAIOpPoll: the library's Wait would have paused
	// up to 1+2+4 s.
	if took < 3*docAIOpPoll-50*time.Millisecond || took > 3*docAIOpPoll+time.Second {
		t.Errorf("four polls took %v; want about %v", took, 3*docAIOpPoll)
	}
	failed := errors.New("the batch failed")
	if _, err := waitDocAI(ctx, &fakeDocAIOp{doneAt: 1, fail: failed}); !errors.Is(err, failed) {
		t.Errorf("a failed operation's wait answered %v", err)
	}
	empty := &fakeDocAIEmptyOp{fakeDocAIOp{doneAt: 2}}
	if err := waitDocAIEmpty(ctx, empty); err != nil || empty.polls != 2 {
		t.Errorf("waitDocAIEmpty: %v after %d polls", err, empty.polls)
	}
	cctx, cancel := context.WithTimeout(ctx, 3*docAIOpPoll/2)
	defer cancel()
	never := &fakeDocAIOp{doneAt: 1 << 30}
	if _, err := waitDocAI(cctx, never); !errors.Is(err, context.DeadlineExceeded) || never.polls > 3 {
		t.Errorf("an operation that never ends: %v after %d polls", err, never.polls)
	}
}

// slowObjects is docAIObjects whose reads take delay, as a slow OCR on a
// loaded runner makes a batch run long, and which records when the batch
// wrote last.
type slowObjects struct {
	*docAIObjects
	delay     time.Duration
	mu        sync.Mutex
	lastWrite time.Time
}

func (s *slowObjects) Read(ctx context.Context, bucket, object string, limit int64) ([]byte, string, error) {
	time.Sleep(s.delay)
	return s.docAIObjects.Read(ctx, bucket, object, limit)
}

func (s *slowObjects) Write(ctx context.Context, bucket, object, ct string, b []byte) error {
	err := s.docAIObjects.Write(ctx, bucket, object, ct, b)
	s.mu.Lock()
	s.lastWrite = time.Now()
	s.mu.Unlock()
	return err
}

// TestConsoleDocumentAIBatchProcessAnswersWhenDone (#3365): Batch process
// on a processor's page answers each document's row as soon as the batch
// has written its shards, not when the client library's backoff next
// polls: main run 51009628246's dialog stayed open past the page's 30 s.
func TestConsoleDocumentAIBatchProcessAnswersWhenDone(t *testing.T) {
	ctx := context.Background()
	s := localAIForConsole(t)
	store := &slowObjects{docAIObjects: &docAIObjects{objs: map[string][]byte{}, ct: map[string]string{}}, delay: 4 * time.Second}
	s.UseStorage(store)
	pdf, err := os.ReadFile("../../internal/embedding/testdata/two-pages.pdf")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.docAIObjects.Write(ctx, "b", "in/two-pages.pdf", "application/pdf", pdf)
	procs := docAIProcessorsProvider{d: docAI{defaultProject: "p1", addr: s.Addr}}
	id, err := procs.Create(ctx, "p1", map[string]string{"type": "OCR_PROCESSOR", "name": "ocr", "region": "us"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := procs.ActAtResult(ctx, "p1", []string{id}, "batch-process", map[string]string{"input": "gs://b/in/two-pages.pdf",
		"output": "gs://b/out", "version": "pretrained-ocr-v1.2-2022-11-10", "pagesPerShard": "1"})
	answered := time.Now()
	if err != nil || len(res.Items) != 1 || res.Items[0].Fields["Status"] != "Succeeded" || !strings.Contains(res.Note, "Succeeded") {
		t.Fatalf("Batch process: %+v %v", res, err)
	}
	store.mu.Lock()
	lag := answered.Sub(store.lastWrite)
	store.mu.Unlock()
	// A poll every docAIOpPoll, and the operation's end after the last
	// write: the library's Wait would have polled next up to 8 s later.
	if lag > docAIOpPoll+time.Second {
		t.Errorf("Batch process answered %v after the batch's last write", lag)
	}
	var shards []string
	for k := range store.objs {
		if strings.HasPrefix(k, "b/out/") {
			shards = append(shards, k)
		}
	}
	if len(shards) != 2 {
		t.Errorf("the batch wrote %q", shards)
	}
}
