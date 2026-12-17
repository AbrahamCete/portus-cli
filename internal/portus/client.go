package portus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultPortusBaseURL is the official public Puertos del Estado Portus API base URL.
	DefaultPortusBaseURL = "https://portus.puertos.es/portussvr/api"
	// DefaultSimoBaseURL is the official public Puertos del Estado SIMO mobile sea-state API base URL.
	DefaultSimoBaseURL = "https://movil.puertos.es/simo"

	defaultRequestTimeout = 15 * time.Second
	defaultRetryDelay     = 300 * time.Millisecond
	maxRetryAfterSleep    = 5 * time.Second
	defaultCacheTTL       = 10 * time.Minute
	maxResponseBytes      = 16 << 20 // 16 MiB safety cap
	maxRedirects          = 5
	defaultUserAgent      = "portus-cli/0.1"
)

// errRedirectPolicy tags terminal redirect violations so they are never retried (M6, L13).
var errRedirectPolicy = errors.New("redirect policy violation")

// errLoopbackPolicy tags terminal loopback dial violations so they are never retried.
var errLoopbackPolicy = errors.New("loopback policy violation")

// Client is a public, keyless HTTP client for Puertos del Estado (Portus & SIMO).
type Client struct {
	portusBaseURL  string
	simoBaseURL    string
	configErr      error
	httpClient     *http.Client
	loopbackClient *http.Client
	retryDelay     time.Duration
	cacheTTL       time.Duration
	userAgent      string
	nowFunc        func() time.Time

	mu            sync.Mutex
	cachedPlaces  []Place
	placesExpires time.Time
	placesGen     uint64
}

// Option customizes a Client.
type Option func(*Client)

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func isLoopbackHost(host string) bool {
	if equalFoldASCII(host, "localhost") {
		return true
	}
	if strings.Contains(host, "%") {
		return false
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.IsLoopback()
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return isLoopbackHost(u.Hostname())
}

// ValidateBaseURL validates an upstream base URL (absolute http/https, valid host & port,
// no userinfo/credentials, no query/fragment, no IPv6 zone scopes). When loopbackOnly is
// true, only ASCII localhost, 127.0.0.1, or ::1 are accepted. Scheme and host are
// canonicalized to lowercase.
func ValidateBaseURL(name, raw string, loopbackOnly bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", &ValidationError{Message: fmt.Sprintf("%s must not be empty", name)}
	}
	if strings.Contains(trimmed, "#") {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: fragment is not allowed in base URL", name)}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: must be an absolute http(s) URL", name)}
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: scheme must be http or https", name)}
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: missing host", name)}
	}
	if strings.HasSuffix(u.Host, ":") {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: empty port is not allowed", name)}
	}
	if strings.Count(u.Host, ":") > 1 && !strings.HasPrefix(u.Host, "[") {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: IPv6 addresses must be enclosed in brackets", name)}
	}
	if u.User != nil {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: credentials/userinfo are not allowed in base URL", name)}
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: query and fragment are not allowed in base URL", name)}
	}
	if strings.Contains(u.Host, "%") {
		return "", &ValidationError{Message: fmt.Sprintf("invalid %s: scoped IPv6 zone literals are not allowed", name)}
	}
	host := u.Hostname()
	port := u.Port()
	if port != "" {
		portNum, err := strconv.Atoi(port)
		if err != nil || portNum < 1 || portNum > 65535 {
			return "", &ValidationError{Message: fmt.Sprintf("invalid %s: port must be between 1 and 65535", name)}
		}
	}
	if loopbackOnly && !isLoopbackHost(host) {
		return "", &ValidationError{Message: fmt.Sprintf("%s only allows loopback hosts (localhost, 127.0.0.1, ::1)", name)}
	}
	u.Scheme = scheme
	canonHost := strings.ToLower(host)
	if port != "" {
		u.Host = net.JoinHostPort(canonHost, port)
	} else if strings.Contains(canonHost, ":") {
		u.Host = "[" + canonHost + "]"
	} else {
		u.Host = canonHost
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// WithPortusBaseURL overrides the Portus API base URL (validated strictly; rejects credentials/query/fragment).
func WithPortusBaseURL(raw string) Option {
	return func(c *Client) {
		u, err := ValidateBaseURL("PORTUS_BASE_URL", raw, false)
		if err != nil {
			if c.configErr == nil {
				c.configErr = err
			}
			return
		}
		c.portusBaseURL = u
	}
}

// WithSimoBaseURL overrides the SIMO API base URL (validated strictly; rejects credentials/query/fragment).
func WithSimoBaseURL(raw string) Option {
	return func(c *Client) {
		u, err := ValidateBaseURL("PORTUS_SIMO_BASE_URL", raw, false)
		if err != nil {
			if c.configErr == nil {
				c.configErr = err
			}
			return
		}
		c.simoBaseURL = u
	}
}

// WithHTTPClient supplies a custom HTTP client (cloned internally so the caller's client is never mutated).
func WithHTTPClient(hc *http.Client) Option {
	return func(c *Client) {
		if hc != nil {
			cloned := *hc
			c.httpClient = &cloned
		}
	}
}

// WithRetryDelay sets the pause before the single transient retry (set to 0 in tests).
func WithRetryDelay(d time.Duration) Option {
	return func(c *Client) {
		if d >= 0 {
			c.retryDelay = d
		}
	}
}

// WithCacheTTL sets the in-memory TTL for the places catalog (0 disables caching).
func WithCacheTTL(d time.Duration) Option {
	return func(c *Client) {
		if d >= 0 {
			c.cacheTTL = d
		}
	}
}

// WithUserAgent overrides the HTTP User-Agent header.
func WithUserAgent(ua string) Option {
	return func(c *Client) {
		if trimmed := strings.TrimSpace(ua); trimmed != "" {
			c.userAgent = trimmed
		}
	}
}

// WithNow supplies a deterministic clock for forecast filtering (defaults to time.Now).
func WithNow(fn func() time.Time) Option {
	return func(c *Client) {
		if fn != nil {
			c.nowFunc = fn
		}
	}
}

// NewClient constructs a hardened Portus/SIMO API client.
func NewClient(opts ...Option) *Client {
	c := &Client{
		portusBaseURL: DefaultPortusBaseURL,
		simoBaseURL:   DefaultSimoBaseURL,
		retryDelay:    defaultRetryDelay,
		cacheTTL:      defaultCacheTTL,
		userAgent:     defaultUserAgent,
		nowFunc:       time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if c.httpClient == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		c.httpClient = &http.Client{Transport: tr}
	}
	// Drive request lifetimes from ctx rather than a shorter fixed http.Client.Timeout.
	c.httpClient.Timeout = 0
	c.httpClient.CheckRedirect = sameOriginCheckRedirect

	// Build a dedicated loopback client that disables proxy selection and enforces
	// loopback-only resolved dial targets for any loopback base URL override.
	lbClient := *c.httpClient
	if tr, ok := lbClient.Transport.(*http.Transport); ok && tr != nil {
		lbTr := tr.Clone()
		lbTr.Proxy = nil
		lbTr.DialContext = makeLoopbackDialContext()
		lbClient.Transport = lbTr
	}
	c.loopbackClient = &lbClient
	return c
}

func makeLoopbackDialContext() func(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout:   defaultRequestTimeout,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid loopback dial address", errLoopbackPolicy)
		}
		if !isLoopbackHost(host) {
			return nil, fmt.Errorf("%w: blocked non-loopback dial target", errLoopbackPolicy)
		}
		if ip := net.ParseIP(host); ip != nil {
			if !ip.IsLoopback() {
				return nil, fmt.Errorf("%w: blocked non-loopback IP", errLoopbackPolicy)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("failed to resolve loopback host: %w", err)
		}
		var firstErr error
		for _, ipAddr := range ips {
			if !ipAddr.IP.IsLoopback() {
				return nil, fmt.Errorf("%w: loopback host resolved to non-loopback IP", errLoopbackPolicy)
			}
			conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if derr == nil {
				return conn, nil
			}
			if firstErr == nil {
				firstErr = derr
			}
		}
		if firstErr != nil {
			return nil, firstErr
		}
		return nil, fmt.Errorf("%w: no loopback address available", errLoopbackPolicy)
	}
}

func sameOriginCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("%w: stopped after %d redirects", errRedirectPolicy, maxRedirects)
	}
	orig := via[0].URL
	next := req.URL
	if next.User != nil {
		return fmt.Errorf("%w: blocked redirect containing credentials", errRedirectPolicy)
	}
	if strings.EqualFold(orig.Scheme, "https") && !strings.EqualFold(next.Scheme, "https") {
		return fmt.Errorf("%w: blocked HTTPS downgrade redirect from %s", errRedirectPolicy, orig.Host)
	}
	if !strings.EqualFold(orig.Scheme, next.Scheme) || !sameOriginHostPort(orig, next) {
		return fmt.Errorf("%w: blocked cross-origin redirect from %s://%s to %s://%s", errRedirectPolicy, orig.Scheme, orig.Host, next.Scheme, next.Host)
	}
	// Reject method-changing redirects (e.g. 302/303 turning POST /lastData into bodyless GET, L13).
	if via[0].Method == http.MethodPost && req.Method != http.MethodPost {
		return fmt.Errorf("%w: blocked method-changing redirect on POST (%s -> %s)", errRedirectPolicy, via[0].Method, req.Method)
	}
	return nil
}

func sameOriginHostPort(a, b *url.URL) bool {
	if !sameCanonicalHost(a.Hostname(), b.Hostname()) {
		return false
	}
	pa, okA := effectivePortNum(a)
	pb, okB := effectivePortNum(b)
	return okA && okB && pa == pb
}

func sameCanonicalHost(ha, hb string) bool {
	if strings.Contains(ha, "%") || strings.Contains(hb, "%") {
		return ha == hb
	}
	addrA, errA := netip.ParseAddr(ha)
	addrB, errB := netip.ParseAddr(hb)
	if errA == nil && errB == nil {
		return addrA.Unmap() == addrB.Unmap()
	}
	return strings.EqualFold(ha, hb)
}

func effectivePortNum(u *url.URL) (int, bool) {
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return 0, false
		}
		return n, true
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return 443, true
	case "http":
		return 80, true
	default:
		return 0, false
	}
}

// Places returns the full catalog of Spanish coastal ports, towns, and beaches from Portus.
func (c *Client) Places(ctx context.Context) ([]Place, error) {
	if c.configErr != nil {
		return nil, c.configErr
	}
	if err := ctx.Err(); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("request canceled: %v", err), Err: err}
	}

	var fetchGen uint64
	if c.cacheTTL > 0 {
		c.mu.Lock()
		if len(c.cachedPlaces) > 0 && c.nowFunc().Before(c.placesExpires) {
			cp := make([]Place, len(c.cachedPlaces))
			for i, p := range c.cachedPlaces {
				cp[i] = clonePlace(p)
			}
			c.mu.Unlock()
			return cp, nil
		}
		c.placesGen++
		fetchGen = c.placesGen
		c.mu.Unlock()
	}

	body, err := c.doRequest(ctx, http.MethodGet, c.portusBaseURL+"/ubicaciones/", "GET /ubicaciones/", nil)
	if err != nil {
		return nil, err
	}
	var raw []rawPlace
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid places JSON payload: %v", err), Err: err}
	}
	places := make([]Place, 0, len(raw))
	for _, rp := range raw {
		if p, ok := normalizePlace(rp); ok {
			places = append(places, p)
		}
	}
	if len(places) == 0 {
		return nil, &UpstreamError{Message: "malformed places catalog: empty result"}
	}

	if c.cacheTTL > 0 {
		c.mu.Lock()
		// Guard against an older slow fetch overwriting a newer cache install (L2).
		if fetchGen >= c.placesGen {
			stored := make([]Place, len(places))
			for i, p := range places {
				stored[i] = clonePlace(p)
			}
			c.cachedPlaces = stored
			c.placesExpires = c.nowFunc().Add(c.cacheTTL)
		}
		c.mu.Unlock()
	}
	return places, nil
}

// SearchPlaces filters and ranks the coastal places catalog by optional query, placeType, and limit.
func (c *Client) SearchPlaces(ctx context.Context, query string, placeType string, limit int) ([]Place, error) {
	if c.configErr != nil {
		return nil, c.configErr
	}
	if limit < 0 {
		return nil, &ValidationError{Message: "limit must be >= 0"}
	}
	var pt PlaceType
	if trimmed := strings.TrimSpace(placeType); trimmed != "" {
		var err error
		pt, err = NormalizePlaceType(trimmed)
		if err != nil {
			return nil, err
		}
	}
	all, err := c.Places(ctx)
	if err != nil {
		return nil, err
	}
	return filterAndRankPlaces(all, query, pt, limit), nil
}

// ResolvePlace resolves a user-supplied place ID or name (optionally constrained by placeType)
// to a single Place, returning *NotFoundError or *AmbiguousPlaceError when unresolved.
func (c *Client) ResolvePlace(ctx context.Context, query string, placeType string) (Place, error) {
	if c.configErr != nil {
		return Place{}, c.configErr
	}
	q := strings.TrimSpace(query)
	if q == "" {
		return Place{}, &ValidationError{Message: "place query or numeric ID is required"}
	}
	var pt PlaceType
	if trimmed := strings.TrimSpace(placeType); trimmed != "" {
		var err error
		pt, err = NormalizePlaceType(trimmed)
		if err != nil {
			return Place{}, err
		}
	}

	all, err := c.Places(ctx)
	if err != nil {
		return Place{}, err
	}

	// Direct numeric ID lookup.
	if id, err := strconv.Atoi(q); err == nil && id > 0 {
		for _, p := range all {
			if p.ID == id {
				if pt != "" && p.Type != pt {
					return Place{}, &NotFoundError{Message: fmt.Sprintf("place id %d (%s) is a %s, not %s", p.ID, p.Name, p.Type, pt)}
				}
				return clonePlace(p), nil
			}
		}
		return Place{}, &NotFoundError{Message: fmt.Sprintf("place id %d not found in Portus catalog", id)}
	}

	matches := filterAndRankPlaces(all, q, pt, 0)
	if len(matches) == 0 {
		return Place{}, &NotFoundError{Message: fmt.Sprintf("no coastal place matching %q", q)}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}

	// Check exact normalized-name matches first.
	foldedQ := FoldText(q)
	exact := make([]Place, 0, 3)
	for _, m := range matches {
		if FoldText(m.Name) == foldedQ {
			exact = append(exact, m)
		}
	}
	if len(exact) == 1 {
		return exact[0], nil
	}
	if len(exact) > 1 {
		return Place{}, &AmbiguousPlaceError{Query: q, TotalMatches: len(exact), Candidates: exact}
	}

	total := len(matches)
	if len(matches) > 10 {
		matches = matches[:10]
	}
	return Place{}, &AmbiguousPlaceError{Query: q, TotalMatches: total, Candidates: matches}
}

// SeaState fetches current sea-state conditions (waves, wind, temperatures, level, alerts) from SIMO.
func (c *Client) SeaState(ctx context.Context, place Place) (*SeaState, error) {
	if c.configErr != nil {
		return nil, c.configErr
	}
	if place.ID <= 0 {
		return nil, &ValidationError{Message: "place ID must be a positive integer"}
	}
	seg, err := place.SimoPathSegment()
	if err != nil {
		return nil, err
	}
	route := fmt.Sprintf("GET /seastate/%s/%d/extended", seg, place.ID)
	endpoint := fmt.Sprintf("%s/seastate/%s/%d/extended", c.simoBaseURL, seg, place.ID)
	body, err := c.doRequest(ctx, http.MethodGet, endpoint, route, nil)
	if err != nil {
		return nil, err
	}
	var raw rawSimoExtended
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid SIMO sea-state JSON: %v", err), Err: err}
	}
	if raw.Status != nil && *raw.Status < 0 {
		return nil, simoStatusUpstreamError("sea-state", place, *raw.Status, raw.Content)
	}
	return normalizeSeaState(place, raw)
}

func simoStatusUpstreamError(endpoint string, place Place, status int, content []string) error {
	detail := strings.TrimSpace(strings.Join(content, ", "))
	if detail != "" {
		return &UpstreamError{Message: fmt.Sprintf("SIMO %s error for place %d (%s): status %d (%s)", endpoint, place.ID, place.Name, status, detail)}
	}
	return &UpstreamError{Message: fmt.Sprintf("SIMO %s error for place %d (%s): status %d", endpoint, place.ID, place.Name, status)}
}

// DailyForecast fetches multi-day coastal forecast and tides (UTC buckets) from SIMO.
func (c *Client) DailyForecast(ctx context.Context, place Place, days int) (*DailyForecast, error) {
	if c.configErr != nil {
		return nil, c.configErr
	}
	if place.ID <= 0 {
		return nil, &ValidationError{Message: "place ID must be a positive integer"}
	}
	if days <= 0 || days > 10 {
		return nil, &ValidationError{Message: "days must be between 1 and 10"}
	}
	seg, err := place.SimoPathSegment()
	if err != nil {
		return nil, err
	}
	route := fmt.Sprintf("GET /seastate/%s/%d/daily_extended", seg, place.ID)
	endpoint := fmt.Sprintf("%s/seastate/%s/%d/daily_extended", c.simoBaseURL, seg, place.ID)
	body, err := c.doRequest(ctx, http.MethodGet, endpoint, route, nil)
	if err != nil {
		return nil, err
	}
	var statusProbe rawSimoStatus
	if err := json.Unmarshal(body, &statusProbe); err == nil && statusProbe.Status != nil && *statusProbe.Status < 0 {
		return nil, simoStatusUpstreamError("daily forecast", place, *statusProbe.Status, statusProbe.Content)
	}
	var raw map[string][]RawDailyEntry
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid SIMO daily forecast JSON: %v", err), Err: err}
	}
	normalizedDays, err := NormalizeDailyForecast(raw, days)
	if err != nil {
		return nil, err
	}
	return &DailyForecast{
		Place:         clonePlace(place),
		Timezone:      "UTC",
		TideReference: SeaLevelRefSIMOUnspecified,
		Days:          normalizedDays,
		Source:        sourceSIMO,
	}, nil
}

// HourlyWaves fetches forward hourly wave & wind forecast points (UTC) for a place's nearest grid point.
// Past hours and the initial analysis point are excluded by default; use HourlyWavesWithOptions to include them.
func (c *Client) HourlyWaves(ctx context.Context, place Place, hours int) (*HourlyWaves, error) {
	return c.HourlyWavesWithOptions(ctx, place, hours, false)
}

// HourlyWavesWithOptions fetches hourly wave & wind entries for a place's nearest grid point.
func (c *Client) HourlyWavesWithOptions(ctx context.Context, place Place, hours int, includePast bool) (*HourlyWaves, error) {
	if c.configErr != nil {
		return nil, c.configErr
	}
	if place.ID <= 0 {
		return nil, &ValidationError{Message: "place ID must be a positive integer"}
	}
	if hours <= 0 || hours > 168 {
		return nil, &ValidationError{Message: "hours must be between 1 and 168"}
	}

	nearestRoute := fmt.Sprintf("GET /puntosMalla/nearest/Wana/%d", place.ID)
	nearestURL := fmt.Sprintf("%s/puntosMalla/nearest/Wana/%d", c.portusBaseURL, place.ID)
	ptBody, err := c.doRequest(ctx, http.MethodGet, nearestURL, nearestRoute, nil)
	if err != nil {
		return nil, err
	}
	var pt rawGridPoint
	if err := json.Unmarshal(ptBody, &pt); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid grid point JSON: %v", err), Err: err}
	}
	if pt.ID <= 0 {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed grid point response for place %d (%s): missing or invalid id", place.ID, place.Name)}
	}

	model := strings.TrimSpace(pt.Modelo)
	if !isSafePathSlug(model) {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed grid point %d for place %d (%s): missing or invalid model %q", pt.ID, place.ID, place.Name, pt.Modelo)}
	}
	predRoute := fmt.Sprintf("GET /predData/%s/WAVE/%d", model, pt.ID)
	predURL := fmt.Sprintf("%s/predData/%s/WAVE/%d?locale=es", c.portusBaseURL, url.PathEscape(model), pt.ID)
	predBody, err := c.doRequest(ctx, http.MethodGet, predURL, predRoute, nil)
	if err != nil {
		return nil, err
	}
	var rawEntries []rawPredEntry
	if err := json.Unmarshal(predBody, &rawEntries); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid hourly wave forecast JSON: %v", err), Err: err}
	}
	if len(rawEntries) == 0 {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed hourly wave forecast for grid point %d: empty result", pt.ID)}
	}
	return normalizeHourlyWaves(place, pt, model, rawEntries, hours, includePast, c.nowFunc())
}

func isSafePathSlug(s string) bool {
	if s == "" || len(s) > 40 {
		return false
	}
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// Stations lists oceanographic stations measuring the specified variable from the historical catalog.
func (c *Client) Stations(ctx context.Context, variable string, activeOnly bool) ([]Station, error) {
	if c.configErr != nil {
		return nil, c.configErr
	}
	v, err := NormalizeVariable(variable)
	if err != nil {
		return nil, err
	}
	route := fmt.Sprintf("GET /estaciones/hist/%s", v)
	endpoint := fmt.Sprintf("%s/estaciones/hist/%s?locale=es", c.portusBaseURL, url.PathEscape(v))
	body, err := c.doRequest(ctx, http.MethodGet, endpoint, route, nil)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed stations catalog for %s: null payload", v)}
	}
	var raw []rawStation
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid stations JSON: %v", err), Err: err}
	}
	if len(raw) == 0 {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed stations catalog for %s: empty result", v)}
	}
	stations := make([]Station, 0, len(raw))
	for _, rs := range raw {
		if rs.ID <= 0 {
			return nil, &UpstreamError{Message: fmt.Sprintf("malformed stations catalog for %s: entry missing id", v)}
		}
		st, err := normalizeStation(v, rs)
		if err != nil {
			return nil, err
		}
		if activeOnly && !st.Active {
			continue
		}
		stations = append(stations, st)
	}
	sort.Slice(stations, func(i, j int) bool { return stations[i].ID < stations[j].ID })
	return stations, nil
}

// StationObservation fetches the latest scaled sensor readings for an oceanographic station ID.
func (c *Client) StationObservation(ctx context.Context, stationID int, variables []string) (*StationObservation, error) {
	if c.configErr != nil {
		return nil, c.configErr
	}
	if stationID <= 0 {
		return nil, &ValidationError{Message: "station ID must be a positive integer"}
	}
	vars := variables
	if len(vars) == 0 {
		vars = ValidVariables
	}
	normalizedVars := make([]string, 0, len(vars))
	seen := make(map[string]struct{}, len(vars))
	for _, rawV := range vars {
		nv, err := NormalizeVariable(rawV)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[nv]; !dup {
			seen[nv] = struct{}{}
			normalizedVars = append(normalizedVars, nv)
		}
	}

	payload, err := json.Marshal(normalizedVars)
	if err != nil {
		return nil, &ValidationError{Message: fmt.Sprintf("failed to encode variables: %v", err)}
	}
	route := fmt.Sprintf("POST /lastData/station/%d", stationID)
	endpoint := fmt.Sprintf("%s/lastData/station/%d?locale=es", c.portusBaseURL, stationID)
	body, err := c.doRequest(ctx, http.MethodPost, endpoint, route, payload)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed station observation response for station %d: empty or null payload", stationID)}
	}
	var raw RawStationObservation
	if err := json.Unmarshal(trimmed, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid station observation JSON: %v", err), Err: err}
	}
	if raw.Datos == nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("malformed station observation response for station %d: missing datos array", stationID)}
	}
	if strings.TrimSpace(raw.Fecha) == "" && len(raw.Datos) == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no observation data found for station %d", stationID)}
	}
	return NormalizeStationObservation(stationID, raw)
}

func (c *Client) doRequest(ctx context.Context, method, rawURL, routeLabel string, reqBody []byte) ([]byte, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRequestTimeout)
		defer cancel()
	}

	httpCli := c.httpClient
	if isLoopbackURL(rawURL) && c.loopbackClient != nil {
		httpCli = c.loopbackClient
	}

	const maxAttempts = 2
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("request canceled (%s): %v", routeLabel, ctx.Err()), Err: ctx.Err()}
		}

		var bodyReader io.Reader
		if len(reqBody) > 0 {
			bodyReader = bytes.NewReader(reqBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("failed to build request (%s)", routeLabel)}
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", c.userAgent)
		if len(reqBody) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := httpCli.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, &UpstreamError{Message: fmt.Sprintf("request timed out or canceled (%s): %v", routeLabel, ctx.Err()), Err: ctx.Err()}
			}
			// Never retry terminal redirect or loopback policy violations (M6, L13).
			if errors.Is(err, errRedirectPolicy) {
				return nil, &UpstreamError{Message: sanitizeURLError(routeLabel, err), Err: errRedirectPolicy}
			}
			if errors.Is(err, errLoopbackPolicy) {
				return nil, &UpstreamError{Message: sanitizeURLError(routeLabel, err), Err: errLoopbackPolicy}
			}
			lastErr = &UpstreamError{Message: fmt.Sprintf("network error calling %s: %s", routeLabel, sanitizeURLError(routeLabel, err))}
			if attempt < maxAttempts {
				if !sleepContext(ctx, c.retryDelay) {
					return nil, &UpstreamError{Message: fmt.Sprintf("request timed out or canceled during retry backoff (%s): %v", routeLabel, ctx.Err()), Err: ctx.Err()}
				}
				continue
			}
			return nil, lastErr
		}

		// Classify 403 / 429 at headers BEFORE reading the body; never retry blocked responses.
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
			_ = resp.Body.Close()
			msg := fmt.Sprintf("upstream blocked or rate-limited %s (HTTP %d)", routeLabel, resp.StatusCode)
			if retryAfter != "" {
				msg += fmt.Sprintf(" (Retry-After: %s)", retryAfter)
			}
			return nil, &UpstreamError{
				Message:    msg,
				StatusCode: resp.StatusCode,
				Blocked:    true,
				RetryAfter: retryAfter,
			}
		}

		// Classify terminal 4xx client errors at status BEFORE body read/retries (M6).
		// Neither Portus nor SIMO signals affirmative absence with HTTP 404, so 404 stays UpstreamError.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			_ = resp.Body.Close()
			return nil, &UpstreamError{
				Message:    fmt.Sprintf("unexpected HTTP status %d (%s)", resp.StatusCode, routeLabel),
				StatusCode: resp.StatusCode,
			}
		}

		if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			retryAfterHeader := strings.TrimSpace(resp.Header.Get("Retry-After"))
			_ = resp.Body.Close()
			msg := fmt.Sprintf("upstream server error on %s (HTTP %d)", routeLabel, resp.StatusCode)
			if retryAfterHeader != "" {
				msg += fmt.Sprintf(" (Retry-After: %s)", retryAfterHeader)
			}
			lastErr = &UpstreamError{
				Message:    msg,
				StatusCode: resp.StatusCode,
				RetryAfter: retryAfterHeader,
			}
			if attempt < maxAttempts {
				delay := c.retryDelay
				if resp.StatusCode == http.StatusServiceUnavailable && retryAfterHeader != "" {
					raDelay, ok := parseRetryAfter(retryAfterHeader, c.nowFunc())
					if !ok || raDelay > maxRetryAfterSleep || !fitsInDeadline(ctx, raDelay) {
						return nil, lastErr
					}
					delay = raDelay
				}
				if !sleepContext(ctx, delay) {
					return nil, &UpstreamError{Message: fmt.Sprintf("request timed out or canceled during retry backoff (%s): %v", routeLabel, ctx.Err()), StatusCode: resp.StatusCode, RetryAfter: retryAfterHeader, Err: ctx.Err()}
				}
				continue
			}
			return nil, lastErr
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return nil, &UpstreamError{
				Message:    fmt.Sprintf("unexpected HTTP status %d (%s)", resp.StatusCode, routeLabel),
				StatusCode: resp.StatusCode,
			}
		}

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = &UpstreamError{Message: fmt.Sprintf("failed reading response body (%s): %v", routeLabel, readErr), StatusCode: resp.StatusCode, Err: readErr}
			if attempt < maxAttempts {
				if !sleepContext(ctx, c.retryDelay) {
					return nil, &UpstreamError{Message: fmt.Sprintf("request timed out or canceled during retry backoff (%s): %v", routeLabel, ctx.Err()), Err: ctx.Err()}
				}
				continue
			}
			return nil, lastErr
		}
		if int64(len(data)) > maxResponseBytes {
			return nil, &UpstreamError{Message: fmt.Sprintf("upstream response exceeded %d-byte safety limit (%s)", maxResponseBytes, routeLabel), StatusCode: resp.StatusCode}
		}

		return data, nil
	}

	if lastErr == nil {
		lastErr = errors.New("request failed without details")
	}
	return nil, lastErr
}

// sanitizeURLError strips any raw URL/userinfo from *url.Error so mirror credentials
// can never leak into CLI stderr or MCP tool error payloads (H4).
func sanitizeURLError(routeLabel string, err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) && uerr.Err != nil {
		return uerr.Err.Error()
	}
	return err.Error()
}

func parseRetryAfter(val string, now time.Time) (time.Duration, bool) {
	if secs, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(strings.TrimSpace(val)); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func fitsInDeadline(ctx context.Context, d time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	return time.Until(deadline) > d
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
