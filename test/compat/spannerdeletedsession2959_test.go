//go:build compat

package compat

import (
	"context"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestSpannerDeletedSessionReleasesLocks2959 (#2959; upstream's
// GoogleCloudPlatform/cloud-spanner-emulator#416 is the same bug class): a
// read-write transaction holds a row lock (an UPDATE of Items(1)), and its
// session is deleted without a commit or rollback. Spanner releases the
// resources of a deleted session (sessions.delete: "Ends a session,
// releasing server resources associated with it"), so a read-write
// transaction in another session then writes the same row at once and
// commits.
//
// The patched emulator kept a pointer to the deleted transaction's lock
// handle, never released its locks, and the next writer of the row used
// the freed handle: the emulator aborted ("Mutex corrupt", exit 255) or the
// writer hung. Each of five rounds therefore checks that the second writer
// succeeds within a few seconds (well under the 10 s after which the lock
// manager wounds an idle holder, so the lock was released, not wounded),
// that it commits, and that the row then holds its value; the sessions
// created and deleted between the two writers reuse the freed memory, as
// the reproduction did.
//
// covers: google.spanner.v1.Spanner/CreateSession, google.spanner.v1.Spanner/BeginTransaction, google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/DeleteSession, google.spanner.v1.Spanner/Commit
func TestSpannerDeletedSessionReleasesLocks2959(t *testing.T) {
	ctx, c, db := spannerDataClient(t, "cb-locks2959", "locks2959")

	session := func() string {
		t.Helper()
		s, err := c.CreateSession(ctx, &spannerpb.CreateSessionRequest{Database: db})
		if err != nil {
			t.Fatalf("CreateSession: %v", err)
		}
		return s.GetName()
	}
	deleteSession := func(name string) {
		t.Helper()
		if err := c.DeleteSession(ctx, &spannerpb.DeleteSessionRequest{Name: name}); err != nil {
			t.Fatalf("DeleteSession %s: %v", name, err)
		}
	}
	begin := func(sess string) []byte {
		t.Helper()
		tx, err := c.BeginTransaction(ctx, &spannerpb.BeginTransactionRequest{Session: sess, Options: spannerReadWrite()})
		if err != nil {
			t.Fatalf("BeginTransaction: %v", err)
		}
		return tx.GetId()
	}
	update := func(ctx context.Context, sess string, tx []byte, value string) (int64, error) {
		rs, err := c.ExecuteSql(ctx, &spannerpb.ExecuteSqlRequest{
			Session:     sess,
			Transaction: &spannerpb.TransactionSelector{Selector: &spannerpb.TransactionSelector_Id{Id: tx}},
			Sql:         "UPDATE Items SET Name = @name WHERE Id = 1",
			Params:      &structpb.Struct{Fields: map[string]*structpb.Value{"name": structpb.NewStringValue(value)}},
			ParamTypes:  map[string]*spannerpb.Type{"name": {Code: spannerpb.TypeCode_STRING}},
			Seqno:       1,
		})
		return rs.GetStats().GetRowCountExact(), err
	}

	// the row both writers update
	s0 := session()
	if _, err := c.Commit(ctx, &spannerpb.CommitRequest{
		Session:     s0,
		Transaction: &spannerpb.CommitRequest_SingleUseTransaction{SingleUseTransaction: spannerReadWrite()},
		Mutations:   []*spannerpb.Mutation{spannerInsert("1", "seed")},
	}); err != nil {
		t.Fatalf("Commit of the seed row: %v", err)
	}

	for round := 0; round < 5; round++ {
		// the holder: a read-write transaction that has locked Items(1)
		s1 := session()
		tx1 := begin(s1)
		if n, err := update(ctx, s1, tx1, "held"); err != nil || n != 1 {
			t.Fatalf("round %d: the holder's UPDATE = %d rows, %v; want 1 row", round, n, err)
		}
		// its session deleted with the transaction open
		deleteSession(s1)
		for i := 0; i < 5; i++ {
			deleteSession(session())
		}

		// the next writer of the same row, in another session
		s2 := session()
		tx2 := begin(s2)
		want := fmt.Sprintf("next-%d", round)
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		start := time.Now()
		n, err := update(wctx, s2, tx2, want)
		took := time.Since(start)
		cancel()
		if err != nil || n != 1 {
			t.Fatalf("round %d: the second writer's UPDATE of the deleted session's locked row = %d rows, %v after %v; want 1 row: the deleted session's locks are released", round, n, err, took.Round(time.Millisecond))
		}
		if took > 5*time.Second {
			t.Errorf("round %d: the second writer waited %v for the deleted session's lock; want no wait: a deleted session's locks are released", round, took.Round(time.Millisecond))
		}
		if _, err := c.Commit(ctx, &spannerpb.CommitRequest{
			Session:     s2,
			Transaction: &spannerpb.CommitRequest_TransactionId{TransactionId: tx2},
		}); err != nil {
			t.Fatalf("round %d: Commit of the second writer: %v", round, err)
		}

		// the emulator is still up, and the row holds the second write
		rs, err := c.ExecuteSql(ctx, &spannerpb.ExecuteSqlRequest{Session: s0, Sql: "SELECT Name FROM Items WHERE Id = 1"})
		if err != nil {
			t.Fatalf("round %d: reading the row: %v", round, err)
		}
		if rows := rs.GetRows(); len(rows) != 1 || rows[0].GetValues()[0].GetStringValue() != want {
			t.Fatalf("round %d: the row is %v; want Name %q", round, rows, want)
		}
		deleteSession(s2)
	}
}
