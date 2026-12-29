// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The facts a detail page shows beside the plot, carried alike for movies and series from provider to database and NFO

package metadata

import (
	"database/sql"
	"encoding/json"
	"maps"
	"net/url"
	"slices"
	"strings"
)

// Director stays empty for a series. Trailers holds the best link per two-letter language
type TitleFacts struct {
	Tagline  string
	Status   string
	Studios  []string
	Director string
	Homepage string
	Trailer  string
	Trailers map[string]string
}

// Keeps every fact f has and takes the missing ones from other
func (f TitleFacts) OrElse(other TitleFacts) TitleFacts {
	if f.Tagline == "" {
		f.Tagline = other.Tagline
	}
	if f.Status == "" {
		f.Status = other.Status
	}
	if len(f.Studios) == 0 {
		f.Studios = other.Studios
	}
	if f.Director == "" {
		f.Director = other.Director
	}
	if f.Homepage == "" {
		f.Homepage = other.Homepage
	}
	if f.Trailer == "" {
		f.Trailer = other.Trailer
	}
	if len(f.Trailers) == 0 {
		f.Trailers = other.Trailers
	}
	return f
}

func (f TitleFacts) Equal(other TitleFacts) bool {
	return f.Tagline == other.Tagline && f.Status == other.Status && slices.Equal(f.Studios, other.Studios) &&
		f.Director == other.Director && f.Homepage == other.Homepage && f.Trailer == other.Trailer && maps.Equal(f.Trailers, other.Trailers)
}

type tmdbVideo struct {
	Key       string `json:"key"`
	Site      string `json:"site"`
	Type      string `json:"type"`
	Official  bool   `json:"official"`
	Language  string `json:"iso_639_1"`
	Published string `json:"published_at"`
}

type tmdbVideos struct {
	Results []tmdbVideo `json:"results"`
}

// Empty for anything but a trailer on a site the clients can link to and play
func (v tmdbVideo) trailerLink() string {
	if v.Type != "Trailer" || v.Key == "" {
		return ""
	}
	switch v.Site {
	case "YouTube":
		return "https://www.youtube.com/watch?v=" + url.QueryEscape(v.Key)
	case "Vimeo":
		return "https://vimeo.com/" + url.PathEscape(v.Key)
	}
	return ""
}

// The one trailer a detail page links to, in the library language before English before any, official before fan uploads, newest first
func (v tmdbVideos) trailerURL(language string) string {
	language = languageCode(language)
	best, bestRank, bestPublished := "", -1, ""
	for _, video := range v.Results {
		link := video.trailerLink()
		if link == "" {
			continue
		}
		rank := 0
		switch strings.ToLower(video.Language) {
		case language:
			rank = 4
		case "en":
			rank = 2
		}
		if video.Official {
			rank++
		}
		if rank > bestRank || (rank == bestRank && video.Published > bestPublished) {
			best, bestRank, bestPublished = link, rank, video.Published
		}
	}
	return best
}

// The best trailer of each language the answer carries, official before fan uploads and newest first, so an account gets the one in its own language
func (v tmdbVideos) trailersByLanguage() map[string]string {
	type pick struct {
		link, published string
		official        bool
	}
	best := map[string]pick{}
	for _, video := range v.Results {
		link, language := video.trailerLink(), strings.ToLower(video.Language)
		if link == "" || len(language) != 2 {
			continue
		}
		current, seen := best[language]
		if !seen || (video.Official && !current.official) || (video.Official == current.official && video.Published > current.published) {
			best[language] = pick{link: link, published: video.Published, official: video.Official}
		}
	}
	if len(best) == 0 {
		return nil
	}
	trailers := make(map[string]string, len(best))
	for language, p := range best {
		trailers[language] = p.link
	}
	return trailers
}

// The languages the interface catalogs ship in, which is every language an account can pick
var interfaceLanguages = []string{"de", "en", "es", "fr", "it"}

func languageCode(language string) string {
	code, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(language)), "-")
	code, _, _ = strings.Cut(code, "_")
	return code
}

// Asks for the library language, the interface languages and videos without a language, so one request finds the trailer of the library and of every account
func videoLanguages(language string) string {
	codes := []string{}
	if code := languageCode(language); code != "" {
		codes = append(codes, code)
	}
	for _, code := range interfaceLanguages {
		if !slices.Contains(codes, code) {
			codes = append(codes, code)
		}
	}
	return strings.Join(codes, ",") + ",null"
}

// The trailer for an account whose interface language is given as de, de-CH or de_CH, and fallback when the title has none in that language
func TrailerFor(trailers map[string]string, language, fallback string) string {
	if link := trailers[languageCode(language)]; link != "" {
		return link
	}
	return fallback
}

// What the trailers column holds once the provider was asked and had none, so an empty column still means nobody asked
const NoTrailers = "{}"

// The trailers column holds a JSON object from language to link, and an empty set encodes as nothing at all
func EncodeTrailers(trailers map[string]string) string {
	if len(trailers) == 0 {
		return ""
	}
	data, err := json.Marshal(trailers)
	if err != nil {
		return ""
	}
	return string(data)
}

func DecodeTrailers(column string) map[string]string {
	if column == "" {
		return nil
	}
	var trailers map[string]string
	_ = json.Unmarshal([]byte(column), &trailers)
	return trailers
}

// The studios column holds a JSON array, and an empty list is stored as nothing at all
func EncodeStudios(studios []string) string {
	if len(studios) == 0 {
		return ""
	}
	data, err := json.Marshal(studios)
	if err != nil {
		return ""
	}
	return string(data)
}

func TitleFactsFromColumns(tagline, status, studios, director, homepage sql.NullString) TitleFacts {
	f := TitleFacts{Tagline: tagline.String, Status: status.String, Director: director.String, Homepage: homepage.String}
	if studios.String != "" {
		_ = json.Unmarshal([]byte(studios.String), &f.Studios)
	}
	return f
}

type tmdbCompany struct {
	Name string `json:"name"`
}

type tmdbCrewMember struct {
	Name string `json:"name"`
	Job  string `json:"job"`
}

func companyNames(companies []tmdbCompany) []string {
	var names []string
	for _, company := range companies {
		if name := strings.TrimSpace(company.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// The first credited director, since the page and the NFO show one
func directorName(crew []tmdbCrewMember) string {
	for _, member := range crew {
		if member.Job == "Director" {
			return strings.TrimSpace(member.Name)
		}
	}
	return ""
}
