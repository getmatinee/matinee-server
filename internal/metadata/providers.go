// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Package metadata fetches metadata from providers and local NFO sidecars and applies it to the library
package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/product"
)

// LRCLIB and MusicBrainz both require a descriptive client with name, version and link
var matineeUserAgent = "Matinee/" + product.Version + " (https://github.com/getmatinee/matinee)"

// Shared by every provider and artwork download, since a client per fetcher would open a fresh pool for every item
var providerHTTPClient = &http.Client{Timeout: 30 * time.Second}

// For a NAT that silently drops idle mappings, idle connections go early and HTTP/2 is pinged
func TuneHTTPTransport() {
	t, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return
	}
	t.IdleConnTimeout = 20 * time.Second
	t.ResponseHeaderTimeout = 20 * time.Second
	t.HTTP2 = &http.HTTP2Config{
		SendPingTimeout:  10 * time.Second,
		PingTimeout:      5 * time.Second,
		WriteByteTimeout: 15 * time.Second,
	}
}

// Failure of the connection itself rather than of an answer, such as one the health check closed mid-request
type transportError struct{ err error }

func (e *transportError) Error() string { return e.err.Error() }

func (e *transportError) Unwrap() error { return e.err }

// Tells a download cut off halfway apart from a disk that refused the write
type transportReader struct{ r io.Reader }

func (t transportReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && err != io.EOF {
		err = &transportError{err}
	}
	return n, err
}

// Failed on the connection or on time rather than on an answer, while the caller was not cancelled
func retryableFailure(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	var transport *transportError
	var netErr net.Error
	return errors.As(err, &transport) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

// Failed connections are not worth a second try, so the next request dials afresh
func dropIdleConnections(client *http.Client) {
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	if t, ok := transport.(interface{ CloseIdleConnections() }); ok {
		t.CloseIdleConnections()
	}
}

// Zero value means Background, and scoped copies a scan job's context into every provider a fetcher owns
type providerContext struct {
	ctx context.Context
}

func (c *providerContext) setContext(ctx context.Context) {
	c.ctx = ctx
}

// Shallow copy whose requests run under ctx. Nil stays nil, since a fetcher only builds configured providers
func scoped[P any, PP interface {
	*P
	setContext(context.Context)
}](p *P, ctx context.Context) *P {
	if p == nil {
		return nil
	}
	c := *p
	PP(&c).setContext(ctx)
	return &c
}

func requestContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// Shared by all workers of one provider, and the pause happens under the lock so concurrent workers queue instead of bursting
type requestThrottle struct {
	mu        sync.Mutex
	last      time.Time
	busyUntil time.Time
}

// Cancelled contexts end the wait early and are reported, so the caller skips the request
func (t *requestThrottle) wait(ctx context.Context, interval time.Duration) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := sleepContext(requestContext(ctx), interval-time.Since(t.last)); err != nil {
		return err
	}
	t.last = time.Now()
	return nil
}

// The interval starts when a request finished, since measuring from departure lets the next one follow a slow answer with no gap
func (t *requestThrottle) done() {
	t.mu.Lock()
	t.last = time.Now()
	t.mu.Unlock()
}

// Providers that refused a request on its retry are not asked again until providerBusyPause passes, and calls in between fail at once
func (t *requestThrottle) get(ctx context.Context, interval time.Duration, client *http.Client, rawURL string, headers map[string]string, secrets ...string) ([]byte, error) {
	t.mu.Lock()
	busyUntil := t.busyUntil
	t.mu.Unlock()
	if time.Now().Before(busyUntil) {
		return nil, &providerPausedError{host: providerHost(rawURL), left: time.Until(busyUntil)}
	}
	if err := t.wait(ctx, interval); err != nil {
		return nil, err
	}
	data, err := httpGet(ctx, client, rawURL, headers, secrets...)
	t.done()
	if errors.Is(err, ErrProviderBusy) {
		t.mu.Lock()
		t.busyUntil = time.Now().Add(max(providerBusyPause, retryAfterOf(err)))
		t.mu.Unlock()
	}
	return data, err
}

// Honours a pause longer than our own, since ignoring it is what earns a temporary ban
func retryAfterOf(err error) time.Duration {
	if status, ok := errors.AsType[*httpStatusError](err); ok {
		return status.retryAfter
	}
	return 0
}

func providerHost(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return "the provider"
}

type SearchResult struct {
	ID             string     `json:"id"`
	Title          string     `json:"title"`
	Artist         string     `json:"artist,omitempty"`
	ReleaseDate    *time.Time `json:"release_date,omitempty"`
	Overview       string     `json:"overview,omitempty"`
	PosterURL      *string    `json:"poster_url,omitempty"`
	BackdropURL    *string    `json:"backdrop_url,omitempty"`
	Series         string     `json:"series,omitempty"`
	SeriesSequence string     `json:"series_sequence,omitempty"`
	ReleaseTypes   []string   `json:"-"`
}

type AlbumDetails struct {
	ID             string
	Title          string
	Artist         string
	Overview       string
	ReleaseDate    *time.Time
	PosterURL      *string
	BackdropURL    *string
	Genres         []string
	Series         string
	Narrator       string
	SeriesSequence string
}

type AlbumProvider interface {
	SearchAlbum(artist, album string, year *int) ([]SearchResult, error)
	GetAlbumDetails(id string) (*AlbumDetails, error)
}

// fanart.tv needs a key but only supplies artwork, so it is never in the metadata provider priority
func ProviderRequiresKey(id string) bool {
	switch id {
	case "tmdb", "tvdb", "omdb", "discogs", "fanarttv":
		return true
	}
	return false
}

// The TVDB PIN stays out of it, since only subscriber accounts have one
func ProviderConfigured(id string, keys models.MetadataProviderKeys) bool {
	var key string
	switch id {
	case "tmdb":
		key = keys.TMDBAPIKey
	case "tvdb":
		key = keys.TVDBAPIKey
	case "omdb":
		key = keys.OMDbAPIKey
	case "discogs":
		key = keys.DiscogsToken
	case "fanarttv":
		key = keys.FanartTVAPIKey
	default:
		return true
	}
	return strings.TrimSpace(key) != ""
}

// Certification, Cast, DateAdded and SidecarTrailer only come from an NFO file
type TitleDetails struct {
	ID       string
	Title    string
	Overview string
	TitleFacts
	ReleaseDate    *time.Time
	PosterURL      *string
	BackdropURL    *string
	Genres         []string
	Keywords       []string
	Rating         *float64
	RatingVotes    *int
	IMDBID         *string
	TMDBID         string
	TVDBID         string
	Certifications map[string]string
	Certification  string
	Cast           []CastMember
	Locked         bool
	DateAdded      *time.Time
	SidecarTrailer string
}

type MovieDetails struct {
	TitleDetails
	Runtime *int
}

type TVDetails struct {
	TitleDetails
	Seasons     []SeasonInfo
	SeasonNames map[int]string
}

type ProviderIDs struct {
	TMDB string
	TVDB string
	IMDB string
}

// Tokens without a slot, plugin providers among them, contribute nothing, so their key never lands in a trusted TMDB column
func (ids *ProviderIDs) attribute(provider, id string) {
	if id == "" {
		return
	}
	slots := map[string]*string{
		"tmdb": &ids.TMDB,
		"tvdb": &ids.TVDB,
		"omdb": &ids.IMDB,
	}
	if slot, ok := slots[provider]; ok {
		*slot = id
	}
}

// Keys a sidecar named survive a remote match by another provider, so a TVDB hit keeps the NFO's TMDB key
func (d *TitleDetails) IDs(provider string) ProviderIDs {
	ids := ProviderIDs{TMDB: d.TMDBID, TVDB: d.TVDBID}
	if d.IMDBID != nil {
		ids.IMDB = *d.IMDBID
	}
	ids.attribute(provider, d.ID)
	return ids
}

type SeasonInfo struct {
	SeasonNumber int
	Name         string
	Overview     string
	AirDate      *time.Time
	EpisodeCount int
	PosterURL    *string
}

type EpisodeDetails struct {
	ID            string
	Name          string
	Overview      string
	SeasonNumber  int
	EpisodeNumber int
	AirDate       *time.Time
	StillURL      *string
	Rating        *float64
	Runtime       *int
}

// Source is "local" for a file in the media folder, which is offered as an /api/assets URL
type ImageCandidate struct {
	URL    string `json:"url"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Source string `json:"source,omitempty"`
}

type ImageSet struct {
	Posters   []ImageCandidate `json:"posters"`
	Backdrops []ImageCandidate `json:"backdrops"`
	Stills    []ImageCandidate `json:"stills,omitempty"`
}

type Rating struct {
	Source string
	Value  float64
	Votes  int
}

// Caps provider bodies read into memory, so a huge response cannot OOM the process on the scan path
const maxMetadataResponseBytes = 16 << 20

// Secrets under four characters stay unmasked, because TheAudioDB's free key is one digit and masking it would mangle the URL
func redactURL(rawURL string, secrets ...string) string {
	redacted := rawURL
	if i := strings.IndexByte(redacted, '?'); i >= 0 {
		redacted = redacted[:i]
	}
	for _, secret := range secrets {
		if len(secret) < 4 {
			continue
		}
		redacted = strings.ReplaceAll(redacted, secret, "REDACTED")
		if escaped := url.PathEscape(secret); escaped != secret {
			redacted = strings.ReplaceAll(redacted, escaped, "REDACTED")
		}
	}
	return redacted
}

// Handed back without a request while the provider is left alone
type providerPausedError struct {
	host string
	left time.Duration
}

// Duration, since a clock time in the text would show the container's zone next to a log stamped in the server's
func (e *providerPausedError) Error() string {
	return fmt.Sprintf("%s is paused for another %s after refusing requests: %v", e.host, e.left.Round(time.Second), ErrProviderBusy)
}

func (e *providerPausedError) Unwrap() error {
	return ErrProviderBusy
}

// How long the provider behind err is left alone from now on. Zero for an error that is not a refusal
func BusyPause(err error) time.Duration {
	if paused, ok := errors.AsType[*providerPausedError](err); ok {
		return paused.left
	}
	var status *httpStatusError
	if errors.As(err, &status) && rateLimited(status.Status) {
		return max(providerBusyPause, status.retryAfter)
	}
	if errors.Is(err, ErrProviderBusy) {
		return providerBusyPause
	}
	return 0
}

// Retry and re-auth decisions match the status through hasHTTPStatus, since the message carries the redacted URL
type httpStatusError struct {
	Status     int
	URL        string
	retryAfter time.Duration
}

// The default covers MusicBrainz and Discogs, which push back without Retry-After, and the cap keeps a hostile value from holding a worker
const (
	retryAfterDefault = 3 * time.Second
	retryAfterMax     = 30 * time.Second
)

func rateLimited(status int) bool {
	return status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable
}

// Seconds or an HTTP date, and now or the past counts as no hint since MusicBrainz sheds load with "Retry-After: 0"
func retryAfterDelay(resp *http.Response) time.Duration {
	header := strings.TrimSpace(resp.Header.Get("Retry-After"))
	delay := retryAfterDefault
	if secs, err := strconv.Atoi(header); err == nil {
		delay = time.Duration(secs) * time.Second
	} else if at, err := http.ParseTime(header); err == nil {
		delay = time.Until(at)
	}
	if delay <= 0 {
		delay = retryAfterDefault
	}
	return delay
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.URL)
}

// Rate-limit refusals and the pause after one, which decide nothing about the item asked for
var ErrProviderBusy = errors.New("provider is busy")

func (e *httpStatusError) Is(target error) bool {
	return target == ErrProviderBusy && rateLimited(e.Status)
}

// How long a provider is left alone after it still refused a request on the retry
const providerBusyPause = time.Minute

// Reports an answer that the item does not exist, which for a stored id means the catalog removed or merged the entry
func NotFound(err error) bool {
	return hasHTTPStatus(err, http.StatusNotFound)
}

// Reports a failure that says nothing about the item asked for, as without a network, with a refused key or from a provider that is down
func Unanswered(err error) bool {
	return err != nil && !hasHTTPStatus(err, http.StatusBadRequest, http.StatusNotFound, http.StatusGone, http.StatusUnprocessableEntity, http.StatusInternalServerError)
}

// Lookups in a row without an answer after which a sweep leaves the rest for its next run
const UnansweredLimit = 5

func hasHTTPStatus(err error, statuses ...int) bool {
	var status *httpStatusError
	if !errors.As(err, &status) {
		return false
	}
	return slices.Contains(statuses, status.Status)
}

// MusicBrainz and Discogs reject requests without a descriptive agent, and a fresh map lets a provider add its own authorization
func jsonHeaders() map[string]string {
	return map[string]string{
		"User-Agent": matineeUserAgent,
		"Accept":     "application/json",
	}
}

func httpGet(ctx context.Context, client *http.Client, rawURL string, headers map[string]string, secrets ...string) ([]byte, error) {
	return httpRequest(ctx, client, http.MethodGet, rawURL, nil, headers, secrets...)
}

// Retries a 429 or 503 once after the pause it asks for, and no error may repeat the raw URL, so named secrets are stripped first
func httpRequest(ctx context.Context, client *http.Client, method, rawURL string, body []byte, headers map[string]string, secrets ...string) ([]byte, error) {
	ctx = requestContext(ctx)
	data, err := doProviderRequest(ctx, client, method, rawURL, body, headers, secrets...)
	// GETs that failed on their connection are asked once more on a fresh one, since the pooled one usually died
	if method == http.MethodGet && retryableFailure(ctx, err) {
		dropIdleConnections(client)
		data, err = doProviderRequest(ctx, client, method, rawURL, body, headers, secrets...)
	}
	var status *httpStatusError
	if !errors.As(err, &status) || !rateLimited(status.Status) {
		return data, err
	}
	if err := sleepContext(ctx, min(status.retryAfter, retryAfterMax)); err != nil {
		return nil, err
	}
	return doProviderRequest(ctx, client, method, rawURL, body, headers, secrets...)
}

func doProviderRequest(ctx context.Context, client *http.Client, method, rawURL string, body []byte, headers map[string]string, secrets ...string) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, fmt.Errorf("invalid provider URL %s", redactURL(rawURL, secrets...))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		// Transport failures arrive as a *url.Error that repeats the raw URL, so it is rebuilt from the redacted one
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			return nil, &transportError{fmt.Errorf("%s %s: %w", urlErr.Op, redactURL(rawURL, secrets...), urlErr.Err)}
		}
		return nil, &transportError{err}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		status := &httpStatusError{Status: resp.StatusCode, URL: redactURL(rawURL, secrets...)}
		if rateLimited(resp.StatusCode) {
			status.retryAfter = retryAfterDelay(resp)
		}
		return nil, status
	}
	return io.ReadAll(io.LimitReader(transportReader{resp.Body}, maxMetadataResponseBytes))
}

// Goes through the provider's own getter, which keeps its headers, throttle, retries and redaction secrets in force
func fetchJSON[T any](get func(string) ([]byte, error), rawURL string) (*T, error) {
	data, err := get(rawURL)
	if err != nil {
		return nil, err
	}
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Full dates, NFO timestamps and the year-month and year-only forms MusicBrainz and the album catalogs return, and nil rather than a zero date
func ParseReleaseDate(value string) *time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	for _, layout := range []string{"2006-01-02", "2006-01-02 15:04:05", "2006-01", "2006"} {
		if t, err := time.Parse(layout, value); err == nil && t.Year() > 0 {
			return &t
		}
	}
	return nil
}

// The same for the optional date fields TMDB and TVDB spell as JSON nulls
func parseOptionalDate(value *string) *time.Time {
	if value == nil {
		return nil
	}
	return ParseReleaseDate(*value)
}
