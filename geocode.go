package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const nominatim = "https://nominatim.openstreetmap.org"

// geocode resolves free-text location to coordinates. A nil result means no match.
func (a *app) geocode(ctx context.Context, place string) (*float64, *float64, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	q := url.Values{"q": {place}, "format": {"jsonv2"}, "limit": {"1"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.geocoder+"/search?"+q.Encode(), nil)
	if err != nil {
		return nil, nil, err
	}
	// Nominatim's usage policy requires an identifying User-Agent.
	req.Header.Set("User-Agent", "Groundlog/1.0 (+"+a.origin+")")
	var hits []struct{ Lat, Lon string }
	if err = a.fetch(req, &hits, 65536); err != nil || len(hits) == 0 {
		return nil, nil, err
	}
	lat, e1 := strconv.ParseFloat(hits[0].Lat, 64)
	lon, e2 := strconv.ParseFloat(hits[0].Lon, 64)
	if e1 != nil || e2 != nil || lat < -90 || lat > 90 || lon < -180 || lon > 180 {
		return nil, nil, nil
	}
	return &lat, &lon, nil
}

// geocodePending works through finds whose text location has no coordinates,
// including entries created before coordinates existed and website posts.
func (a *app) geocodePending(ctx context.Context) {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		delay := 1100 * time.Millisecond // Nominatim allows one request per second.
		var id int64
		var place string
		err := a.db.QueryRowContext(ctx, "SELECT id,location FROM finds WHERE geocode_pending ORDER BY id LIMIT 1").Scan(&id, &place)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
				log.Printf("geocode queue failed: %T", err)
			}
			timer.Reset(time.Minute)
			continue
		}
		lat, lon, err := a.geocode(ctx, place)
		if err != nil {
			delay = 5 * time.Minute
		} else if _, err = a.db.ExecContext(ctx, "UPDATE finds SET latitude=$3,longitude=$4,geocode_pending=false WHERE id=$1 AND location=$2 AND geocode_pending", id, place, lat, lon); err != nil && ctx.Err() == nil {
			log.Printf("geocode update failed: %T", err)
			delay = time.Minute
		}
		timer.Reset(delay)
	}
}
