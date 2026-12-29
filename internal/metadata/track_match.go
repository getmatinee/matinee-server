// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Finds the one local file an external track names, for playlist syncs and the ghost re-check after a scan

package metadata

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
)

// Viewer is the user whose library grants limit the candidates, empty for every library
type TrackQuery struct {
	Title           string
	Artists         []string
	Album           string
	DurationSeconds int
	ISRC            string
	Viewer          string
}

// The largest duration gap, in seconds, between two files that are still the same recording
const trackDurationTolerance = 15

var (
	trackBracketRe   = regexp.MustCompile(`\s*[(\[{]([^)\]}]*)[)\]}]`)
	trackDashRe      = regexp.MustCompile(`\s+-\s+`)
	trackFeatRe      = regexp.MustCompile(`(?i)^\s*(?:feat\.?|ft\.?|featuring)\s+(.+)$`)
	trackFeatTailRe  = regexp.MustCompile(`(?i)\s+(?:feat\.?|ft\.?|featuring)\s+.+$`)
	trackArtistSepRe = regexp.MustCompile(`(?i)\s*(?:,|&|;|/|\+|\sand\s|\sx\s|\svs\.?\s)\s*`)
)

// Markers made only of these and numbers are dropped, and any other marker has to appear on both sides
var trackNeutralWords = map[string]bool{
	"remaster": true, "remastered": true, "edit": true, "radio": true, "single": true, "album": true,
	"version": true, "original": true, "mix": true, "deluxe": true, "bonus": true, "track": true,
	"explicit": true, "clean": true, "mono": true, "stereo": true, "extended": true, "edition": true,
	"reissue": true, "anniversary": true, "digital": true,
}

type trackTitle struct {
	core     string
	search   string
	markers  []string
	featured []string
}

// Markers sit in brackets or after a spaced dash, the way Spotify writes them
func splitTrackTitle(title string) trackTitle {
	var segments []string
	core := trackBracketRe.ReplaceAllStringFunc(title, func(m string) string {
		segments = append(segments, trackBracketRe.FindStringSubmatch(m)[1])
		return " "
	})
	if parts := trackDashRe.Split(core, -1); len(parts) > 1 {
		core = parts[0]
		segments = append(segments, parts[1:]...)
	}
	if m := trackFeatTailRe.FindStringSubmatch(core); m != nil {
		segments = append(segments, strings.TrimSpace(m[0]))
		core = trackFeatTailRe.ReplaceAllString(core, "")
	}
	out := trackTitle{search: strings.Join(strings.Fields(core), " ")}
	out.core = normalizeTitle(out.search)
	for _, segment := range segments {
		if m := trackFeatRe.FindStringSubmatch(segment); m != nil {
			out.featured = append(out.featured, splitArtistCredits(m[1])...)
			continue
		}
		if marker := versionMarker(segment); marker != "" {
			out.markers = append(out.markers, marker)
		}
	}
	sort.Strings(out.markers)
	return out
}

// Words that name a different recording, so "Instrumental Version" equals "Instrumental", and "" when only neutral words remain
func versionMarker(segment string) string {
	var words []string
	for word := range strings.FieldsSeq(normalizeTitle(segment)) {
		if trackNeutralWords[word] || strings.Trim(word, "0123456789") == "" {
			continue
		}
		words = append(words, word)
	}
	return strings.Join(words, " ")
}

// The single names in a credit such as "A, B & C feat. D"
func splitArtistCredits(credit string) []string {
	var names []string
	for _, name := range trackArtistSepRe.Split(credit, -1) {
		if name = strings.TrimSpace(name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func sameMarkers(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Token-wise, so "Sia" agrees with "Sia feat. Sean Paul" but not "Cassia", and a compilation credit agrees with nobody
func trackArtistsAgree(want []string, credited ...string) bool {
	for _, w := range want {
		for _, c := range credited {
			if IsVariousArtists(c) || strings.TrimSpace(c) == "" {
				continue
			}
			if namesOverlap(w, c) {
				return true
			}
		}
	}
	return false
}

// The recording code without the dashes and spaces some taggers write, upper case
func NormalizeISRC(code string) string {
	return strings.ToUpper(strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, strings.TrimSpace(code)))
}

func trackViewerScopeSQL(args *[]any, viewer string) string {
	if viewer == "" {
		return ""
	}
	*args = append(*args, viewer)
	return " AND " + database.LibraryGrantSQL("m.library_id", len(*args))
}

type trackCandidate struct {
	id          string
	title       string
	filePath    string
	artist      string
	albumArtist string
	album       string
	duration    int
}

// Empty when none matches confidently. The same ISRC wins outright, otherwise title, markers, artist and duration must agree
func MatchTrack(ctx context.Context, db *sql.DB, q TrackQuery) (string, error) {
	if isrc := NormalizeISRC(q.ISRC); isrc != "" {
		args := []any{isrc}
		query := `SELECT mf.id FROM media_files mf JOIN media m ON m.id = mf.media_id
			WHERE m.media_type = 'music' AND mf.missing_since IS NULL AND mf.isrc = $1` +
			trackViewerScopeSQL(&args, q.Viewer) + ` ORDER BY mf.file_path LIMIT 1`
		var id string
		if err := db.QueryRowContext(ctx, query, args...).Scan(&id); err == nil {
			return id, nil
		} else if err != sql.ErrNoRows {
			return "", err
		}
	}

	want := splitTrackTitle(q.Title)
	if want.core == "" {
		return "", nil
	}
	artists := append(append([]string{}, q.Artists...), want.featured...)
	if len(artists) == 0 {
		return "", nil
	}

	predicate, args := database.TrackSearchPredicate("mf", 1, want.search)
	args = append(args, "%"+strings.ToLower(want.search)+"%")
	query := `SELECT mf.id, COALESCE(mf.title, ''), mf.file_path, COALESCE(mf.artist, ''), COALESCE(m.album_artist, ''),
		       m.title, COALESCE(mf.duration_seconds, 0)
		FROM media_files mf JOIN media m ON m.id = mf.media_id
		WHERE m.media_type = 'music' AND mf.missing_since IS NULL
		  AND (` + predicate + fmt.Sprintf(` OR (COALESCE(mf.title, '') = '' AND %s LIKE $%d))`, database.SQLDialect().Fold("mf.file_path"), len(args)) +
		trackViewerScopeSQL(&args, q.Viewer)
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var candidates []trackCandidate
	for rows.Next() {
		var c trackCandidate
		if err := rows.Scan(&c.id, &c.title, &c.filePath, &c.artist, &c.albumArtist, &c.album, &c.duration); err != nil {
			return "", err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}

	wantAlbum := normalizeTitle(q.Album)
	type ranked struct {
		trackCandidate
		gap        int
		albumMatch bool
	}
	var kept []ranked
	for _, c := range candidates {
		title := c.title
		if title == "" {
			title = strings.TrimSuffix(filepath.Base(c.filePath), filepath.Ext(c.filePath))
		}
		got := splitTrackTitle(title)
		if got.core != want.core || !sameMarkers(want.markers, got.markers) {
			continue
		}
		credited := append([]string{c.artist}, got.featured...)
		if c.artist == "" {
			credited = append(credited, c.albumArtist)
		}
		if !trackArtistsAgree(artists, credited...) {
			continue
		}
		r := ranked{trackCandidate: c, gap: 1 << 30, albumMatch: wantAlbum != "" && normalizeTitle(c.album) == wantAlbum}
		if q.DurationSeconds > 0 && c.duration > 0 {
			r.gap = q.DurationSeconds - c.duration
			if r.gap < 0 {
				r.gap = -r.gap
			}
			if r.gap > trackDurationTolerance {
				continue
			}
		}
		kept = append(kept, r)
	}
	if len(kept) == 0 {
		return "", nil
	}
	sort.SliceStable(kept, func(i, j int) bool {
		a, b := kept[i], kept[j]
		if a.gap != b.gap {
			return a.gap < b.gap
		}
		if a.albumMatch != b.albumMatch {
			return a.albumMatch
		}
		if len(a.title) != len(b.title) {
			return len(a.title) < len(b.title)
		}
		return a.filePath < b.filePath
	})
	return kept[0].id, nil
}
