package redisadmin

import (
	"context"
	"log"
	"time"
)

// A Standard tier instance's maintenance failover waits for a replica to
// have the primary's data (#3115). Memorystore documents that "during
// maintenance, Standard Tier instances undergo a failover", that
// "Standard Tier Redis instances failover to a replica as the primary
// recovery mechanism" (About RDB snapshots), and the failover is a planned
// one: the instance is unavailable "15 seconds for maintenance events"
// against "30 seconds during automated repairs" (High availability,
// re-read 2026-12-17). The maintenance failed over at once
// (FORCE_DATA_LOSS) to the replica with the greatest offset, whatever it
// had received: a write the primary had acknowledged a moment before the
// maintenance began, not yet replicated (replication is asynchronous), was
// lost. Main run 50117738506's TestMemorystoreDataAcrossServerRestart/
// standard-none set its key, scheduled the maintenance and ran it at once,
// and read the key back nil from the promoted replica.
//
// So before the planned failover, catchUp reads the primary's offset and
// waits, for up to catchUpWait, until a replica linked to it has all of
// it. A write acknowledged after that read may still be lost, as Google's
// "acknowledged writes might be lost during a failover" allows; a primary
// that does not answer, or replicas that do not catch up in time, fail
// over as before.

// catchUpWait bounds catchUp, within the maintenance's 15 seconds.
var catchUpWait = 10 * time.Second

// catchUp waits until a replica of from, at addrs, has the primary's
// offset as it is now, or catchUpWait passes.
func (c *instances) catchUp(ctx context.Context, from *record, addrs map[int]string) {
	p, err := c.replicator(addrs[from.Primary], from.AuthString, from.caPEM())
	if err != nil {
		return
	}
	st, err := p.Replication(ctx)
	if err != nil || !st.Primary {
		return
	}
	want := st.Offset
	ctx, cancel := context.WithTimeout(ctx, catchUpWait)
	defer cancel()
	for {
		for _, n := range from.replicas() {
			rp, err := c.replicator(addrs[n], from.AuthString, from.caPEM())
			if err != nil {
				continue
			}
			if rs, err := rp.Replication(ctx); err == nil && rs.LinkUp && rs.Offset >= want {
				return
			}
		}
		select {
		case <-ctx.Done():
			log.Printf("memorystore: %s: maintenance: no replica reached the primary's offset %d in %s; failing over anyway", from.Name, want, catchUpWait)
			return
		case <-time.After(savePoll):
		}
	}
}
