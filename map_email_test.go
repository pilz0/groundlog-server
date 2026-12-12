package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestGeocodeParsesFirstHit(t *testing.T) {
	body := `[{"lat":"52.52","lon":"13.405"}]`
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") == "" || !strings.HasPrefix(r.UserAgent(), "Groundlog/") {
			w.WriteHeader(400)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	a := app{client: srv.Client(), geocoder: srv.URL, origin: "https://groundlog.example"}
	lat, lon, err := a.geocode(context.Background(), "Alexanderplatz, Berlin")
	if err != nil || lat == nil || *lat != 52.52 || *lon != 13.405 {
		t.Fatal(lat, lon, err)
	}
	body = `[]`
	if lat, _, err = a.geocode(context.Background(), "nowhere"); err != nil || lat != nil {
		t.Fatal(lat, err)
	}
}

func TestNormalizedEmail(t *testing.T) {
	for in, want := range map[string]string{"Alice@Example.org": "alice@example.org", " bob@x.io ": "bob@x.io"} {
		if got, ok := normalizedEmail(in); !ok || got != want {
			t.Fatal(in, got)
		}
	}
	for _, in := range []string{"", "nope", "Alice <a@b.c>", "a@b.c\r\nBcc: x@y.z"} {
		if _, ok := normalizedEmail(in); ok {
			t.Fatal("accepted", in)
		}
	}
}

func TestPostgresCoordinatesAndMagicLink(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Set TEST_DATABASE_URL to use a disposable PostgreSQL database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	schema, _ := assets.ReadFile("schema.sql")
	if _, err = db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	const origin = "https://groundlog.example"
	a := app{db: db, maxFindsPerHour: 100, origin: origin, states: newStates(), catalogue: newCatalogue()}
	site := a.routes()
	user := fmt.Sprintf("m_%x", hash(secret())[:8])
	var id int64
	if err = db.QueryRow("INSERT INTO accounts(issuer,subject,username) VALUES('test',$1,$1) RETURNING id", user).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM accounts WHERE id=$1", id)
	key, err := a.issue(context.Background(), id, "device", "Test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, b any) (int, string) {
		var body bytes.Buffer
		_ = json.NewEncoder(&body).Encode(b)
		req := httptest.NewRequest(method, path, &body)
		req.SetBasicAuth(user, key)
		w := httptest.NewRecorder()
		site.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	if c, _ := call("POST", "/v1/finds", map[string]any{"substance": "X", "requestId": secret(), "latitude": 1.5}); c != 400 {
		t.Fatal("accepted a lone latitude", c)
	}
	c, s := call("POST", "/v1/finds", map[string]any{"substance": "X", "location": "Park", "requestId": secret(), "latitude": 48.2, "longitude": 16.37})
	if c != 200 {
		t.Fatal(c, s)
	}
	var created struct{ ID int64 }
	_ = json.Unmarshal([]byte(s), &created)
	path := fmt.Sprint("/v1/finds/", created.ID)
	state := func() (lat sql.NullFloat64, pending bool) {
		if err := db.QueryRow("SELECT latitude,geocode_pending FROM finds WHERE id=$1", created.ID).Scan(&lat, &pending); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, s = call("GET", "/v1/map", nil); !strings.Contains(s, fmt.Sprintf(`"id":%d`, created.ID)) {
		t.Fatal("map omits located find", s)
	}
	// An older client edits text without coordinates: same location keeps them.
	call("PATCH", path, map[string]string{"substance": "Y", "location": "Park"})
	if lat, pending := state(); !lat.Valid || lat.Float64 != 48.2 || pending {
		t.Fatal(lat, pending)
	}
	// A changed location without coordinates is queued for geocoding.
	call("PATCH", path, map[string]string{"substance": "Y", "location": "Station"})
	if lat, pending := state(); lat.Valid || !pending {
		t.Fatal(lat, pending)
	}

	email := user + "@example.org"
	token := secret()
	if _, err = db.Exec("INSERT INTO magic_links(digest,email,expires_at) VALUES($1,$2,now()+interval '1 minute')", hash(token), email); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM accounts WHERE issuer='email' AND subject=$1", email)
	verify := func(from string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", "/auth/email/verify", strings.NewReader(`{"token":"`+token+`"}`))
		req.Header.Set("Origin", from)
		w := httptest.NewRecorder()
		site.ServeHTTP(w, req)
		return w
	}
	if w := verify("https://evil.example"); w.Code != 403 {
		t.Fatal("cross-origin verification", w.Code)
	}
	w := verify(origin)
	if w.Code != 204 || !strings.Contains(w.Header().Get("Set-Cookie"), "__Host-groundlog=") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w = verify(origin); w.Code != 400 {
		t.Fatal("magic link reused", w.Code)
	}
}
