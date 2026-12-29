// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Decides who may open artwork from the metadata cache, whose hashed file names say nothing about the title they belong to

package api

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/google/uuid"
)

const assetURLPrefix = "/api/assets?path="

type artworkDecision struct {
	viewer assetViewer
	title  uuid.UUID
}

// Titles are keyed by the stored artwork URL in lower case, since Windows opens a path in any case. An entry without titles is open to everybody
type artworkAccess struct {
	loading sync.Mutex
	mu      sync.Mutex
	loaded  time.Time
	titles  map[string][]uuid.UUID
	decided time.Time
	allowed map[artworkDecision]bool
}

func artworkKey(path string) string {
	return strings.ToLower(assetURLPrefix + url.QueryEscape(path))
}

// Artwork no title holds, such as portraits and leftovers, is open to every signed-in viewer
func (s *Server) viewerMaySeeCachedArtwork(viewer assetViewer, path string) bool {
	images := filepath.Join(s.config.MetadataCachePath, "images")
	if viewer.admin && !viewer.kids || !mediapath.Within(images, path) {
		return true
	}
	key := artworkKey(path)
	for {
		titles, held, current := s.artworkAccess.lookup(key)
		if held && s.viewerMaySeeOneOf(viewer, titles) {
			return true
		}
		// An old index may still open a poster, but it must not refuse one or miss that a title holds it
		if current {
			return !held
		}
		if err := s.refreshArtworkTitles(images); err != nil {
			s.logDebug("cached artwork could not be matched to its titles: %v", err)
			return false
		}
	}
}

func (a *artworkAccess) lookup(key string) (titles []uuid.UUID, held, current bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	titles, held = a.titles[key]
	return titles, held, time.Since(a.loaded) < assetViewerTTL
}

func (s *Server) viewerMaySeeOneOf(viewer assetViewer, titles []uuid.UUID) bool {
	for _, title := range titles {
		if s.viewerMaySeeTitle(artworkDecision{viewer: viewer, title: title}) {
			return true
		}
	}
	return len(titles) == 0
}

// Remembers each answer for assetViewerTTL, so a wall of covers asks the database once per title
func (s *Server) viewerMaySeeTitle(decision artworkDecision) bool {
	a := &s.artworkAccess
	a.mu.Lock()
	if time.Since(a.decided) >= assetViewerTTL {
		a.allowed, a.decided = map[artworkDecision]bool{}, time.Now()
	}
	answers := a.allowed
	allowed, known := answers[decision]
	a.mu.Unlock()
	if known {
		return allowed
	}
	viewer := decision.viewer
	allowed = s.canAccess(viewer.userID, kindMedia, decision.title, viewer.kids, !viewer.admin, false)
	a.mu.Lock()
	answers[decision] = allowed
	a.mu.Unlock()
	return allowed
}

func (s *Server) refreshArtworkTitles(images string) error {
	a := &s.artworkAccess
	a.loading.Lock()
	defer a.loading.Unlock()
	if _, _, current := a.lookup(""); current {
		return nil
	}
	titles, err := s.loadArtworkTitles(images)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.titles, a.loaded = titles, time.Now()
	a.mu.Unlock()
	return nil
}

func (s *Server) loadArtworkTitles(images string) (map[string][]uuid.UUID, error) {
	prefix := assetURLPrefix + url.QueryEscape(images+string(filepath.Separator))
	cached := func(column string) string {
		return fmt.Sprintf("substr(%s, 1, %d) = $1", column, len(prefix))
	}
	rows, err := s.db.QueryContext(s.bgCtx(), `
		SELECT m.id, m.poster_url FROM media m WHERE `+cached("m.poster_url")+`
		UNION ALL
		SELECT m.id, m.backdrop_url FROM media m WHERE `+cached("m.backdrop_url")+`
		UNION ALL
		SELECT ts.media_id, se.poster_url FROM tv_seasons se JOIN tv_series ts ON ts.id = se.series_id WHERE `+cached("se.poster_url")+`
		UNION ALL
		SELECT ts.media_id, te.still_url
		FROM tv_episodes te JOIN tv_seasons se ON se.id = te.season_id JOIN tv_series ts ON ts.id = se.series_id
		WHERE `+cached("te.still_url"), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	titles := map[string][]uuid.UUID{}
	for rows.Next() {
		var title uuid.UUID
		var artwork string
		if err := rows.Scan(&title, &artwork); err != nil {
			return nil, err
		}
		key := strings.ToLower(artwork)
		titles[key] = append(titles[key], title)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return titles, s.openPlaylistCovers(titles, cached("cover_url"), prefix)
}

// Playlists show the poster their owner picked to everybody they are shared with, whatever library it comes from
func (s *Server) openPlaylistCovers(titles map[string][]uuid.UUID, cached, prefix string) error {
	rows, err := s.db.QueryContext(s.bgCtx(), `SELECT cover_url FROM playlists WHERE `+cached, prefix)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cover string
		if err := rows.Scan(&cover); err != nil {
			return err
		}
		titles[strings.ToLower(cover)] = nil
	}
	return rows.Err()
}
