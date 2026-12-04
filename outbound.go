package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

func publicURL(s string) (*url.URL, error) {
	if len(s) > 2048 {
		return nil, bad("A public HTTPS URL is required.")
	}
	u, e := url.Parse(s)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Port() != "" && u.Port() != "443") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, bad("A public HTTPS URL is required.")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !routable(ip) {
		return nil, bad("A public HTTPS URL is required.")
	}
	u.Host = strings.ToLower(u.Host)
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	return u, nil
}

var excludedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}
var globalIPv6 = netip.MustParsePrefix("2000::/3")

func routable(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range excludedNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return ip.Is4() || globalIPv6.Contains(ip)
}

// Operator-configured identities and the documented Anodyne index can use a
// deployment's HTTPS_PROXY. A custom catalogue URL always uses the public-IP
// dialer below, so proxy routing cannot bypass its destination checks.
type outboundTransport struct {
	direct, proxied *http.Transport
	trusted         map[string]bool
}

func (t *outboundTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.trusted[req.URL.String()] {
		proxy, err := http.ProxyFromEnvironment(req)
		if err != nil {
			return nil, err
		}
		if proxy != nil {
			return t.proxied.RoundTrip(req)
		}
	}
	return t.direct.RoundTrip(req)
}

func publicClient(providers signIns) *http.Client {
	t := &http.Transport{MaxIdleConns: 24, MaxConnsPerHost: 4, IdleConnTimeout: 45 * time.Second, TLSHandshakeTimeout: 5 * time.Second, MaxResponseHeaderBytes: 32768, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, e := net.SplitHostPort(addr)
		if e != nil || port != "443" {
			return nil, errors.New("invalid destination")
		}
		ips, e := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if e != nil {
			return nil, e
		}
		d := net.Dialer{Timeout: 4 * time.Second}
		for _, ip := range ips {
			if routable(ip) {
				conn, e := d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if e == nil {
					return conn, nil
				}
			}
		}
		return nil, errors.New("unreachable public host")
	}}
	trusted := map[string]bool{defaultCatalogue + "/api/index/substance": true}
	if g, e := providers.providerFor("google", ""); e == nil {
		trusted[g.Token], trusted[g.Profile] = true, true
	}
	for host := range providers.mastodon {
		p, e := providers.providerFor("mastodon", host)
		if e == nil {
			trusted[p.Token], trusted[p.Profile] = true, true
		}
	}
	proxied := t.Clone()
	proxied.DialContext = (&net.Dialer{Timeout: 4 * time.Second}).DialContext
	proxied.Proxy = http.ProxyFromEnvironment
	return &http.Client{Transport: &outboundTransport{direct: t, proxied: proxied, trusted: trusted}, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func (a *app) fetch(req *http.Request, v any, limit int64) error {
	res, e := a.client.Do(req)
	if e != nil {
		return problem{502, "Provider unavailable."}
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return problem{502, "Provider rejected the request."}
	}
	b, e := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if e != nil || int64(len(b)) > limit || json.Unmarshal(b, v) != nil {
		return problem{502, "Invalid provider response."}
	}
	return nil
}

// The upstream uses both a string and an array for an abbreviation. Normalize
// once per refresh so typing into the search box never re-parses the JSON.
type catalogueEntry struct {
	title string
	names []string
}
type catalogueEntries []catalogueEntry

func (entries *catalogueEntries) UnmarshalJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	opening, err := dec.Token()
	if err != nil || opening != json.Delim('[') {
		return errors.New("invalid entries")
	}
	valid := make(catalogueEntries, 0)
	for n := 0; dec.More(); n++ {
		if n >= 16384 {
			return errors.New("too many entries")
		}
		var wire struct {
			Title string
			Abr   json.RawMessage
		}
		if err := dec.Decode(&wire); err != nil {
			return err
		}
		title := strings.TrimSpace(wire.Title)
		if title == "" || utf8.RuneCountInString(title) > 240 || strings.ContainsFunc(title, unicode.IsControl) {
			continue
		}
		names := []string{strings.ToLower(title)}
		if len(wire.Abr) > 0 && len(wire.Abr) <= 4096 {
			var aliases []string
			if wire.Abr[0] == '"' {
				var alias string
				if json.Unmarshal(wire.Abr, &alias) == nil {
					aliases = []string{alias}
				}
			} else {
				_ = json.Unmarshal(wire.Abr, &aliases)
			}
			for _, alias := range aliases {
				if alias != "" && len(alias) <= 240 {
					names = append(names, strings.ToLower(alias))
				}
				if len(names) >= 40 {
					break
				}
			}
		}
		valid = append(valid, catalogueEntry{title, names})
	}
	closing, err := dec.Token()
	if err != nil || closing != json.Delim(']') {
		return errors.New("invalid entries")
	}
	*entries = valid
	return nil
}

const (
	defaultCatalogue        = "https://anodyne.wiki"
	maxCustomCatalogues     = 7
	maxCustomRefreshes      = 2
	catalogueRefreshTimeout = 10 * time.Second
)

type index struct {
	entries      catalogueEntries
	refreshAfter time.Time
}
type indexRefresh struct {
	done   chan struct{}
	result index
}
type catalogue struct {
	mu     sync.Mutex
	data   map[string]index
	active map[string]*indexRefresh
}

func newCatalogue() *catalogue {
	return &catalogue{data: make(map[string]index), active: make(map[string]*indexRefresh)}
}
func cachedIndex(idx index) (catalogueEntries, error) {
	if idx.entries == nil {
		return nil, problem{502, "Catalogue unavailable."}
	}
	return idx.entries, nil
}

// The default catalogue has its own refresh slot and cache entry. Only the
// custom portion of either map participates in custom-source admission.
func (a *app) indexFor(ctx context.Context, source string) (catalogueEntries, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := a.catalogue
	c.mu.Lock()
	idx := c.data[source]
	if time.Now().Before(idx.refreshAfter) {
		c.mu.Unlock()
		return cachedIndex(idx)
	}
	flight := c.active[source]
	if flight == nil {
		activeCustom := len(c.active)
		if c.active[defaultCatalogue] != nil {
			activeCustom--
		}
		if source != defaultCatalogue && activeCustom >= maxCustomRefreshes {
			c.mu.Unlock()
			if idx.entries != nil {
				return idx.entries, nil
			}
			return nil, problem{429, "Catalogue busy. Try again."}
		}
		flight = &indexRefresh{done: make(chan struct{})}
		c.active[source] = flight
		c.mu.Unlock()
		// The initiating client may leave while another client awaits the shared
		// result. Only the upstream deadline controls this bounded unit of work.
		go a.refreshIndex(source, idx, flight)
	} else {
		c.mu.Unlock()
		if idx.entries != nil {
			return idx.entries, nil
		}
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-flight.done:
		return cachedIndex(flight.result)
	}
}
func (a *app) refreshIndex(source string, idx index, flight *indexRefresh) {
	ctx, cancel := context.WithTimeout(context.Background(), catalogueRefreshTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source+"/api/index/substance", nil)
	var response struct{ Entries catalogueEntries }
	if err == nil {
		err = a.fetch(req, &response, 5<<20)
	}
	if err == nil && response.Entries != nil {
		idx = index{entries: response.Entries, refreshAfter: time.Now().Add(12 * time.Hour)}
	} else {
		idx.refreshAfter = time.Now().Add(30 * time.Second)
	}

	c := a.catalogue
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, present := c.data[source]; !present && source != defaultCatalogue {
		cachedCustom := len(c.data)
		if _, ok := c.data[defaultCatalogue]; ok {
			cachedCustom--
		}
		if cachedCustom >= maxCustomCatalogues {
			var oldest string
			for k, v := range c.data {
				if k == defaultCatalogue {
					continue
				}
				before := c.data[oldest]
				// Empty entries are short-lived backoffs for unavailable custom sources.
				if oldest == "" || (v.entries == nil && before.entries != nil) || ((v.entries == nil) == (before.entries == nil) && v.refreshAfter.Before(before.refreshAfter)) {
					oldest = k
				}
			}
			delete(c.data, oldest)
		}
	}
	c.data[source] = idx
	flight.result = idx
	delete(c.active, source)
	close(flight.done)
}
func catalogueSource(source string) (string, error) {
	if source == "" {
		return defaultCatalogue, nil
	}
	if !utf8.ValidString(source) || utf8.RuneCountInString(source) > 240 {
		return "", bad("Catalogue URL exceeds 240 characters or contains invalid text.")
	}
	u, err := publicURL(source)
	if err != nil {
		return "", err
	}
	// publicURL accepts HTTPS and its default port only. Canonicalizing here
	// keeps cache and concurrency budgets independent of equivalent spellings.
	host := strings.TrimSuffix(u.Hostname(), ".")
	if host == "" {
		return "", bad("A public HTTPS URL is required.")
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	u.Host = host
	return u.String(), nil
}
func (a *app) search(w http.ResponseWriter, r *http.Request) error {
	params := r.URL.Query()
	source, err := catalogueSource(params.Get("source"))
	if err != nil {
		return err
	}
	rawQuery := strings.TrimSpace(params.Get("q"))
	if !utf8.ValidString(rawQuery) {
		return bad("The search query contains invalid text.")
	}
	if count := utf8.RuneCountInString(rawQuery); count < 2 || count > 120 {
		return reply(w, []string{})
	}
	q := strings.ToLower(rawQuery)
	entries, err := a.indexFor(r.Context(), source)
	if err != nil {
		return err
	}
	return reply(w, matches(entries, q))
}
func matches(entries catalogueEntries, q string) []string {
	// Put exact names and abbreviations ahead of substring matches.
	var ranks [3][]string
	for _, entry := range entries {
		rank := 3
		for _, n := range entry.names {
			switch {
			case n == q:
				rank = 0
			case strings.HasPrefix(n, q):
				rank = min(rank, 1)
			case strings.Contains(n, q):
				rank = min(rank, 2)
			}
		}
		if rank < 3 && len(ranks[rank]) < 20 {
			ranks[rank] = append(ranks[rank], entry.title)
		}
	}
	result := make([]string, 0, 20)
	for _, rank := range ranks {
		result = append(result, rank[:min(len(rank), 20-len(result))]...)
	}
	return result
}
