package main

import (
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lib/pq"
)

func (a *app) me(w http.ResponseWriter, r *http.Request) error {
	u, e := a.identity(r, false)
	if e != nil {
		return e
	}
	return reply(w, map[string]string{"username": u.Username})
}
func (a *app) name(w http.ResponseWriter, r *http.Request) error {
	u, e := a.identity(r, true)
	if e != nil {
		return e
	}
	var b struct{ Username string }
	if e = read(r, &b, 512); e != nil {
		return e
	}
	if !usernameRx.MatchString(b.Username) {
		return bad("Use 3–30 lowercase letters, digits or underscores.")
	}
	res, e := a.db.ExecContext(r.Context(), "UPDATE accounts SET username=$1 WHERE id=$2 AND username IS NULL", b.Username, u.ID)
	if e != nil {
		var pg *pq.Error
		if errors.As(e, &pg) && pg.Code == "23505" {
			return problem{409, "Username unavailable."}
		}
		return e
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return bad("Username already set.")
	}
	w.WriteHeader(204)
	return nil
}
func (a *app) token(w http.ResponseWriter, r *http.Request) error {
	u, e := a.identity(r, true)
	if e != nil {
		return e
	}
	if u.Username == "" {
		return bad("Set a username first.")
	}
	var b struct{ Name string }
	if e = read(r, &b, 1024); e != nil {
		return e
	}
	if strings.ContainsFunc(b.Name, unicode.IsControl) {
		return bad("Enter a printable device name.")
	}
	b.Name = strings.TrimSpace(b.Name)
	if b.Name == "" || utf8.RuneCountInString(b.Name) > 60 {
		return bad("Enter a device name up to 60 characters.")
	}
	t, e := a.issue(r.Context(), u.ID, "device", b.Name, 365*24*time.Hour)
	if e != nil {
		return e
	}
	return reply(w, map[string]string{"token": t, "username": u.Username})
}
func (a *app) tokens(w http.ResponseWriter, r *http.Request) error {
	u, e := a.identity(r, true)
	if e != nil {
		return e
	}
	rows, e := a.db.QueryContext(r.Context(), "SELECT encode(digest,'hex'),name FROM credentials WHERE account_id=$1 AND kind='device' AND expires_at>now() ORDER BY created_at", u.ID)
	if e != nil {
		return e
	}
	defer rows.Close()
	all := []map[string]string{}
	for rows.Next() {
		var id, n string
		if e = rows.Scan(&id, &n); e != nil {
			return e
		}
		all = append(all, map[string]string{"id": id, "name": n})
	}
	if e = rows.Err(); e != nil {
		return e
	}
	return reply(w, all)
}

var digestRx = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (a *app) revoke(w http.ResponseWriter, r *http.Request) error {
	u, e := a.identity(r, true)
	if e != nil {
		return e
	}
	encoded := r.PathValue("digest")
	if !digestRx.MatchString(encoded) {
		return bad("Invalid token identifier.")
	}
	digest, err := hex.DecodeString(encoded)
	if err != nil {
		return bad("Invalid token identifier.")
	}
	_, e = a.db.ExecContext(r.Context(), "DELETE FROM credentials WHERE digest=$1 AND account_id=$2 AND kind='device'", digest, u.ID)
	if e == nil {
		w.WriteHeader(204)
	}
	return e
}
func (a *app) logout(w http.ResponseWriter, r *http.Request) error {
	if c, e := r.Cookie("__Host-groundlog"); e == nil {
		_, e = a.db.ExecContext(r.Context(), "DELETE FROM credentials WHERE digest=$1 AND kind='session'", hash(c.Value))
		if e != nil {
			return e
		}
	}
	cookie(w, "__Host-groundlog", "", -1)
	w.WriteHeader(204)
	return nil
}
func (a *app) deleteAccount(w http.ResponseWriter, r *http.Request) error {
	u, e := a.identity(r, true)
	if e != nil {
		return e
	}
	_, e = a.db.ExecContext(r.Context(), "DELETE FROM accounts WHERE id=$1", u.ID)
	if e == nil {
		cookie(w, "__Host-groundlog", "", -1)
		w.WriteHeader(204)
	}
	return e
}
