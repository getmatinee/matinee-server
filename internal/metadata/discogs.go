// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Discogs release search and album details over the public API, where the search needs a token and a known release id does not

package metadata

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Discogs allows 25 requests per minute anonymously and 60 with a token, shared by all scan workers
var discogsThrottle requestThrottle

func discogsInterval(authenticated bool) time.Duration {
	if authenticated {
		return 1200 * time.Millisecond
	}
	return 3 * time.Second
}

var discogsArtistSuffixRe = regexp.MustCompile(`\s+\(\d+\)$`)

func discogsCleanArtist(name string) string {
	return discogsArtistSuffixRe.ReplaceAllString(strings.TrimSpace(name), "")
}

type DiscogsProvider struct {
	providerContext
	token   string
	client  *http.Client
	baseURL string
}

func NewDiscogsProvider(token string) *DiscogsProvider {
	return &DiscogsProvider{
		token:   strings.TrimSpace(token),
		client:  providerHTTPClient,
		baseURL: "https://api.discogs.com",
	}
}

func (p *DiscogsProvider) get(u string) ([]byte, error) {
	headers := jsonHeaders()
	if p.token != "" {
		headers["Authorization"] = "Discogs token=" + p.token
	}
	return discogsThrottle.get(p.ctx, discogsInterval(p.token != ""), p.client, u, headers)
}

type discogsSearchResult struct {
	ID    int64    `json:"id"`
	Title string   `json:"title"`
	Year  string   `json:"year"`
	Thumb string   `json:"thumb"`
	Genre []string `json:"genre"`
}

type discogsSearchResponse struct {
	Results []discogsSearchResult `json:"results"`
}

func (p *DiscogsProvider) SearchAlbum(artist, album string, year *int) ([]SearchResult, error) {
	if strings.TrimSpace(album) == "" {
		return nil, nil
	}
	if p.token == "" {
		return nil, fmt.Errorf("no Discogs token configured")
	}
	values := url.Values{}
	values.Set("type", "release")
	values.Set("release_title", album)
	values.Set("per_page", "25")
	if strings.TrimSpace(artist) != "" {
		values.Set("artist", artist)
	}
	resp, err := fetchJSON[discogsSearchResponse](p.get, p.baseURL+"/database/search?"+values.Encode())
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(resp.Results))
	for _, r := range resp.Results {
		resultArtist, title := splitDiscogsTitle(r.Title)
		out := SearchResult{
			ID:          strconv.FormatInt(r.ID, 10),
			Title:       title,
			Artist:      discogsCleanArtist(resultArtist),
			ReleaseDate: ParseReleaseDate(r.Year),
		}
		if r.Thumb != "" {
			thumb := r.Thumb
			out.PosterURL = &thumb
		}
		results = append(results, out)
	}
	return results, nil
}

type discogsRelease struct {
	ID      int64  `json:"id"`
	Title   string `json:"title"`
	Year    int    `json:"year"`
	Notes   string `json:"notes"`
	Artists []struct {
		Name string `json:"name"`
	} `json:"artists"`
	Genres []string `json:"genres"`
	Styles []string `json:"styles"`
	Images []struct {
		Type string `json:"type"`
		URI  string `json:"uri"`
	} `json:"images"`
}

func (p *DiscogsProvider) GetAlbumDetails(releaseID string) (*AlbumDetails, error) {
	rel, err := fetchJSON[discogsRelease](p.get, p.baseURL+"/releases/"+url.PathEscape(releaseID))
	if err != nil {
		return nil, err
	}
	if rel.ID == 0 {
		return nil, fmt.Errorf("discogs release not found: %s", releaseID)
	}
	details := &AlbumDetails{
		ID:       strconv.FormatInt(rel.ID, 10),
		Title:    rel.Title,
		Overview: strings.TrimSpace(rel.Notes),
		Genres:   discogsMergeGenres(rel.Genres, rel.Styles),
	}
	artists := make([]string, 0, len(rel.Artists))
	for _, a := range rel.Artists {
		if name := discogsCleanArtist(a.Name); name != "" {
			artists = append(artists, name)
		}
	}
	details.Artist = strings.Join(artists, ", ")
	if rel.Year > 0 {
		details.ReleaseDate = ParseReleaseDate(strconv.Itoa(rel.Year))
	}
	for _, img := range rel.Images {
		if img.Type == "primary" && img.URI != "" {
			uri := img.URI
			details.PosterURL = &uri
			break
		}
	}
	if details.PosterURL == nil && len(rel.Images) > 0 && rel.Images[0].URI != "" {
		uri := rel.Images[0].URI
		details.PosterURL = &uri
	}
	return details, nil
}

// Only the hyphen separates artist and album, because a colon in a release title belongs to the album
func splitDiscogsTitle(combined string) (artist, album string) {
	if before, after, ok := strings.Cut(combined, " - "); ok {
		return strings.TrimSpace(before), strings.TrimSpace(after)
	}
	return "", strings.TrimSpace(combined)
}

func discogsMergeGenres(genres, styles []string) []string {
	seen := make(map[string]struct{}, len(genres)+len(styles))
	var out []string
	for _, value := range append(append([]string{}, genres...), styles...) {
		for _, g := range SplitVocabularyNames(value) {
			key := strings.ToLower(g)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, g)
		}
	}
	return out
}
