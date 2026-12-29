// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// TMDB movie and TV search, details, certifications, episode data and artwork lists

package metadata

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/settingsval"
	lang "golang.org/x/text/language"
)

// TMDB allows around forty requests a second, so the gap only smooths bursts
var tmdbThrottle requestThrottle

const tmdbInterval = 50 * time.Millisecond

// SkipTrailers is set when the server has online trailers switched off, and no request asks for videos then
type TMDBProvider struct {
	providerContext
	APIKey       string
	Language     string
	SkipTrailers bool
	client       *http.Client
	baseURL      string
}

func NewTMDBProvider(apiKey, language string) *TMDBProvider {
	return &TMDBProvider{
		APIKey:   apiKey,
		Language: normalizeTMDBLanguage(language),
		client:   providerHTTPClient,
		baseURL:  "https://api.themoviedb.org/3",
	}
}

func TMDBFor(settings models.MetadataSettings) *TMDBProvider {
	p := NewTMDBProvider(settings.Providers.TMDBAPIKey, settings.ProviderLanguage)
	p.SkipTrailers = !settingsval.BoolDefault(settings.OnlineTrailers, true)
	return p
}

// The append_to_response list, with videos and their languages unless trailers are off
func (p *TMDBProvider) detailValues(appended, language string) url.Values {
	values := url.Values{"append_to_response": {appended}}
	if !p.SkipTrailers {
		values.Set("append_to_response", appended+",videos")
		values.Set("include_video_language", videoLanguages(language))
	}
	return values
}

// For the by-id lookups that build a provider directly instead of going through a fetcher
func (p *TMDBProvider) WithContext(ctx context.Context) *TMDBProvider {
	return scoped(p, ctx)
}

// TMDB expects a BCP 47 tag, and an unparseable value passes through since a rejection beats silently querying in English
func normalizeTMDBLanguage(language string) string {
	language = strings.TrimSpace(language)
	if language == "" {
		return ""
	}
	tag, err := lang.All.Parse(language)
	if err != nil || tag == lang.Und {
		return language
	}
	return tag.String()
}

// Attaches the API key and a non-empty language, and an unconfigured key fails here instead of in every caller
func (p *TMDBProvider) requestURL(path, language string, values url.Values) (string, error) {
	if p.APIKey == "" {
		return "", fmt.Errorf("TMDB API key not configured")
	}
	if values == nil {
		values = url.Values{}
	}
	values.Set("api_key", p.APIKey)
	if language != "" {
		values.Set("language", language)
	}
	return p.baseURL + path + "?" + values.Encode(), nil
}

func (p *TMDBProvider) get(u string) ([]byte, error) {
	return tmdbThrottle.get(p.ctx, tmdbInterval, p.client, u, nil)
}

type tmdbSearchResponse struct {
	Results []tmdbSearchResult `json:"results"`
}

type tmdbSearchResult struct {
	ID           int     `json:"id"`
	Title        *string `json:"title"`
	Name         *string `json:"name"`
	ReleaseDate  *string `json:"release_date"`
	FirstAirDate *string `json:"first_air_date"`
	Overview     string  `json:"overview"`
	PosterPath   *string `json:"poster_path"`
	BackdropPath *string `json:"backdrop_path"`
}

type tmdbMovieDetails struct {
	ID           int     `json:"id"`
	Title        string  `json:"title"`
	Overview     string  `json:"overview"`
	ReleaseDate  *string `json:"release_date"`
	PosterPath   *string `json:"poster_path"`
	BackdropPath *string `json:"backdrop_path"`
	Genres       []struct {
		Name string `json:"name"`
	} `json:"genres"`
	VoteAverage         float64                  `json:"vote_average"`
	Runtime             *int                     `json:"runtime"`
	IMDBID              *string                  `json:"imdb_id"`
	ReleaseDates        tmdbReleaseDatesResponse `json:"release_dates"`
	Keywords            tmdbKeywordsResponse     `json:"keywords"`
	Tagline             string                   `json:"tagline"`
	Status              string                   `json:"status"`
	Homepage            string                   `json:"homepage"`
	ProductionCompanies []tmdbCompany            `json:"production_companies"`
	Credits             struct {
		Crew []tmdbCrewMember `json:"crew"`
	} `json:"credits"`
	Videos tmdbVideos `json:"videos"`
}

// Movies spell the array "keywords" and series spell the same thing "results", so both keys are accepted
type tmdbKeywordsResponse struct {
	Keywords []struct {
		Name string `json:"name"`
	} `json:"keywords"`
	Results []struct {
		Name string `json:"name"`
	} `json:"results"`
}

func (r tmdbKeywordsResponse) names() []string {
	out := make([]string, 0, len(r.Keywords)+len(r.Results))
	for _, k := range r.Keywords {
		if name := strings.TrimSpace(k.Name); name != "" {
			out = append(out, name)
		}
	}
	for _, k := range r.Results {
		if name := strings.TrimSpace(k.Name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// The certification lives on the release events each country lists
type tmdbReleaseDatesResponse struct {
	Results []struct {
		ISO3166_1    string `json:"iso_3166_1"`
		ReleaseDates []struct {
			Certification string `json:"certification"`
		} `json:"release_dates"`
	} `json:"results"`
}

type tmdbContentRatingsResponse struct {
	Results []struct {
		ISO3166_1 string `json:"iso_3166_1"`
		Rating    string `json:"rating"`
	} `json:"results"`
}

// Keeps the first non-empty certification per country
func certificationsFromReleaseDates(resp tmdbReleaseDatesResponse) map[string]string {
	certs := map[string]string{}
	for _, r := range resp.Results {
		country := strings.ToUpper(strings.TrimSpace(r.ISO3166_1))
		if country == "" {
			continue
		}
		if _, ok := certs[country]; ok {
			continue
		}
		for _, rd := range r.ReleaseDates {
			if c := strings.TrimSpace(rd.Certification); c != "" {
				certs[country] = c
				break
			}
		}
	}
	return certs
}

func certificationsFromContentRatings(resp tmdbContentRatingsResponse) map[string]string {
	certs := map[string]string{}
	for _, r := range resp.Results {
		country := strings.ToUpper(strings.TrimSpace(r.ISO3166_1))
		rating := strings.TrimSpace(r.Rating)
		if country == "" || rating == "" {
			continue
		}
		if _, ok := certs[country]; !ok {
			certs[country] = rating
		}
	}
	return certs
}

type tmdbTVDetails struct {
	ID           int     `json:"id"`
	Name         string  `json:"name"`
	Overview     string  `json:"overview"`
	FirstAirDate *string `json:"first_air_date"`
	PosterPath   *string `json:"poster_path"`
	BackdropPath *string `json:"backdrop_path"`
	Genres       []struct {
		Name string `json:"name"`
	} `json:"genres"`
	VoteAverage float64 `json:"vote_average"`
	Seasons     []struct {
		SeasonNumber int     `json:"season_number"`
		Name         string  `json:"name"`
		Overview     string  `json:"overview"`
		AirDate      *string `json:"air_date"`
		EpisodeCount int     `json:"episode_count"`
		PosterPath   *string `json:"poster_path"`
	} `json:"seasons"`
	ExternalIDs struct {
		IMDBID *string `json:"imdb_id"`
	} `json:"external_ids"`
	ContentRatings      tmdbContentRatingsResponse `json:"content_ratings"`
	Keywords            tmdbKeywordsResponse       `json:"keywords"`
	Tagline             string                     `json:"tagline"`
	Status              string                     `json:"status"`
	Homepage            string                     `json:"homepage"`
	ProductionCompanies []tmdbCompany              `json:"production_companies"`
	Videos              tmdbVideos                 `json:"videos"`
}

type tmdbEpisodeDetails struct {
	ID            int     `json:"id"`
	Name          string  `json:"name"`
	Overview      string  `json:"overview"`
	SeasonNumber  int     `json:"season_number"`
	EpisodeNumber int     `json:"episode_number"`
	AirDate       *string `json:"air_date"`
	StillPath     *string `json:"still_path"`
	VoteAverage   float64 `json:"vote_average"`
	Runtime       *int    `json:"runtime"`
}

func (p *TMDBProvider) imageURL(path *string, size string) *string {
	if path == nil || *path == "" {
		return nil
	}
	if strings.HasPrefix(*path, "http") {
		return path
	}
	full := fmt.Sprintf("https://image.tmdb.org/t/p/%s%s", size, *path)
	return &full
}

// TMDB names title and date differently per kind and fills only the pair of the endpoint
func (p *TMDBProvider) toResult(r tmdbSearchResult) SearchResult {
	title := ""
	switch {
	case r.Title != nil:
		title = *r.Title
	case r.Name != nil:
		title = *r.Name
	}
	date := r.ReleaseDate
	if date == nil {
		date = r.FirstAirDate
	}
	return SearchResult{
		ID:          strconv.Itoa(r.ID),
		Title:       title,
		ReleaseDate: parseOptionalDate(date),
		Overview:    r.Overview,
		PosterURL:   p.imageURL(r.PosterPath, "w500"),
		BackdropURL: p.imageURL(r.BackdropPath, "w1280"),
	}
}

func (p *TMDBProvider) search(path string, values url.Values) ([]SearchResult, error) {
	u, err := p.requestURL(path, p.Language, values)
	if err != nil {
		return nil, err
	}
	resp, err := fetchJSON[tmdbSearchResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	results := make([]SearchResult, 0, len(resp.Results))
	for _, r := range resp.Results {
		results = append(results, p.toResult(r))
	}
	return results, nil
}

func (p *TMDBProvider) SearchMovie(query string, year *int) ([]SearchResult, error) {
	values := url.Values{"query": {query}}
	if year != nil {
		values.Set("year", strconv.Itoa(*year))
	}
	return p.search("/search/movie", values)
}

func (p *TMDBProvider) SearchTV(query string, year *int) ([]SearchResult, error) {
	values := url.Values{"query": {query}}
	if year != nil {
		values.Set("first_air_date_year", strconv.Itoa(*year))
	}
	return p.search("/search/tv", values)
}

// The credits only name the director, so the language fallback fetch goes without them
func (p *TMDBProvider) fetchMovieDetails(id, language string, withCredits bool) (*tmdbMovieDetails, error) {
	values := url.Values{"append_to_response": {"external_ids,release_dates,keywords"}}
	if withCredits {
		values = p.detailValues("external_ids,release_dates,keywords,credits", language)
	}
	u, err := p.requestURL("/movie/"+url.PathEscape(id), language, values)
	if err != nil {
		return nil, err
	}
	return fetchJSON[tmdbMovieDetails](p.get, u)
}

func (p *TMDBProvider) GetMovieDetails(id string) (*MovieDetails, error) {
	resp, err := p.fetchMovieDetails(id, p.Language, true)
	if err != nil {
		return nil, err
	}
	// TMDB often has no localized text, so the English default fills what the library language is missing
	if p.Language != "" && (resp.Title == "" || resp.Overview == "") {
		if fallback, err := p.fetchMovieDetails(id, "", false); err == nil {
			if resp.Title == "" {
				resp.Title = fallback.Title
			}
			if resp.Overview == "" {
				resp.Overview = fallback.Overview
			}
		}
	}
	genres := make([]string, len(resp.Genres))
	for i, g := range resp.Genres {
		genres[i] = g.Name
	}
	var rating *float64
	if resp.VoteAverage > 0 {
		rating = &resp.VoteAverage
	}
	return &MovieDetails{
		ID:             strconv.Itoa(resp.ID),
		Title:          resp.Title,
		Overview:       resp.Overview,
		Tagline:        resp.Tagline,
		Status:         resp.Status,
		Studios:        companyNames(resp.ProductionCompanies),
		Director:       directorName(resp.Credits.Crew),
		Homepage:       resp.Homepage,
		Trailer:        resp.Videos.trailerURL(p.Language),
		Trailers:       resp.Videos.trailersByLanguage(),
		ReleaseDate:    parseOptionalDate(resp.ReleaseDate),
		PosterURL:      p.imageURL(resp.PosterPath, "w500"),
		BackdropURL:    p.imageURL(resp.BackdropPath, "w1280"),
		Genres:         genres,
		Keywords:       resp.Keywords.names(),
		Rating:         rating,
		IMDBID:         resp.IMDBID,
		Certifications: certificationsFromReleaseDates(resp.ReleaseDates),
		Runtime:        resp.Runtime,
	}, nil
}

func (p *TMDBProvider) fetchTVDetails(id, language string) (*tmdbTVDetails, error) {
	u, err := p.requestURL("/tv/"+url.PathEscape(id), language, p.detailValues("external_ids,content_ratings,keywords", language))
	if err != nil {
		return nil, err
	}
	return fetchJSON[tmdbTVDetails](p.get, u)
}

func tvSeasonTextMissing(resp *tmdbTVDetails) bool {
	for _, s := range resp.Seasons {
		if s.Overview == "" {
			return true
		}
	}
	return false
}

func (p *TMDBProvider) GetTVDetails(id string) (*TVDetails, error) {
	resp, err := p.fetchTVDetails(id, p.Language)
	if err != nil {
		return nil, err
	}
	// English default fills whatever the configured language is missing, including per-season names and overviews
	if p.Language != "" && (resp.Name == "" || resp.Overview == "" || tvSeasonTextMissing(resp)) {
		if fallback, err := p.fetchTVDetails(id, ""); err == nil {
			if resp.Name == "" {
				resp.Name = fallback.Name
			}
			if resp.Overview == "" {
				resp.Overview = fallback.Overview
			}
			fallbackSeasons := map[int]int{}
			for i, s := range fallback.Seasons {
				fallbackSeasons[s.SeasonNumber] = i
			}
			for i := range resp.Seasons {
				fi, ok := fallbackSeasons[resp.Seasons[i].SeasonNumber]
				if !ok {
					continue
				}
				if resp.Seasons[i].Name == "" {
					resp.Seasons[i].Name = fallback.Seasons[fi].Name
				}
				if resp.Seasons[i].Overview == "" {
					resp.Seasons[i].Overview = fallback.Seasons[fi].Overview
				}
			}
		}
	}
	genres := make([]string, len(resp.Genres))
	for i, g := range resp.Genres {
		genres[i] = g.Name
	}
	var rating *float64
	if resp.VoteAverage > 0 {
		rating = &resp.VoteAverage
	}
	seasons := make([]SeasonInfo, len(resp.Seasons))
	for i, s := range resp.Seasons {
		seasons[i] = SeasonInfo{
			SeasonNumber: s.SeasonNumber,
			Name:         s.Name,
			Overview:     s.Overview,
			AirDate:      parseOptionalDate(s.AirDate),
			EpisodeCount: s.EpisodeCount,
			PosterURL:    p.imageURL(s.PosterPath, "w500"),
		}
	}
	return &TVDetails{
		ID:             strconv.Itoa(resp.ID),
		Title:          resp.Name,
		Overview:       resp.Overview,
		Tagline:        resp.Tagline,
		Status:         resp.Status,
		Studios:        companyNames(resp.ProductionCompanies),
		Homepage:       resp.Homepage,
		Trailer:        resp.Videos.trailerURL(p.Language),
		Trailers:       resp.Videos.trailersByLanguage(),
		ReleaseDate:    parseOptionalDate(resp.FirstAirDate),
		PosterURL:      p.imageURL(resp.PosterPath, "w500"),
		BackdropURL:    p.imageURL(resp.BackdropPath, "w1280"),
		Genres:         genres,
		Keywords:       resp.Keywords.names(),
		Rating:         rating,
		IMDBID:         resp.ExternalIDs.IMDBID,
		Certifications: certificationsFromContentRatings(resp.ContentRatings),
		Seasons:        seasons,
	}, nil
}

// Without the full details payload, which is what the backfill sweeper wants
func (p *TMDBProvider) GetMovieCertifications(id string) (map[string]string, error) {
	u, err := p.requestURL("/movie/"+url.PathEscape(id)+"/release_dates", "", nil)
	if err != nil {
		return nil, err
	}
	resp, err := fetchJSON[tmdbReleaseDatesResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	return certificationsFromReleaseDates(*resp), nil
}

func (p *TMDBProvider) GetTVCertifications(id string) (map[string]string, error) {
	u, err := p.requestURL("/tv/"+url.PathEscape(id)+"/content_ratings", "", nil)
	if err != nil {
		return nil, err
	}
	resp, err := fetchJSON[tmdbContentRatingsResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	return certificationsFromContentRatings(*resp), nil
}

type tmdbFindResult struct {
	ID int `json:"id"`
}

type tmdbFindResponse struct {
	TVResults    []tmdbFindResult `json:"tv_results"`
	MovieResults []tmdbFindResult `json:"movie_results"`
}

// The external id namespaces the find endpoint accepts, as TMDB spells them
const (
	ExternalSourceTVDB = "tvdb_id"
	ExternalSourceIMDB = "imdb_id"
)

// Reads tv_results or movie_results as asked, and an error means TMDB does not know the title, normal for something obscure
func (p *TMDBProvider) FindByExternalID(externalSource, externalID string, wantSeries bool) (string, error) {
	if strings.TrimSpace(externalID) == "" {
		return "", fmt.Errorf("no %s to resolve", externalSource)
	}
	values := url.Values{"external_source": {externalSource}}
	u, err := p.requestURL("/find/"+url.PathEscape(externalID), "", values)
	if err != nil {
		return "", err
	}
	resp, err := fetchJSON[tmdbFindResponse](p.get, u)
	if err != nil {
		return "", err
	}
	results := resp.MovieResults
	if wantSeries {
		results = resp.TVResults
	}
	if len(results) == 0 {
		return "", fmt.Errorf("no TMDB match for %s %s", externalSource, externalID)
	}
	return strconv.Itoa(results[0].ID), nil
}

// Shared by the details and the image endpoint
func tmdbEpisodePath(seriesID string, seasonNumber, episodeNumber int) string {
	return fmt.Sprintf("/tv/%s/season/%d/episode/%d", url.PathEscape(seriesID), seasonNumber, episodeNumber)
}

func (p *TMDBProvider) fetchEpisodeDetails(seriesID string, seasonNumber, episodeNumber int, language string) (*tmdbEpisodeDetails, error) {
	u, err := p.requestURL(tmdbEpisodePath(seriesID, seasonNumber, episodeNumber), language, nil)
	if err != nil {
		return nil, err
	}
	return fetchJSON[tmdbEpisodeDetails](p.get, u)
}

// TMDB fills a missing translation with a numbered label such as "Folge 3", which names no episode
var generatedEpisodeName = regexp.MustCompile(`(?i)^(folge|episode|épisode|episodio|episódio|capítulo|aflevering|odcinek|avsnitt|afsnit|jakso)\s+\d+$`)

func generatedEpisodeTitle(name string) bool {
	return generatedEpisodeName.MatchString(strings.TrimSpace(name))
}

// An empty name keeps the stored title, which is what a generated label in every language leaves behind
func (p *TMDBProvider) GetTVEpisodeDetails(seriesID string, seasonNumber, episodeNumber int) (*EpisodeDetails, error) {
	resp, err := p.fetchEpisodeDetails(seriesID, seasonNumber, episodeNumber, p.Language)
	if err != nil {
		return nil, err
	}
	if generatedEpisodeTitle(resp.Name) {
		resp.Name = ""
	}
	// English default fills what the configured language is missing, so an episode refresh never blanks a plot TMDB has
	if p.Language != "" && (resp.Name == "" || resp.Overview == "") {
		if fallback, err := p.fetchEpisodeDetails(seriesID, seasonNumber, episodeNumber, ""); err == nil {
			if resp.Name == "" && !generatedEpisodeTitle(fallback.Name) {
				resp.Name = fallback.Name
			}
			if resp.Overview == "" {
				resp.Overview = fallback.Overview
			}
		}
	}
	var rating *float64
	if resp.VoteAverage > 0 {
		rating = &resp.VoteAverage
	}
	return &EpisodeDetails{
		ID:            strconv.Itoa(resp.ID),
		Name:          resp.Name,
		Overview:      resp.Overview,
		SeasonNumber:  resp.SeasonNumber,
		EpisodeNumber: resp.EpisodeNumber,
		AirDate:       parseOptionalDate(resp.AirDate),
		StillURL:      p.imageURL(resp.StillPath, "w500"),
		Rating:        rating,
		Runtime:       resp.Runtime,
	}, nil
}

type tmdbImage struct {
	FilePath string `json:"file_path"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
}

type tmdbImagesResponse struct {
	Posters   []tmdbImage `json:"posters"`
	Backdrops []tmdbImage `json:"backdrops"`
	Stills    []tmdbImage `json:"stills"`
}

func (p *TMDBProvider) imageCandidates(images []tmdbImage, size string) []ImageCandidate {
	var out []ImageCandidate
	for _, item := range images {
		if u := p.imageURL(&item.FilePath, size); u != nil {
			out = append(out, ImageCandidate{URL: *u, Width: item.Width, Height: item.Height})
		}
	}
	return out
}

func (p *TMDBProvider) GetMovieImages(id string) (*ImageSet, error) {
	return p.fetchImages("/movie/" + url.PathEscape(id) + "/images")
}

func (p *TMDBProvider) GetTVImages(id string) (*ImageSet, error) {
	return p.fetchImages("/tv/" + url.PathEscape(id) + "/images")
}

func (p *TMDBProvider) GetTVEpisodeImages(seriesID string, seasonNumber, episodeNumber int) (*ImageSet, error) {
	return p.fetchImages(tmdbEpisodePath(seriesID, seasonNumber, episodeNumber) + "/images")
}

// Unlocalized so the picker sees every candidate, not only those tagged with the library language
func (p *TMDBProvider) fetchImages(path string) (*ImageSet, error) {
	u, err := p.requestURL(path, "", nil)
	if err != nil {
		return nil, err
	}
	resp, err := fetchJSON[tmdbImagesResponse](p.get, u)
	if err != nil {
		return nil, err
	}
	return &ImageSet{
		Posters:   p.imageCandidates(resp.Posters, "w500"),
		Backdrops: p.imageCandidates(resp.Backdrops, "w1280"),
		Stills:    p.imageCandidates(resp.Stills, "w500"),
	}, nil
}
