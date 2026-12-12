package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type provider struct{ Issuer, ID, Secret, Authorize, Token, Profile, Scope string }
type clientConfig struct {
	ID     string `json:"id"`
	Secret string `json:"secret"`
}

type signIns struct {
	google   clientConfig
	mastodon map[string]clientConfig
}

func configuredSignIns() (signIns, error) {
	cfg := signIns{google: clientConfig{ID: os.Getenv("GOOGLE_CLIENT_ID"), Secret: os.Getenv("GOOGLE_CLIENT_SECRET")}, mastodon: make(map[string]clientConfig)}
	if (cfg.google.ID == "") != (cfg.google.Secret == "") {
		return cfg, errors.New("configure both Google OAuth credentials")
	}
	raw := os.Getenv("MASTODON_CLIENTS")
	if raw == "" {
		return cfg, nil
	}
	var registered map[string]clientConfig
	if err := json.Unmarshal([]byte(raw), &registered); err != nil || registered == nil {
		return cfg, errors.New("MASTODON_CLIENTS must be a JSON object")
	}
	for host, creds := range registered {
		uri, err := publicURL("https://" + host)
		if err != nil || uri.Host != host || uri.Path != "" || creds.ID == "" || creds.Secret == "" {
			return cfg, errors.New("each Mastodon registration requires a hostname, id and secret")
		}
		cfg.mastodon[strings.ToLower(host)] = creds
	}
	return cfg, nil
}

func (a *app) availableProviders(w http.ResponseWriter, _ *http.Request) error {
	hosts := make([]string, 0, len(a.providers.mastodon))
	for host := range a.providers.mastodon {
		hosts = append(hosts, host)
	}
	sort.Strings(hosts)
	return reply(w, struct {
		Google   bool     `json:"google"`
		Mastodon []string `json:"mastodon"`
		Email    bool     `json:"email"`
		MapsKey  string   `json:"mapsKey,omitempty"`
	}{a.providers.google.ID != "", hosts, a.mail != nil, a.mapsKey})
}

func (cfg signIns) providerFor(name, instance string) (provider, error) {
	if name == "google" {
		if cfg.google.ID == "" {
			return provider{}, problem{503, "Google sign-in is not configured on this server."}
		}
		return provider{Issuer: "https://accounts.google.com", ID: cfg.google.ID, Secret: cfg.google.Secret, Authorize: "https://accounts.google.com/o/oauth2/v2/auth", Token: "https://oauth2.googleapis.com/token", Profile: "https://openidconnect.googleapis.com/v1/userinfo", Scope: "openid"}, nil
	}
	if name != "mastodon" {
		return provider{}, bad("Unknown provider.")
	}
	instance = strings.TrimRight(strings.TrimSpace(instance), "/")
	if !strings.Contains(instance, "://") {
		instance = "https://" + instance
	}
	u, err := publicURL(instance)
	if err != nil || u.Path != "" {
		return provider{}, bad("Enter a Mastodon instance hostname.")
	}
	host := strings.ToLower(u.Host)
	creds, ok := cfg.mastodon[host]
	if !ok {
		return provider{}, bad("This Mastodon instance is not configured on this server.")
	}
	issuer := "https://" + host
	return provider{Issuer: issuer, ID: creds.ID, Secret: creds.Secret, Authorize: issuer + "/oauth/authorize", Token: issuer + "/oauth/token", Profile: issuer + "/api/v1/accounts/verify_credentials", Scope: "read:accounts"}, nil
}

const loginCookie = "__Host-groundlog-login"
const loginLifetime = 10 * time.Minute

// The browser carries the short-lived state and PKCE verifier in an encrypted,
// authenticated cookie. Starting a login never allocates a server-side entry.
type loginTicket struct {
	State    string `json:"s"`
	Verifier string `json:"v"`
	Provider string `json:"p"`
	Instance string `json:"i,omitempty"`
	Expires  int64  `json:"e"`
}
type handshake struct {
	Expiry   time.Time
	consumed bool
}
type loginStates struct {
	cookieCipher cipher.AEAD
	mu           sync.Mutex
	// Only a successful upstream code exchange may create a replay marker.
	m map[string]handshake
}

func newStates() *loginStates {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	return &loginStates{cookieCipher: aead, m: make(map[string]handshake)}
}
func (s *loginStates) seal(ticket loginTicket) (string, error) {
	plain, err := json.Marshal(ticket)
	if err != nil {
		return "", err
	}
	raw := s.cookieCipher.Seal(nil, nil, plain, []byte(loginCookie))
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
func (s *loginStates) open(value, state, providerName string) (loginTicket, bool) {
	var ticket loginTicket
	if len(value) > 2048 || len(state) != 43 {
		return ticket, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) < s.cookieCipher.Overhead() {
		return ticket, false
	}
	plain, err := s.cookieCipher.Open(nil, nil, raw, []byte(loginCookie))
	if err != nil || json.Unmarshal(plain, &ticket) != nil {
		return ticket, false
	}
	valid := ticket.Provider == providerName && ticket.Expires > time.Now().Unix() && len(ticket.Verifier) == 43 && subtle.ConstantTimeCompare([]byte(ticket.State), []byte(state)) == 1
	return ticket, valid
}
func (s *loginStates) registered(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.m[key]
	return ok && time.Now().Before(h.Expiry)
}
func (s *loginStates) add(key string, h handshake) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if !now.Before(h.Expiry) {
		return false
	}
	for k, v := range s.m {
		if !now.Before(v.Expiry) {
			delete(s.m, k)
		}
	}
	if _, exists := s.m[key]; exists || len(s.m) >= 2048 {
		return false
	}
	s.m[key] = h
	return true
}
func (s *loginStates) take(k string) (handshake, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.m[k]
	if !ok || h.consumed || !time.Now().Before(h.Expiry) {
		return handshake{}, false
	}
	h.consumed = true
	s.m[k] = h
	return h, true
}
func cookie(w http.ResponseWriter, n, v string, age int) {
	http.SetCookie(w, &http.Cookie{Name: n, Value: v, Path: "/", HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: age})
}
func (a *app) login(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("provider")
	p, e := a.providers.providerFor(name, r.URL.Query().Get("instance"))
	if e != nil {
		return e
	}
	state, verifier := secret(), secret()
	ticket := loginTicket{State: state, Verifier: verifier, Provider: name, Expires: time.Now().Add(loginLifetime).Unix()}
	if name == "mastodon" {
		ticket.Instance = p.Issuer
	}
	value, err := a.states.seal(ticket)
	if err != nil {
		return err
	}
	cookie(w, loginCookie, value, int(loginLifetime/time.Second))
	q := url.Values{"client_id": {p.ID}, "scope": {p.Scope}, "response_type": {"code"}, "state": {state}, "redirect_uri": {a.origin + "/auth/callback/" + name}, "code_challenge": {base64.RawURLEncoding.EncodeToString(hash(verifier))}, "code_challenge_method": {"S256"}}
	http.Redirect(w, r, p.Authorize+"?"+q.Encode(), 302)
	return nil
}
func (a *app) callback(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	c, e := r.Cookie(loginCookie)
	if e != nil {
		return bad("Sign-in expired. Start again.")
	}
	ticket, ok := a.states.open(c.Value, q.Get("state"), r.PathValue("provider"))
	if !ok {
		return bad("Sign-in expired. Start again.")
	}
	cookie(w, loginCookie, "", -1)
	if a.states.registered(ticket.State) {
		return bad("Sign-in was already used.")
	}
	code := q.Get("code")
	if code == "" || len(code) > 4096 {
		return bad("Sign-in was cancelled or expired.")
	}
	p, e := a.providers.providerFor(ticket.Provider, ticket.Instance)
	if e != nil {
		return e
	}
	v := url.Values{"grant_type": {"authorization_code"}, "client_id": {p.ID}, "client_secret": {p.Secret}, "code": {code}, "code_verifier": {ticket.Verifier}, "redirect_uri": {a.origin + "/auth/callback/" + ticket.Provider}}
	req, e := http.NewRequestWithContext(r.Context(), "POST", p.Token, strings.NewReader(v.Encode()))
	if e != nil {
		return e
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token struct {
		Access string `json:"access_token"`
		Type   string `json:"token_type"`
	}
	if e = a.fetch(req, &token, 65536); e != nil {
		return e
	}
	if token.Access == "" || token.Type != "" && !strings.EqualFold(token.Type, "bearer") {
		return unauthorized()
	}
	// The provider accepted a code bound to this ticket's PKCE verifier.
	// Reserve the state for this authenticated exchange before requesting userinfo.
	if !a.states.add(ticket.State, handshake{Expiry: time.Unix(ticket.Expires, 0)}) {
		return bad("Sign-in was already used or expired.")
	}
	req, e = http.NewRequestWithContext(r.Context(), "GET", p.Profile, nil)
	if e != nil {
		return e
	}
	req.Header.Set("Authorization", "Bearer "+token.Access)
	var profile struct{ Sub, ID string }
	if e = a.fetch(req, &profile, 131072); e != nil {
		return e
	}
	subject := profile.Sub
	if ticket.Provider == "mastodon" {
		subject = profile.ID
	}
	if subject == "" || len(subject) > 256 {
		return unauthorized()
	}
	if _, ok := a.states.take(ticket.State); !ok {
		return bad("Sign-in was already used or expired.")
	}
	var id int64
	e = a.db.QueryRowContext(r.Context(), "INSERT INTO accounts(issuer,subject) VALUES($1,$2) ON CONFLICT(issuer,subject) DO UPDATE SET subject=excluded.subject RETURNING id", p.Issuer, subject).Scan(&id)
	if e != nil {
		return e
	}
	t, e := a.issue(r.Context(), id, "session", "Browser", 7*24*time.Hour)
	if e != nil {
		return e
	}
	cookie(w, "__Host-groundlog", t, 7*86400)
	http.Redirect(w, r, "/settings", 303)
	return nil
}
