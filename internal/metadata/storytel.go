// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Audiobook metadata from Storytel's undocumented keyless search API, with the locale taken from the provider language

package metadata

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var storytelThrottle requestThrottle

const storytelInterval = 500 * time.Millisecond

type StorytelProvider struct {
	providerContext
	client  *http.Client
	baseURL string
	locale  string
}

func NewStorytelProvider(language string) *StorytelProvider {
	locale := strings.ToLower(strings.SplitN(strings.TrimSpace(language), "-", 2)[0])
	if locale == "" {
		locale = "en"
	}
	return &StorytelProvider{
		client:  providerHTTPClient,
		baseURL: "https://www.storytel.com",
		locale:  locale,
	}
}

type storytelBook struct {
	ID              int64          `json:"id"`
	Name            string         `json:"name"`
	AuthorsAsString string         `json:"authorsAsString"`
	LargeCover      string         `json:"largeCover"`
	Cover           string         `json:"cover"`
	Series          []storytelName `json:"series"`
}

type storytelName struct {
	Name string `json:"name"`
}

type storytelABook struct {
	Description       string `json:"description"`
	NarratorAsString  string `json:"narratorAsString"`
	ReleaseDateFormat string `json:"releaseDateFormat"`
}

type storytelEntry struct {
	Book  *storytelBook  `json:"book"`
	ABook *storytelABook `json:"abook"`
}

type storytelSearchResponse struct {
	Books []storytelEntry `json:"books"`
}

type storytelBookResponse struct {
	Result string        `json:"result"`
	SLB    storytelEntry `json:"slb"`
}

func (p *StorytelProvider) get(u string) ([]byte, error) {
	return storytelThrottle.get(p.ctx, storytelInterval, p.client, u, jsonHeaders())
}

func (p *StorytelProvider) coverURL(book *storytelBook) *string {
	path := book.LargeCover
	if path == "" {
		path = book.Cover
	}
	if path == "" {
		return nil
	}
	if !strings.HasPrefix(path, "http") {
		path = p.baseURL + path
	}
	return &path
}

func storytelDate(entry storytelEntry) *time.Time {
	if entry.ABook == nil {
		return nil
	}
	return ParseReleaseDate(entry.ABook.ReleaseDateFormat)
}

func storytelOverview(entry storytelEntry) string {
	if entry.ABook == nil {
		return ""
	}
	return stripHTMLTags(entry.ABook.Description)
}

func (p *StorytelProvider) toResult(entry storytelEntry) SearchResult {
	book := entry.Book
	result := SearchResult{
		ID:          strconv.FormatInt(book.ID, 10),
		Title:       book.Name,
		Artist:      strings.TrimSpace(book.AuthorsAsString),
		Overview:    storytelOverview(entry),
		ReleaseDate: storytelDate(entry),
		PosterURL:   p.coverURL(book),
	}
	if len(book.Series) > 0 {
		result.Series = strings.TrimSpace(book.Series[0].Name)
	}
	return result
}

func (p *StorytelProvider) SearchAlbum(author, title string, year *int) ([]SearchResult, error) {
	query := strings.TrimSpace(strings.TrimSpace(author) + " " + strings.TrimSpace(title))
	if query == "" {
		return nil, nil
	}
	values := url.Values{}
	values.Set("q", query)
	values.Set("request_locale", p.locale)
	resp, err := fetchJSON[storytelSearchResponse](p.get, p.baseURL+"/api/search.action?"+values.Encode())
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(resp.Books))
	for _, entry := range resp.Books {
		// Entries without an audiobook edition are ebooks
		if entry.Book == nil || entry.ABook == nil {
			continue
		}
		results = append(results, p.toResult(entry))
	}
	return results, nil
}

func (p *StorytelProvider) GetAlbumDetails(bookID string) (*AlbumDetails, error) {
	values := url.Values{}
	values.Set("bookId", bookID)
	resp, err := fetchJSON[storytelBookResponse](p.get, p.baseURL+"/api/getBookInfoForContent.action?"+values.Encode())
	if err != nil {
		return nil, err
	}
	if resp.Result != "success" || resp.SLB.Book == nil {
		return nil, fmt.Errorf("storytel book %s not found", bookID)
	}
	entry := resp.SLB
	series := ""
	if len(entry.Book.Series) > 0 {
		series = strings.TrimSpace(entry.Book.Series[0].Name)
	}
	narrator := ""
	if entry.ABook != nil {
		narrator = strings.TrimSpace(entry.ABook.NarratorAsString)
	}
	return &AlbumDetails{
		ID:          strconv.FormatInt(entry.Book.ID, 10),
		Title:       entry.Book.Name,
		Artist:      strings.TrimSpace(entry.Book.AuthorsAsString),
		Overview:    storytelOverview(entry),
		ReleaseDate: storytelDate(entry),
		PosterURL:   p.coverURL(entry.Book),
		Series:      series,
		Narrator:    narrator,
	}, nil
}
