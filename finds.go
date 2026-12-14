package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

type find struct {
	ID        int64     `json:"id"`
	Username  string    `json:"username"`
	Substance string    `json:"substance"`
	Dose      string    `json:"dose"`
	Brand     string    `json:"brand"`
	Location  string    `json:"location"`
	Source    string    `json:"source"`
	HasPhoto  bool      `json:"hasPhoto"`
	Created   time.Time `json:"createdAt"`
	Latitude  *float64  `json:"latitude"`
	Longitude *float64  `json:"longitude"`
}
type fields struct {
	Substance string   `json:"substance"`
	Dose      string   `json:"dose"`
	Brand     string   `json:"brand"`
	Location  string   `json:"location"`
	Source    string   `json:"source"`
	Photo     *string  `json:"photo"`
	RequestID string   `json:"requestId"`
	Latitude  *float64 `json:"latitude"`
	Longitude *float64 `json:"longitude"`
}

var requestRx = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,80}$`)

func (f *fields) validate() error {
	for _, p := range []*string{&f.Substance, &f.Dose, &f.Brand, &f.Location, &f.Source} {
		if strings.ContainsFunc(*p, unicode.IsControl) {
			return bad("Fields must contain printable text.")
		}
		*p = strings.TrimSpace(*p)
		if utf8.RuneCountInString(*p) > 240 {
			return bad("Field exceeds 240 characters.")
		}
	}
	if f.Substance == "" {
		return bad("Enter a substance or choose Unknown.")
	}
	if (f.Latitude == nil) != (f.Longitude == nil) || f.Latitude != nil && (*f.Latitude < -90 || *f.Latitude > 90 || *f.Longitude < -180 || *f.Longitude > 180) {
		return bad("Send both latitude and longitude within valid ranges.")
	}
	if f.Source != "" {
		if _, e := publicURL(f.Source); e != nil {
			return bad("Invalid catalogue URL.")
		}
	}
	return nil
}
func cleanImage(s *string) ([]byte, error) {
	if s == nil || *s == "" {
		return nil, nil
	}
	raw, e := base64.StdEncoding.DecodeString(*s)
	if e != nil || len(raw) > 4<<20 {
		return nil, bad("Choose a JPEG or PNG under 4 MiB.")
	}
	cfg, _, e := image.DecodeConfig(bytes.NewReader(raw))
	if e != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 12000 || cfg.Height > 12000 || int64(cfg.Width)*int64(cfg.Height) > 12000000 {
		return nil, bad("Unsupported image size.")
	}
	im, _, e := image.Decode(bytes.NewReader(raw))
	if e != nil {
		return nil, bad("Invalid image.")
	}
	return scaledJPEG(im, 1600)
}

func scaledJPEG(im image.Image, limit int) ([]byte, error) {
	b := im.Bounds()
	width, height := b.Dx(), b.Dy()
	if m := max(width, height); m > limit {
		width = max(1, width*limit/m)
		height = max(1, height*limit/m)
	}
	out := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			r, g, bl, a := im.At(b.Min.X+x*b.Dx()/width, b.Min.Y+y*b.Dy()/height).RGBA()
			out.SetRGBA(x, y, color.RGBA{uint8((r + 65535 - a) >> 8), uint8((g + 65535 - a) >> 8), uint8((bl + 65535 - a) >> 8), 255})
		}
	}
	var buf bytes.Buffer
	e := jpeg.Encode(&buf, out, &jpeg.Options{Quality: 83})
	return buf.Bytes(), e
}

const columns = `f.id,a.username,f.substance,f.dose,f.brand,f.location,f.source,f.picture IS NOT NULL,f.created_at,f.latitude,f.longitude`
const visible = `NOT f.hidden AND NOT EXISTS(SELECT 1 FROM blocks WHERE owner_id=$1 AND blocked_id=f.account_id)`

type scanner interface{ Scan(...any) error }

func parseFind(row scanner) (find, error) {
	var f find
	e := row.Scan(&f.ID, &f.Username, &f.Substance, &f.Dose, &f.Brand, &f.Location, &f.Source, &f.HasPhoto, &f.Created, &f.Latitude, &f.Longitude)
	return f, e
}
func idOf(r *http.Request) (int64, error) {
	id, e := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if e != nil || id < 1 {
		return 0, bad("Invalid entry ID.")
	}
	return id, nil
}
func (a *app) list(w http.ResponseWriter, r *http.Request) error {
	v := r.URL.Query()
	before := int64(9223372036854775807)
	if x := v.Get("before"); x != "" {
		var e error
		before, e = strconv.ParseInt(x, 10, 64)
		if e != nil || before < 1 {
			return bad("Invalid cursor.")
		}
	}
	viewer, e := a.viewer(r)
	if e != nil {
		return e
	}
	mine := v.Get("mine") == "1"
	if mine && viewer == 0 {
		return unauthorized()
	}
	rows, e := a.db.QueryContext(r.Context(), "SELECT "+columns+" FROM finds f JOIN accounts a ON a.id=f.account_id WHERE "+visible+" AND f.id<$2 AND ($3=false OR f.picture IS NOT NULL) AND ($4=false OR f.account_id=$1) ORDER BY f.id DESC LIMIT 25", viewer, before, v.Get("photos") == "1", mine)
	if e != nil {
		return e
	}
	defer rows.Close()
	items := []find{}
	for rows.Next() {
		f, e := parseFind(rows)
		if e != nil {
			return e
		}
		items = append(items, f)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	return reply(w, items)
}
func (a *app) detail(w http.ResponseWriter, r *http.Request) error {
	id, e := idOf(r)
	if e != nil {
		return e
	}
	viewer, e := a.viewer(r)
	if e != nil {
		return e
	}
	f, e := parseFind(a.db.QueryRowContext(r.Context(), "SELECT "+columns+" FROM finds f JOIN accounts a ON a.id=f.account_id WHERE "+visible+" AND f.id=$2", viewer, id))
	if e != nil {
		return e
	}
	return reply(w, f)
}

// ponytail: one unpaginated response capped at the newest 5000 located finds; add a bounding-box query when maps outgrow it.
func (a *app) located(w http.ResponseWriter, r *http.Request) error {
	viewer, e := a.viewer(r)
	if e != nil {
		return e
	}
	rows, e := a.db.QueryContext(r.Context(), "SELECT "+columns+" FROM finds f JOIN accounts a ON a.id=f.account_id WHERE "+visible+" AND f.latitude IS NOT NULL ORDER BY f.id DESC LIMIT 5000", viewer)
	if e != nil {
		return e
	}
	defer rows.Close()
	items := []find{}
	for rows.Next() {
		f, e := parseFind(rows)
		if e != nil {
			return e
		}
		items = append(items, f)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	return reply(w, items)
}

var thumbnailWorkers = make(chan struct{}, 3)

func (a *app) photo(w http.ResponseWriter, r *http.Request) error {
	return a.servePhoto(w, r, false)
}

func (a *app) thumbnail(w http.ResponseWriter, r *http.Request) error {
	return a.servePhoto(w, r, true)
}

func (a *app) servePhoto(w http.ResponseWriter, r *http.Request, thumbnail bool) error {
	id, e := idOf(r)
	if e != nil {
		return e
	}
	viewer, e := a.viewer(r)
	if e != nil {
		return e
	}
	var b []byte
	var generate bool
	e = a.db.QueryRowContext(r.Context(), `SELECT CASE WHEN $3 THEN COALESCE(f.thumbnail, f.picture) ELSE f.picture END,
		$3 AND f.thumbnail IS NULL FROM finds f WHERE `+visible+` AND f.id=$2 AND f.picture IS NOT NULL`, viewer, id, thumbnail).Scan(&b, &generate)
	if e != nil {
		return e
	}
	if generate {
		b, e = a.makeThumbnail(r.Context(), id, b)
		if e != nil {
			return e
		}
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, e = w.Write(b)
	return e
}

func (a *app) makeThumbnail(ctx context.Context, id int64, picture []byte) ([]byte, error) {
	select {
	case thumbnailWorkers <- struct{}{}:
		defer func() { <-thumbnailWorkers }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	im, err := jpeg.Decode(bytes.NewReader(picture))
	if err != nil {
		return nil, err
	}
	preview := picture
	if max(im.Bounds().Dx(), im.Bounds().Dy()) > 500 {
		preview, err = scaledJPEG(im, 500)
		if err != nil {
			return nil, err
		}
	}
	// A concurrent replacement must not inherit the previous picture's thumbnail.
	_, err = a.db.ExecContext(ctx, `UPDATE finds SET thumbnail=$3 WHERE id=$1 AND picture=$2 AND thumbnail IS NULL`, id, picture, preview)
	return preview, err
}

// Slow uploads and CPU-intensive image work have separate budgets. Release the
// input reservation after the parsed request is admitted to the write pool.
var findWrites = make(chan struct{}, 3)
var findInputs = inputBudget{perOwner: make(map[int64]int)}

type inputBudget struct {
	mu       sync.Mutex
	active   int
	perOwner map[int64]int
}

func (b *inputBudget) admit(owner int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.active >= 16 || b.perOwner[owner] >= 4 {
		return nil, problem{429, "Too many uploads in progress. Retry shortly."}
	}
	b.active++
	b.perOwner[owner]++
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.active--
		b.perOwner[owner]--
		if b.perOwner[owner] == 0 {
			delete(b.perOwner, owner)
		}
	}, nil
}

func acquireWrite(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(300 * time.Millisecond)
	defer timer.Stop()
	select {
	case findWrites <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return problem{429, "Submissions are busy. Retry shortly."}
	}
}

// On success the caller owns one findWrites slot for its remaining work.
func readFind(w http.ResponseWriter, r *http.Request, owner int64, create bool) (fields, error) {
	var f fields
	release, err := findInputs.admit(owner)
	if err != nil {
		return f, err
	}
	defer release()
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(12 * time.Second)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return f, err
	}
	if err := read(r, &f, 6<<20); err != nil {
		return f, err
	}
	if err := f.validate(); err != nil {
		return f, err
	}
	if create && !requestRx.MatchString(f.RequestID) {
		return f, bad("A request ID is required.")
	}
	return f, acquireWrite(r.Context())
}

func (a *app) namedAccount(r *http.Request) (account, error) {
	u, err := a.identity(r, false)
	if err == nil && u.Username == "" {
		err = bad("Choose your username in Settings.")
	}
	return u, err
}

func (a *app) writeFind(w http.ResponseWriter, r *http.Request, create bool) error {
	u, err := a.namedAccount(r)
	if err != nil {
		return err
	}
	var id int64
	if !create {
		id, err = idOf(r)
		if err != nil {
			return err
		}
	}
	f, err := readFind(w, r, u.ID, create)
	if err != nil {
		return err
	}
	defer func() { <-findWrites }()
	if create {
		id, err = a.insertFind(r.Context(), u.ID, &f)
	} else {
		err = a.patchFind(r.Context(), u.ID, id, &f)
	}
	if err != nil {
		return err
	}
	return reply(w, map[string]int64{"id": id})
}

func (a *app) patchFind(ctx context.Context, owner, id int64, f *fields) error {
	if f.Photo != nil && *f.Photo != "" {
		// Charge an authorized replacement before decoding, including an invalid
		// image. The final UPDATE rechecks ownership and moderation visibility.
		if err := a.reservePhotoReplacement(ctx, owner, id); err != nil {
			return err
		}
	}
	img, err := cleanImage(f.Photo)
	if err != nil {
		return err
	}
	return a.db.QueryRowContext(ctx, `
        WITH next AS (
            -- Clients that omit coordinates keep them while the location text is unchanged.
            SELECT CASE WHEN $10::float8 IS NOT NULL THEN $10::float8 WHEN location=$6 THEN latitude END AS lat,
                   CASE WHEN $10::float8 IS NOT NULL THEN $11::float8 WHEN location=$6 THEN longitude END AS lon
            FROM finds WHERE id=$1
        )
        UPDATE finds SET substance=$3,dose=$4,brand=$5,location=$6,source=$7,
            picture=CASE WHEN $8 THEN $9::bytea ELSE picture END,
            thumbnail=CASE WHEN $8 THEN NULL ELSE thumbnail END,
            latitude=next.lat, longitude=next.lon, geocode_pending=($6<>'' AND next.lat IS NULL)
        FROM next WHERE id=$1 AND account_id=$2 AND NOT hidden RETURNING id`,
		id, owner, f.Substance, f.Dose, f.Brand, f.Location, f.Source, f.Photo != nil, img, f.Latitude, f.Longitude).Scan(&id)
}

func (a *app) reservePhotoReplacement(ctx context.Context, owner, id int64) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var authorized int64
	err = tx.QueryRowContext(ctx, `SELECT a.id FROM accounts a JOIN finds f ON f.account_id=a.id
        WHERE a.id=$1 AND f.id=$2 AND NOT f.hidden FOR UPDATE OF a`, owner, id).Scan(&authorized)
	if err != nil {
		return err
	}
	if err = reserveWrite(ctx, tx, owner, "photo", a.maxPhotoReplacementsPerHour); err != nil {
		return err
	}
	return tx.Commit()
}

// Call with the account row locked. History survives deletion of a find and
// concurrent application instances observe the same rolling-hour allowance.
func reserveWrite(ctx context.Context, tx *sql.Tx, owner int64, kind string, limit int) error {
	if limit <= 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM find_write_events WHERE account_id=$1 AND occurred_at <= now() - interval '1 hour'", owner); err != nil {
		return err
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM find_write_events WHERE account_id=$1 AND kind=$2", owner, kind).Scan(&count); err != nil {
		return err
	}
	if count >= limit {
		return problem{429, "Hourly write limit reached. Try again later."}
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO find_write_events(account_id,kind) VALUES($1,$2)", owner, kind)
	return err
}

// A per-account lock makes both idempotency and the hourly storage budget
// consistent across concurrent posts and multiple application instances.
func (a *app) insertFind(ctx context.Context, owner int64, f *fields) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	// Cancel pool/row-lock waits with the caller. After quota and ownership
	// checks, finish admitted image processing under a bounded server deadline:
	// a lost connection cannot undo the charge or create a duplicate on retry.
	work, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	stopDisconnect := context.AfterFunc(ctx, cancel)
	defer stopDisconnect()
	tx, err := a.db.BeginTx(work, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	if err = tx.QueryRowContext(work, "SELECT id FROM accounts WHERE id=$1 FOR UPDATE", owner).Scan(&id); err != nil {
		return 0, err
	}
	err = tx.QueryRowContext(work, "SELECT id FROM finds WHERE account_id=$1 AND request_id=$2", owner, f.RequestID).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if err = reserveWrite(work, tx, owner, "create", a.maxFindsPerHour); err != nil {
		return 0, err
	}
	if !stopDisconnect() || ctx.Err() != nil {
		return 0, ctx.Err()
	}
	img, imageErr := cleanImage(f.Photo)
	if imageErr != nil {
		// Validation ran against this allowance. Commit the event on its own;
		// there is no find or idempotency result to publish for an invalid picture.
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		return 0, imageErr
	}
	err = tx.QueryRowContext(work, `
  INSERT INTO finds(account_id,request_id,substance,dose,brand,location,source,picture,latitude,longitude,geocode_pending)
  VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$6<>'' AND $9::float8 IS NULL) RETURNING id`,
		owner, f.RequestID, f.Substance, f.Dose, f.Brand, f.Location, f.Source, img, f.Latitude, f.Longitude).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}
func (a *app) create(w http.ResponseWriter, r *http.Request) error { return a.writeFind(w, r, true) }
func (a *app) update(w http.ResponseWriter, r *http.Request) error { return a.writeFind(w, r, false) }
func (a *app) remove(w http.ResponseWriter, r *http.Request) error {
	u, e := a.identity(r, false)
	if e != nil {
		return e
	}
	id, e := idOf(r)
	if e != nil {
		return e
	}
	res, e := a.db.ExecContext(r.Context(), "DELETE FROM finds WHERE id=$1 AND account_id=$2", id, u.ID)
	if e != nil {
		return e
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	w.WriteHeader(204)
	return nil
}
func (a *app) report(w http.ResponseWriter, r *http.Request) error {
	u, e := a.namedAccount(r)
	if e != nil {
		return e
	}
	id, e := idOf(r)
	if e != nil {
		return e
	}
	e = a.db.QueryRowContext(r.Context(), `
        WITH target AS (
            SELECT id FROM finds WHERE id=$2 AND account_id <> $1 AND NOT hidden FOR SHARE
        ), recorded AS (
            INSERT INTO reports(find_id,account_id) SELECT id,$1 FROM target ON CONFLICT DO NOTHING
        )
        SELECT id FROM target`, u.ID, id).Scan(&id)
	if e == nil {
		w.WriteHeader(204)
	}
	return e
}
func (a *app) block(w http.ResponseWriter, r *http.Request) error {
	u, e := a.namedAccount(r)
	if e != nil {
		return e
	}
	var b struct{ Username string }
	if e = read(r, &b, 512); e != nil {
		return e
	}
	if !usernameRx.MatchString(b.Username) {
		return bad("Invalid username.")
	}
	if b.Username == u.Username {
		return bad("Choose a different user.")
	}
	_, e = a.db.ExecContext(r.Context(), "INSERT INTO blocks SELECT $1,id FROM accounts WHERE username=$2 ON CONFLICT DO NOTHING", u.ID, b.Username)
	if e == nil {
		w.WriteHeader(204)
	}
	return e
}
