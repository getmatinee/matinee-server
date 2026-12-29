// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// IMDb rating provider

package metadata

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// IMDb has no API and the rating is scraped off the title page, so the interval stays polite
var imdbThrottle requestThrottle

const imdbInterval = 500 * time.Millisecond

type IMDbProvider struct {
	providerContext
	client *http.Client
}

func NewIMDbProvider() *IMDbProvider {
	return &IMDbProvider{client: providerHTTPClient}
}

var imdbRatingRegex = regexp.MustCompile(`(?i)ratingValue["\s]*:["\s]*([0-9.]+)`)
var imdbVotesRegex = regexp.MustCompile(`(?i)ratingCount["\s]*:["\s]*([0-9]+)`)

func (p *IMDbProvider) GetRating(imdbID string) (*Rating, error) {
	if !strings.HasPrefix(imdbID, "tt") {
		imdbID = "tt" + strings.TrimLeft(imdbID, "0")
	}
	url := fmt.Sprintf("https://www.imdb.com/title/%s", imdbID)
	data, err := imdbThrottle.get(p.ctx, imdbInterval, p.client, url, map[string]string{
		"User-Agent": "Mozilla/5.0 (compatible; Matinee/1.0)",
	})
	if err != nil {
		return nil, err
	}
	content := string(data)
	ratingMatch := imdbRatingRegex.FindStringSubmatch(content)
	votesMatch := imdbVotesRegex.FindStringSubmatch(content)
	if len(ratingMatch) < 2 {
		return nil, fmt.Errorf("could not parse IMDb rating")
	}
	rating, err := strconv.ParseFloat(ratingMatch[1], 64)
	if err != nil {
		return nil, err
	}
	votes := 0
	if len(votesMatch) >= 2 {
		if v, err := strconv.Atoi(votesMatch[1]); err == nil {
			votes = v
		}
	}
	return &Rating{
		Source: "imdb",
		Value:  rating,
		Votes:  votes,
	}, nil
}
