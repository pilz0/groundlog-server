package main

import (
	"context"
	"log"
	"time"
)

// Lock a bounded, indexed batch. SKIP LOCKED lets several instances clean
// different rows and avoids waiting on an account's in-progress quota check.
const writeCleanupBatch = 1024

func (a *app) pruneExpiredWrites(ctx context.Context, limit int) (int64, error) {
	result, err := a.db.ExecContext(ctx, `
  WITH expired AS (
    SELECT ctid FROM find_write_events
    WHERE occurred_at <= now() - interval '1 hour'
    ORDER BY occurred_at LIMIT $1 FOR UPDATE SKIP LOCKED
  )
  DELETE FROM find_write_events e USING expired WHERE e.ctid=expired.ctid`, limit)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (a *app) maintainWriteHistory(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			batch, cancel := context.WithTimeout(ctx, 3*time.Second)
			n, err := a.pruneExpiredWrites(batch, writeCleanupBatch)
			cancel()
			delay := time.Minute
			if err != nil && ctx.Err() == nil {
				log.Printf("write history cleanup failed: %T", err)
			}
			if n == writeCleanupBatch {
				delay = time.Second
			}
			timer.Reset(delay)
		}
	}
}
