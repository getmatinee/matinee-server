// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// OMDb movie search, details and IMDb ratings

package metadata

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// OMDb caps by the day rather than the second, so the gap only smooths bursts
var omdbThrottle requestThrottle

const omdbInterval = 50 * time.Millisecond

type OMDbProvider struct {
	providerContext
	APIKey  string
	client  *http.Client
	baseURL string
}

func NewOMDbProvider(apiKey string) *OMDbProvider {
	return &OMDbProvider{
		APIKey:  apiKey,
		client:  providerHTTPClient,
		baseURL: "https://www.omdbapi.com",
	}
}

type omdbSearchResponse struct {
	Search   []omdbSearchResult `json:"Search"`
	Response string             `json:"Response"`
	Error    string             `json:"Error"`
}

type omdbSearchResult struct {
	IMDBID string `json:"imdbID"`
	Title  string `json:"Title"`
	Year   string `json:"Year"`
	Poster string `json:"Poster"`
}

type omdbDetailsResponse struct {
	IMDBID     string `json:"imdbID"`
	Title      string `json:"Title"`
	Year       string `json:"Year"`
	Released   string `json:"Released"`
	Runtime    string `json:"Runtime"`
	Genre      string `json:"Genre"`
	Plot       string `json:"Plot"`
	Poster     string `json:"Poster"`
	IMDBRating string `json:"imdbRating"`
	IMDBVotes  string `json:"imdbVotes"`
	Response   string `json:"Response"`
	Error      string `json:"Error"`
}

// OMDb has a single endpoint, so a request is only a set of parameters plus the key
func (p *OMDbProvider) requestURL(values url.Values) (string, error) {
	if strings.TrimSpace(p.APIKey) == "" {
		return "", fmt.Errorf("OMDb API key not configured")
	}
	values.Set("apikey", p.APIKey)
	return p.baseURL + "?" + values.Encode(), nil
}

func (p *OMDbProvider) get(u string) ([]byte, error) {
	return omdbThrottle.get(p.ctx, omdbInterval, p.client, u, nil)
}

// OMDb writes dates as "12 Sep 2008" and a missing one as "N/A", and a bare year falls through to the shared parser
func parseOMDbDate(value string) *time.Time {
	if value == "" || value == "N/A" {
		return nil
	}
	if t, err := time.Parse("02 Jan 2006", value); err == nil {
		return &t
	}
	if len(value) >= 4 {
		return ParseReleaseDate(value[:4])
	}
	return nil
}

func parseOMDbRuntime(value string) *int {
	fields := strings.Fields(value)
	if len(fields) == 0 {
		return nil
	}
	mins, err := strconv.Atoi(fields[0])
	if err != nil || mins <= 0 {
		return nil
	}
	return &mins
}

func omdbPoster(value string) *string {
	if value == "" || value == "N/A" {
		return nil
	}
	return &value
}

func omdbNotFound(errMsg string) bool {
	m := strings.ToLower(strings.TrimSpace(errMsg))
	return strings.Contains(m, "not found") || strings.Contains(m, "incorrect imdb id")
}

func (p *OMDbProvider) SearchMovie(query string, year *int) ([]SearchResult, error) {
	values := url.Values{}
	values.Set("s", query)
	values.Set("type", "movie")
	if year != nil {
		values.Set("y", strconv.Itoa(*year))
	}
	u, err := p.requestURL(values)
	if err != nil {
		return nil, err
	}
	resp, err := fetchJSON[omdbSearchResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Response, "False") {
		if omdbNotFound(resp.Error) {
			return []SearchResult{}, nil
		}
		return nil, fmt.Errorf("OMDb search failed: %s", resp.Error)
	}
	results := make([]SearchResult, 0, len(resp.Search))
	for _, item := range resp.Search {
		results = append(results, SearchResult{
			ID:          item.IMDBID,
			Title:       item.Title,
			ReleaseDate: parseOMDbDate(item.Year),
			PosterURL:   omdbPoster(item.Poster),
		})
	}
	return results, nil
}

func (p *OMDbProvider) GetMovieDetails(id string) (*MovieDetails, error) {
	values := url.Values{}
	values.Set("i", id)
	values.Set("plot", "full")
	u, err := p.requestURL(values)
	if err != nil {
		return nil, err
	}
	resp, err := fetchJSON[omdbDetailsResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(resp.Response, "False") {
		return nil, fmt.Errorf("OMDb details failed: %s", resp.Error)
	}
	var rating *float64
	if resp.IMDBRating != "" && resp.IMDBRating != "N/A" {
		if parsed, err := strconv.ParseFloat(resp.IMDBRating, 64); err == nil {
			rating = &parsed
		}
	}
	var votes *int
	if resp.IMDBVotes != "" && resp.IMDBVotes != "N/A" {
		cleaned := strings.ReplaceAll(resp.IMDBVotes, ",", "")
		if parsed, err := strconv.Atoi(cleaned); err == nil {
			votes = &parsed
		}
	}
	genres := []string{}
	for genre := range strings.SplitSeq(resp.Genre, ",") {
		genre = strings.TrimSpace(genre)
		if genre != "" && genre != "N/A" {
			genres = append(genres, genre)
		}
	}
	imdbID := resp.IMDBID
	return &MovieDetails{
		ID:          resp.IMDBID,
		Title:       resp.Title,
		Overview:    resp.Plot,
		ReleaseDate: parseOMDbDate(resp.Released),
		PosterURL:   omdbPoster(resp.Poster),
		Genres:      genres,
		Rating:      rating,
		RatingVotes: votes,
		IMDBID:      &imdbID,
		Runtime:     parseOMDbRuntime(resp.Runtime),
	}, nil
}

func (p *OMDbProvider) GetRating(imdbID string) (*Rating, error) {
	details, err := p.GetMovieDetails(imdbID)
	if err != nil {
		return nil, err
	}
	if details.Rating == nil {
		return nil, fmt.Errorf("OMDb rating unavailable")
	}
	votes := 0
	if details.RatingVotes != nil {
		votes = *details.RatingVotes
	}
	return &Rating{
		Source: "omdb",
		Value:  *details.Rating,
		Votes:  votes,
	}, nil
}
