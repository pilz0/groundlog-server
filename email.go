package main

import (
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/url"
	"os"
	"strings"
	"time"
)

// Passwordless sign-in: an emailed single-use link creates or opens the
// account identified by that address.
type mailer struct {
	addr, host, from string
	implicitTLS      bool
	auth             smtp.Auth
}

func configuredMailer() (*mailer, error) {
	raw, from := os.Getenv("SMTP_URL"), os.Getenv("MAIL_FROM")
	if raw == "" && from == "" {
		return nil, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "smtp" && u.Scheme != "smtps") || u.Hostname() == "" {
		return nil, errors.New("SMTP_URL must look like smtps://user:password@mail.example.org:465")
	}
	if a, err := mail.ParseAddress(from); err != nil || a.Address != from {
		return nil, errors.New("MAIL_FROM must be a bare email address")
	}
	m := &mailer{host: u.Hostname(), from: from, implicitTLS: u.Scheme == "smtps"}
	port := u.Port()
	if port == "" {
		port = map[bool]string{true: "465", false: "587"}[m.implicitTLS]
	}
	m.addr = net.JoinHostPort(m.host, port)
	if u.User != nil {
		pass, _ := u.User.Password()
		m.auth = smtp.PlainAuth("", u.User.Username(), pass, m.host)
	}
	return m, nil
}

func (m *mailer) send(to, subject, body string) error {
	conn, err := net.DialTimeout("tcp", m.addr, 10*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	if m.implicitTLS {
		conn = tls.Client(conn, &tls.Config{ServerName: m.host})
	}
	c, err := smtp.NewClient(conn, m.host)
	if err != nil {
		return err
	}
	if ok, _ := c.Extension("STARTTLS"); ok && !m.implicitTLS {
		if err = c.StartTLS(&tls.Config{ServerName: m.host}); err != nil {
			return err
		}
	}
	// PlainAuth refuses to send credentials without TLS except to localhost.
	if m.auth != nil {
		if err = c.Auth(m.auth); err != nil {
			return err
		}
	}
	if err = c.Mail(m.from); err != nil {
		return err
	}
	if err = c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s",
		m.from, to, subject, time.Now().Format(time.RFC1123Z), strings.ReplaceAll(body, "\n", "\r\n"))
	if _, err = w.Write([]byte(msg)); err != nil {
		return err
	}
	if err = w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// normalizedEmail accepts only a bare address, which also rules out header injection.
func normalizedEmail(s string) (string, bool) {
	s = strings.TrimSpace(s)
	a, err := mail.ParseAddress(s)
	if err != nil || a.Address != s || len(s) > 254 || !strings.Contains(s, "@") {
		return "", false
	}
	return strings.ToLower(s), true
}

const magicLinkLifetime = 15 * time.Minute

func (a *app) emailLink(w http.ResponseWriter, r *http.Request) error {
	if a.mail == nil {
		return problem{503, "Email sign-in is not configured on this server."}
	}
	var b struct{ Email string }
	if err := read(r, &b, 1024); err != nil {
		return err
	}
	email, ok := normalizedEmail(b.Email)
	if !ok {
		return bad("Enter a valid email address.")
	}
	if _, err := a.db.ExecContext(r.Context(), "DELETE FROM magic_links WHERE expires_at <= now()"); err != nil {
		return err
	}
	// ponytail: per-address limit only; add a per-client limit if the endpoint is abused for mail volume.
	var recent int
	if err := a.db.QueryRowContext(r.Context(), "SELECT count(*) FROM magic_links WHERE email=$1 AND created_at > now() - interval '15 minutes'", email).Scan(&recent); err != nil {
		return err
	}
	if recent >= 3 {
		return problem{429, "A sign-in link was sent recently. Check your inbox or try again later."}
	}
	token := secret()
	if _, err := a.db.ExecContext(r.Context(), "INSERT INTO magic_links(digest,email,expires_at) VALUES($1,$2,$3)", hash(token), email, time.Now().Add(magicLinkLifetime)); err != nil {
		return err
	}
	body := "Open this link within 15 minutes to sign in to Groundlog. A new account is created on first use.\n\n" +
		a.origin + "/login?token=" + token + "\n\nIf you did not request this email, ignore it."
	if err := a.mail.send(email, "Your Groundlog sign-in link", body); err != nil {
		_, _ = a.db.ExecContext(r.Context(), "DELETE FROM magic_links WHERE digest=$1", hash(token))
		return problem{502, "Could not send the sign-in email."}
	}
	w.WriteHeader(204)
	return nil
}

// Verification is a POST from the /login page so that mail scanners which
// prefetch links cannot consume the token.
func (a *app) emailVerify(w http.ResponseWriter, r *http.Request) error {
	var b struct{ Token string }
	if err := read(r, &b, 512); err != nil {
		return err
	}
	if len(b.Token) != 43 {
		return bad("This sign-in link is invalid or expired.")
	}
	var email string
	err := a.db.QueryRowContext(r.Context(), "DELETE FROM magic_links WHERE digest=$1 AND expires_at > now() RETURNING email", hash(b.Token)).Scan(&email)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return bad("This sign-in link is invalid or expired.")
		}
		return err
	}
	var id int64
	if err = a.db.QueryRowContext(r.Context(), "INSERT INTO accounts(issuer,subject) VALUES('email',$1) ON CONFLICT(issuer,subject) DO UPDATE SET subject=excluded.subject RETURNING id", email).Scan(&id); err != nil {
		return err
	}
	t, err := a.issue(r.Context(), id, "session", "Browser", 7*24*time.Hour)
	if err != nil {
		return err
	}
	cookie(w, "__Host-groundlog", t, 7*86400)
	w.WriteHeader(204)
	return nil
}
