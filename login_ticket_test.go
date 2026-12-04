package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAnonymousLoginStartUsesOnlyAnAuthenticatedCookie(t *testing.T) {
	states := newStates()
	a := app{origin: "https://groundlog.example", providers: signIns{google: clientConfig{ID: "client", Secret: "provider-secret"}}, states: states}
	handler := a.routes()
	start := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/auth/google", nil)
	req.Header.Set("X-Forwarded-For", "192.0.2.18")
	handler.ServeHTTP(start, req)
	if start.Code != http.StatusFound {
		t.Fatalf("start: %d", start.Code)
	}
	if len(states.m) != 0 {
		t.Fatal("anonymous login start claimed a server-side state slot")
	}
	loc, err := url.Parse(start.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	state := loc.Query().Get("state")
	cookies := start.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != loginCookie || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Fatal("invalid login cookie")
	}
	ticket, ok := states.open(cookies[0].Value, state, "google")
	if !ok || ticket.State != state || len(ticket.Verifier) != 43 {
		t.Fatal("invalid ticket")
	}
	if _, ok = states.open(cookies[0].Value, secret(), "google"); ok {
		t.Fatal("ticket accepted another state")
	}
	if _, ok = states.open(cookies[0].Value, state, "mastodon"); ok {
		t.Fatal("ticket accepted another provider")
	}
	raw, err := base64.RawURLEncoding.DecodeString(cookies[0].Value)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if _, ok = states.open(base64.RawURLEncoding.EncodeToString(raw), state, "google"); ok {
		t.Fatal("altered ticket accepted")
	}
	ticket.Expires = time.Now().Add(-time.Minute).Unix()
	expired, err := states.seal(ticket)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok = states.open(expired, state, "google"); ok {
		t.Fatal("expired ticket accepted")
	}
	// The provider declining an ordinary code still creates no server-side state.
	a.client = &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		res := jsonResponse(`{"error":"invalid_grant"}`)
		res.StatusCode = http.StatusBadRequest
		return res, nil
	})}
	callback := httptest.NewRequest(http.MethodGet, "/auth/callback/google?code=declined&state="+url.QueryEscape(state), nil)
	callback.AddCookie(cookies[0])
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, callback)
	if w.Code < 400 || len(states.m) != 0 {
		t.Fatal("declined exchange created server-side state")
	}
}
func TestSuccessfulStateCannotBeRegisteredAgain(t *testing.T) {
	states := newStates()
	h := handshake{Expiry: time.Now().Add(loginLifetime)}
	key := strings.Repeat("x", 43)
	if !states.add(key, h) {
		t.Fatal("registration failed")
	}
	if states.add(key, h) {
		t.Fatal("concurrent verifier claimed state twice")
	}
	if _, ok := states.take(key); !ok {
		t.Fatal("valid state not consumed")
	}
	if states.add(key, h) {
		t.Fatal("consumed state registered twice")
	}
	if _, ok := states.take(key); ok {
		t.Fatal("consumed state accepted twice")
	}
}
