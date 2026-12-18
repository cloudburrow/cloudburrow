//go:build compat

package compat

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
)

// TestSpannerChangeStreamsChurnTogether3100 (#3100): databases whose change
// streams were created by one DDL batch keep working after the streams'
// partitions first churn. The emulator churns each change stream's
// partitions on its own thread, every 20 seconds from the stream's creation,
// in a read-write transaction that writes the stream's partition table; the
// streams of one batch churn together. Since emulator patch 0009 those
// transactions run concurrently, and each first write of a partition table
// inserted into the schema's shared action registry: two at once corrupted
// the heap, the emulator aborted ("malloc(): unaligned tcache chunk
// detected", "double free or corruption") and every instance was lost, as
// TestSpannerQueryStatistics2388 found 20 seconds after
// TestSpannerFGACGaps2694 created its two change streams. Patch 0013 makes
// the registry read-only once built. The race needs two threads to meet, so
// several databases with the limit of ten change streams each (Spanner's
// quota, which the emulator enforces) give it many chances; each must still
// answer a read once their first churn is past.
func TestSpannerChangeStreamsChurnTogether3100(t *testing.T) {
	f := newSpannerAdmin(t, "cb-churn3100", "churn3100") // skips without CLOUDBURROW_TEST_SPANNER
	ctx := f.ctx
	const databases, streams = 4, 10
	var ddl []string
	for i := 0; i < streams; i++ {
		ddl = append(ddl,
			fmt.Sprintf("CREATE TABLE T%d (Id INT64 NOT NULL, V STRING(MAX)) PRIMARY KEY (Id)", i),
			fmt.Sprintf("CREATE CHANGE STREAM S%d FOR T%d", i, i))
	}
	dbs := []string{f.database}
	for d := 1; d < databases; d++ {
		dbs = append(dbs, spannerDatabase(t, ctx, f.addr, f.project, "cb-churn3100", fmt.Sprintf("churn3100n%d", d),
			`CREATE TABLE Items (Id INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (Id)`))
	}
	t.Cleanup(func() {
		// the churning threads end with their databases
		for _, db := range dbs {
			_ = f.db.DropDatabase(context.Background(), &databasepb.DropDatabaseRequest{Database: db})
		}
	})
	var wg sync.WaitGroup
	errs := make([]error, len(dbs))
	for i, db := range dbs {
		wg.Add(1)
		go func(i int, db string) {
			defer wg.Done()
			errs[i] = pgDDL2343(f, db, ddl...)
		}(i, db)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("the change streams of %s: %v", dbs[i], err)
		}
	}
	clients := make([]*spanner.Client, len(dbs))
	for i, db := range dbs {
		clients[i] = fgacClient(t, f, db, "")
		if _, err := clients[i].Apply(ctx, []*spanner.Mutation{
			spanner.Insert("T0", []string{"Id", "V"}, []any{int64(1), "kept"}),
		}); err != nil {
			t.Fatalf("writing %s: %v", db, err)
		}
	}
	// the first churn is 20 seconds after the streams' creation
	time.Sleep(25 * time.Second)
	for i, db := range dbs {
		row, err := clients[i].Single().ReadRow(ctx, "T0", spanner.Key{int64(1)}, []string{"V"})
		var v string
		if err == nil {
			err = row.Column(0, &v)
		}
		if err != nil || v != "kept" {
			t.Errorf("reading %s after the change streams' first churn = %q, %v; want the row written before it", db, v, err)
		}
		if _, err := f.db.GetDatabase(ctx, &databasepb.GetDatabaseRequest{Name: db}); err != nil {
			t.Errorf("GetDatabase %s after the first churn: %v", db, err)
		}
	}
}
