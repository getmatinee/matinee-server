// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Media reads, the filtered and sorted listings and the flat music-track listing

package api

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/database"
	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const maxListLimit = 500

type pageWindow struct {
	page  int
	limit int
}

func (w pageWindow) offset() int {
	return (w.page - 1) * w.limit
}

func pageQuery(c *gin.Context, defaultLimit int) pageWindow {
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", strconv.Itoa(defaultLimit)))
	if limit <= 0 {
		limit = defaultLimit
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	if page < 1 {
		page = 1
	}
	return pageWindow{page: page, limit: limit}
}

// Lets a client reading a bare array tell a full page from the last one
func setTotalCount(c *gin.Context, total int) {
	c.Header("X-Total-Count", strconv.Itoa(total))
}

type MediaListResponse struct {
	Media []models.Media `json:"media"`
	Total int            `json:"total"`
	Page  int            `json:"page"`
	Limit int            `json:"limit"`
}

// Libraries whose covers a plugin delivers square say so once for all their titles
const squarePosterSQL = `COALESCE((SELECT l.square_posters FROM libraries l WHERE l.id = m.library_id), FALSE)`

// The column list scanMediaRow expects, with m aliasing media
const mediaSelectColumns = `m.id, m.library_id, m.title, m.overview, m.release_date, m.poster_url, m.backdrop_url,
	       m.media_type, m.album_artist, m.book_series, m.book_number, m.narrator,
	       m.imdb_id, m.tmdb_id, m.tvdb_id, m.rating_average, m.rating_count,
	       m.duration_minutes, m.certification, m.certification_age, m.metadata_locked, m.created_at, m.updated_at, ` + squarePosterSQL + `, ` + newestFirstSQL

func scanMediaRow(scanner interface {
	Scan(dest ...any) error
}) (models.Media, error) {
	var m models.Media
	var releaseDate sql.NullTime
	var certification, albumArtist, bookSeries, narrator sql.NullString
	var bookNumber sql.NullFloat64
	var certificationAge sql.NullInt32
	err := scanner.Scan(
		&m.ID, &m.LibraryID, &m.Title, &m.Overview, &releaseDate, &m.PosterURL, &m.BackdropURL,
		&m.MediaType, &albumArtist, &bookSeries, &bookNumber, &narrator,
		&m.IMDBID, &m.TMDBID, &m.TVDBID, &m.RatingAverage, &m.RatingCount,
		&m.DurationMinutes, &certification, &certificationAge, &m.MetadataLocked, &m.CreatedAt, &m.UpdatedAt, &m.SquarePoster, &m.NewestFirst,
	)
	if err != nil {
		return m, err
	}
	if releaseDate.Valid {
		m.ReleaseDate = &releaseDate.Time
	}
	if albumArtist.Valid && albumArtist.String != "" {
		m.AlbumArtist = &albumArtist.String
	}
	if bookSeries.Valid && bookSeries.String != "" {
		m.BookSeries = &bookSeries.String
	}
	if bookNumber.Valid {
		m.BookNumber = &bookNumber.Float64
	}
	if narrator.Valid && narrator.String != "" {
		m.Narrator = &narrator.String
	}
	if certification.Valid {
		m.Certification = &certification.String
	}
	if certificationAge.Valid {
		age := int(certificationAge.Int32)
		m.CertificationAge = &age
	}
	return m, nil
}

// Audio entries without a file stay out of every listing and search
const mediaListScope = `
		FROM media m
		WHERE 1=1
		  AND (
		      m.media_type NOT IN ` + mediatype.AudioSQL + `
		      OR EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = m.id)
		  )
	`

// Shared with the letter index so both walk the same set in the same order
type mediaListing struct {
	scope         string
	args          []any
	sortBy        string
	order         string
	mediaType     string
	series        bool
	libraryScoped bool
}

// Postgres puts NULLs first on DESC, floating undated rows to the top, and the id tiebreak keeps pages from overlapping
func (l mediaListing) orderBy() string {
	expr := sortExpr(l.sortBy)
	if l.sortBy == "created_at" && l.mediaType != "" && l.mediaType != "documentary" && !mediatype.IsSeries(l.mediaType) {
		// Only the bare column is read from its index, and these types have no episodes to look at
		expr = "m.created_at"
	}
	expr += " " + strings.ToUpper(l.order)
	if l.sortBy == "release_date" || l.sortBy == "rating_average" {
		expr += " NULLS LAST"
	}
	return expr + ", m.id"
}

// Malformed ids answer 400, since dropping one silently would widen the listing to every library
func libraryIDQuery(c *gin.Context) (*uuid.UUID, bool) {
	raw := strings.TrimSpace(c.Query("library_id"))
	if raw == "" {
		return nil, true
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid library_id"})
		return nil, false
	}
	return &id, true
}

// Writes the error response itself when the request cannot be served
func (s *Server) mediaListing(c *gin.Context) (mediaListing, bool) {
	mediaType := c.Query("type")
	if forcedType, exists := c.Get("forced_media_type"); exists {
		if val, ok := forcedType.(string); ok {
			mediaType = val
		}
	}
	genre := c.Query("genre")

	l := mediaListing{
		sortBy:    c.DefaultQuery("sort", "created_at"),
		order:     c.DefaultQuery("order", "desc"),
		mediaType: mediaType,
		series:    c.Query("listing") == "series",
		scope:     mediaListScope,
		args:      []any{},
	}
	next := func() int { return len(l.args) + 1 }

	if mediaType == "documentary" {
		// Documentary libraries mix movie-shaped docs and doc series, and the listing shows both
		docTypes := []string{"documentary", "documentary_series"}
		l.scope += " AND m.media_type IN " + database.In(next(), len(docTypes))
		l.args = database.Expand(l.args, docTypes)
	} else if mediaType != "" {
		l.scope += fmt.Sprintf(" AND m.media_type = $%d", next())
		l.args = append(l.args, mediaType)
	}

	libraryID, ok := libraryIDQuery(c)
	if !ok {
		return l, false
	}
	if libraryID != nil {
		l.scope += fmt.Sprintf(" AND m.library_id = $%d", next())
		l.args = append(l.args, *libraryID)
		l.libraryScoped = true
	}

	if genre != "" {
		l.scope += " AND " + genreFilterSQL(next())
		l.args = append(l.args, strings.ToLower(genre))
	}

	if artist := strings.TrimSpace(c.Query("album_artist")); artist != "" {
		l.scope += fmt.Sprintf(" AND "+artistGroupExpr()+" = $%d", next())
		l.args = append(l.args, strings.ToLower(artist))
	}

	if series := strings.TrimSpace(c.Query("book_series")); series != "" {
		l.scope += fmt.Sprintf(" AND "+database.SQLDialect().Fold("m.book_series")+" = $%d", next())
		l.args = append(l.args, strings.ToLower(series))
	}

	l.scope, l.args = s.appendContentFilters(c, l.scope, l.args, defaultMediaCols)

	allowedSorts := map[string]bool{
		"title": true, "release_date": true, "rating_average": true,
		"created_at": true, "duration_minutes": true, "book_number": true,
	}
	if !allowedSorts[l.sortBy] {
		l.sortBy = "created_at"
	}
	if l.order != "asc" && l.order != "desc" {
		l.order = "desc"
	}
	return l, true
}

func (s *Server) listMedia(c *gin.Context) {
	window := pageQuery(c, 20)
	page, limit := window.page, window.limit

	listing, ok := s.mediaListing(c)
	if !ok {
		return
	}
	listQuery := `SELECT ` + mediaSelectColumns + listing.scope +
		fmt.Sprintf(" ORDER BY %s LIMIT $%d OFFSET $%d", listing.orderBy(), len(listing.args)+1, len(listing.args)+2)
	args := append(listing.args, limit, window.offset())

	rows, err := s.db.Query(listQuery, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query media"})
		return
	}
	defer rows.Close()

	var mediaList []models.Media
	for rows.Next() {
		m, err := scanMediaRow(rows)
		if err != nil {
			continue
		}
		mediaList = append(mediaList, m)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query media"})
		return
	}

	var total int
	if err := s.db.QueryRow("SELECT COUNT(*) "+listing.scope, listing.args...).Scan(&total); err != nil {
		total = len(mediaList)
	}

	c.JSON(http.StatusOK, MediaListResponse{
		Media: mediaList,
		Total: total,
		Page:  page,
		Limit: limit,
	})
}

type letterIndexEntry struct {
	Letter string `json:"letter"`
	Index  int    `json:"index"`
}

// Everything outside A to Z lands in "#"
func letterBucket(first string) string {
	letters := make([]string, 0, 26)
	for ch := 'A'; ch <= 'Z'; ch++ {
		letters = append(letters, "'"+string(ch)+"'")
	}
	return "CASE WHEN " + first + " IN (" + strings.Join(letters, ",") + ") THEN " + first + " ELSE '#' END"
}

// First character of the title sort key in sortKey, the letter the web's getSortLetter derives
func sortLetterExpr(sortKey, title string) string {
	// Titles that are nothing but an article strip to nothing, and the client then reads the raw title
	source := "CASE WHEN " + sortKey + " = '' THEN " + database.SQLDialect().Fold(title) + " ELSE " + sortKey + " END"
	return letterBucket("upper(substr(" + source + ", 1, 1))")
}

// The letter the web's getRawSortLetter derives for listings ordered without article stripping
func rawLetterExpr(title string) string {
	return letterBucket("upper(substr(trim(" + title + "), 1, 1))")
}

// Each letter with the zero-based position of its first title, and only a title sort has letters
func (s *Server) listMediaLetters(c *gin.Context) {
	listing, ok := s.mediaListing(c)
	if !ok {
		return
	}
	if listing.sortBy != "title" {
		c.JSON(http.StatusOK, gin.H{"letters": []letterIndexEntry{}})
		return
	}
	if c.Query("listing") == "book_series" {
		s.listBookSeriesLetters(c, listing.order)
		return
	}

	scope := listing.scope
	if listing.series || listing.mediaType == "tv_series" {
		// The series listing in tv.go joins tv_series, so a show without that row is not in the page set this indexes
		scope += " AND EXISTS (SELECT 1 FROM tv_series ts WHERE ts.media_id = m.id)"
	}
	if listing.series && !listing.libraryScoped {
		// Scoped to one library that handler lists whatever the library holds, so a reclassified documentary series counts
		scope += " AND m.media_type = 'tv_series'"
	}
	// The sort key strips the article with a regular expression, so it is computed once per title and not again for the letter
	query := fmt.Sprintf(`
		WITH keyed AS MATERIALIZED (
			SELECT %s AS sort_key, m.title AS title, m.id AS id
			%s
		)
		SELECT letter, MIN(position) - 1
		FROM (
			SELECT %s AS letter, ROW_NUMBER() OVER (ORDER BY sort_key %s, id) AS position
			FROM keyed
		) ranked
		GROUP BY letter
		ORDER BY MIN(position)
	`, sortExpr("title"), scope, sortLetterExpr("sort_key", "title"), strings.ToUpper(listing.order))
	s.answerLetterIndex(c, query, listing.args)
}

// Ranks the same collapsed entries listAudiobooksGrouped pages through, ordered on the raw title
func (s *Server) listBookSeriesLetters(c *gin.Context, order string) {
	inner, args, ok := s.groupedAudiobookEntries(c)
	if !ok {
		return
	}
	query := fmt.Sprintf(`
		SELECT letter, MIN(position) - 1
		FROM (
			SELECT %s AS letter, ROW_NUMBER() OVER (ORDER BY %s) AS position
			FROM (%s) entries
		) ranked
		GROUP BY letter
		ORDER BY MIN(position)
	`, rawLetterExpr("title"), groupedAudiobookOrder("title", order), inner)
	s.answerLetterIndex(c, query, args)
}

// Rows are letter and zero-based position pairs
func (s *Server) answerLetterIndex(c *gin.Context, query string, args []any) {
	letters := []letterIndexEntry{}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query media"})
		return
	}
	defer rows.Close()
	for rows.Next() {
		var entry letterIndexEntry
		if err := rows.Scan(&entry.Letter, &entry.Index); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query media"})
			return
		}
		letters = append(letters, entry)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query media"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"letters": letters})
}

func (s *Server) getMedia(c *gin.Context) {
	id := c.Param("id")
	mediaID, err := uuid.Parse(id)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid media ID"})
		return
	}
	if !s.mediaVisibleToRequest(c, mediaID) {
		return
	}

	m, err := scanMediaRow(s.db.QueryRow(`
		SELECT `+mediaSelectColumns+`
		FROM media m WHERE id = $1
	`, mediaID))

	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Media not found"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	m.Genres = s.mediaGenres(mediaID)

	rows, err := s.db.Query(`
		SELECT id, media_id, file_path, title, artist, track_number, disc_number, file_size, mime_type, duration_seconds,
		       replaygain_track_gain, replaygain_album_gain, missing_since, created_at
		FROM media_files mf WHERE media_id = $1
		ORDER BY `+mediatype.PartOrderBy("mf")+`
	`, mediaID)
	if err != nil {
		c.JSON(http.StatusOK, m)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var f models.MediaFile
		var title, artist sql.NullString
		var trackNum, discNum sql.NullInt32
		var trackGain, albumGain sql.NullFloat64
		var missingSince sql.NullTime
		if err := rows.Scan(&f.ID, &f.MediaID, &f.FilePath, &title, &artist, &trackNum, &discNum, &f.FileSize, &f.MimeType, &f.DurationSeconds, &trackGain, &albumGain, &missingSince, &f.CreatedAt); err != nil {
			s.logDebug("media files: a row failed to scan: %v", err)
		}
		if missingSince.Valid {
			f.MissingSince = &missingSince.Time
		}
		if title.Valid {
			f.Title = &title.String
		}
		if artist.Valid && artist.String != "" {
			f.Artist = &artist.String
		}
		if trackNum.Valid {
			v := int(trackNum.Int32)
			f.TrackNumber = &v
		}
		if discNum.Valid {
			v := int(discNum.Int32)
			f.DiscNumber = &v
		}
		if trackGain.Valid {
			v := trackGain.Float64
			f.ReplayGainTrack = &v
		}
		if albumGain.Valid {
			v := albumGain.Float64
			f.ReplayGainAlbum = &v
		}
		f.FilePath = shownPath(c, f.FilePath)
		m.Files = append(m.Files, f)
	}
	_ = rows.Err()

	c.JSON(http.StatusOK, m)
}

func (s *Server) mediaGenres(mediaID uuid.UUID) []models.Genre {
	rows, err := s.db.Query(`
		SELECT g.id, g.name FROM genres g
		JOIN media_genres mg ON g.id = mg.genre_id
		WHERE mg.media_id = $1 ORDER BY g.name
	`, mediaID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var genres []models.Genre
	for rows.Next() {
		var g models.Genre
		if err := rows.Scan(&g.ID, &g.Name); err != nil {
			s.logDebug("media genres: a row failed to scan: %v", err)
			continue
		}
		genres = append(genres, g)
	}
	_ = rows.Err()
	return genres
}

func (s *Server) queryFileIDs(query string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(s.bgCtx(), query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id.String())
	}
	return ids, rows.Err()
}

func (s *Server) removeFileArtifacts(fileIDs []string) {
	s.removeTrickplaySets(fileIDs)
	transcode.RemoveDownloadArtifacts(s.downloadBaseDir(), fileIDs)
}

// The title pages of a library read this index in order, so its key is the expression the listing sorts by
func EnsureListingIndexes(db *sql.DB) error {
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS media_library_title_sort_idx ON media (library_id, (` + strings.ReplaceAll(sortExpr("title"), "m.title", "title") + `), id)`)
	return err
}

// Only a new episode brings a series back to the front, since a replaced file leaves the episode row and its date alone
const addedAtSQL = `CASE WHEN m.media_type IN ` + mediatype.SeriesSQL + ` THEN GREATEST(m.created_at, COALESCE((
		SELECT MAX((SELECT MAX(ate.created_at) FROM tv_episodes ate WHERE ate.season_id = ats.id))
		FROM tv_series atv
		JOIN tv_seasons ats ON ats.series_id = atv.id
		WHERE atv.media_id = m.id
	), m.created_at)) ELSE m.created_at END`

// Title sorting strips leading articles in EN, DE, FR, IT and ES and lowercases
func sortExpr(sortBy string) string {
	if sortBy == "title" {
		return database.SQLDialect().Fold(`regexp_replace(m.title, '^((the|a|an|der|die|das|ein|eine|le|la|les|un|une|des|il|lo|gli|el|los|las|uno|una|unos|unas)\s+|(l|un)[''’]\s*)', '', 'i')`)
	}
	if sortBy == "created_at" {
		return addedAtSQL
	}
	if sortBy == "book_number" {
		// Unnumbered books sort behind the numbered series run
		return "COALESCE(m.book_number, 999999)"
	}
	return "m." + sortBy
}

func (s *Server) listMusic(c *gin.Context) {
	c.Set("forced_media_type", "music")
	s.listMedia(c)
}

func (s *Server) listAudiobooks(c *gin.Context) {
	if c.Query("group") == "1" {
		s.listAudiobooksGrouped(c)
		return
	}
	c.Set("forced_media_type", "audiobook")
	s.listMedia(c)
}

// Series with more books than this collapse into one grid entry
const bookSeriesGroupThreshold = 3

func (s *Server) listAudiobooksGrouped(c *gin.Context) {
	window := pageQuery(c, 20)
	sortBy := c.DefaultQuery("sort", "created_at")
	order := c.DefaultQuery("order", "desc")
	if order != "asc" && order != "desc" {
		order = "desc"
	}

	inner, args, ok := s.groupedAudiobookEntries(c)
	if !ok {
		return
	}
	query := fmt.Sprintf(`
		SELECT kind, id, title, poster_url, created_at, book_count
		FROM (%s) entries
		ORDER BY %s
		LIMIT $%d OFFSET $%d
	`, inner, groupedAudiobookOrder(sortBy, order), len(args)+1, len(args)+2)
	countArgs := append([]any{}, args...)
	args = append(args, window.limit, window.offset())

	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query audiobooks"})
		return
	}
	defer rows.Close()

	type groupedEntry struct {
		ID        string    `json:"id"`
		Title     string    `json:"title"`
		MediaType string    `json:"media_type"`
		PosterURL *string   `json:"poster_url,omitempty"`
		CreatedAt time.Time `json:"created_at"`
		BookCount int       `json:"book_count"`
		LibraryID string    `json:"library_id,omitempty"`
	}
	requestLibraryID := c.Query("library_id")
	entries := []groupedEntry{}
	for rows.Next() {
		var e groupedEntry
		var poster sql.NullString
		if err := rows.Scan(&e.MediaType, &e.ID, &e.Title, &poster, &e.CreatedAt, &e.BookCount); err != nil {
			s.logDebug("grouped media: skipped a row that failed to scan: %v", err)
			continue
		}
		if poster.Valid && poster.String != "" {
			e.PosterURL = &poster.String
		}
		if e.MediaType == "book_series" {
			e.LibraryID = requestLibraryID
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not query audiobooks"})
		return
	}

	var total int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM ("+inner+") entries", countArgs...).Scan(&total); err != nil {
		total = len(entries)
	}

	c.JSON(http.StatusOK, gin.H{
		"media": entries,
		"total": total,
		"page":  window.page,
		"limit": window.limit,
	})
}

// Shared by the page query and the letter index. Series match a genre most of their books carry
func (s *Server) groupedAudiobookEntries(c *gin.Context) (string, []any, bool) {
	scope := `
		FROM media m
		WHERE m.media_type = 'audiobook'
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_id = m.id)
	`
	args := []any{}
	libraryArgPos := 0
	libraryID, ok := libraryIDQuery(c)
	if !ok {
		return "", nil, false
	}
	if libraryID != nil {
		scope += fmt.Sprintf(" AND m.library_id = $%d", len(args)+1)
		args = append(args, *libraryID)
		libraryArgPos = len(args)
	}
	scope, args = s.appendContentFilters(c, scope, args, defaultMediaCols)

	// Collapsed series count and open whole, so filters only decide whether they show
	bookFilter, seriesFilter := "", ""
	if genre := strings.TrimSpace(c.Query("genre")); genre != "" {
		member := genreFilterSQL(len(args) + 1)
		bookFilter += " AND " + member
		seriesFilter += " AND SUM(CASE WHEN " + member + " THEN 1 ELSE 0 END) * 2 >= COUNT(*)"
		args = append(args, strings.ToLower(genre))
	}

	// Two libraries may carry same-named series, so the series lookup is scoped to the requested library
	metaScope := ""
	if libraryArgPos > 0 {
		metaScope = fmt.Sprintf(" AND bsm.library_id = $%d", libraryArgPos)
	}
	const seriesSize = `(SELECT COUNT(*) FROM media b
		WHERE b.library_id = m.library_id AND b.media_type = 'audiobook' AND b.book_series = m.book_series)`
	inner := fmt.Sprintf(`
		SELECT 'audiobook' AS kind, CAST(m.id AS TEXT) AS id, m.title AS title, m.poster_url AS poster_url,
		       m.created_at AS created_at, 1 AS book_count
		%[1]s%[2]s
		  AND (m.book_series IS NULL OR %[3]s <= %[4]d)
		UNION ALL
		SELECT 'book_series', 'series:' || m.book_series, m.book_series,
		       COALESCE((SELECT bsm.poster_url FROM book_series_meta bsm
		                 WHERE bsm.name = m.book_series AND bsm.poster_url IS NOT NULL%[5]s
		                 ORDER BY bsm.updated_at DESC LIMIT 1), `+artistPosterExpr()+`),
		       MAX(m.created_at), COUNT(*)
		%[1]s
		  AND COALESCE(m.book_series, '') != ''
		GROUP BY m.book_series
		HAVING MAX(%[3]s) > %[4]d%[6]s
	`, scope, bookFilter, seriesSize, bookSeriesGroupThreshold, metaScope, seriesFilter)
	return inner, args, true
}

// The nested shape folds the small genres table first, so the link table is probed instead of scanned
func genreFilterSQL(argPos int) string {
	return fmt.Sprintf(`m.id IN (
			SELECT mg.media_id FROM media_genres mg
			WHERE mg.genre_id IN (SELECT g.id FROM genres g WHERE `+database.SQLDialect().Fold("g.name")+` = $%d)
		)`, argPos)
}

// Grouped entries sort on the raw title or on the newest book, nothing else
func groupedAudiobookOrder(sortBy, order string) string {
	if sortBy == "title" {
		return database.SQLDialect().Fold("title") + " " + strings.ToUpper(order)
	}
	if order == "asc" {
		return "created_at ASC"
	}
	return "created_at DESC"
}

func (s *Server) listMusicTracks(c *gin.Context) {
	libraryID, ok := libraryIDQuery(c)
	if !ok {
		return
	}
	window := pageQuery(c, maxListLimit)
	scope := `
		FROM media_files mf
		JOIN media m ON mf.media_id = m.id
		WHERE m.media_type = 'music'
	`
	args := []any{}
	if libraryID != nil {
		scope += fmt.Sprintf(` AND m.library_id = $%d`, len(args)+1)
		args = append(args, *libraryID)
	}
	scope, args = s.appendContentFilters(c, scope, args, defaultMediaCols)
	s.respondTrackPage(c, scope, ` ORDER BY m.title, `+mediatype.PartOrderBy("mf")+`, mf.id`, args, window)
}

// The scope starts at FROM, and the order must end in a unique column or pages would overlap
func (s *Server) respondTrackPage(c *gin.Context, scope, orderBy string, args []any, window pageWindow) {
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) `+scope, args...).Scan(&total); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	query := `SELECT ` + musicTrackColumns + scope + orderBy + fmt.Sprintf(` LIMIT $%d OFFSET $%d`, len(args)+1, len(args)+2)
	args = append(args, window.limit, window.offset())

	rows, err := s.db.Query(query, args...)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}
	defer rows.Close()

	tracks, err := s.scanMusicTrackRows(rows)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Database error"})
		return
	}

	setTotalCount(c, total)
	c.JSON(http.StatusOK, tracks)
}
