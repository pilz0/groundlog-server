package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed schema.sql openapi.json web/*
var assets embed.FS

type app struct {
	db                          *sql.DB
	providers                   signIns
	maxFindsPerHour             int
	maxPhotoReplacementsPerHour int
	origin                      string
	client                      *http.Client
	catalogue                   *catalogue
	states                      *loginStates
	origins                     map[string]bool
	geocoder                    string
	mail                        *mailer
	mapsKey                     string
}
type account struct {
	ID       int64
	Username string
}
type handler func(http.ResponseWriter, *http.Request) error
type problem struct {
	code    int
	message string
}

func (p problem) Error() string { return p.message }
func bad(s string) error        { return problem{400, s} }
func unauthorized() error       { return problem{401, "Sign in to continue."} }
func endpoint(fn handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			code, msg := 500, "The request could not be completed."
			var p problem
			if errors.As(err, &p) {
				code, msg = p.code, p.message
			} else if errors.Is(err, sql.ErrNoRows) {
				code, msg = 404, "Entry not found."
			} else {
				log.Printf("request failed: %s %T", r.Pattern, err)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
		}
	}
}
func reply(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}
func read(r *http.Request, v any, limit int64) error {
	if r.ContentLength > limit {
		return problem{http.StatusRequestEntityTooLarge, "Request is too large."}
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return problem{http.StatusRequestTimeout, "Request body timed out."}
	}
	if err != nil {
		return bad("Could not read the request body.")
	}
	if int64(len(body)) > limit {
		return problem{http.StatusRequestEntityTooLarge, "Request is too large."}
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if dec.Decode(v) != nil || dec.Decode(&struct{}{}) != io.EOF {
		return bad("Invalid JSON request.")
	}
	return nil
}
func secret() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
func hash(s string) []byte { h := sha256.Sum256([]byte(s)); return h[:] }
func (a *app) identity(r *http.Request, sessionOnly bool) (account, error) {
	var u account
	var token, kind, username string
	if r.Header.Get("Authorization") != "" {
		user, pwd, ok := r.BasicAuth()
		if !ok || sessionOnly || !usernameRx.MatchString(user) {
			return u, unauthorized()
		}
		username, token, kind = user, pwd, "device"
	} else if c, e := r.Cookie("__Host-groundlog"); e == nil {
		token, kind = c.Value, "session"
	}
	if len(token) != 43 {
		return u, unauthorized()
	}
	err := a.db.QueryRowContext(r.Context(), `SELECT a.id,coalesce(a.username,'') FROM accounts a JOIN credentials c ON c.account_id=a.id WHERE c.digest=$1 AND c.kind=$2 AND c.expires_at>now() AND ($2='session' OR a.username=$3)`, hash(token), kind, username).Scan(&u.ID, &u.Username)
	if errors.Is(err, sql.ErrNoRows) {
		return u, unauthorized()
	}
	return u, err
}

// An expired session cookie may still accompany a public read. A client
// supplying an explicit device credential must learn whether it is valid.
func (a *app) viewer(r *http.Request) (int64, error) {
	u, err := a.identity(r, false)
	var fail problem
	if r.Header.Get("Authorization") == "" && errors.As(err, &fail) && fail.code == http.StatusUnauthorized {
		return 0, nil
	}
	return u.ID, err
}
func (a *app) issue(ctx context.Context, id int64, kind, name string, ttl time.Duration) (string, error) {
	// The account row serializes issuance and active-token limits across replicas.
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var owner int64
	if err = tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=$1 FOR UPDATE", id).Scan(&owner); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM credentials WHERE account_id=$1 AND expires_at <= now()", id); err != nil {
		return "", err
	}
	if kind == "device" {
		var count int
		if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM credentials WHERE account_id=$1 AND kind='device'", id).Scan(&count); err != nil {
			return "", err
		}
		if count >= 64 {
			return "", problem{409, "Revoke an unused device token before adding another."}
		}
	} else {
		// Retain the newest sessions when the same account signs in repeatedly.
		if _, err = tx.ExecContext(ctx, "DELETE FROM credentials WHERE digest IN (SELECT digest FROM credentials WHERE account_id=$1 AND kind='session' ORDER BY created_at DESC OFFSET 31)", id); err != nil {
			return "", err
		}
	}
	token := secret()
	if _, err = tx.ExecContext(ctx, "INSERT INTO credentials(digest,account_id,kind,name,expires_at) VALUES($1,$2,$3,$4,$5)", hash(token), id, kind, name, time.Now().Add(ttl)); err != nil {
		return "", err
	}
	return token, tx.Commit()
}

var usernameRx = regexp.MustCompile("^[a-z0-9_]{3,30}$")
var findPath = regexp.MustCompile(`^/finds/[0-9]+$`)

func (a *app) routes() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /openapi.json", func(w http.ResponseWriter, _ *http.Request) {
		contract, _ := assets.ReadFile("openapi.json")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(contract)
	})
	m.HandleFunc("GET /v1/providers", endpoint(a.availableProviders))
	m.HandleFunc("GET /v1/finds", endpoint(a.list))
	m.HandleFunc("POST /v1/finds", endpoint(a.create))
	m.HandleFunc("GET /v1/map", endpoint(a.located))
	m.HandleFunc("GET /v1/finds/{id}", endpoint(a.detail))
	m.HandleFunc("PATCH /v1/finds/{id}", endpoint(a.update))
	m.HandleFunc("DELETE /v1/finds/{id}", endpoint(a.remove))
	m.HandleFunc("GET /v1/finds/{id}/photo", endpoint(a.photo))
	m.HandleFunc("GET /v1/finds/{id}/thumbnail", endpoint(a.thumbnail))
	m.HandleFunc("POST /v1/finds/{id}/report", endpoint(a.report))
	m.HandleFunc("POST /v1/blocks", endpoint(a.block))
	m.HandleFunc("GET /v1/substances", endpoint(a.search))
	m.HandleFunc("GET /v1/me", endpoint(a.me))
	m.HandleFunc("POST /account/name", endpoint(a.name))
	m.HandleFunc("GET /account/tokens", endpoint(a.tokens))
	m.HandleFunc("POST /account/tokens", endpoint(a.token))
	m.HandleFunc("DELETE /account/tokens/{digest}", endpoint(a.revoke))
	m.HandleFunc("POST /account/logout", endpoint(a.logout))
	m.HandleFunc("DELETE /account", endpoint(a.deleteAccount))
	m.HandleFunc("POST /auth/email", endpoint(a.emailLink))
	m.HandleFunc("POST /auth/email/verify", endpoint(a.emailVerify))
	m.HandleFunc("GET /auth/{provider}", endpoint(a.login))
	m.HandleFunc("GET /auth/callback/{provider}", endpoint(a.callback))
	m.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		file := "index.html"
		switch p {
		case "/app.js":
			file = "app.js"
		case "/style.css":
			file = "style.css"
		case "/", "/new", "/settings", "/mine", "/map", "/login":
		default:
			if !findPath.MatchString(p) {
				http.NotFound(w, r)
				return
			}
		}
		b, _ := assets.ReadFile("web/" + file)
		types := map[string]string{"index.html": "text/html; charset=utf-8", "app.js": "text/javascript", "style.css": "text/css"}
		w.Header().Set("Content-Type", types[file])
		_, _ = w.Write(b)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		h.Set("Cache-Control", "no-store")
		if r.URL.Path == "/map" && a.mapsKey != "" {
			// Google Maps JavaScript API allowlist, applied only to the map page.
			h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self' https://*.googleapis.com https://*.gstatic.com *.google.com https://*.ggpht.com *.googleusercontent.com blob:; style-src 'self' 'unsafe-inline' https://fonts.googleapis.com; img-src 'self' https: data: blob:; font-src https://fonts.gstatic.com; frame-src *.google.com; worker-src blob:; connect-src 'self' https: data: blob:; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		} else {
			h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' https: blob:; connect-src 'self' https:; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		}
		origin := r.Header.Get("Origin")
		if origin != "" && origin != a.origin {
			if !a.origins[origin] || !strings.HasPrefix(r.URL.Path, "/v1/") {
				rejectOrigin(w)
				return
			}
			h.Set("Access-Control-Allow-Origin", origin)
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
		}
		if r.Method == "OPTIONS" {
			w.WriteHeader(204)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" {
			_, cookieErr := r.Cookie("__Host-groundlog")
			// Email sign-in posts are same-origin only: no login CSRF and no third-party mail triggering.
			if (strings.HasPrefix(r.URL.Path, "/account") || strings.HasPrefix(r.URL.Path, "/auth/") || cookieErr == nil) && origin != a.origin {
				rejectOrigin(w)
				return
			}
		}
		m.ServeHTTP(w, r)
	})
}
func rejectOrigin(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "Origin denied."})
}

func hourlyLimit(key string, fallback int) int {
	setting := os.Getenv(key)
	if setting == "" {
		return fallback
	}
	n, err := strconv.Atoi(setting)
	if err != nil || n < 1 || n > 100000 {
		log.Fatalf("%s must be between 1 and 100000", key)
	}
	return n
}

func main() {
	origin := strings.TrimRight(os.Getenv("PUBLIC_URL"), "/")
	u, e := url.Parse(origin)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.ForceQuery || u.Path != "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		log.Fatal("Set PUBLIC_URL to the external HTTPS origin")
	}
	db, e := sql.Open("postgres", os.Getenv("DATABASE_URL"))
	if e != nil {
		log.Fatal(e)
	}
	defer db.Close()
	db.SetMaxOpenConns(12)
	db.SetMaxIdleConns(4)
	schema, _ := assets.ReadFile("schema.sql")
	initCtx, cancelInit := context.WithTimeout(context.Background(), 20*time.Second)
	_, e = db.ExecContext(initCtx, string(schema))
	cancelInit()
	if e != nil {
		log.Fatal("Database initialization failed. Check DATABASE_URL, database availability and permissions.")
	}
	providers, e := configuredSignIns()
	if e != nil {
		log.Fatal(e)
	}
	mailer, e := configuredMailer()
	if e != nil {
		log.Fatal(e)
	}
	maxFindsPerHour := hourlyLimit("MAX_FINDS_PER_HOUR", 120)
	maxPhotosPerHour := hourlyLimit("MAX_PHOTO_REPLACEMENTS_PER_HOUR", 60)
	a := &app{db: db, maxFindsPerHour: maxFindsPerHour, maxPhotoReplacementsPerHour: maxPhotosPerHour, providers: providers, origin: origin, client: publicClient(providers), catalogue: newCatalogue(), states: newStates(), origins: map[string]bool{}, geocoder: nominatim, mail: mailer, mapsKey: os.Getenv("GOOGLE_MAPS_API_KEY")}
	for _, o := range strings.Split(os.Getenv("WEB_ORIGINS"), ",") {
		o = strings.TrimSpace(o)
		if o == "" {
			continue
		}
		uri, err := url.Parse(o)
		if err != nil || uri.Scheme != "https" || uri.Hostname() == "" || uri.User != nil || uri.Path != "" || uri.RawQuery != "" || uri.ForceQuery || uri.Fragment != "" {
			log.Fatal("WEB_ORIGINS must contain only HTTPS origins")
		}
		a.origins[o] = true
	}
	addr := os.Getenv("LISTEN")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	srv := http.Server{Addr: addr, Handler: a.routes(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 25 * time.Second, WriteTimeout: 40 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	go a.maintainWriteHistory(ctx)
	go a.geocodePending(ctx)
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	fmt.Println("Groundlog listening on", addr)
	if e := srv.ListenAndServe(); !errors.Is(e, http.ErrServerClosed) {
		log.Fatal(e)
	}
}
