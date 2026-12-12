package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// A recorder exposing the same deadline method as net/http's ResponseWriter.
type timedRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *timedRecorder) SetReadDeadline(deadline time.Time) error { w.deadline = deadline; return nil }

func TestFindWriteAdmission(t *testing.T) {
	for i := 0; i < cap(findWrites); i++ {
		findWrites <- struct{}{}
	}
	defer func() {
		for len(findWrites) > 0 {
			<-findWrites
		}
	}()
	// Ordinary validation still runs while no image worker is available.
	w := &timedRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest("POST", "/v1/finds", strings.NewReader(`{"substance":"bad\nlabel"}`))
	start := time.Now()
	_, err := readFind(w, req, 99, true)
	var p problem
	if !errors.As(err, &p) || p.code != 400 || w.deadline.Before(start) || w.deadline.After(start.Add(13*time.Second)) {
		t.Fatalf("validation or read deadline: %v, %v", err, w.deadline)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := acquireWrite(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled admission: %v", err)
	}
	if err := acquireWrite(context.Background()); !errors.As(err, &p) || p.code != 429 {
		t.Fatalf("queue deadline: %v", err)
	}
	// A worker released during the grace period can serve the waiting request.
	result := make(chan error, 1)
	go func() { result <- acquireWrite(context.Background()) }()
	<-findWrites
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestAccountInputReservation(t *testing.T) {
	b := inputBudget{perOwner: make(map[int64]int)}
	for i := 0; i < 4; i++ {
		done, e := b.admit(1)
		if e != nil {
			t.Fatal(e)
		}
		defer done()
	}
	if _, e := b.admit(1); e == nil {
		t.Fatal("owner cap missing")
	}
	done, e := b.admit(2)
	if e != nil {
		t.Fatal(e)
	}
	done()
	if _, retained := b.perOwner[2]; retained {
		t.Fatal("released owners must leave the budget")
	}
}

func TestAccountAndModerationContracts(t *testing.T) {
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
	a := app{db: db, origin: "https://groundlog.example", maxFindsPerHour: 1, maxPhotoReplacementsPerHour: 1}
	routes := a.routes()
	type user struct {
		id            int64
		session, name string
	}
	newUser := func(named bool) user {
		t.Helper()
		var u user
		var name any
		subject := fmt.Sprintf("%x", hash(secret())[:8])
		if named {
			u.name = "u_" + subject
			name = u.name
		}
		if err := db.QueryRow("INSERT INTO accounts(issuer,subject,username) VALUES('contract',$1,$2) RETURNING id", subject, name).Scan(&u.id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, e := db.Exec("DELETE FROM accounts WHERE id=$1", u.id); e != nil {
				t.Error(e)
			}
		})
		u.session, err = a.issue(context.Background(), u.id, "session", "Browser", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return u
	}
	call := func(u user, method, path string, body any, want int) []byte {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			if err := json.NewEncoder(&buf).Encode(body); err != nil {
				t.Fatal(err)
			}
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Origin", a.origin)
		req.AddCookie(&http.Cookie{Name: "__Host-groundlog", Value: u.session})
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d: %s", method, path, w.Code, want, w.Body.String())
		}
		return w.Body.Bytes()
	}
	alice, bob, unnamed := newUser(true), newUser(true), newUser(false)
	data := map[string]string{"substance": "Unknown", "requestId": secret()}
	var find struct{ ID int64 }
	if err := json.Unmarshal(call(alice, "POST", "/v1/finds", data, 200), &find); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/v1/finds/%d", find.ID)
	call(unnamed, "POST", path+"/report", nil, 400)
	call(unnamed, "POST", "/v1/blocks", map[string]string{"username": alice.name}, 400)
	call(alice, "POST", path+"/report", nil, 404)
	call(bob, "POST", path+"/report", nil, 204)
	call(bob, "POST", path+"/report", nil, 204)
	call(bob, "POST", "/v1/blocks", map[string]string{"username": "bad name"}, 400)
	call(bob, "POST", "/v1/blocks", map[string]string{"username": bob.name}, 400)
	if _, err := db.Exec("INSERT INTO blocks(owner_id,blocked_id) VALUES($1,$1)", bob.id); err == nil {
		t.Fatal("missing DB check for self-blocks")
	}
	// Failed image decoding consumes the owner's replacement allowance. An
	// unrelated account cannot modify the entry or consume the owner's allowance.
	photo := map[string]string{"substance": "Unknown", "photo": "not a photograph"}
	call(bob, "PATCH", path, photo, 404)
	call(alice, "PATCH", path, photo, 400)
	call(alice, "PATCH", path, photo, 429)
	call(alice, "PATCH", path, map[string]string{"substance": "Unknown", "photo": ""}, 200)
	if _, err := db.Exec("UPDATE finds SET hidden=true WHERE id=$1", find.ID); err != nil {
		t.Fatal(err)
	}
	call(bob, "POST", path+"/report", nil, 404)
	call(alice, "DELETE", path, nil, 204)
	call(bob, "POST", path+"/report", nil, 404)
	data["requestId"] = secret()
	call(alice, "POST", "/v1/finds", data, 429)
	call(alice, "POST", "/account/tokens", map[string]string{"name": strings.Repeat("💊", 61)}, 400)
	call(alice, "POST", "/account/tokens", map[string]string{"name": " "}, 400)
	var issued struct{ Token string }
	if err := json.Unmarshal(call(alice, "POST", "/account/tokens", map[string]string{"name": strings.Repeat("💊", 60)}, 200), &issued); err != nil {
		t.Fatal(err)
	}
	if len(issued.Token) != 43 {
		t.Fatal("expected a device token")
	}
	digest := hex.EncodeToString(hash(issued.Token))
	call(alice, "DELETE", "/account/tokens/"+strings.ToUpper(digest), nil, 400)
	call(alice, "DELETE", "/account/tokens/abc", nil, 400)
	call(bob, "DELETE", "/account/tokens/"+digest, nil, 204)
	var present bool
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM credentials WHERE digest=$1)", hash(issued.Token)).Scan(&present); err != nil || !present {
		t.Fatal("cross-account revoke", err)
	}
	call(alice, "DELETE", "/account/tokens/"+digest, nil, 204)
	if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM credentials WHERE digest=$1)", hash(issued.Token)).Scan(&present); err != nil || present {
		t.Fatal("owner revoke", err)
	}
}

// Exercise the startup batch on the previous schema inside a transaction. The
// private search path also isolates unqualified relation names in the migration.
func TestSchemaUpgradePreservesExistingRows(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	batch, err := assets.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, historicalSelfBlock := range []bool{false, true} {
		t.Run(fmt.Sprintf("historical_self_block_%t", historicalSelfBlock), func(t *testing.T) {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			exec := func(statement string) {
				t.Helper()
				if _, err := tx.Exec(statement); err != nil {
					t.Fatal(err)
				}
			}
			schema := "upgrade_" + hex.EncodeToString(hash(secret())[:8])
			exec("CREATE SCHEMA " + schema)
			exec("SET LOCAL search_path TO " + schema)
			exec(string(batch))
			exec(`DROP TABLE find_write_events;
				ALTER TABLE blocks DROP CONSTRAINT blocks_distinct_accounts;
				DROP INDEX finds_visible_author, reports_account, blocks_target;
				ALTER TABLE finds DROP COLUMN geocode_pending;
				INSERT INTO accounts(issuer,subject,username) VALUES ('test','1','alice'),('test','2','bob');
				INSERT INTO finds(account_id,request_id,substance,dose,brand,location,source,created_at)
				VALUES (1,'recent','Unknown','','','','',now()), (2,'old','Unknown','','','Park','',now()-interval '2 hours')`)
			if historicalSelfBlock {
				exec("INSERT INTO blocks(owner_id,blocked_id) VALUES(1,1)")
			}
			exec(string(batch))
			exec(string(batch))
			var finds, writes, ownBlocks, indexes int
			var checked bool
			err = tx.QueryRow(`SELECT (SELECT count(*) FROM finds),
				(SELECT count(*) FROM find_write_events WHERE kind='create' AND account_id=1),
				(SELECT count(*) FROM blocks WHERE owner_id=blocked_id),
				(SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema()
				 AND indexname IN ('finds_visible_author','reports_account','blocks_target')),
				(SELECT convalidated FROM pg_constraint WHERE conrelid='blocks'::regclass AND conname='blocks_distinct_accounts')`).
				Scan(&finds, &writes, &ownBlocks, &indexes, &checked)
			if err != nil {
				t.Fatal(err)
			}
			if finds != 2 || writes != 1 || indexes != 3 {
				t.Errorf("upgrade: finds=%d recent writes=%d indexes=%d", finds, writes, indexes)
			}
			wantOwnBlocks := 0
			if historicalSelfBlock {
				wantOwnBlocks = 1
			}
			if ownBlocks != wantOwnBlocks || checked != !historicalSelfBlock {
				t.Errorf("upgrade: self-blocks=%d constraint validated=%t", ownBlocks, checked)
			}
			var queued int
			if err := tx.QueryRow("SELECT count(*) FROM finds WHERE geocode_pending").Scan(&queued); err != nil || queued != 1 {
				t.Fatalf("existing text locations queued for geocoding: %d, %v", queued, err)
			}
			var oldWrites int
			if err := tx.QueryRow("SELECT count(*) FROM find_write_events WHERE account_id=2").Scan(&oldWrites); err != nil || oldWrites != 0 {
				t.Fatalf("expired creates counted on upgrade: %d, %v", oldWrites, err)
			}
			// Check the constraint on a new row even when historical rows prevented validation.
			if _, err := tx.Exec("INSERT INTO blocks(owner_id,blocked_id) VALUES(2,2)"); err == nil {
				t.Fatal("new self block allowed")
			}
		})
	}
}
