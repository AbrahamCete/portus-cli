package portus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	defaultCacheTTL       = 10 * time.Minute
	maxResponseBytes      = 16 << 20 // 16 MiB safety cap
	maxRedirects          = 5
	defaultUserAgent      = "portus-cli/0.1"
)

// Client is a public, keyless HTTP client for Puertos del Estado (Portus & SIMO).
type Client struct {
	portusBaseURL string
	simoBaseURL   string
	httpClient    *http.Client
	retryDelay    time.Duration
	cacheTTL      time.Duration
	userAgent     string

	mu            sync.Mutex
	cachedPlaces  []Place
	placesExpires time.Time
}

// Option customizes a Client.
type Option func(*Client)

// WithPortusBaseURL overrides the Portus API base URL.
func WithPortusBaseURL(u string) Option {
	return func(c *Client) {
		if trimmed := strings.TrimRight(strings.TrimSpace(u), "/"); trimmed != "" {
			c.portusBaseURL = trimmed
		}
	}
}

// WithSimoBaseURL overrides the SIMO API base URL.
func WithSimoBaseURL(u string) Option {
	return func(c *Client) {
		if trimmed := strings.TrimRight(strings.TrimSpace(u), "/"); trimmed != "" {
			c.simoBaseURL = trimmed
		}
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

// NewClient constructs a hardened Portus/SIMO API client.
func NewClient(opts ...Option) *Client {
	c := &Client{
		portusBaseURL: DefaultPortusBaseURL,
		simoBaseURL:   DefaultSimoBaseURL,
		retryDelay:    defaultRetryDelay,
		cacheTTL:      defaultCacheTTL,
		userAgent:     defaultUserAgent,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
	if c.httpClient == nil {
		c.httpClient = &http.Client{}
	}
	// Drive request lifetimes from ctx rather than a shorter fixed http.Client.Timeout.
	c.httpClient.Timeout = 0
	c.httpClient.CheckRedirect = sameOriginCheckRedirect
	return c
}

func sameOriginCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	orig := via[0].URL
	next := req.URL
	if orig.Scheme == "https" && next.Scheme != "https" {
		return fmt.Errorf("blocked HTTPS downgrade redirect from %s to %s", orig.Host, next.String())
	}
	if !strings.EqualFold(orig.Scheme, next.Scheme) || !sameOriginHostPort(orig, next) {
		return fmt.Errorf("blocked cross-origin redirect from %s://%s to %s://%s", orig.Scheme, orig.Host, next.Scheme, next.Host)
	}
	return nil
}

func sameOriginHostPort(a, b *url.URL) bool {
	if !strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	return effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

// Places returns the full catalog of Spanish coastal ports, towns, and beaches from Portus.
func (c *Client) Places(ctx context.Context) ([]Place, error) {
	if c.cacheTTL > 0 {
		c.mu.Lock()
		if len(c.cachedPlaces) > 0 && time.Now().Before(c.placesExpires) {
			cp := make([]Place, len(c.cachedPlaces))
			copy(cp, c.cachedPlaces)
			c.mu.Unlock()
			return cp, nil
		}
		c.mu.Unlock()
	}

	body, err := c.doRequest(ctx, http.MethodGet, c.portusBaseURL+"/ubicaciones/", nil, false)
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
		c.cachedPlaces = make([]Place, len(places))
		copy(c.cachedPlaces, places)
		c.placesExpires = time.Now().Add(c.cacheTTL)
		c.mu.Unlock()
	}
	return places, nil
}

// SearchPlaces filters and ranks the coastal places catalog by optional query, placeType, and limit.
func (c *Client) SearchPlaces(ctx context.Context, query string, placeType string, limit int) ([]Place, error) {
	if limit < 0 {
		return nil, &ValidationError{Message: "limit must be >= 0"}
	}
	var pt PlaceType
	if trimmed := strings.TrimSpace(placeType); trimmed != "" && !strings.EqualFold(trimmed, "all") {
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
	q := strings.TrimSpace(query)
	if q == "" {
		return Place{}, &ValidationError{Message: "place query or numeric ID is required"}
	}
	var pt PlaceType
	if trimmed := strings.TrimSpace(placeType); trimmed != "" && !strings.EqualFold(trimmed, "all") {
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
				return p, nil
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
		return Place{}, &AmbiguousPlaceError{Query: q, Candidates: exact}
	}

	if len(matches) > 10 {
		matches = matches[:10]
	}
	return Place{}, &AmbiguousPlaceError{Query: q, Candidates: matches}
}

// SeaState fetches current sea-state conditions (waves, wind, temperatures, level, alerts) from SIMO.
func (c *Client) SeaState(ctx context.Context, place Place) (*SeaState, error) {
	if place.ID <= 0 {
		return nil, &ValidationError{Message: "place ID must be a positive integer"}
	}
	endpoint := fmt.Sprintf("%s/seastate/%s/%d/extended", c.simoBaseURL, place.SimoPathSegment(), place.ID)
	body, err := c.doRequest(ctx, http.MethodGet, endpoint, nil, true)
	if err != nil {
		return nil, err
	}
	var raw rawSimoExtended
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid SIMO sea-state JSON: %v", err), Err: err}
	}
	if raw.Status != nil && *raw.Status < 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no sea-state data for place %d (%s)", place.ID, place.Name)}
	}
	return normalizeSeaState(place, raw)
}

// DailyForecast fetches multi-day coastal forecast and tides from SIMO.
func (c *Client) DailyForecast(ctx context.Context, place Place, days int) (*DailyForecast, error) {
	if place.ID <= 0 {
		return nil, &ValidationError{Message: "place ID must be a positive integer"}
	}
	if days <= 0 || days > 10 {
		return nil, &ValidationError{Message: "days must be between 1 and 10"}
	}
	endpoint := fmt.Sprintf("%s/seastate/%s/%d/daily_extended", c.simoBaseURL, place.SimoPathSegment(), place.ID)
	body, err := c.doRequest(ctx, http.MethodGet, endpoint, nil, true)
	if err != nil {
		return nil, err
	}
	var statusProbe rawSimoStatus
	if err := json.Unmarshal(body, &statusProbe); err == nil && statusProbe.Status != nil && *statusProbe.Status < 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no daily forecast data for place %d (%s)", place.ID, place.Name)}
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
		Place:  place,
		Days:   normalizedDays,
		Source: portusSource,
	}, nil
}

// HourlyWaves fetches up to 72h of hourly wave & wind analysis/forecast for a place's nearest Portus grid point.
func (c *Client) HourlyWaves(ctx context.Context, place Place, hours int) (*HourlyWaves, error) {
	if place.ID <= 0 {
		return nil, &ValidationError{Message: "place ID must be a positive integer"}
	}
	if hours <= 0 || hours > 168 {
		return nil, &ValidationError{Message: "hours must be between 1 and 168"}
	}

	nearestURL := fmt.Sprintf("%s/puntosMalla/nearest/Wana/%d", c.portusBaseURL, place.ID)
	ptBody, err := c.doRequest(ctx, http.MethodGet, nearestURL, nil, true)
	if err != nil {
		return nil, err
	}
	var pt rawGridPoint
	if err := json.Unmarshal(ptBody, &pt); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid grid point JSON: %v", err), Err: err}
	}
	if pt.ID <= 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no wave forecast grid point found for place %d (%s)", place.ID, place.Name)}
	}

	model := strings.TrimSpace(pt.Modelo)
	if !isSafePathSlug(model) {
		model = "portus"
	}
	predURL := fmt.Sprintf("%s/predData/%s/WAVE/%d?locale=es", c.portusBaseURL, url.PathEscape(model), pt.ID)
	predBody, err := c.doRequest(ctx, http.MethodGet, predURL, nil, true)
	if err != nil {
		return nil, err
	}
	var rawEntries []rawPredEntry
	if err := json.Unmarshal(predBody, &rawEntries); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid hourly wave forecast JSON: %v", err), Err: err}
	}
	if len(rawEntries) == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no hourly wave data available for grid point %d", pt.ID)}
	}
	return normalizeHourlyWaves(place, pt, rawEntries, hours), nil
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

// Stations lists oceanographic stations measuring the specified variable (WAVE, WIND, SEA_LEVEL, WATER_TEMP, CURRENTS, SALINITY).
func (c *Client) Stations(ctx context.Context, variable string, activeOnly bool) ([]Station, error) {
	v, err := NormalizeVariable(variable)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("%s/estaciones/hist/%s?locale=es", c.portusBaseURL, url.PathEscape(v))
	body, err := c.doRequest(ctx, http.MethodGet, endpoint, nil, false)
	if err != nil {
		return nil, err
	}
	var raw []rawStation
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid stations JSON: %v", err), Err: err}
	}
	stations := make([]Station, 0, len(raw))
	for _, rs := range raw {
		if rs.ID <= 0 {
			continue
		}
		st := normalizeStation(v, rs)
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
	endpoint := fmt.Sprintf("%s/lastData/station/%d?locale=es", c.portusBaseURL, stationID)
	body, err := c.doRequest(ctx, http.MethodPost, endpoint, payload, true)
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no observation data for station %d", stationID)}
	}
	var raw RawStationObservation
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &UpstreamError{Message: fmt.Sprintf("invalid station observation JSON: %v", err), Err: err}
	}
	if strings.TrimSpace(raw.Fecha) == "" && len(raw.Datos) == 0 {
		return nil, &NotFoundError{Message: fmt.Sprintf("no observation data found for station %d", stationID)}
	}
	return NormalizeStationObservation(stationID, raw), nil
}

func (c *Client) doRequest(ctx context.Context, method, rawURL string, reqBody []byte, map404ToNotFound bool) ([]byte, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultRequestTimeout)
		defer cancel()
	}

	const maxAttempts = 2
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("request canceled: %v", ctx.Err()), Err: ctx.Err()}
		}

		var bodyReader io.Reader
		if len(reqBody) > 0 {
			bodyReader = bytes.NewReader(reqBody)
		}
		req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
		if err != nil {
			return nil, &UpstreamError{Message: fmt.Sprintf("invalid request URL: %v", err), Err: err}
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", c.userAgent)
		if len(reqBody) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, &UpstreamError{Message: fmt.Sprintf("request timed out or canceled: %v", ctx.Err()), Err: ctx.Err()}
			}
			// Do not retry blocked redirect errors.
			if strings.Contains(err.Error(), "blocked cross-origin redirect") || strings.Contains(err.Error(), "blocked HTTPS downgrade redirect") {
				return nil, &UpstreamError{Message: err.Error(), Err: err}
			}
			lastErr = &UpstreamError{Message: fmt.Sprintf("network error calling %s: %v", rawURL, err), Err: err}
			if attempt < maxAttempts && sleepContext(ctx, c.retryDelay) {
				continue
			}
			return nil, lastErr
		}

		// Classify 403 / 429 at headers BEFORE reading the body; never retry blocked responses.
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
			_ = resp.Body.Close()
			msg := fmt.Sprintf("upstream blocked or rate-limited request (HTTP %d)", resp.StatusCode)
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

		data, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = &UpstreamError{Message: fmt.Sprintf("failed reading response body: %v", readErr), StatusCode: resp.StatusCode, Err: readErr}
			if attempt < maxAttempts && sleepContext(ctx, c.retryDelay) {
				continue
			}
			return nil, lastErr
		}
		if int64(len(data)) > maxResponseBytes {
			return nil, &UpstreamError{Message: fmt.Sprintf("upstream response exceeded %d-byte safety limit", maxResponseBytes), StatusCode: resp.StatusCode}
		}

		if resp.StatusCode == http.StatusNotFound {
			if map404ToNotFound {
				return nil, &NotFoundError{Message: fmt.Sprintf("resource not found at %s", rawURL)}
			}
			return nil, &UpstreamError{Message: fmt.Sprintf("unexpected HTTP 404 from %s", rawURL), StatusCode: resp.StatusCode}
		}

		if resp.StatusCode >= 500 && resp.StatusCode <= 599 {
			lastErr = &UpstreamError{
				Message:    fmt.Sprintf("upstream server error (HTTP %d)", resp.StatusCode),
				StatusCode: resp.StatusCode,
			}
			if attempt < maxAttempts && sleepContext(ctx, c.retryDelay) {
				continue
			}
			return nil, lastErr
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &UpstreamError{
				Message:    fmt.Sprintf("unexpected HTTP status %d", resp.StatusCode),
				StatusCode: resp.StatusCode,
			}
		}

		return data, nil
	}

	if lastErr == nil {
		lastErr = errors.New("request failed without details")
	}
	return nil, lastErr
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
