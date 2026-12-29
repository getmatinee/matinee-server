// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Which providers need a key, and that credentials never survive into an error string on their way to the API, the log and cast_sync_error

package metadata

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
)

const testAPIKey = "0123456789abcdef0123456789abcdef"

func assertNoSecret(t *testing.T, message string) {
	t.Helper()
	if message == "" {
		t.Fatal("expected an error message")
	}
	if strings.Contains(message, testAPIKey) {
		t.Fatalf("error leaks the API key: %s", message)
	}
	if strings.Contains(message, "api_key") || strings.Contains(message, "apikey") {
		t.Fatalf("error leaks a credential parameter: %s", message)
	}
}

func TestHTTPGetErrorHidesQueryCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := httpGet(context.Background(), srv.Client(), srv.URL+"/movie/550?api_key="+testAPIKey+"&language=en", nil)
	if err == nil {
		t.Fatal("expected an error for HTTP 404")
	}
	assertNoSecret(t, err.Error())
	if !strings.Contains(err.Error(), "/movie/550") {
		t.Fatalf("error should still name the request path: %s", err)
	}
}

func TestHTTPGetErrorHidesPathCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := httpGet(context.Background(), srv.Client(), srv.URL+"/api/v1/json/"+testAPIKey+"/album.php?m=1", nil, testAPIKey)
	if err == nil {
		t.Fatal("expected an error for HTTP 500")
	}
	assertNoSecret(t, err.Error())
}

func TestHTTPGetTransportErrorHidesCredentials(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	client := srv.Client()
	target := srv.URL + "/search/movie?api_key=" + testAPIKey
	srv.Close()

	_, err := httpGet(context.Background(), client, target, nil)
	if err == nil {
		t.Fatal("expected a transport error against a closed server")
	}
	assertNoSecret(t, err.Error())
}

func TestProviderKeyRequirements(t *testing.T) {
	keys := models.MetadataProviderKeys{
		TMDBAPIKey:     "tm-key",
		OMDbAPIKey:     "   ",
		DiscogsToken:   "",
		FanartTVAPIKey: "fa-key",
	}
	cases := []struct {
		provider    string
		requiresKey bool
		configured  bool
	}{
		{"tmdb", true, true},
		{"tvdb", true, false},
		{"omdb", true, false},
		{"fanarttv", true, true},
		{"local", false, true},
		{"musicbrainz", false, true},
		{"discogs", true, false},
		{"audiodb", false, true},
		{"audible", false, true},
		{"storytel", false, true},
		{"my-plugin", false, true},
	}
	for _, tc := range cases {
		if got := ProviderRequiresKey(tc.provider); got != tc.requiresKey {
			t.Errorf("%s requires a key = %v, want %v", tc.provider, got, tc.requiresKey)
		}
		if got := ProviderConfigured(tc.provider, keys); got != tc.configured {
			t.Errorf("%s configured = %v, want %v", tc.provider, got, tc.configured)
		}
	}
}

func TestRedactURLKeepsShortSecretsIntact(t *testing.T) {
	// TheAudioDB's free key is the single digit 2, and masking it would replace every 2 in the URL
	got := redactURL("https://www.theaudiodb.com/api/v1/json/2/album.php?m=2", "2")
	if got != "https://www.theaudiodb.com/api/v1/json/2/album.php" {
		t.Fatalf("unexpected redaction: %s", got)
	}
}

// Answers the first `limited` requests with 429 and the given Retry-After, then 200 with the body "ok"
func rateLimitedServer(t *testing.T, limited int, retryAfter string, requests *int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*requests++
		if *requests <= limited {
			w.Header().Set("Retry-After", retryAfter)
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestHTTPRequestRetriesOnceAfterRetryAfter(t *testing.T) {
	requests := 0
	srv := rateLimitedServer(t, 1, "1", &requests)

	started := time.Now()
	data, err := httpGet(context.Background(), srv.Client(), srv.URL+"/search", nil)
	if err != nil {
		t.Fatalf("a single 429 must be absorbed: %v", err)
	}
	if string(data) != "ok" {
		t.Errorf("body = %q, want the retried answer", data)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want the rejected one plus the retry", requests)
	}
	if waited := time.Since(started); waited < time.Second {
		t.Errorf("retried after %v, want at least the advertised second", waited)
	}
}

func TestHTTPRequestSurfacesPersistentRateLimit(t *testing.T) {
	requests := 0
	srv := rateLimitedServer(t, 2, "0", &requests)

	_, err := httpGet(context.Background(), srv.Client(), srv.URL+"/search?api_key="+testAPIKey, nil)
	if !hasHTTPStatus(err, http.StatusTooManyRequests) {
		t.Fatalf("a repeated 429 must surface as the status error, got %v", err)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want exactly one retry", requests)
	}
	assertNoSecret(t, err.Error())
}

func TestRetryAfterDelayBounds(t *testing.T) {
	response := func(header string) *http.Response {
		resp := &http.Response{Header: http.Header{}}
		if header != "" {
			resp.Header.Set("Retry-After", header)
		}
		return resp
	}
	tests := []struct {
		name   string
		header string
		want   time.Duration
	}{
		{"seconds are honoured", "5", 5 * time.Second},
		{"a missing header falls back to the default", "", retryAfterDefault},
		{"a long pause is reported as the provider asked for it", "3600", time.Hour},
		{"a date in the past falls back to the default", "Sun, 06 Nov 1994 08:49:37 GMT", retryAfterDefault},
		{"a hint of zero falls back to the default", "0", retryAfterDefault},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryAfterDelay(response(tc.header)); got != tc.want {
				t.Errorf("delay = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestThrottleWaitStopsOnCancelledContext(t *testing.T) {
	throttle := &requestThrottle{last: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	started := time.Now()
	err := throttle.wait(ctx, 10*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the context error", err)
	}
	if time.Since(started) > time.Second {
		t.Error("a cancelled caller must not sit out the interval")
	}
	if err := throttle.wait(context.Background(), 0); err != nil {
		t.Errorf("a zero interval must pass straight through: %v", err)
	}
}

func TestFetcherWithContextScopesEveryProvider(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	t.Cleanup(srv.Close)
	f := NewMetadataFetcher(models.MetadataSettings{
		Providers: models.MetadataProviderKeys{TMDBAPIKey: "test", FanartTVAPIKey: "test"},
	})
	f.tmdb.baseURL = srv.URL
	f.tmdb.client = srv.Client()
	f.fanarttv.mb.baseURL = srv.URL
	f.fanarttv.mb.client = srv.Client()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	scopedFetcher := f.WithContext(ctx)
	if _, err := scopedFetcher.tmdb.SearchMovie("Alien", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("tmdb under a cancelled context = %v, want the context error", err)
	}
	if _, err := scopedFetcher.fanarttv.mb.get(srv.URL + "/artist"); !errors.Is(err, context.Canceled) {
		t.Errorf("the fanart.tv MusicBrainz lookup must follow the context, got %v", err)
	}
	if scopedFetcher.tvdb != nil {
		t.Error("an unconfigured provider must stay nil after scoping")
	}
	if _, err := f.tmdb.SearchMovie("Alien", nil); err != nil {
		t.Errorf("the original fetcher must keep working under Background: %v", err)
	}
}

func TestABusyProviderIsLeftAloneForAPause(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(srv.Close)
	throttle := &requestThrottle{}

	_, err := throttle.get(context.Background(), 0, srv.Client(), srv.URL+"/ws/2/release-group", nil)
	if !errors.Is(err, ErrProviderBusy) || requests != 2 {
		t.Fatalf("first call = %v after %d requests, want a busy error after the retry", err, requests)
	}
	_, err = throttle.get(context.Background(), 0, srv.Client(), srv.URL+"/ws/2/release-group", nil)
	if !errors.Is(err, ErrProviderBusy) || requests != 2 {
		t.Fatalf("call during the pause = %v after %d requests, want a busy error without a request", err, requests)
	}
	if !strings.Contains(err.Error(), strings.TrimPrefix(srv.URL, "http://")) {
		t.Errorf("pause error %q does not name the provider host", err)
	}
	if !regexp.MustCompile(`paused for another (\d+m)?\d+s `).MatchString(err.Error()) || regexp.MustCompile(`\d{2}:\d{2}`).MatchString(err.Error()) {
		t.Errorf("pause error %q, want the remaining pause as a duration instead of a clock time", err)
	}

	for _, left := range []time.Duration{20 * time.Second, 5 * time.Minute} {
		throttle.busyUntil = time.Now().Add(left)
		_, err := throttle.get(context.Background(), 0, srv.Client(), srv.URL, nil)
		if pause := BusyPause(fmt.Errorf("album: %w", err)); pause > left || pause < left-5*time.Second {
			t.Errorf("a pause with %s left is reported as %s", left, pause)
		}
	}

	throttle.mu.Lock()
	throttle.busyUntil = time.Now().Add(-time.Second)
	throttle.mu.Unlock()
	if _, err := throttle.get(context.Background(), 0, srv.Client(), srv.URL, nil); !errors.Is(err, ErrProviderBusy) || requests != 4 {
		t.Errorf("call after the pause = %v after %d requests, want the provider asked again", err, requests)
	}
	if errors.Is(&httpStatusError{Status: http.StatusNotFound}, ErrProviderBusy) {
		t.Error("a 404 is an answer, not a busy provider")
	}
}

// Otherwise an answer slower than the interval would be followed at once by the next request
func TestTheIntervalStartsWhenAResponseArrives(t *testing.T) {
	const answer = 80 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(answer)
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	throttle := &requestThrottle{}
	const interval = 120 * time.Millisecond

	if _, err := throttle.get(context.Background(), interval, srv.Client(), srv.URL, nil); err != nil {
		t.Fatalf("first call: %v", err)
	}
	start := time.Now()
	if _, err := throttle.get(context.Background(), interval, srv.Client(), srv.URL, nil); err != nil {
		t.Fatalf("second call: %v", err)
	}
	waited := time.Since(start) - answer
	if waited < interval-20*time.Millisecond {
		t.Errorf("the second request left %s after the first answer, want about %s", waited, interval)
	}
}

// Ignoring what the provider asked for earns a ban, while the wait inside one request stays capped
func TestALongerRetryAfterOutranksOurOwnPause(t *testing.T) {
	asked := 10 * time.Minute
	err := &httpStatusError{Status: http.StatusTooManyRequests, retryAfter: asked}
	if got := retryAfterOf(err); got != asked {
		t.Errorf("pause = %s, want the one the provider asked for", got)
	}
	if got := retryAfterOf(&httpStatusError{Status: http.StatusNotFound}); got != 0 {
		t.Errorf("a status that asked for nothing yields %s, want none", got)
	}
	if min(asked, retryAfterMax) != retryAfterMax {
		t.Error("the wait inside one request must stay capped")
	}
}

func TestDiscogsSearchWithoutATokenAsksNothing(t *testing.T) {
	var asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = w.Write([]byte(`{"results":[{"id":1,"title":"Pink Floyd - The Wall","year":"1979"}]}`))
	}))
	defer srv.Close()

	anonymous := NewDiscogsProvider("  ")
	anonymous.baseURL = srv.URL
	if results, err := anonymous.SearchAlbum("Pink Floyd", "The Wall", nil); err == nil || len(results) != 0 {
		t.Errorf("search without a token = %v, %v, want an error and no results", results, err)
	}
	if asked.Load() != 0 {
		t.Errorf("Discogs was asked %d times without a token, and it answers 401 to each", asked.Load())
	}

	authenticated := NewDiscogsProvider("token")
	authenticated.baseURL = srv.URL
	results, err := authenticated.SearchAlbum("Pink Floyd", "The Wall", nil)
	if err != nil || len(results) != 1 || results[0].Title != "The Wall" {
		t.Errorf("search with a token = %v, %v", results, err)
	}
}
