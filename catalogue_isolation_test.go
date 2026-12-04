package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// A client navigates away while an ordinary index download is in progress.
// Its replacement shares the same download, with an independent timeout.
func TestCancelledLookupLeavesSharedRefreshRunning(t *testing.T) {
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	var calls atomic.Int32
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		started <- r.Context()
		select {
		case <-r.Context().Done():
			return nil, r.Context().Err()
		case <-release:
			return jsonResponse(`{"Entries":[{"Title":"Caffeine"}]}`), nil
		}
	})}
	a := app{catalogue: newCatalogue(), client: client}
	original, leave := context.WithCancel(t.Context())
	defer leave()
	first := make(chan error, 1)
	go func() { _, err := a.indexFor(original, defaultCatalogue); first <- err }()
	var upstream context.Context
	select {
	case upstream = <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request did not start")
	}
	deadline, ok := upstream.Deadline()
	if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 10*time.Second {
		t.Fatal("shared refresh lacks the expected independent deadline")
	}
	leave()
	select {
	case err := <-first:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("initiator received %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled caller still waiting")
	}
	if err := upstream.Err(); err != nil {
		t.Fatalf("upstream cancelled with caller: %v", err)
	}
	close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	entries, err := a.indexFor(ctx, defaultCatalogue)
	if err != nil || len(entries) != 1 || entries[0].title != "Caffeine" || calls.Load() != 1 {
		t.Fatalf("subsequent lookup lost shared result: %v, %d calls", err, calls.Load())
	}
}

func TestDefaultCatalogueHasAReservedRefreshSlot(t *testing.T) {
	c := newCatalogue()
	for i := range maxCustomRefreshes {
		c.active[fmt.Sprintf("https://mirror-%d.example", i)] = &indexRefresh{done: make(chan struct{})}
	}
	var calls atomic.Int32
	a := app{catalogue: c, client: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.String() != defaultCatalogue+"/api/index/substance" {
			return nil, errors.New("unexpected source")
		}
		return jsonResponse(`{"Entries":[{"Title":"Caffeine"}]}`), nil
	})}}
	_, err := a.indexFor(t.Context(), "https://another.example")
	var unavailable problem
	if !errors.As(err, &unavailable) || unavailable.code != http.StatusTooManyRequests {
		t.Fatalf("expected custom source concurrency limit, got %v", err)
	}
	entries, err := a.indexFor(t.Context(), defaultCatalogue)
	if err != nil || len(entries) != 1 || calls.Load() != 1 {
		t.Fatalf("default source could not refresh: %v", err)
	}
}

func TestCustomEvictionPreservesDefaultAndPrefersUnusableEntries(t *testing.T) {
	now := time.Now()
	c := newCatalogue()
	healthy := catalogueEntries{{title: "Example", names: []string{"example"}}}
	c.data[defaultCatalogue] = index{entries: healthy, refreshAfter: now.Add(-time.Hour)}
	for i := range maxCustomCatalogues - 1 {
		c.data[fmt.Sprintf("https://mirror-%d.example", i)] = index{entries: healthy, refreshAfter: now}
	}
	const unavailable = "https://unavailable.example"
	c.data[unavailable] = index{refreshAfter: now.Add(time.Hour)}
	a := app{catalogue: c, client: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return jsonResponse(`{"Entries":[{"Title":"New source"}]}`), nil
	})}}
	if _, err := a.indexFor(t.Context(), "https://new.example"); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.data[defaultCatalogue].entries == nil {
		t.Fatal("default catalogue was evicted")
	}
	if _, found := c.data[unavailable]; found {
		t.Fatal("unusable custom entry retained over a healthy index")
	}
	if size := len(c.data); size != maxCustomCatalogues+1 {
		t.Fatalf("unexpected cache size %d", size)
	}
}

func TestCatalogueURLAliasesAndUnicodeLimits(t *testing.T) {
	for _, source := range []string{"", "https://ANODYNE.WIKI:443/", "https://anodyne.wiki./"} {
		normalized, err := catalogueSource(source)
		if err != nil || normalized != defaultCatalogue {
			t.Fatalf("%q normalized to %q, %v", source, normalized, err)
		}
	}
	const prefix = "https://mirror.example/"
	atLimit := prefix + strings.Repeat("界", 240-len(prefix))
	if _, err := catalogueSource(atLimit); err != nil {
		t.Fatalf("240-character URL refused: %v", err)
	}
	if _, err := catalogueSource(atLimit + "界"); err == nil {
		t.Fatal("overlong URL accepted")
	}
	query := strings.Repeat("界", 120)
	c := newCatalogue()
	c.data[defaultCatalogue] = index{refreshAfter: time.Now().Add(time.Hour), entries: catalogueEntries{{title: query, names: []string{query}}}}
	a := app{catalogue: c}
	for _, tc := range []struct {
		q    string
		want int
	}{{"界", 0}, {"界界", 1}, {query, 1}, {query + "界", 0}} {
		r := httptest.NewRequest(http.MethodGet, "/v1/substances?"+url.Values{"q": {tc.q}, "source": {"https://anodyne.wiki:443/"}}.Encode(), nil)
		w := httptest.NewRecorder()
		if err := a.search(w, r); err != nil {
			t.Fatal(err)
		}
		var names []string
		if err := json.Unmarshal(w.Body.Bytes(), &names); err != nil || len(names) != tc.want {
			t.Fatalf("query length %d: wanted %d result(s), got %v", utf8.RuneCountInString(tc.q), tc.want, names)
		}
	}
}

func TestCatalogueSuggestionsFitFindFields(t *testing.T) {
	// This Japanese personal/place-name spelling includes a four-byte scalar.
	atLimit := strings.Repeat("𠮷野", 120)
	tooLong := strings.Repeat("é", 241)
	raw, err := json.Marshal([]map[string]string{{"Title": "Caféine"}, {"Title": atLimit}, {"Title": tooLong}})
	if err != nil {
		t.Fatal(err)
	}
	var entries catalogueEntries
	if err = json.Unmarshal(raw, &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].title != "Caféine" || entries[1].title != atLimit {
		t.Fatal("suggestions do not respect the 240-scalar find field bound")
	}
	for _, entry := range entries {
		f := fields{Substance: entry.title}
		if err := f.validate(); err != nil {
			t.Fatalf("suggested title cannot be posted: %v", err)
		}
	}
}
