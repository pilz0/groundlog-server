package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"testing"
	"time"
)

func TestCatalogueAndImages(t *testing.T) {
	var e catalogueEntries
	if err := json.Unmarshal([]byte(`[{"Title":"Example","Abr":["EX","abc"]},{"Title":"Other","Abr":"ABC2"}]`), &e); err != nil {
		t.Fatal(err)
	}
	if n := len(matches(e, "abc")); n != 2 {
		t.Fatal(n)
	}
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	s := base64.StdEncoding.EncodeToString(b.Bytes())
	out, err := cleanImage(&s)
	if err != nil || http.DetectContentType(out) != "image/jpeg" {
		t.Fatal(err)
	}
	for _, s := range []string{"127.0.0.1", "169.254.1.2", "::1", "192.168.10.1", "100.64.0.1", "::ffff:10.0.0.1"} {
		if routable(netip.MustParseAddr(s)) {
			t.Fatal(s)
		}
	}
}
func TestPostgresFindLifecycle(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Set TEST_DATABASE_URL to use a disposable PostgreSQL database")
	}
	db, e := sql.Open("postgres", dsn)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	schema, _ := assets.ReadFile("schema.sql")
	if _, e = db.Exec(string(schema)); e != nil {
		t.Fatal(e)
	}
	a := app{db: db, maxFindsPerHour: 1, origin: "https://groundlog.example", states: newStates(), catalogue: newCatalogue()}
	site := a.routes()
	add := func() (string, string) {
		u := fmt.Sprintf("t_%x", hash(secret())[:8])
		var id int64
		if e := db.QueryRow("INSERT INTO accounts(issuer,subject,username) VALUES('test',$1,$1) RETURNING id", u).Scan(&id); e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() {
			d, _ := sql.Open("postgres", dsn)
			defer d.Close()
			_, _ = d.Exec("DELETE FROM accounts WHERE id=$1", id)
		})
		tok, e := a.issue(context.Background(), id, "device", "Test", time.Hour)
		if e != nil {
			t.Fatal(e)
		}
		return u, tok
	}
	alice, ak := add()
	bob, bk := add()
	call := func(method, path, user, key string, b any) (int, string) {
		var body bytes.Buffer
		if b != nil {
			_ = json.NewEncoder(&body).Encode(b)
		}
		req := httptest.NewRequest(method, path, &body)
		if user != "" {
			req.SetBasicAuth(user, key)
		}
		w := httptest.NewRecorder()
		site.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 800, 400)))
	data := map[string]string{"substance": "Unknown", "requestId": secret(), "photo": base64.StdEncoding.EncodeToString(b.Bytes())}
	code, s := call("POST", "/v1/finds", alice, ak, data)
	if code != 200 {
		t.Fatal(code, s)
	}
	var result struct{ ID json.Number }
	if e = json.Unmarshal([]byte(s), &result); e != nil {
		t.Fatal(e)
	}
	path := "/v1/finds/" + result.ID.String()
	if _, r := call("POST", "/v1/finds", alice, ak, data); r != s {
		t.Fatal("Duplicate submission")
	}
	other := map[string]string{"substance": "Another find", "requestId": secret()}
	if c, _ := call("POST", "/v1/finds", alice, ak, other); c != 429 {
		t.Fatal("hourly submission limit", c)
	}
	if c, _ := call("GET", path+"/photo", "", "", nil); c != 200 {
		t.Fatal(c)
	}
	for _, route := range []string{"/thumbnail", "/thumbnail", "/photo"} {
		c, body := call("GET", path+route, "", "", nil)
		cfg, format, err := image.DecodeConfig(bytes.NewBufferString(body))
		width := 500
		if route == "/photo" {
			width = 800
		}
		if c != 200 || err != nil || format != "jpeg" || cfg.Width != width || cfg.Height != width/2 {
			t.Fatalf("%s: status %d, %s %dx%d, %v", route, c, format, cfg.Width, cfg.Height, err)
		}
	}
	if c, _ := call("DELETE", path, bob, bk, nil); c != 404 {
		t.Fatal(c)
	}
	if c, _ := call("POST", "/v1/blocks", bob, bk, map[string]string{"username": alice}); c != 204 {
		t.Fatal(c)
	}
	if c, _ := call("GET", path, bob, bk, nil); c != 404 {
		t.Fatal(c)
	}
	if c, _ := call("GET", path+"/thumbnail", bob, bk, nil); c != 404 {
		t.Fatal("blocked thumbnail", c)
	}
	if c, _ := call("PATCH", path, alice, ak, map[string]string{"substance": "Printed label", "photo": ""}); c != 200 {
		t.Fatal(c)
	}
	if c, _ := call("GET", path+"/thumbnail", "", "", nil); c != 404 {
		t.Fatal("removed thumbnail", c)
	}
	if c, _ := call("GET", path+"/photo", "", "", nil); c != 404 {
		t.Fatal(c)
	}
	if c, _ := call("DELETE", path, alice, ak, nil); c != 204 {
		t.Fatal(c)
	}
	if c, _ := call("GET", path, "", "", nil); c != 404 {
		t.Fatal(c)
	}
	if c, _ := call("POST", "/v1/finds", "", "", data); c != 401 {
		t.Fatal(c)
	}
}
func TestLoginStateIsSingleUse(t *testing.T) {
	s := newStates()
	s.add("a", handshake{Expiry: time.Now().Add(time.Minute)})
	if _, ok := s.take("a"); !ok {
		t.Fatal("missing")
	}
	if _, ok := s.take("a"); ok {
		t.Fatal("reused")
	}
}
