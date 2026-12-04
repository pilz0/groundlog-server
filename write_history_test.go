package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"testing"
	"time"
)

func writeHistoryTestApp(t *testing.T) (*app, int64) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	schema, err := assets.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	var owner int64
	username := fmt.Sprintf("quota_%x", hash(secret())[:8])
	if err = db.QueryRow("INSERT INTO accounts(issuer,subject,username) VALUES('quota-test',$1,$1) RETURNING id", username).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec("DELETE FROM accounts WHERE id=$1", owner); err != nil {
			t.Error(err)
		}
	})
	return &app{db: db, maxFindsPerHour: 1}, owner
}
func TestInvalidCreateConsumesAllowanceWithoutPublishing(t *testing.T) {
	a, owner := writeHistoryTestApp(t)
	badImage := "invalid image"
	f := fields{RequestID: secret(), Substance: "Unknown", Photo: &badImage}
	_, err := a.insertFind(t.Context(), owner, &f)
	var p problem
	if !errors.As(err, &p) || p.code != 400 {
		t.Fatalf("invalid image: %v", err)
	}
	f.Photo = nil
	_, err = a.insertFind(t.Context(), owner, &f)
	if !errors.As(err, &p) || p.code != 429 {
		t.Fatalf("expected consumed allowance, got %v", err)
	}
	var published int
	if err := a.db.QueryRow("SELECT count(*) FROM finds WHERE account_id=$1", owner).Scan(&published); err != nil || published != 0 {
		t.Fatalf("failed create appeared in feed: %d, %v", published, err)
	}
}

func TestPruneDormantWriteHistory(t *testing.T) {
	a, owner := writeHistoryTestApp(t)
	// Oldest rows are deliberately older than other test fixtures.
	if _, err := a.db.Exec(`INSERT INTO find_write_events(account_id,kind,occurred_at) VALUES
  ($1,'create',now()-interval '201 years'),($1,'photo',now()-interval '200 years'),($1,'photo',now())`, owner); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		if n, err := a.pruneExpiredWrites(t.Context(), 1); err != nil || n != 1 {
			t.Fatalf("batch %d: %d removed, %v", i, n, err)
		}
		var old, fresh int
		if err := a.db.QueryRow(`SELECT count(*) FILTER(WHERE occurred_at<=now()-interval '1 hour'),
   count(*) FILTER(WHERE occurred_at>now()-interval '1 hour') FROM find_write_events WHERE account_id=$1`, owner).Scan(&old, &fresh); err != nil || old != 1-i || fresh != 1 {
			t.Fatalf("batch %d: old=%d, current=%d, err=%v", i, old, fresh, err)
		}
	}
}

// Observe the normal PostgreSQL lock wait instead of introducing a timing
// delay or a test hook into the application's create transaction.
func waitForWriteBlock(t *testing.T, db *sql.DB, blocker int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, blocker).Scan(&blocked)
		if err != nil {
			t.Fatalf("waiting for transaction phase: %v", err)
		}
		if blocked {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("transaction did not reach expected lock")
		case <-ticker.C:
		}
	}
}
func TestCreateCancellationBeforeAndAfterAdmission(t *testing.T) {
	a, owner := writeHistoryTestApp(t)
	var valid bytes.Buffer
	if err := png.Encode(&valid, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}
	photo := base64.StdEncoding.EncodeToString(valid.Bytes())
	f := fields{RequestID: secret(), Substance: "Unknown", Photo: &photo}
	type result struct {
		id  int64
		err error
	}
	var publishedID int64
	for _, stage := range []string{"before admission", "after image processing"} {
		t.Run(stage, func(t *testing.T) {
			// Use only the disposable integration database supplied by this test suite.
			blocker, err := a.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback()
			var pid int
			if err = blocker.QueryRow("SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			if stage == "before admission" {
				var id int64
				err = blocker.QueryRow("SELECT id FROM accounts WHERE id=$1 FOR UPDATE", owner).Scan(&id)
			} else {
				// Reads and quota charging proceed, then the final INSERT waits here.
				_, err = blocker.Exec("LOCK TABLE finds IN SHARE MODE")
			}
			if err != nil {
				t.Fatal(err)
			}
			req, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan result, 1)
			go func() { id, err := a.insertFind(req, owner, &f); done <- result{id, err} }()
			waitForWriteBlock(t, a.db, pid)
			cancel()
			if stage == "after image processing" {
				if err = blocker.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			var out result
			select {
			case out = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("create did not finish")
			}
			if stage == "before admission" {
				if out.err == nil {
					t.Fatal("disconnected caller waited through account admission")
				}
			} else {
				if out.err != nil || out.id == 0 {
					t.Fatalf("admitted create lost: %+v", out)
				}
				publishedID = out.id
			}
		})
	}
	if publishedID == 0 {
		t.FailNow()
	}
	id, err := a.insertFind(t.Context(), owner, &f)
	if err != nil || id != publishedID {
		t.Fatalf("lost response was not idempotent: %d, %v", id, err)
	}
	f.RequestID = secret()
	_, err = a.insertFind(t.Context(), owner, &f)
	var limit problem
	if !errors.As(err, &limit) || limit.code != 429 {
		t.Fatalf("lost response did not count against allowance: %v", err)
	}
}
