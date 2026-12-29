// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// TVDB offering token login, TV series search and series details lookup

package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	lang "golang.org/x/text/language"
)

// TVDB publishes no per-second cap, so a small gap only keeps concurrent scan workers from bursting
var tvdbThrottle requestThrottle

const tvdbInterval = 50 * time.Millisecond

// Tokens stay valid for a month, so one login per process serves every provider a scan builds per item
var tvdbTokens = struct {
	mu    sync.Mutex
	byKey map[string]tvdbToken
}{byKey: map[string]tvdbToken{}}

type tvdbToken struct {
	value   string
	expires time.Time
}

const tvdbTokenLifetime = 12 * time.Hour

type TVDBProvider struct {
	providerContext
	APIKey   string
	Pin      string
	Token    string
	Language string
	client   *http.Client
	baseURL  string
}

func NewTVDBProvider(apiKey, pin, language string) *TVDBProvider {
	return &TVDBProvider{
		APIKey:   apiKey,
		Pin:      pin,
		Language: normalizeTVDBLanguage(language),
		client:   providerHTTPClient,
		baseURL:  "https://api4.thetvdb.com/v4",
	}
}

func (p *TVDBProvider) WithContext(ctx context.Context) *TVDBProvider {
	return scoped(p, ctx)
}

// TheTVDB expects an ISO 639-2/T code, so "de-DE" becomes "deu" and "pt-PT" becomes "por"
func normalizeTVDBLanguage(language string) string {
	language = strings.TrimSpace(language)
	if language == "" {
		return ""
	}
	tag, err := lang.All.Parse(language)
	if err != nil || tag == lang.Und {
		return strings.ToLower(language)
	}
	base, confidence := tag.Base()
	if confidence == lang.No {
		return strings.ToLower(language)
	}
	return strings.ToLower(base.ISO3())
}

type tvdbLoginResponse struct {
	Data struct {
		Token string `json:"token"`
	} `json:"data"`
}

type tvdbSearchResponse struct {
	Data []tvdbSearchResult `json:"data"`
}

type tvdbSearchResult struct {
	ID         string  `json:"tvdb_id"`
	Title      string  `json:"name"`
	Overview   string  `json:"overview"`
	FirstAired *string `json:"first_air_time"`
	Poster     *string `json:"image_url"`
}

// The v4 SeriesExtendedRecord, which names its fields differently from a search result
type tvdbSeriesDetails struct {
	Data struct {
		ID         int64   `json:"id"`
		Name       string  `json:"name"`
		Overview   string  `json:"overview"`
		FirstAired *string `json:"firstAired"`
		Poster     *string `json:"image"`
		Genres     []struct {
			Name string `json:"name"`
		} `json:"genres"`
		RemoteIDs []struct {
			ID         string `json:"id"`
			SourceName string `json:"sourceName"`
		} `json:"remoteIds"`
		Artworks []tvdbArtwork `json:"artworks"`
	} `json:"data"`
}

type tvdbArtwork struct {
	Image string  `json:"image"`
	Type  int     `json:"type"`
	Score float64 `json:"score"`
}

// Artwork type 3 of the v4 /artwork/types list, where 1 is the wide banner strip
const tvdbSeriesBackground = 3

// The best-scored series background, or nil when the record carries none
func tvdbBackground(artworks []tvdbArtwork) *string {
	best := -1
	for i, a := range artworks {
		if a.Type == tvdbSeriesBackground && a.Image != "" && (best < 0 || a.Score > artworks[best].Score) {
			best = i
		}
	}
	if best < 0 {
		return nil
	}
	return tvdbArtworkURL(&artworks[best].Image)
}

// Artwork paths arrive relative to the artwork host, except for the rows that already carry a full URL
func tvdbArtworkURL(path *string) *string {
	if path == nil || *path == "" {
		return nil
	}
	if strings.HasPrefix(*path, "http") {
		return path
	}
	full := "https://artworks.thetvdb.com" + *path
	return &full
}

// The base URL is part of the key because a token is only good against the host that issued it
func (p *TVDBProvider) tokenKey() string {
	return p.baseURL + "\n" + p.APIKey + "\n" + p.Pin
}

func (p *TVDBProvider) cachedToken() string {
	tvdbTokens.mu.Lock()
	defer tvdbTokens.mu.Unlock()
	token, ok := tvdbTokens.byKey[p.tokenKey()]
	if !ok || time.Now().After(token.expires) {
		return ""
	}
	return token.value
}

func (p *TVDBProvider) storeToken(value string) {
	tvdbTokens.mu.Lock()
	defer tvdbTokens.mu.Unlock()
	tvdbTokens.byKey[p.tokenKey()] = tvdbToken{value: value, expires: time.Now().Add(tvdbTokenLifetime)}
}

// Newer tokens another worker stored in the meantime are left alone
func (p *TVDBProvider) forgetToken(value string) {
	tvdbTokens.mu.Lock()
	defer tvdbTokens.mu.Unlock()
	key := p.tokenKey()
	if tvdbTokens.byKey[key].value == value {
		delete(tvdbTokens.byKey, key)
	}
}

func (p *TVDBProvider) login() error {
	if p.APIKey == "" {
		return fmt.Errorf("TVDB API key not configured")
	}
	credentials := map[string]string{"apikey": p.APIKey}
	if p.Pin != "" {
		credentials["pin"] = p.Pin
	}
	body, err := json.Marshal(credentials)
	if err != nil {
		return err
	}
	if err := tvdbThrottle.wait(p.ctx, tvdbInterval); err != nil {
		return err
	}
	headers := map[string]string{"Content-Type": "application/json"}
	data, err := httpRequest(p.ctx, p.client, http.MethodPost, p.baseURL+"/login", body, headers)
	if err != nil {
		return fmt.Errorf("TVDB login failed: %w", err)
	}
	var resp tvdbLoginResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return err
	}
	if resp.Data.Token == "" {
		return fmt.Errorf("TVDB login returned no token")
	}
	p.Token = resp.Data.Token
	p.storeToken(p.Token)
	return nil
}

func (p *TVDBProvider) ensureToken() error {
	if p.Token != "" {
		return nil
	}
	if p.Token = p.cachedToken(); p.Token != "" {
		return nil
	}
	return p.login()
}

func (p *TVDBProvider) get(u string) ([]byte, error) {
	if err := p.ensureToken(); err != nil {
		return nil, err
	}
	data, err := p.tokenGet(u)
	if hasHTTPStatus(err, http.StatusUnauthorized) {
		p.forgetToken(p.Token)
		p.Token = ""
		if err := p.login(); err != nil {
			return nil, err
		}
		return p.tokenGet(u)
	}
	return data, err
}

func (p *TVDBProvider) tokenGet(u string) ([]byte, error) {
	headers := map[string]string{"Authorization": "Bearer " + p.Token}
	if p.Language != "" {
		headers["Accept-Language"] = p.Language
	}
	return tvdbThrottle.get(p.ctx, tvdbInterval, p.client, u, headers)
}

func (p *TVDBProvider) SearchTV(query string, year *int) ([]SearchResult, error) {
	values := url.Values{}
	values.Set("query", query)
	values.Set("type", "series")
	if p.Language != "" {
		values.Set("language", p.Language)
	}
	resp, err := fetchJSON[tvdbSearchResponse](p.get, p.baseURL+"/search?"+values.Encode())
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(resp.Data))
	for _, r := range resp.Data {
		results = append(results, SearchResult{
			ID:          r.ID,
			Title:       r.Title,
			ReleaseDate: parseOptionalDate(r.FirstAired),
			Overview:    r.Overview,
			PosterURL:   tvdbArtworkURL(r.Poster),
		})
	}
	return results, nil
}

func (p *TVDBProvider) GetTVDetails(id string) (*TVDetails, error) {
	resp, err := fetchJSON[tvdbSeriesDetails](p.get, p.baseURL+"/series/"+url.PathEscape(id)+"/extended")
	if err != nil {
		return nil, err
	}
	series := resp.Data
	genres := make([]string, len(series.Genres))
	for i, g := range series.Genres {
		genres[i] = g.Name
	}
	details := &TVDetails{
		Title:       series.Name,
		Overview:    series.Overview,
		ReleaseDate: parseOptionalDate(series.FirstAired),
		PosterURL:   tvdbArtworkURL(series.Poster),
		BackdropURL: tvdbBackground(series.Artworks),
		Genres:      genres,
	}
	if series.ID > 0 {
		details.ID = strconv.FormatInt(series.ID, 10)
	}
	for _, remote := range series.RemoteIDs {
		if strings.EqualFold(remote.SourceName, "IMDB") && strings.TrimSpace(remote.ID) != "" {
			imdb := strings.TrimSpace(remote.ID)
			details.IMDBID = &imdb
			break
		}
	}
	return details, nil
}
