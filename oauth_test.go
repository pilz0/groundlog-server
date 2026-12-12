package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Inject the provider transport only. Authorization redirects, state cookies,
// PKCE, account persistence and credential validation use the application code.
type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestSSODeviceTokenLifecycle(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Set TEST_DATABASE_URL to use a disposable PostgreSQL database")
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

	cfg := signIns{google: clientConfig{"google-client", "google-test-secret"}, mastodon: map[string]clientConfig{"social.example": {ID: "mastodon-client", Secret: "mastodon-test-secret"}}}
	for _, name := range []string{"google", "mastodon"} {
		t.Run(name, func(t *testing.T) {
			p, err := cfg.providerFor(name, "social.example")
			if err != nil {
				t.Fatal(err)
			}
			subject := secret()
			challenge := ""
			const origin = "https://groundlog.example"
			client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				switch r.URL.String() {
				case p.Token:
					if r.Method != "POST" || r.Header.Get("Authorization") != "" {
						return nil, fmt.Errorf("unexpected token exchange")
					}
					if err := r.ParseForm(); err != nil {
						return nil, err
					}
					if r.PostForm.Get("redirect_uri") != origin+"/auth/callback/"+name || r.PostForm.Get("client_id") != p.ID || r.PostForm.Get("client_secret") != p.Secret || r.PostForm.Get("code") != "issued-code" {
						return nil, fmt.Errorf("unexpected exchange parameters")
					}
					verifier := r.PostForm.Get("code_verifier")
					if len(verifier) != 43 || base64.RawURLEncoding.EncodeToString(hash(verifier)) != challenge {
						return nil, fmt.Errorf("PKCE mismatch")
					}
					return jsonResponse(`{"access_token":"provider-token","token_type":"Bearer"}`), nil
				case p.Profile:
					if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer provider-token" {
						return nil, fmt.Errorf("missing profile authorization")
					}
					body := map[string]string{"sub": subject}
					if name == "mastodon" {
						body = map[string]string{"id": subject}
					}
					b, _ := json.Marshal(body)
					return jsonResponse(string(b)), nil
				default:
					return nil, fmt.Errorf("unexpected network destination")
				}
			})}
			a := app{origin: origin, db: db, providers: cfg, states: newStates(), client: client}
			site := a.routes()
			request := func(method, path, body string, c *http.Cookie, orig string, username, token string) *httptest.ResponseRecorder {
				req := httptest.NewRequest(method, path, strings.NewReader(body))
				if c != nil {
					req.AddCookie(c)
				}
				if orig != "" {
					req.Header.Set("Origin", orig)
				}
				if token != "" {
					req.SetBasicAuth(username, token)
				}
				w := httptest.NewRecorder()
				site.ServeHTTP(w, req)
				return w
			}
			start := request("GET", "/auth/"+name+"?instance=social.example", "", nil, "", "", "")
			if start.Code != 302 {
				t.Fatal("authorization did not start", start.Code)
			}
			redirect, err := url.Parse(start.Header().Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			challenge = redirect.Query().Get("code_challenge")
			if !strings.HasPrefix(redirect.String(), p.Authorize+"?") || challenge == "" || redirect.Query().Get("code_challenge_method") != "S256" {
				t.Fatal("unexpected authorization redirect")
			}
			csrf := start.Result().Cookies()[0]
			if !csrf.Secure || !csrf.HttpOnly || csrf.SameSite != http.SameSiteLaxMode {
				t.Fatal("missing cookie protections")
			}
			cbPath := "/auth/callback/" + name + "?code=issued-code&state=" + url.QueryEscape(redirect.Query().Get("state"))
			if w := request("GET", cbPath, "", nil, "", "", ""); w.Code != 400 {
				t.Fatal("callback accepted without login cookie", w.Code)
			}
			callback := request("GET", cbPath, "", csrf, "", "", "")
			if callback.Code != 303 {
				t.Fatal("callback failed", callback.Code, callback.Body.String())
			}
			t.Cleanup(func() {
				if _, err := db.Exec("DELETE FROM accounts WHERE issuer=$1 AND subject=$2", p.Issuer, subject); err != nil {
					t.Error(err)
				}
			})
			if w := request("GET", cbPath, "", csrf, "", "", ""); w.Code != 400 {
				t.Fatal("replayed callback", w.Code)
			}
			var session *http.Cookie
			for _, c := range callback.Result().Cookies() {
				if c.Name == "__Host-groundlog" {
					session = c
				}
			}
			if session == nil || !session.Secure || !session.HttpOnly || session.Domain != "" || session.Path != "/" {
				t.Fatal("invalid session cookie")
			}
			user := fmt.Sprintf("t_%x", hash(subject)[:8])
			nameJSON := fmt.Sprintf(`{"username":%q}`, user)
			if w := request("POST", "/account/name", nameJSON, session, "https://other.example", "", ""); w.Code != 403 {
				t.Fatal("cross-origin account mutation", w.Code)
			}
			if w := request("POST", "/account/name", nameJSON, session, origin, "", ""); w.Code != 204 {
				t.Fatal(w.Code, w.Body.String())
			}
			issued := request("POST", "/account/tokens", `{"name":"phone"}`, session, origin, "", "")
			var device struct{ Token, Username string }
			if err := json.Unmarshal(issued.Body.Bytes(), &device); err != nil || device.Username != user || len(device.Token) != 43 {
				t.Fatal("expected a device token", issued.Code)
			}
			if w := request("GET", "/v1/me", "", nil, "", user, device.Token); w.Code != 200 {
				t.Fatal("valid token was rejected", w.Code)
			}
			if w := request("GET", "/account/tokens", "", nil, "", user, device.Token); w.Code != 401 {
				t.Fatal("device may manage credentials", w.Code)
			}
			var tokens []struct{ ID string }
			if err := json.Unmarshal(request("GET", "/account/tokens", "", session, "", "", "").Body.Bytes(), &tokens); err != nil || len(tokens) != 1 {
				t.Fatal("invalid token list")
			}
			if w := request("DELETE", "/account/tokens/"+tokens[0].ID, "", session, origin, "", ""); w.Code != 204 {
				t.Fatal("revoke", w.Code)
			}
			if w := request("GET", "/v1/me", "", nil, "", user, device.Token); w.Code != 401 {
				t.Fatal("revoked credential accepted", w.Code)
			}
			if w := request("POST", "/account/logout", "", session, origin, "", ""); w.Code != 204 {
				t.Fatal(w.Code)
			}
			if w := request("GET", "/v1/me", "", session, "", "", ""); w.Code != 401 {
				t.Fatal("logged-out session accepted", w.Code)
			}
		})
	}
}

func TestProviderDiscovery(t *testing.T) {
	t.Setenv("GOOGLE_CLIENT_ID", "public-id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "test-secret")
	t.Setenv("MASTODON_CLIENTS", `{"social.example":{"id":"client","secret":"test-secret"}}`)
	providers, err := configuredSignIns()
	if err != nil {
		t.Fatal(err)
	}
	app := app{providers: providers}
	w := httptest.NewRecorder()
	app.routes().ServeHTTP(w, httptest.NewRequest("GET", "/v1/providers", nil))
	if s := strings.TrimSpace(w.Body.String()); s != `{"google":true,"mastodon":["social.example"],"email":false}` {
		t.Fatal(s)
	}
	t.Setenv("MASTODON_CLIENTS", `{"social.example/path":{"id":"id","secret":"value"}}`)
	if _, err = configuredSignIns(); err == nil {
		t.Fatal("accepted invalid OAuth configuration")
	}
}
func TestCatalogueCoalescesRefreshAndKeepsStaleIndex(t *testing.T) {
	const src = "https://catalogue.example"
	wait := make(chan struct{})
	var requests atomic.Int32
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != src+"/api/index/substance" || r.Header.Get("Authorization") != "" {
			return nil, fmt.Errorf("unexpected catalogue request")
		}
		n := requests.Add(1)
		<-wait
		if n > 1 {
			return nil, fmt.Errorf("temporary outage")
		}
		return jsonResponse(`{"Entries":[{"Title":"Example","Abr":["XYZ"]}]}`), nil
	})}
	a := app{client: client, catalogue: newCatalogue()}
	const n = 8
	results := make(chan error, n)
	for range n {
		go func() { _, err := a.indexFor(context.Background(), src); results <- err }()
	}
	close(wait)
	for range n {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 1 {
		t.Fatal("duplicate refreshes", requests.Load())
	}
	a.catalogue.mu.Lock()
	idx := a.catalogue.data[src]
	idx.refreshAfter = time.Time{}
	a.catalogue.data[src] = idx
	a.catalogue.mu.Unlock()
	entries, err := a.indexFor(context.Background(), src)
	if err != nil || len(matches(entries, "xyz")) != 1 {
		t.Fatal("lost cached index", err)
	}
	_, err = a.indexFor(context.Background(), src)
	if err != nil || requests.Load() != 2 {
		t.Fatal("failed refresh was retried immediately")
	}
}
