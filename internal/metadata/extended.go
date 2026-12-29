// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The credits and title facts the cast sweep fetches once per title

package metadata

import (
	"encoding/json"
	"net/url"
)

type CastMember struct {
	TMDBID     int64
	Name       string
	Character  string
	Order      int
	ProfileURL *string
}

// TrailersAsked is false with online trailers off, when empty trailers say nothing about the title
type ExtendedDetails struct {
	TitleFacts
	TrailersAsked    bool
	OriginalLanguage string
	IMDBID           string
	Cast             []CastMember
}

type tmdbExtendedResponse struct {
	Tagline             string        `json:"tagline"`
	Status              string        `json:"status"`
	Homepage            string        `json:"homepage"`
	OriginalLanguage    string        `json:"original_language"`
	IMDBID              *string       `json:"imdb_id"`
	ProductionCompanies []tmdbCompany `json:"production_companies"`
	Videos              tmdbVideos    `json:"videos"`
	ExternalIDs         struct {
		IMDBID *string `json:"imdb_id"`
	} `json:"external_ids"`
	Credits struct {
		Cast []struct {
			ID          int64   `json:"id"`
			Name        string  `json:"name"`
			Character   string  `json:"character"`
			Order       int     `json:"order"`
			ProfilePath *string `json:"profile_path"`
		} `json:"cast"`
		Crew []tmdbCrewMember `json:"crew"`
	} `json:"credits"`
}

// How many credited actors the cast sync keeps unless the admin sets another number
const DefaultCastLimit = 15

func (p *TMDBProvider) fetchExtended(kind, id string, castLimit int) (*ExtendedDetails, error) {
	u, err := p.requestURL("/"+kind+"/"+url.PathEscape(id), p.Language, p.detailValues("credits,external_ids", p.Language))
	if err != nil {
		return nil, err
	}
	data, err := p.get(u)
	if err != nil {
		return nil, err
	}
	var resp tmdbExtendedResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}

	ext := &ExtendedDetails{
		Tagline:          resp.Tagline,
		Status:           resp.Status,
		Studios:          companyNames(resp.ProductionCompanies),
		Director:         directorName(resp.Credits.Crew),
		Homepage:         resp.Homepage,
		Trailer:          resp.Videos.trailerURL(p.Language),
		Trailers:         resp.Videos.trailersByLanguage(),
		TrailersAsked:    !p.SkipTrailers,
		OriginalLanguage: resp.OriginalLanguage,
	}
	if resp.IMDBID != nil {
		ext.IMDBID = *resp.IMDBID
	} else if resp.ExternalIDs.IMDBID != nil {
		ext.IMDBID = *resp.ExternalIDs.IMDBID
	}
	if kind == "tv" {
		ext.Director = ""
	}
	limit := len(resp.Credits.Cast)
	if castLimit > 0 && limit > castLimit {
		limit = castLimit
	}
	for _, cm := range resp.Credits.Cast[:limit] {
		ext.Cast = append(ext.Cast, CastMember{
			TMDBID:     cm.ID,
			Name:       cm.Name,
			Character:  cm.Character,
			Order:      cm.Order,
			ProfileURL: p.imageURL(cm.ProfilePath, "w185"),
		})
	}
	return ext, nil
}

// Movies, or series when series is set, and a castLimit of zero or less keeps every actor TMDB returns
func (p *TMDBProvider) GetExtended(series bool, id string, castLimit int) (*ExtendedDetails, error) {
	kind := "movie"
	if series {
		kind = "tv"
	}
	return p.fetchExtended(kind, id, castLimit)
}
