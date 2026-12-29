// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Lyrics from the keyless LRCLIB catalog, taken only when the result names the same recording

package metadata

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The service asks for one request at a time with 200 to 500 ms between, and a library sweep takes the slow end
var lrclibThrottle requestThrottle

const lrclibInterval = 500 * time.Millisecond

// The largest lyric text ever stored, whichever source it came from
const MaxLyricsBytes = 200 * 1024

var lrcTimeTagRe = regexp.MustCompile(`\[\d{1,3}:\d{2}(?:[.:]\d{1,3})?\]`)

// Two stamps are asked for, since one is a stray tag and the players parse by the same rule
func LyricsAreTimed(text string) bool {
	return len(lrcTimeTagRe.FindAllStringIndex(text, 2)) == 2
}

// Seconds. LRCLIB matches within two itself, and one more covers the truncation of our own duration
const lyricsDurationTolerance = 3

// Everything a lookup needs to verify its result, since an unverified lyric must never be stored
type LyricsQuery struct {
	Title           string
	Artist          string
	AlbumArtist     string
	Album           string
	DurationSeconds int
	ISRC            string
}

type LyricsResult struct {
	TrackName    string
	ArtistName   string
	AlbumName    string
	ISRC         string
	Duration     float64
	Plain        string
	Synced       string
	Instrumental bool
}

// The timed text where the catalog has it, since that is what the players follow line by line
func (r LyricsResult) Text() string {
	if text := strings.TrimSpace(r.Synced); text != "" {
		return text
	}
	return strings.TrimSpace(r.Plain)
}

type lrclibRecord struct {
	TrackName    string  `json:"trackName"`
	ArtistName   string  `json:"artistName"`
	AlbumName    string  `json:"albumName"`
	ISRC         string  `json:"isrc"`
	Duration     float64 `json:"duration"`
	Instrumental bool    `json:"instrumental"`
	PlainLyrics  string  `json:"plainLyrics"`
	SyncedLyrics string  `json:"syncedLyrics"`
}

func (r lrclibRecord) result() LyricsResult {
	return LyricsResult{
		TrackName: r.TrackName, ArtistName: r.ArtistName, AlbumName: r.AlbumName, ISRC: r.ISRC,
		Duration: r.Duration, Plain: r.PlainLyrics, Synced: r.SyncedLyrics, Instrumental: r.Instrumental,
	}
}

type LRCLibProvider struct {
	providerContext
	client  *http.Client
	baseURL string
}

func NewLRCLibProvider(ctx context.Context) *LRCLibProvider {
	return &LRCLibProvider{ctx: ctx, client: providerHTTPClient, baseURL: "https://lrclib.net"}
}

func (p *LRCLibProvider) get(u string) ([]byte, error) {
	return lrclibThrottle.get(p.ctx, lrclibInterval, p.client, u, jsonHeaders())
}

// Nil when the catalog does not have it, and an instrumental is an answer too so it is not asked for every night
func (p *LRCLibProvider) Lyrics(q LyricsQuery) (*LyricsResult, error) {
	if !lyricsQueryAnswerable(q) {
		return nil, nil
	}
	exact := url.Values{}
	exact.Set("track_name", q.Title)
	exact.Set("artist_name", lyricsArtist(q))
	exact.Set("album_name", q.Album)
	exact.Set("duration", strconv.Itoa(q.DurationSeconds))
	record, err := fetchJSON[lrclibRecord](p.get, p.baseURL+"/api/get?"+exact.Encode())
	switch {
	case err == nil && record != nil:
		if result := record.result(); lyricsResultMatches(q, result) {
			return &result, nil
		}
	case err != nil && !hasHTTPStatus(err, http.StatusNotFound):
		return nil, err
	}
	return p.search(q)
}

// The exact request needs the album title to agree, which compilations and reissues never do, so a miss is retried by track and artist
func (p *LRCLibProvider) search(q LyricsQuery) (*LyricsResult, error) {
	values := url.Values{}
	values.Set("track_name", q.Title)
	values.Set("artist_name", lyricsArtist(q))
	records, err := fetchJSON[[]lrclibRecord](p.get, p.baseURL+"/api/search?"+values.Encode())
	if err != nil {
		if hasHTTPStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return nil, err
	}
	var best *LyricsResult
	bestGap := lyricsDurationTolerance + 1
	for _, record := range *records {
		result := record.result()
		if !lyricsResultMatches(q, result) {
			continue
		}
		gap := durationGap(result.Duration, q.DurationSeconds)
		if best == nil || gap < bestGap {
			match := result
			best, bestGap = &match, gap
		}
	}
	return best, nil
}

// Without a duration nothing can be verified, and without an artist the catalog answers about another recording
func lyricsQueryAnswerable(q LyricsQuery) bool {
	return strings.TrimSpace(q.Title) != "" && lyricsArtist(q) != "" && q.DurationSeconds > 0
}

// Album artists only stand in where the track has none, and a compilation credit names nobody
func lyricsArtist(q LyricsQuery) string {
	for _, name := range []string{q.Artist, q.AlbumArtist} {
		if trimmed := strings.TrimSpace(name); trimmed != "" && !IsVariousArtists(trimmed) {
			return trimmed
		}
	}
	return ""
}

// The ISRC settles it outright, and without one the title, version markers, artist and length all have to agree
func lyricsResultMatches(q LyricsQuery, r LyricsResult) bool {
	if code := NormalizeISRC(r.ISRC); code != "" && code == NormalizeISRC(q.ISRC) {
		return true
	}
	want, got := splitTrackTitle(q.Title), splitTrackTitle(r.TrackName)
	if want.core != got.core || !sameMarkers(want.markers, got.markers) {
		return false
	}
	credits := append([]string{q.Artist, q.AlbumArtist}, want.featured...)
	if !trackArtistsAgree(credits, r.ArtistName) {
		return false
	}
	return durationGap(r.Duration, q.DurationSeconds) <= lyricsDurationTolerance
}

func durationGap(have float64, want int) int {
	gap := int(have) - want
	if gap < 0 {
		return -gap
	}
	return gap
}
