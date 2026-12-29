// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Plugin metadata providers that join the per-library priority, and plugin filename parsers called scanners

package plugins

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/getmatinee/matinee-server/internal/metadata"
)

func (i *Instance) callJS(fn goja.Callable, args ...any) (any, error) {
	var result any
	err := i.runOnExecutor(func() error {
		values := make([]goja.Value, len(args))
		for idx, arg := range args {
			values[idx] = i.vm.ToValue(arg)
		}
		v, err := fn(goja.Undefined(), values...)
		if err != nil {
			return err
		}
		if v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
			result = v.Export()
		}
		return nil
	})
	return result, err
}

func decodeInto(value any, target any) error {
	if value == nil {
		return fmt.Errorf("plugin returned nothing")
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, target)
}

func parseDate(value string, year int) *time.Time {
	if t := metadata.ParseReleaseDate(value); t != nil {
		return t
	}
	if year > 0 {
		t := time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC)
		return &t
	}
	return nil
}

type jsSearchResult struct {
	ID          any    `json:"id"`
	Title       string `json:"title"`
	Year        int    `json:"year,omitempty"`
	ReleaseDate string `json:"release_date,omitempty"`
	Overview    string `json:"overview,omitempty"`
	PosterURL   string `json:"poster_url,omitempty"`
	BackdropURL string `json:"backdrop_url,omitempty"`
}

type jsDetails struct {
	ID           any      `json:"id"`
	Title        string   `json:"title,omitempty"`
	Name         string   `json:"name,omitempty"`
	Overview     string   `json:"overview,omitempty"`
	ReleaseDate  string   `json:"release_date,omitempty"`
	FirstAirDate string   `json:"first_air_date,omitempty"`
	Year         int      `json:"year,omitempty"`
	PosterURL    string   `json:"poster_url,omitempty"`
	BackdropURL  string   `json:"backdrop_url,omitempty"`
	Genres       []string `json:"genres,omitempty"`
	Rating       *float64 `json:"rating,omitempty"`
	RatingVotes  *int     `json:"rating_votes,omitempty"`
	Runtime      *int     `json:"runtime,omitempty"`
	IMDBID       string   `json:"imdb_id,omitempty"`
}

func anyToID(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

type jsMetadataProvider struct {
	instance   *Instance
	id         string
	mediaTypes map[string]bool
	search     goja.Callable
	details    goja.Callable
}

func (p *jsMetadataProvider) ProviderID() string { return p.id }

func (p *jsMetadataProvider) SupportsMediaType(mediaType string) bool {
	return p.mediaTypes[mediaType]
}

func (p *jsMetadataProvider) Search(query string, year *int, mediaType string) ([]metadata.SearchResult, error) {
	var yearArg any
	if year != nil {
		yearArg = *year
	}
	raw, err := p.instance.callJS(p.search, query, yearArg, mediaType)
	if err != nil {
		return nil, err
	}
	var rows []jsSearchResult
	if err := decodeInto(raw, &rows); err != nil {
		return nil, fmt.Errorf("provider %s returned an invalid search result: %w", p.id, err)
	}
	out := make([]metadata.SearchResult, 0, len(rows))
	for _, row := range rows {
		result := metadata.SearchResult{
			ID:          anyToID(row.ID),
			Title:       row.Title,
			Overview:    row.Overview,
			ReleaseDate: parseDate(row.ReleaseDate, row.Year),
		}
		if row.PosterURL != "" {
			poster := row.PosterURL
			result.PosterURL = &poster
		}
		if row.BackdropURL != "" {
			backdrop := row.BackdropURL
			result.BackdropURL = &backdrop
		}
		out = append(out, result)
	}
	return out, nil
}

func (p *jsMetadataProvider) fetchDetails(id, mediaType string) (*jsDetails, error) {
	raw, err := p.instance.callJS(p.details, id, mediaType)
	if err != nil {
		return nil, err
	}
	var details jsDetails
	if err := decodeInto(raw, &details); err != nil {
		return nil, fmt.Errorf("provider %s returned invalid details: %w", p.id, err)
	}
	return &details, nil
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (p *jsMetadataProvider) MovieDetails(id string) (*metadata.MovieDetails, error) {
	d, err := p.fetchDetails(id, "movie")
	if err != nil {
		return nil, err
	}
	title := d.Title
	if title == "" {
		title = d.Name
	}
	if title == "" {
		return nil, fmt.Errorf("provider %s returned details without a title", p.id)
	}
	return &metadata.MovieDetails{
		ID:          anyToID(d.ID),
		Title:       title,
		Overview:    d.Overview,
		ReleaseDate: parseDate(d.ReleaseDate, d.Year),
		PosterURL:   strPtr(d.PosterURL),
		BackdropURL: strPtr(d.BackdropURL),
		Genres:      d.Genres,
		Rating:      d.Rating,
		RatingVotes: d.RatingVotes,
		IMDBID:      strPtr(d.IMDBID),
		Runtime:     d.Runtime,
	}, nil
}

func (p *jsMetadataProvider) TVDetails(id string) (*metadata.TVDetails, error) {
	d, err := p.fetchDetails(id, "tv_series")
	if err != nil {
		return nil, err
	}
	name := d.Name
	if name == "" {
		name = d.Title
	}
	if name == "" {
		return nil, fmt.Errorf("provider %s returned details without a name", p.id)
	}
	firstAir := d.FirstAirDate
	if firstAir == "" {
		firstAir = d.ReleaseDate
	}
	return &metadata.TVDetails{
		ID:          anyToID(d.ID),
		Title:       name,
		Overview:    d.Overview,
		ReleaseDate: parseDate(firstAir, d.Year),
		PosterURL:   strPtr(d.PosterURL),
		BackdropURL: strPtr(d.BackdropURL),
		Genres:      d.Genres,
		Rating:      d.Rating,
		RatingVotes: d.RatingVotes,
		IMDBID:      strPtr(d.IMDBID),
	}, nil
}

type ParsedMovie struct {
	Title string `json:"title"`
	Year  *int   `json:"year,omitempty"`
}

type ParsedEpisode struct {
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	Title   string `json:"title,omitempty"`
}

// Returning false or nil falls back to the built-in parsing
type NameParser interface {
	ScannerID() string
	ParseMovie(path string) (*ParsedMovie, bool)
	ParseEpisode(path string) (*ParsedEpisode, bool)
}

type jsScanner struct {
	instance     *Instance
	id           string
	parseMovie   goja.Callable
	parseEpisode goja.Callable
}

func (s *jsScanner) ScannerID() string { return s.id }

func (s *jsScanner) ParseMovie(path string) (*ParsedMovie, bool) {
	if s.parseMovie == nil {
		return nil, false
	}
	raw, err := s.instance.callJS(s.parseMovie, path)
	if err != nil {
		s.instance.appendLog("error", fmt.Sprintf("scanner parseMovie error: %v", err))
		return nil, false
	}
	if raw == nil {
		return nil, false
	}
	var parsed ParsedMovie
	if decodeInto(raw, &parsed) != nil || strings.TrimSpace(parsed.Title) == "" {
		return nil, false
	}
	return &parsed, true
}

func (s *jsScanner) ParseEpisode(path string) (*ParsedEpisode, bool) {
	if s.parseEpisode == nil {
		return nil, false
	}
	raw, err := s.instance.callJS(s.parseEpisode, path)
	if err != nil {
		s.instance.appendLog("error", fmt.Sprintf("scanner parseEpisode error: %v", err))
		return nil, false
	}
	if raw == nil {
		return nil, false
	}
	var parsed ParsedEpisode
	if decodeInto(raw, &parsed) != nil || parsed.Episode <= 0 {
		return nil, false
	}
	if parsed.Season <= 0 {
		parsed.Season = 1
	}
	return &parsed, true
}

var (
	scannerMu sync.RWMutex
	scanners  = map[string]NameParser{}
)

func registerScanner(s NameParser) {
	scannerMu.Lock()
	scanners[strings.ToLower(s.ScannerID())] = s
	scannerMu.Unlock()
}

func unregisterScanner(id string) {
	scannerMu.Lock()
	delete(scanners, strings.ToLower(id))
	scannerMu.Unlock()
}

func ScannerByID(id string) (NameParser, bool) {
	scannerMu.RLock()
	defer scannerMu.RUnlock()
	s, ok := scanners[strings.ToLower(id)]
	return s, ok
}

func ScannerIDs() []string {
	scannerMu.RLock()
	defer scannerMu.RUnlock()
	ids := make([]string, 0, len(scanners))
	for id := range scanners {
		ids = append(ids, id)
	}
	return ids
}

// Each API has its own scope, since adding a metadata source is no licence to replace the filename parser
func (i *Instance) installExtensionAPI(host *goja.Object) {
	if i.manifest.HasScope("metadata-providers") {
		i.installMetadataProviderAPI(host)
	}
	if i.manifest.HasScope("scanners") {
		i.installScannerAPI(host)
	}
}

func (i *Instance) installMetadataProviderAPI(host *goja.Object) {
	_ = host.Set("registerMetadataProvider", func(def *goja.Object) {
		id := strings.ToLower(strings.TrimSpace(def.Get("id").String()))
		if id == "" || metadata.IsBuiltinProviderID(id) {
			panic(i.vm.ToValue("registerMetadataProvider: id missing or reserved"))
		}
		searchFn, okSearch := goja.AssertFunction(def.Get("search"))
		detailsFn, okDetails := goja.AssertFunction(def.Get("details"))
		if !okSearch || !okDetails {
			panic(i.vm.ToValue("registerMetadataProvider: search and details functions are required"))
		}
		mediaTypes := map[string]bool{}
		if raw := def.Get("mediaTypes"); raw != nil && !goja.IsUndefined(raw) && !goja.IsNull(raw) {
			var list []string
			if decodeInto(raw.Export(), &list) == nil {
				for _, mt := range list {
					mediaTypes[mt] = true
				}
			}
		}
		if len(mediaTypes) == 0 {
			mediaTypes = map[string]bool{"movie": true, "tv_series": true}
		}
		provider := &jsMetadataProvider{instance: i, id: id, mediaTypes: mediaTypes, search: searchFn, details: detailsFn}
		metadata.RegisterExternalProvider(provider)
		i.mu.Lock()
		i.providerIDs = append(i.providerIDs, id)
		i.mu.Unlock()
		i.appendLog("info", "registered metadata provider: "+id)
	})
}

func (i *Instance) installScannerAPI(host *goja.Object) {
	_ = host.Set("registerScanner", func(def *goja.Object) {
		id := strings.ToLower(strings.TrimSpace(def.Get("id").String()))
		if id == "" || id == "matinee-default" {
			panic(i.vm.ToValue("registerScanner: id missing or reserved"))
		}
		scanner := &jsScanner{instance: i, id: id}
		if fn, ok := goja.AssertFunction(def.Get("parseMovie")); ok {
			scanner.parseMovie = fn
		}
		if fn, ok := goja.AssertFunction(def.Get("parseEpisode")); ok {
			scanner.parseEpisode = fn
		}
		if scanner.parseMovie == nil && scanner.parseEpisode == nil {
			panic(i.vm.ToValue("registerScanner: parseMovie or parseEpisode is required"))
		}
		registerScanner(scanner)
		i.mu.Lock()
		i.scannerIDs = append(i.scannerIDs, id)
		i.mu.Unlock()
		i.appendLog("info", "registered scanner: "+id)
	})
}

func (i *Instance) unregisterExtensions() {
	i.mu.Lock()
	providerIDs := i.providerIDs
	scannerIDs := i.scannerIDs
	authProvider := i.authProvider
	i.providerIDs = nil
	i.scannerIDs = nil
	i.authProvider = false
	i.mu.Unlock()
	for _, id := range providerIDs {
		metadata.UnregisterExternalProvider(id)
	}
	for _, id := range scannerIDs {
		unregisterScanner(id)
	}
	if authProvider {
		UnregisterAuthProvider(i.manifest.ID)
	}
}
