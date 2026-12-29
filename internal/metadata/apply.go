// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Applies fetched metadata to the library, covering media rows, genres, artwork, season posters and optional NFO writing

package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/google/uuid"
)

const VariousArtists = "Various Artists"

// Compilations collapse to "Various Artists", while a single act or a band of two or three names passes through
func NormalizeAlbumArtist(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return trimmed
	}
	if len(strings.Split(trimmed, ", ")) >= 4 {
		return VariousArtists
	}
	return trimmed
}

type AssetURLFunc func(baseDir, candidate string) *string

// An admin's own identify or image pick sets ExplicitArtwork, whose images then outrank local art and later automatic runs
type ApplyContext struct {
	Context         context.Context
	DB              *sql.DB
	AssetURL        AssetURLFunc
	WriteNFO        bool
	Fetcher         *MetadataFetcher
	Settings        models.MetadataSettings
	CacheDir        string
	Warnings        []string
	NewIdentity     bool
	RespectLock     bool
	ExplicitArtwork bool
}

func (c *ApplyContext) AddWarning(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.Warnings = append(c.Warnings, msg)
	log.Printf("metadata warning: %s", msg)
}

// Set replace when the supplied list is authoritative, including an explicitly empty list
func (c *ApplyContext) ApplyGenres(mediaID uuid.UUID, genres []string, replace bool) error {
	tx, err := c.DB.BeginTx(c.Context, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := c.applyVocabulary(tx, mediaID, "genres", "media_genres", "genre_id", genres, replace, GenreFoldKey, genreFoldSQL); err != nil {
		return err
	}
	return tx.Commit()
}

// Interns names by key, and without replace an empty list leaves the links alone
func (c *ApplyContext) applyVocabulary(tx *sql.Tx, mediaID uuid.UUID, vocabulary, link, linkColumn string, names []string, replace bool, key func(string) string, keySQL func(string) string) error {
	seen := map[string]struct{}{}
	var normalized []string
	for _, value := range names {
		for _, name := range SplitVocabularyNames(value) {
			folded := key(name)
			if _, ok := seen[folded]; !ok {
				seen[folded] = struct{}{}
				normalized = append(normalized, name)
			}
		}
	}
	if len(normalized) == 0 && !replace {
		return nil
	}
	if _, err := tx.ExecContext(c.Context, fmt.Sprintf(`DELETE FROM %s WHERE media_id = $1`, link), mediaID); err != nil {
		return err
	}
	for _, name := range normalized {
		var id uuid.UUID
		err := tx.QueryRowContext(c.Context, fmt.Sprintf(`SELECT id FROM %s WHERE %s = $1 ORDER BY name LIMIT 1`,
			vocabulary, keySQL("name")), key(name)).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(c.Context, fmt.Sprintf(`
				INSERT INTO %s (id, name) VALUES ($1, $2)
				ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name RETURNING id
			`, vocabulary), uuid.New(), name).Scan(&id)
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(c.Context, fmt.Sprintf(`
			INSERT INTO %s (media_id, %s) VALUES ($1, $2) ON CONFLICT DO NOTHING
		`, link, linkColumn), mediaID, id); err != nil {
			return err
		}
	}
	return nil
}

// Local art replaces automatic artwork only, never an image an admin chose
func (c *ApplyContext) ApplyLocalArtwork(mediaID uuid.UUID, mediaDir string, art *LocalArtwork) {
	if art == nil || c.AssetURL == nil {
		return
	}
	if art.PosterPath != "" {
		if url := c.AssetURL(mediaDir, art.PosterPath); url != nil {
			_ = SetMediaArtwork(c.Context, c.DB, mediaID, "poster", *url, false)
		}
	}
	if art.BackdropPath != "" {
		if url := c.AssetURL(mediaDir, art.BackdropPath); url != nil {
			_ = SetMediaArtwork(c.Context, c.DB, mediaID, "backdrop", *url, false)
		}
	}
}

// Marks the image as chosen when ExplicitArtwork is set
func (c *ApplyContext) DownloadAndSetPoster(mediaID uuid.UUID, mediaDir, mediaPath string, imageURL *string) (string, error) {
	return c.downloadArtwork(mediaID, mediaDir, mediaPath, imageURL, "poster", c.ExplicitArtwork)
}

// Marks the image as chosen when ExplicitArtwork is set
func (c *ApplyContext) DownloadAndSetBackdrop(mediaID uuid.UUID, mediaDir, mediaPath string, imageURL *string) (string, error) {
	return c.downloadArtwork(mediaID, mediaDir, mediaPath, imageURL, "backdrop", c.ExplicitArtwork)
}

func (c *ApplyContext) downloadArtwork(mediaID uuid.UUID, mediaDir, mediaPath string, imageURL *string, kind string, explicit bool) (string, error) {
	if imageURL == nil || *imageURL == "" || c.Fetcher == nil {
		return "", nil
	}
	// Chosen images live at the same sidecar path, so an automatic download would overwrite their bytes
	if !explicit && MediaArtworkChosen(c.Context, c.DB, mediaID, kind) {
		return "", nil
	}
	imagePath, err := DownloadImage(c.Context, *imageURL, GetImagePath(mediaPath, kind, c.Settings.StoreMode, c.CacheDir), MaxImageBytes)
	if err != nil {
		return "", err
	}
	if c.AssetURL != nil {
		if assetURL := c.AssetURL(mediaDir, imagePath); assetURL != nil {
			if err := SetMediaArtwork(c.Context, c.DB, mediaID, kind, *assetURL, explicit); err != nil {
				return "", err
			}
		}
	}
	return imagePath, nil
}

type mediaUpdate struct {
	updates []string
	args    []any
}

func newMediaUpdate(mediaID uuid.UUID) *mediaUpdate {
	return &mediaUpdate{
		updates: []string{"updated_at = NOW()"},
		args:    []any{mediaID},
	}
}

func (u *mediaUpdate) set(column string, value any) {
	u.args = append(u.args, value)
	u.updates = append(u.updates, fmt.Sprintf("%s = $%d", column, len(u.args)))
}

// Facts the provider has none of keep their stored value, unless clear says it belongs to an earlier identity
func (u *mediaUpdate) setTitleFacts(f TitleFacts, clear bool) {
	for _, fact := range []struct{ column, value string }{
		{"tagline", f.Tagline},
		{"production_status", f.Status},
		{"studios", EncodeStudios(f.Studios)},
		{"director", f.Director},
		{"homepage", f.Homepage},
		{"trailer_url", f.Trailer},
		{"trailers", EncodeTrailers(f.Trailers)},
	} {
		switch {
		case fact.value != "":
			u.set(fact.column, fact.value)
		case clear:
			u.setLiteral(fact.column + " = NULL")
		}
	}
}

func (u *mediaUpdate) setLiteral(clause string) {
	u.updates = append(u.updates, clause)
}

// The format takes the placeholder number as its only verb, so no caller counts arguments itself
func (u *mediaUpdate) setExpr(format string, value any) {
	u.args = append(u.args, value)
	u.updates = append(u.updates, fmt.Sprintf(format, len(u.args)))
}

// PostgreSQL allows each column once, so only fields missing from the replacement are cleared here
func (u *mediaUpdate) clearMissing(release []string, columns ...string) {
	assigned := make(map[string]bool, len(u.updates))
	for _, clause := range u.updates {
		column, _, _ := strings.Cut(clause, " ")
		assigned[column] = true
	}
	for _, column := range columns {
		if !assigned[column] {
			u.setLiteral(column + " = NULL")
		}
	}
	for _, kind := range []string{"poster", "backdrop"} {
		if slices.Contains(release, kind) {
			u.setLiteral(kind + "_url = NULL")
			u.setLiteral(kind + "_chosen = FALSE")
		} else {
			u.setLiteral(kind + "_url = CASE WHEN " + kind + "_chosen THEN " + kind + "_url END")
		}
	}
}

// Only a match somebody picked by hand replaces an image chosen by hand, and it brings its own or leaves the automatic rules to fill the gap
func (c *ApplyContext) releasedArtwork(kinds ...string) []string {
	if !c.ExplicitArtwork {
		return nil
	}
	return kinds
}

// Keep the row and its associations together even if a provider returns invalid data or the job is cancelled
func (c *ApplyContext) storeMetadata(mediaID uuid.UUID, update *mediaUpdate, genres []string, title *TitleDetails) error {
	tx, err := c.DB.BeginTx(c.Context, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	query := "UPDATE media SET " + strings.Join(update.updates, ", ") + " WHERE id = $1"
	if c.RespectLock {
		query += " AND metadata_locked = FALSE"
	}
	result, err := tx.ExecContext(c.Context, query, update.args...)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	if err := c.applyVocabulary(tx, mediaID, "genres", "media_genres", "genre_id", genres, c.NewIdentity, GenreFoldKey, genreFoldSQL); err != nil {
		return err
	}
	if title != nil {
		if err := c.applyVocabulary(tx, mediaID, "keywords", "media_keywords", "keyword_id", title.Keywords, c.NewIdentity, strings.ToLower, database.SQLDialect().Fold); err != nil {
			return err
		}
		if c.NewIdentity {
			if _, err := tx.ExecContext(c.Context, `DELETE FROM media_cast WHERE media_id = $1`, mediaID); err != nil {
				return err
			}
		}
		if err := c.fillSidecarCast(tx, mediaID, title.Cast); err != nil {
			return err
		}
	}
	return tx.Commit()
}

var providerIDColumns = map[string]string{
	"tmdb": "tmdb_id",
	"tvdb": "tvdb_id",
	"omdb": "imdb_id",
}

// tmdb_id and tvdb_id are integer columns, so a key that is not a number is left out
func (u *mediaUpdate) setProviderIDs(ids ProviderIDs) {
	for _, pair := range []struct{ column, id string }{
		{providerIDColumns["tmdb"], ids.TMDB},
		{providerIDColumns["tvdb"], ids.TVDB},
	} {
		if numeric, err := strconv.Atoi(pair.id); err == nil {
			u.set(pair.column, numeric)
		}
	}
	if ids.IMDB != "" {
		u.set(providerIDColumns["omdb"], ids.IMDB)
	}
}

// Nil certs leaves both columns alone, while an empty map writes an empty label and a NULL age so the item counts as fetched
func (u *mediaUpdate) setCertification(certs map[string]string, country string) {
	if certs == nil {
		return
	}
	label, _ := PickCertification(certs, country)
	u.setCertificationLabel(label)
}

func (u *mediaUpdate) setCertificationLabel(label string) {
	u.set("certification", label)
	if age := CertificationAge(label); age != nil {
		u.set("certification_age", *age)
	} else {
		u.set("certification_age", nil)
	}
}

func (c *ApplyContext) ApplyMovieDetails(mediaID uuid.UUID, mediaPath string, details *MovieDetails, provider string) error {
	if details == nil {
		return fmt.Errorf("movie details required")
	}
	localized := *details
	localized.Genres = LocalizeGenres(details.Genres, c.Settings.ProviderLanguage, MovieGenres)
	details = &localized
	if details.Title == "" {
		return fmt.Errorf("movie title required")
	}
	ids := details.IDs(provider)
	err := c.applyTitleDetails(mediaID, &details.TitleDetails, ids, func(update *mediaUpdate) {
		if details.Runtime != nil {
			update.set("duration_minutes", *details.Runtime)
		}
	})
	if err != nil {
		return err
	}
	mediaDir := filepath.Dir(mediaPath)
	art := c.applyTitleArtwork(mediaID, mediaDir, mediaPath, &details.TitleDetails)
	if c.WriteNFO && c.Context.Err() == nil {
		if err := WriteTitleNFOFromDB(c.Context, c.DB, mediaID, mediaPath, art, c.nfoMode()); err != nil {
			c.AddWarning("movie NFO was not written beside %s: %v", mediaPath, err)
		}
	}
	return nil
}

// Under a new identity nothing of the old title stays in the sidecar, while every other apply keeps what the file holds beyond the row
func (c *ApplyContext) nfoMode() NFOWriteMode {
	if c.NewIdentity {
		return IdentityNFO
	}
	return FillNFO
}

func (c *ApplyContext) ApplyTVDetails(mediaID uuid.UUID, showPath string, details *TVDetails, provider string) error {
	if details == nil {
		return fmt.Errorf("tv details required")
	}
	localized := *details
	localized.Genres = LocalizeGenres(details.Genres, c.Settings.ProviderLanguage, SeriesGenres)
	details = &localized
	if details.Title == "" {
		return fmt.Errorf("series title required")
	}
	ids := details.IDs(provider)
	if err := c.applyTitleDetails(mediaID, &details.TitleDetails, ids, nil); err != nil {
		return err
	}
	if c.Settings.PreferLocal {
		c.applySeasonNames(mediaID, details.SeasonNames)
	}
	c.applySeasonDetails(mediaID, showPath, details.Seasons)
	c.applySeasonNames(mediaID, details.SeasonNames)
	art := c.applyTitleArtwork(mediaID, showPath, filepath.Join(showPath, "tvshow.nfo"), &details.TitleDetails)
	if c.WriteNFO && c.Context.Err() == nil {
		if err := WriteTitleNFOFromDB(c.Context, c.DB, mediaID, showPath, art, c.nfoMode()); err != nil {
			c.AddWarning("TV show NFO was not written to %s: %v", showPath, err)
		}
	}
	return nil
}

// Writes the columns, genres and keywords every title has, and kindColumns adds what only one kind stores
func (c *ApplyContext) applyTitleDetails(mediaID uuid.UUID, details *TitleDetails, ids ProviderIDs, kindColumns func(*mediaUpdate)) error {
	update := newMediaUpdate(mediaID)
	update.set("title", details.Title)
	if details.Overview != "" {
		update.set("overview", details.Overview)
	}
	if details.ReleaseDate != nil {
		update.set("release_date", details.ReleaseDate)
	}
	if details.Rating != nil {
		update.set("rating_average", *details.Rating)
	}
	if details.RatingVotes != nil {
		update.set("rating_count", *details.RatingVotes)
	} else if c.NewIdentity {
		update.setLiteral("rating_count = 0")
	}
	if kindColumns != nil {
		kindColumns(update)
	}
	facts := details.TitleFacts
	if c.NewIdentity && facts.Trailer == "" {
		facts.Trailer = details.SidecarTrailer
	}
	update.setTitleFacts(facts, c.NewIdentity)
	// The trailer of a sidecar is one link in one language, so it only fills a title no provider gave a trailer
	if !c.NewIdentity && details.Trailer == "" && details.SidecarTrailer != "" {
		update.setExpr("trailer_url = COALESCE(NULLIF(trailer_url, ''), $%d)", details.SidecarTrailer)
	}
	if details.DateAdded != nil {
		update.set("created_at", *details.DateAdded)
	}
	update.setProviderIDs(ids)
	if details.Locked {
		update.setLiteral("metadata_locked = TRUE")
	}
	update.setCertification(details.Certifications, c.Settings.CertificationCountry)
	if details.Certifications == nil && details.Certification != "" {
		update.setCertificationLabel(details.Certification)
	}
	if c.NewIdentity {
		update.clearMissing(c.releasedArtwork("poster", "backdrop"), "overview", "release_date", "duration_minutes", "rating_average",
			"tmdb_id", "tvdb_id", "imdb_id", "certification", "certification_age", "cast_synced_at", "cast_sync_error")
	}
	return c.storeMetadata(mediaID, update, details.Genres, details)
}

// Names from an NFO file only fill a title without a cast
func (c *ApplyContext) fillSidecarCast(tx *sql.Tx, mediaID uuid.UUID, cast []CastMember) error {
	if len(cast) == 0 {
		return nil
	}
	var stored int
	if err := tx.QueryRowContext(c.Context, `SELECT COUNT(*) FROM media_cast WHERE media_id = $1`, mediaID).Scan(&stored); err != nil || stored > 0 {
		return err
	}
	fold := database.SQLDialect().Fold
	for _, member := range cast {
		profile := ""
		if member.ProfileURL != nil {
			profile = *member.ProfileURL
		}
		var personID uuid.UUID
		var err error
		if member.TMDBID > 0 {
			err = tx.QueryRowContext(c.Context, `
				INSERT INTO people (tmdb_person_id, name, profile_path, updated_at) VALUES ($1, $2, $3, NOW())
				ON CONFLICT (tmdb_person_id) DO UPDATE SET name = people.name RETURNING id
			`, member.TMDBID, member.Name, profile).Scan(&personID)
		} else {
			err = tx.QueryRowContext(c.Context, `
				SELECT id FROM people WHERE `+fold("name")+` = $1 ORDER BY tmdb_person_id IS NULL, created_at LIMIT 1
			`, strings.ToLower(member.Name)).Scan(&personID)
			if errors.Is(err, sql.ErrNoRows) {
				err = tx.QueryRowContext(c.Context, `
					INSERT INTO people (name, profile_path, updated_at) VALUES ($1, $2, NOW()) RETURNING id
				`, member.Name, profile).Scan(&personID)
			}
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(c.Context, `
			INSERT INTO media_cast (media_id, person_id, character, cast_order) VALUES ($1, $2, $3, $4)
			ON CONFLICT (media_id, person_id) DO NOTHING
		`, mediaID, personID, member.Character, member.Order); err != nil {
			return err
		}
	}
	return nil
}

// mediaPath names the file the artwork is filed next to, the video for a movie and tvshow.nfo for a series
func (c *ApplyContext) applyTitleArtwork(mediaID uuid.UUID, mediaDir, mediaPath string, details *TitleDetails) ArtworkPaths {
	posterPath, err := c.DownloadAndSetPoster(mediaID, mediaDir, mediaPath, details.PosterURL)
	if err != nil {
		c.AddWarning("poster image was not written: %v", err)
	}
	backdropPath, err := c.DownloadAndSetBackdrop(mediaID, mediaDir, mediaPath, details.BackdropURL)
	if err != nil {
		c.AddWarning("backdrop image was not written: %v", err)
	}
	return ArtworkPaths{PosterPath: posterPath, BackdropPath: backdropPath}
}

// mediaPath is any track of the album, and its directory receives the artwork
func (c *ApplyContext) ApplyAlbumDetails(mediaID uuid.UUID, mediaPath string, details *AlbumDetails, provider string, force bool) error {
	if details == nil {
		return fmt.Errorf("album details required")
	}
	if details.Title == "" {
		return fmt.Errorf("album title required")
	}
	mediaDir := filepath.Dir(mediaPath)

	var mediaType, oldTitle string
	var libraryID uuid.NullUUID
	_ = c.DB.QueryRowContext(c.Context, `SELECT media_type, title, library_id FROM media WHERE id = $1`, mediaID).Scan(&mediaType, &oldTitle, &libraryID)
	isAudiobook := mediaType == "audiobook"
	catalogTitleWins := isAudiobook && (provider == "audible" || provider == "storytel")

	update := newMediaUpdate(mediaID)

	if force || catalogTitleWins {
		update.set("title", details.Title)
	} else {
		update.setExpr("title = CASE WHEN COALESCE(title, '') = '' THEN $%d ELSE title END", details.Title)
	}
	if artist := NormalizeAlbumArtist(details.Artist); artist != "" && !(isAudiobook && IsPlaceholderAuthor(artist)) {
		if force {
			update.set("album_artist", artist)
		} else {
			update.setExpr("album_artist = COALESCE(NULLIF(album_artist, ''), $%d)", artist)
		}
	}
	if overview := strings.TrimSpace(details.Overview); overview != "" {
		update.set("overview", overview)
	}
	if details.ReleaseDate != nil {
		if force {
			update.set("release_date", details.ReleaseDate)
		} else {
			update.setExpr("release_date = COALESCE(release_date, $%d)", details.ReleaseDate)
		}
	}
	column := AlbumIDColumnFor(provider)
	if c.NewIdentity && (column == "" || strings.TrimSpace(details.ID) == "") {
		return errors.New("album provider identity required")
	}
	if column != "" && details.ID != "" {
		update.set(column, details.ID)
		// New identities replace the old one whole, or the next refresh would resolve by a stale id first
		if c.NewIdentity {
			for _, other := range AlbumIDColumns {
				if other.Column != column {
					update.set(other.Column, nil)
				}
			}
		}
	}
	if series := strings.TrimSpace(details.Series); series != "" {
		if libraryID.Valid {
			series = ResolveBookSeriesSpelling(c.DB, libraryID.UUID, series)
		}
		if force {
			update.set("book_series", series)
		} else {
			update.setExpr("book_series = COALESCE(NULLIF(book_series, ''), $%d)", series)
		}
	}
	if narrator := strings.TrimSpace(details.Narrator); narrator != "" {
		update.set("narrator", narrator)
	}
	if isAudiobook {
		number := AlbumSequenceNumber(details.SeriesSequence)
		if number <= 0 && !c.NewIdentity {
			number = float64(AudiobookEpisodeNumber(oldTitle))
		}
		if number > 0 {
			if c.NewIdentity || force && details.SeriesSequence != "" {
				update.set("book_number", number)
			} else {
				update.setExpr("book_number = COALESCE(book_number, $%d)", number)
			}
		}
	}

	if c.NewIdentity {
		update.clearMissing(c.releasedArtwork("poster"), "overview", "release_date", "book_series", "book_number", "narrator", "album_artist")
	}
	tagGenres, err := AlbumTagGenres(c.Context, c.DB, mediaID)
	if err != nil {
		return err
	}
	genres := tagGenres
	if isAudiobook {
		genres = LocalizeGenres(append(append([]string{}, details.Genres...), tagGenres...), c.Settings.ProviderLanguage, AudiobookGenres)
	} else if len(tagGenres) == 0 {
		genres = CleanMusicGenres(details.Genres)
	} else if !c.NewIdentity {
		// Existing tag genres take precedence over a music catalogue
		genres = nil
	}
	if err := c.storeMetadata(mediaID, update, genres, nil); err != nil {
		return err
	}

	posterPath := c.applyAlbumCover(mediaID, mediaDir, mediaPath, details.PosterURL)
	backdropPath := c.applyAlbumBackdrop(mediaID, mediaDir, mediaPath, details.BackdropURL, posterPath)

	if c.WriteNFO && c.Context.Err() == nil {
		if err := WriteAlbumNFOFromDB(c.Context, c.DB, mediaID, mediaPath, ArtworkPaths{PosterPath: posterPath, BackdropPath: backdropPath}, c.nfoMode()); err != nil {
			c.AddWarning("album NFO was not written: %v", err)
		}
	}
	return nil
}

// An explicit match brings its own cover. Otherwise local art outranks the provider, and a chosen cover stays
func (c *ApplyContext) applyAlbumCover(mediaID uuid.UUID, mediaDir, mediaPath string, posterURL *string) string {
	if c.ExplicitArtwork && posterURL != nil && *posterURL != "" {
		path, err := c.downloadArtwork(mediaID, mediaDir, mediaPath, posterURL, "poster", true)
		if err == nil && path != "" {
			return path
		}
		if err != nil {
			c.AddWarning("album cover image was not written: %v", err)
		}
	}
	if MediaArtworkChosen(c.Context, c.DB, mediaID, "poster") {
		return c.chosenArtworkFile(mediaID, mediaDir, mediaPath, "poster")
	}
	if path := c.keepLocalAlbumCover(mediaID, mediaDir, mediaPath); path != "" {
		return path
	}
	path, err := c.downloadArtwork(mediaID, mediaDir, mediaPath, posterURL, "poster", false)
	if err != nil {
		c.AddWarning("album cover image was not written: %v", err)
	}
	return path
}

// Local art first, then the provider backdrop, then one derived from the cover. A chosen backdrop stays
func (c *ApplyContext) applyAlbumBackdrop(mediaID uuid.UUID, mediaDir, mediaPath string, backdropURL *string, coverPath string) string {
	if MediaArtworkChosen(c.Context, c.DB, mediaID, "backdrop") {
		return c.chosenArtworkFile(mediaID, mediaDir, mediaPath, "backdrop")
	}
	if c.AssetURL != nil {
		for _, dir := range []string{mediaDir, AlbumDirForTrack(mediaPath)} {
			art := DiscoverArtwork(dir)
			if art.BackdropPath == "" {
				continue
			}
			if url := c.AssetURL(dir, art.BackdropPath); url != nil {
				_ = SetMediaArtwork(c.Context, c.DB, mediaID, "backdrop", *url, false)
			}
			return art.BackdropPath
		}
	}
	path, err := c.downloadArtwork(mediaID, mediaDir, mediaPath, backdropURL, "backdrop", false)
	if err != nil {
		c.AddWarning("artist backdrop image was not written: %v", err)
	}
	if path != "" {
		return path
	}
	// New covers from an explicit match leave the backdrop derived from the old one stale
	if c.EnsureAlbumBackdrop(mediaID, mediaDir, mediaPath, coverPath, c.ExplicitArtwork) {
		return GetImagePath(mediaPath, "backdrop", c.Settings.StoreMode, c.CacheDir)
	}
	return ""
}

// The file Matinee wrote for a chosen image, or "" when the admin picked a local file
func (c *ApplyContext) chosenArtworkFile(mediaID uuid.UUID, mediaDir, mediaPath, kind string) string {
	if c.AssetURL == nil {
		return ""
	}
	column, _ := artworkColumns(kind)
	var current sql.NullString
	if err := c.DB.QueryRowContext(c.Context, `SELECT `+column+` FROM media WHERE id = $1`, mediaID).Scan(&current); err != nil || !current.Valid {
		return ""
	}
	file := FindImagePath(mediaPath, kind, c.Settings.StoreMode, c.CacheDir)
	if file == "" {
		return ""
	}
	if url := c.AssetURL(mediaDir, file); url != nil && *url == current.String {
		return file
	}
	return ""
}

func (c *ApplyContext) keepLocalAlbumCover(mediaID uuid.UUID, mediaDir, mediaPath string) string {
	if c.AssetURL == nil {
		return ""
	}
	for _, dir := range []string{mediaDir, AlbumDirForTrack(mediaPath)} {
		art := DiscoverArtwork(dir)
		if art.PosterPath == "" {
			continue
		}
		if url := c.AssetURL(dir, art.PosterPath); url != nil {
			_ = SetMediaArtwork(c.Context, c.DB, mediaID, "poster", *url, false)
		}
		return art.PosterPath
	}
	return ""
}

// redo renders again over a backdrop Matinee made itself, as after a new cover, but never over a local file or a chosen image
func (c *ApplyContext) EnsureAlbumBackdrop(mediaID uuid.UUID, mediaDir, mediaPath, coverPath string, redo bool) bool {
	if c.Fetcher == nil || c.AssetURL == nil {
		return false
	}
	var backdrop sql.NullString
	var chosen bool
	if err := c.DB.QueryRowContext(c.Context, `SELECT backdrop_url, backdrop_chosen FROM media WHERE id = $1`, mediaID).Scan(&backdrop, &chosen); err != nil || chosen {
		return false
	}
	if backdrop.Valid && backdrop.String != "" && (!redo || !IsDownloadedImagePath(AssetPathFromURL(backdrop.String), "backdrop")) {
		return false
	}
	if coverPath == "" {
		if art := DiscoverArtwork(mediaDir); art.PosterPath != "" {
			coverPath = art.PosterPath
		} else if p := FindImagePath(mediaPath, "poster", c.Settings.StoreMode, c.CacheDir); p != "" {
			coverPath = p
		}
	}
	if coverPath == "" {
		return false
	}
	dest := GetImagePath(mediaPath, "backdrop", c.Settings.StoreMode, c.CacheDir)
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(c.Context, 30*time.Second)
	defer cancel()
	if err := transcode.RenderCoverBackdrop(ctx, "", coverPath, dest); err != nil {
		c.AddWarning("derived backdrop was not written: %v", err)
		return false
	}
	url := c.AssetURL(mediaDir, dest)
	if url == nil {
		return false
	}
	_ = SetMediaArtwork(c.Context, c.DB, mediaID, "backdrop", *url, false)
	return true
}

var genericSeasonTitle = regexp.MustCompile(`(?i)^(` + mediatype.SeasonWordPattern + `|specials?)\s*\d*$`)

// Season names from tvshow.nfo, for seasons that have none yet
func (c *ApplyContext) applySeasonNames(mediaID uuid.UUID, names map[int]string) {
	for number, name := range names {
		if genericSeasonTitle.MatchString(name) {
			continue
		}
		var seasonID uuid.UUID
		var stored string
		if err := c.DB.QueryRowContext(c.Context, `
			SELECT ts.id, COALESCE(ts.title, '')
			FROM tv_seasons ts
			JOIN tv_series tv ON ts.series_id = tv.id
			WHERE tv.media_id = $1 AND ts.season_number = $2
		`, mediaID, number).Scan(&seasonID, &stored); err != nil {
			continue
		}
		if stored == "" || genericSeasonTitle.MatchString(stored) {
			_, _ = c.DB.ExecContext(c.Context, `UPDATE tv_seasons SET title = $2, updated_at = NOW() WHERE id = $1`, seasonID, name)
		}
	}
}

func (c *ApplyContext) applySeasonDetails(mediaID uuid.UUID, showPath string, seasons []SeasonInfo) {
	for _, si := range seasons {
		var seasonID uuid.UUID
		var existingTitle, existingPoster sql.NullString
		var folderPath, rootPath string
		err := c.DB.QueryRowContext(c.Context, `
			SELECT ts.id, ts.title, ts.poster_url, COALESCE(ts.folder_path, ''), COALESCE(tv.root_path, '')
			FROM tv_seasons ts
			JOIN tv_series tv ON ts.series_id = tv.id
			WHERE tv.media_id = $1 AND ts.season_number = $2
		`, mediaID, si.SeasonNumber).Scan(&seasonID, &existingTitle, &existingPoster, &folderPath, &rootPath)
		if err != nil {
			continue
		}
		name := strings.TrimSpace(si.Name)
		if name != "" && !genericSeasonTitle.MatchString(name) &&
			(!existingTitle.Valid || existingTitle.String == "" || genericSeasonTitle.MatchString(existingTitle.String)) {
			_, _ = c.DB.ExecContext(c.Context, `UPDATE tv_seasons SET title = $2, updated_at = NOW() WHERE id = $1`, seasonID, name)
		}
		if overview := strings.TrimSpace(si.Overview); overview != "" {
			_, _ = c.DB.ExecContext(c.Context, `UPDATE tv_seasons SET overview = $2, updated_at = NOW() WHERE id = $1`, seasonID, overview)
		}
		// The date read from season.nfo stays, except under a new identity, whose seasons are other seasons
		if si.AirDate != nil {
			statement := `UPDATE tv_seasons SET air_date = $2, updated_at = NOW() WHERE id = $1 AND air_date IS NULL`
			if c.NewIdentity {
				statement = `UPDATE tv_seasons SET air_date = $2, updated_at = NOW() WHERE id = $1`
			}
			_, _ = c.DB.ExecContext(c.Context, statement, seasonID, *si.AirDate)
		}
		seasonKey := filepath.Join(showPath, fmt.Sprintf("season-%02d", si.SeasonNumber))
		var posterPath string
		if c.Fetcher != nil {
			posterPath = GetImagePath(seasonKey, "poster", c.Settings.StoreMode, c.CacheDir)
		}
		// An explicit match also replaces the season posters Matinee downloaded for the old one, but never local season art
		replaceable := !existingPoster.Valid || existingPoster.String == "" ||
			(c.ExplicitArtwork && IsDownloadedImagePath(AssetPathFromURL(existingPoster.String), "poster"))
		wantPoster := c.Fetcher != nil && c.AssetURL != nil && si.PosterURL != nil && *si.PosterURL != "" && replaceable
		if wantPoster {
			written, err := DownloadImage(c.Context, *si.PosterURL, posterPath, MaxImageBytes)
			if err != nil {
				c.AddWarning("season %d poster was not written: %v", si.SeasonNumber, err)
			} else {
				posterPath = written
				if localURL := c.AssetURL(showPath, posterPath); localURL != nil {
					_, _ = c.DB.ExecContext(c.Context, `UPDATE tv_seasons SET poster_url = $2, updated_at = NOW() WHERE id = $1`, seasonID, *localURL)
				}
			}
		}
		if c.WriteNFO && c.Context.Err() == nil {
			c.writeSeasonSidecar(mediaID, showPath, si.SeasonNumber, folderPath, rootPath, posterPath)
		}
	}
}

// Writes season.nfo for every season of a series that has a folder of its own, keeping the poster each file names
func (c *ApplyContext) WriteSeasonSidecars(mediaID uuid.UUID, showPath string) error {
	rows, err := c.DB.QueryContext(c.Context, `
		SELECT ts.season_number, COALESCE(ts.folder_path, ''), COALESCE(tv.root_path, '')
		FROM tv_seasons ts
		JOIN tv_series tv ON ts.series_id = tv.id
		WHERE tv.media_id = $1
		ORDER BY ts.season_number`, mediaID)
	if err != nil {
		return err
	}
	type season struct {
		number           int
		folder, rootPath string
	}
	var seasons []season
	for rows.Next() {
		var s season
		if err := rows.Scan(&s.number, &s.folder, &s.rootPath); err != nil {
			_ = rows.Close()
			return err
		}
		seasons = append(seasons, s)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, s := range seasons {
		c.writeSeasonSidecar(mediaID, showPath, s.number, s.folder, s.rootPath, "")
	}
	return nil
}

// Flat shows are skipped so season.nfo never lands next to tvshow.nfo
func (c *ApplyContext) writeSeasonSidecar(mediaID uuid.UUID, showPath string, seasonNumber int, folderPath, rootPath, posterPath string) {
	if folderPath == "" || rootPath == "" {
		return
	}
	rel, err := filepath.Rel(rootPath, folderPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return
	}
	if posterPath != "" {
		if _, err := os.Stat(posterPath); err != nil {
			posterPath = ""
		}
	}
	seasonDir := filepath.Join(showPath, rel)
	if err := WriteSeasonNFOFromDB(c.DB, mediaID, seasonNumber, seasonDir, posterPath); err != nil {
		c.AddWarning("season %d NFO was not written: %v", seasonNumber, err)
	}
}

type EpisodeWriteMode int

const (
	// Scans fill what is missing, since a stored value may be the viewer's own edit or come from their sidecar
	FillEpisodeGaps EpisodeWriteMode = iota
	// Refreshes and re-identifies take the provider's version
	ReplaceEpisodeDetails
)

const fillEpisodeSQL = `
	UPDATE tv_episodes
	SET title = CASE WHEN COALESCE(title, '') = '' THEN $2 ELSE title END,
	    overview = CASE WHEN COALESCE(overview, '') = '' THEN $3 ELSE overview END,
	    air_date = COALESCE(air_date, $4),
	    duration_minutes = COALESCE(duration_minutes, $5),
	    updated_at = NOW()
	WHERE id = $1
	  AND ((COALESCE(title, '') = '' AND COALESCE($2, '') <> '')
	    OR (COALESCE(overview, '') = '' AND COALESCE($3, '') <> '')
	    OR (air_date IS NULL AND COALESCE(air_date, $4) IS NOT NULL)
	    OR (duration_minutes IS NULL AND COALESCE(duration_minutes, $5) IS NOT NULL))
`

const replaceEpisodeSQL = `
	UPDATE tv_episodes
	SET title = CASE WHEN $2 <> '' THEN $2 ELSE title END,
	    overview = COALESCE(NULLIF($3, ''), overview),
	    air_date = COALESCE($4, air_date),
	    duration_minutes = COALESCE($5, duration_minutes),
	    updated_at = NOW()
	WHERE id = $1
`

// Every episode write goes through here, so scan and refresh agree on its name, runtime and thumbnail
func (c *ApplyContext) ApplyEpisodeDetails(episodeID uuid.UUID, episodePath string, details *EpisodeDetails, mode EpisodeWriteMode) error {
	if details == nil {
		return fmt.Errorf("episode details required")
	}

	var airDate sql.NullTime
	if details.AirDate != nil {
		airDate = sql.NullTime{Time: *details.AirDate, Valid: true}
	}
	var runtime sql.NullInt32
	// Zero minutes means an unknown runtime, and storing it would read as an episode of no length
	if details.Runtime != nil && *details.Runtime > 0 {
		runtime = sql.NullInt32{Int32: int32(*details.Runtime), Valid: true}
	}

	statement := replaceEpisodeSQL
	if mode == FillEpisodeGaps {
		statement = fillEpisodeSQL
	}
	if _, err := c.DB.ExecContext(c.Context, statement, episodeID, details.Name, details.Overview, airDate, runtime); err != nil {
		return err
	}

	stillName := c.applyEpisodeStill(episodeID, episodePath, details, mode)

	if c.WriteNFO && c.Context.Err() == nil {
		if err := WriteEpisodeNFOFromDB(c.Context, c.DB, episodeID, episodePath, stillName, details.Rating, FillNFO); err != nil {
			c.AddWarning("episode NFO was not written beside %s: %v", episodePath, err)
		}
	}
	return nil
}

// Empty when there is no still. Filling gaps leaves an existing still alone, so a viewer's own thumbnail survives a scan
func (c *ApplyContext) applyEpisodeStill(episodeID uuid.UUID, episodePath string, details *EpisodeDetails, mode EpisodeWriteMode) string {
	var stored sql.NullString
	_ = c.DB.QueryRowContext(c.Context, `SELECT still_url FROM tv_episodes WHERE id = $1`, episodeID).Scan(&stored)
	hasStill := stored.Valid && stored.String != ""
	if hasStill && mode == FillEpisodeGaps {
		return existingStillName(episodePath)
	}
	if details.StillURL == nil || c.Fetcher == nil {
		return ""
	}
	// Provider URLs stop working once the item is re-identified, so the still is stored locally
	imagePath, err := DownloadImage(c.Context, *details.StillURL, GetImagePath(episodePath, "still", c.Settings.StoreMode, c.CacheDir), MaxImageBytes)
	if err != nil {
		c.AddWarning("episode still was not written: %v", err)
		return ""
	}
	if c.AssetURL != nil {
		if url := c.AssetURL(filepath.Dir(episodePath), imagePath); url != nil {
			if _, err := c.DB.ExecContext(c.Context, "UPDATE tv_episodes SET still_url = $1, updated_at = NOW() WHERE id = $2", *url, episodeID); err != nil {
				c.AddWarning("episode still was not recorded: %v", err)
			}
		}
	}
	return imagePath
}

func existingStillName(episodePath string) string {
	stem := strings.TrimSuffix(filepath.Base(episodePath), filepath.Ext(episodePath))
	dir := filepath.Dir(episodePath)
	for _, ext := range imageExtensionOrder {
		if name := stem + ".still" + ext; fileExists(filepath.Join(dir, name)) {
			return name
		}
	}
	return ""
}
