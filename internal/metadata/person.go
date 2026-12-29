// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// What TMDB knows about a person beyond the name and portrait the credits carry

package metadata

import (
	"net/url"
	"strconv"
	"strings"
	"time"
)

type PersonDetails struct {
	Biography    string
	Birthday     *time.Time
	Deathday     *time.Time
	PlaceOfBirth string
	KnownFor     string
	IMDBID       string
	Homepage     string
}

type tmdbPerson struct {
	Biography    string  `json:"biography"`
	Birthday     *string `json:"birthday"`
	Deathday     *string `json:"deathday"`
	PlaceOfBirth *string `json:"place_of_birth"`
	KnownFor     string  `json:"known_for_department"`
	IMDBID       *string `json:"imdb_id"`
	Homepage     *string `json:"homepage"`
	ExternalIDs  struct {
		IMDBID *string `json:"imdb_id"`
	} `json:"external_ids"`
}

func (p *TMDBProvider) fetchPerson(id int64, language string) (*tmdbPerson, error) {
	u, err := p.requestURL("/person/"+strconv.FormatInt(id, 10), language, url.Values{"append_to_response": {"external_ids"}})
	if err != nil {
		return nil, err
	}
	return fetchJSON[tmdbPerson](p.get, u)
}

// TMDB translates biographies only where somebody wrote one, so an empty one is asked for again in English
func (p *TMDBProvider) GetPerson(id int64) (*PersonDetails, error) {
	resp, err := p.fetchPerson(id, p.Language)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(resp.Biography) == "" && p.Language != "" {
		if fallback, err := p.fetchPerson(id, ""); err == nil && strings.TrimSpace(fallback.Biography) != "" {
			resp.Biography = fallback.Biography
		}
	}
	details := &PersonDetails{
		Biography: strings.TrimSpace(resp.Biography),
		Birthday:  parseOptionalDate(resp.Birthday),
		Deathday:  parseOptionalDate(resp.Deathday),
		KnownFor:  strings.TrimSpace(resp.KnownFor),
	}
	if resp.PlaceOfBirth != nil {
		details.PlaceOfBirth = strings.TrimSpace(*resp.PlaceOfBirth)
	}
	if resp.Homepage != nil {
		details.Homepage = strings.TrimSpace(*resp.Homepage)
	}
	if resp.IMDBID != nil {
		details.IMDBID = strings.TrimSpace(*resp.IMDBID)
	} else if resp.ExternalIDs.IMDBID != nil {
		details.IMDBID = strings.TrimSpace(*resp.ExternalIDs.IMDBID)
	}
	return details, nil
}
