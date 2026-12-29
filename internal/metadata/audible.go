// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Audiobook metadata from Audible's keyless catalog API, with the marketplace host taken from the provider language

package metadata

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// The catalog API is generous, but a shared limiter keeps retry sweeps from bursting it
var audibleThrottle requestThrottle

const audibleInterval = 500 * time.Millisecond

var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

func stripHTMLTags(s string) string {
	return strings.TrimSpace(collapseSpaces(htmlTagRe.ReplaceAllString(s, " ")))
}

var audibleImageSizeRe = regexp.MustCompile(`_SL\d+_`)

func audibleUpscaleImage(u string) string {
	return audibleImageSizeRe.ReplaceAllString(u, "_SL1000_")
}

func audibleHost(language string) string {
	switch strings.ToLower(strings.SplitN(language, "-", 2)[0]) {
	case "de":
		return "api.audible.de"
	case "fr":
		return "api.audible.fr"
	case "it":
		return "api.audible.it"
	case "es":
		return "api.audible.es"
	default:
		return "api.audible.com"
	}
}

type AudibleProvider struct {
	providerContext
	client  *http.Client
	baseURL string
}

func NewAudibleProvider(language string) *AudibleProvider {
	return &AudibleProvider{
		client:  providerHTTPClient,
		baseURL: "https://" + audibleHost(language) + "/1.0",
	}
}

// product_extended_attrs is what actually carries publisher_summary
const audibleResponseGroups = "media,contributors,series,product_desc,product_extended_attrs,category_ladders"

type audibleName struct {
	Name string `json:"name"`
}

type audibleSeries struct {
	Title    string `json:"title"`
	Sequence string `json:"sequence"`
}

type audibleProduct struct {
	ASIN             string            `json:"asin"`
	Title            string            `json:"title"`
	ContentType      string            `json:"content_type"`
	Authors          []audibleName     `json:"authors"`
	Narrators        []audibleName     `json:"narrators"`
	ReleaseDate      string            `json:"release_date"`
	PublisherSummary string            `json:"publisher_summary"`
	MerchSummary     string            `json:"merchandising_summary"`
	ProductImages    map[string]string `json:"product_images"`
	Series           []audibleSeries   `json:"series"`
	CategoryLadders  []struct {
		Ladder []audibleName `json:"ladder"`
	} `json:"category_ladders"`
}

type audibleSearchResponse struct {
	Products []audibleProduct `json:"products"`
}

type audibleProductResponse struct {
	Product audibleProduct `json:"product"`
}

func (p *AudibleProvider) get(u string) ([]byte, error) {
	return audibleThrottle.get(p.ctx, audibleInterval, p.client, u, jsonHeaders())
}

// Drops catalog placeholders like "N.N." so a real co-author is never buried, and an all-placeholder credit yields ""
func audibleJoinNames(names []audibleName) string {
	var parts []string
	for _, n := range names {
		if v := strings.TrimSpace(n.Name); v != "" && !IsPlaceholderAuthor(v) {
			parts = append(parts, v)
		}
	}
	return strings.Join(parts, ", ")
}

func audibleCover(images map[string]string) *string {
	for _, size := range []string{"1024", "500", "252"} {
		if u := images[size]; u != "" {
			v := audibleUpscaleImage(u)
			return &v
		}
	}
	for _, u := range images {
		if u != "" {
			v := audibleUpscaleImage(u)
			return &v
		}
	}
	return nil
}

func audibleOverview(p audibleProduct) string {
	if s := stripHTMLTags(p.PublisherSummary); s != "" {
		return s
	}
	return stripHTMLTags(p.MerchSummary)
}

func audibleSeriesTitle(series []audibleSeries) string {
	if len(series) == 0 {
		return ""
	}
	return strings.TrimSpace(series[0].Title)
}

func (p *AudibleProvider) toResult(prod audibleProduct) SearchResult {
	result := SearchResult{
		ID:          prod.ASIN,
		Title:       prod.Title,
		Artist:      audibleJoinNames(prod.Authors),
		Overview:    audibleOverview(prod),
		ReleaseDate: ParseReleaseDate(prod.ReleaseDate),
		PosterURL:   audibleCover(prod.ProductImages),
		Series:      audibleSeriesTitle(prod.Series),
	}
	if len(prod.Series) > 0 {
		result.SeriesSequence = strings.TrimSpace(prod.Series[0].Sequence)
	}
	return result
}

func (p *AudibleProvider) SearchAlbum(author, title string, year *int) ([]SearchResult, error) {
	keywords := strings.TrimSpace(strings.TrimSpace(author) + " " + strings.TrimSpace(title))
	if keywords == "" {
		return nil, nil
	}
	values := url.Values{}
	values.Set("keywords", keywords)
	values.Set("num_results", "25")
	values.Set("products_sort_by", "Relevance")
	values.Set("response_groups", audibleResponseGroups)
	resp, err := fetchJSON[audibleSearchResponse](p.get, p.baseURL+"/catalog/products?"+values.Encode())
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(resp.Products))
	for _, prod := range resp.Products {
		if !prod.isPodcast() {
			results = append(results, p.toResult(prod))
		}
	}
	return results, nil
}

func (prod audibleProduct) isPodcast() bool {
	return strings.EqualFold(strings.TrimSpace(prod.ContentType), "Podcast")
}

func (p *AudibleProvider) GetAlbumDetails(asin string) (*AlbumDetails, error) {
	values := url.Values{}
	values.Set("response_groups", audibleResponseGroups)
	u := fmt.Sprintf("%s/catalog/products/%s?%s", p.baseURL, url.PathEscape(asin), values.Encode())
	resp, err := fetchJSON[audibleProductResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	prod := resp.Product
	if prod.ASIN == "" {
		return nil, fmt.Errorf("audible product %s not found", asin)
	}
	if prod.isPodcast() {
		return nil, fmt.Errorf("audible product %s is a podcast episode: %w", asin, ErrStoredIdentityWrong)
	}
	var genres []string
	for _, ladder := range prod.CategoryLadders {
		for _, entry := range ladder.Ladder {
			if v := strings.TrimSpace(entry.Name); v != "" {
				genres = append(genres, v)
			}
		}
	}
	details := &AlbumDetails{
		ID:          prod.ASIN,
		Title:       prod.Title,
		Artist:      audibleJoinNames(prod.Authors),
		Overview:    audibleOverview(prod),
		ReleaseDate: ParseReleaseDate(prod.ReleaseDate),
		PosterURL:   audibleCover(prod.ProductImages),
		Series:      audibleSeriesTitle(prod.Series),
		Narrator:    audibleJoinNames(prod.Narrators),
		Genres:      genres,
	}
	if len(prod.Series) > 0 {
		details.SeriesSequence = strings.TrimSpace(prod.Series[0].Sequence)
	}
	return details, nil
}
