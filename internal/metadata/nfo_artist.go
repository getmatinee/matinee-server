// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The artist.nfo sidecar in the folder that holds the albums of one artist, read into the stored artist and written from it

package metadata

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediapath"
)

type artistNFOAlbum struct {
	Title  string     `xml:"title"`
	Year   string     `xml:"year,omitempty"`
	Extras []nfoExtra `xml:",any"`
}

// Kodi names the artist in name and Jellyfin and Emby in title, and each spells the MusicBrainz id its own way, so both are read and both are written
type artistNFO struct {
	Name         string           `xml:"name"`
	Title        string           `xml:"title"`
	KodiMBID     string           `xml:"musicBrainzArtistID,omitempty"`
	JellyfinMBID string           `xml:"musicbrainzartistid,omitempty"`
	AudioDBID    string           `xml:"audiodbartistid,omitempty"`
	Biography    string           `xml:"biography,omitempty"`
	Formed       string           `xml:"formed,omitempty"`
	Born         string           `xml:"born,omitempty"`
	Died         string           `xml:"died,omitempty"`
	Genres       []string         `xml:"genre"`
	Thumbs       []nfoThumb       `xml:"thumb"`
	Albums       []artistNFOAlbum `xml:"album"`
	Extras       []nfoExtra       `xml:",any"`
	Tail         string           `xml:"-"`
}

var yearInTextPattern = regexp.MustCompile(`\b(1[5-9]\d{2}|20\d{2})\b`)

// Kodi keeps free text in formed, born and died, and Jellyfin a full date, so the year is whatever four digits read as one
func yearInText(text string) int {
	year, _ := strconv.Atoi(yearInTextPattern.FindString(text))
	return year
}

// The text of the old file stays while it names the year of the row, so a full date is not cut down to its year
func keptYearText(prev string, year int) string {
	switch {
	case year <= 0:
		return prev
	case yearInText(prev) == year:
		return prev
	}
	return strconv.Itoa(year)
}

type ArtistAlbum struct {
	Title string
	Year  int
}

// One folder that holds the albums of an artist and carries the name of that artist
type ArtistFolder struct {
	Dir    string
	Albums []ArtistAlbum
}

// What an artist folder says about its artist. Portrait is the path of an image in that folder, empty without one
type ArtistSidecar struct {
	Details  ArtistDetails
	Portrait string
}

func artistNFOPath(dir string) string {
	return filepath.Join(dir, "artist.nfo")
}

// Nil when the folder holds neither artist.nfo nor a portrait
func ReadArtistSidecar(dir string) *ArtistSidecar {
	sidecar := &ArtistSidecar{}
	doc, err := readNFO[artistNFO](artistNFOPath(dir))
	if err == nil {
		sidecar.Details = ArtistDetails{
			Name:          strings.TrimSpace(firstNonBlank(doc.Name, doc.Title)),
			MusicBrainzID: strings.TrimSpace(firstNonBlank(doc.KodiMBID, doc.JellyfinMBID)),
			AudioDBID:     strings.TrimSpace(doc.AudioDBID),
			Biography:     strings.TrimSpace(doc.Biography),
			FormedYear:    yearInText(doc.Formed),
			BornYear:      yearInText(doc.Born),
			DiedYear:      yearInText(doc.Died),
			Genre:         strings.Join(trimmedValues(doc.Genres), ", "),
		}
		if thumb := localThumb(doc.Thumbs); thumb != "" {
			if !filepath.IsAbs(thumb) {
				thumb = filepath.Join(dir, thumb)
			}
			if fileExists(thumb) {
				sidecar.Portrait = thumb
			}
		}
	}
	if portraits := LocalArtworkFiles(dir, "artist"); sidecar.Portrait == "" && len(portraits) > 0 {
		sidecar.Portrait = portraits[0]
	}
	if err != nil && sidecar.Portrait == "" {
		return nil
	}
	return sidecar
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// The fields a sidecar states win where local metadata is preferred and fill what the provider left open where it is not
func (d ArtistDetails) withSidecar(local ArtistDetails, preferLocal bool) ArtistDetails {
	text := func(own *string, stated string) {
		if stated != "" && (preferLocal || *own == "") {
			*own = stated
		}
	}
	year := func(own *int, stated int) {
		if stated > 0 && (preferLocal || *own <= 0) {
			*own = stated
		}
	}
	text(&d.MusicBrainzID, local.MusicBrainzID)
	text(&d.AudioDBID, local.AudioDBID)
	text(&d.Biography, local.Biography)
	text(&d.Genre, local.Genre)
	year(&d.FormedYear, local.FormedYear)
	year(&d.BornYear, local.BornYear)
	year(&d.DiedYear, local.DiedYear)
	return d
}

// Albums directly in a library root have no artist folder
func ArtistFolders(ctx context.Context, db *sql.DB, mediaRoot, name string) ([]ArtistFolder, error) {
	roots, err := libraryRoots(ctx, db, mediaRoot)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT m.title, m.release_date, (SELECT MIN(mf.file_path) FROM media_files mf WHERE mf.media_id = m.id)
		FROM media m
		WHERE m.media_type = 'music' AND `+database.SQLDialect().Fold("m.album_artist")+` = $1
		ORDER BY m.release_date, m.title`, ArtistKey(name))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	albums := map[string][]ArtistAlbum{}
	var order []string
	for rows.Next() {
		var album ArtistAlbum
		var released sql.NullTime
		var track sql.NullString
		if err := rows.Scan(&album.Title, &released, &track); err != nil {
			return nil, err
		}
		trackPath := mediapath.Resolve(mediaRoot, track.String)
		if trackPath == "" {
			continue
		}
		albumDir := filepath.Clean(AlbumDirForTrack(trackPath))
		dir := filepath.Dir(albumDir)
		if roots[dir] || roots[albumDir] {
			continue
		}
		if released.Valid {
			album.Year = released.Time.Year()
		}
		if _, seen := albums[dir]; !seen {
			order = append(order, dir)
		}
		albums[dir] = append(albums[dir], album)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var folders []ArtistFolder
	for _, dir := range order {
		if folderNamesArtist(dir, name) {
			folders = append(folders, ArtistFolder{Dir: dir, Albums: albums[dir]})
		}
	}
	return folders, nil
}

func folderNamesArtist(dir, name string) bool {
	if ArtistKey(filepath.Base(dir)) == ArtistKey(name) {
		return true
	}
	doc, err := readNFO[artistNFO](artistNFOPath(dir))
	return err == nil && ArtistKey(firstNonBlank(doc.Name, doc.Title)) == ArtistKey(name)
}

// Every library folder and the media root, none of which is the folder of one artist
func libraryRoots(ctx context.Context, db *sql.DB, mediaRoot string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, `SELECT path FROM library_paths`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	roots := map[string]bool{}
	if mediaRoot != "" {
		roots[filepath.Clean(mediaRoot)] = true
	}
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		if resolved := mediapath.Resolve(mediaRoot, path); resolved != "" {
			roots[filepath.Clean(resolved)] = true
		}
	}
	return roots, rows.Err()
}

// Entries that are not in the catalog stay, since Kodi lists the whole discography there
func mergedArtistAlbums(prev []artistNFOAlbum, albums []ArtistAlbum) []artistNFOAlbum {
	key := func(title string) string { return strings.ToLower(strings.TrimSpace(title)) }
	taken := make([]bool, len(prev))
	listed := map[string]bool{}
	var merged []artistNFOAlbum
	for _, album := range albums {
		if listed[key(album.Title)] {
			continue
		}
		listed[key(album.Title)] = true
		entry := artistNFOAlbum{Title: album.Title, Year: keptYearText("", album.Year)}
		for i, old := range prev {
			if !taken[i] && key(old.Title) == key(album.Title) {
				taken[i] = true
				entry.Year, entry.Extras = keptYearText(old.Year, album.Year), old.Extras
				break
			}
		}
		merged = append(merged, entry)
	}
	for i, old := range prev {
		if !taken[i] {
			merged = append(merged, old)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return yearInText(merged[i].Year) < yearInText(merged[j].Year)
	})
	return merged
}

// Keeps everything else in artist.nfo. The portrait is only written when it lies in that folder
func writeArtistNFO(folder ArtistFolder, name string, details ArtistDetails, portrait string) error {
	nfoPath := artistNFOPath(folder.Dir)
	doc := artistNFO{
		Name:         name,
		Title:        name,
		KodiMBID:     details.MusicBrainzID,
		JellyfinMBID: details.MusicBrainzID,
		AudioDBID:    details.AudioDBID,
		Biography:    details.Biography,
	}
	if details.Genre != "" {
		doc.Genres = []string{details.Genre}
	}
	prev, _ := readNFO[artistNFO](nfoPath)
	if prev == nil {
		prev = &artistNFO{}
	}
	fillFromPrevious(&doc, prev, nil)
	doc.Formed = keptYearText(prev.Formed, details.FormedYear)
	doc.Born = keptYearText(prev.Born, details.BornYear)
	doc.Died = keptYearText(prev.Died, details.DiedYear)
	local := ""
	if portrait != "" && filepath.Dir(portrait) == filepath.Clean(folder.Dir) {
		local = filepath.Base(portrait)
	}
	doc.Thumbs = withLocalThumb(prev.Thumbs, local, false)
	doc.Albums = mergedArtistAlbums(prev.Albums, folder.Albums)
	doc.Extras = prev.Extras
	if _, err := os.Stat(folder.Dir); err != nil {
		return err
	}
	return writeNFOFile(nfoPath, "artist", doc)
}
