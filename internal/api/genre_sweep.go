// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Maintenance pass that moves stored genres into their library language and narrows audiobook genres to the curated list

package api

import (
	"slices"

	"github.com/getmatinee/matinee-server/internal/mediatype"
	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

type storedTitleGenres struct {
	mediaType string
	language  string
	names     []string
}

func (s *Server) localizeStoredGenres() {
	ctx := s.bgCtx()
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.id, m.media_type, COALESCE(l.language, ''), g.name
		FROM media m
		JOIN libraries l ON l.id = m.library_id
		JOIN media_genres mg ON mg.media_id = m.id
		JOIN genres g ON g.id = mg.genre_id
		WHERE m.media_type IN `+mediatype.VisualSQL+` OR m.media_type = 'audiobook'
		ORDER BY m.id, g.name`)
	if err != nil {
		s.sweepLogf("warn", "Maintenance: genres were not translated, they could not be read: %v", err)
		return
	}
	titles := map[uuid.UUID]*storedTitleGenres{}
	var order []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		var mediaType, language, name string
		if err := rows.Scan(&id, &mediaType, &language, &name); err != nil {
			rows.Close()
			s.sweepLogf("warn", "Maintenance: genres were not translated, a row could not be read: %v", err)
			return
		}
		title, ok := titles[id]
		if !ok {
			title = &storedTitleGenres{mediaType: mediaType, language: language}
			titles[id] = title
			order = append(order, id)
		}
		title.names = append(title.names, name)
	}
	err = rows.Err()
	rows.Close()
	// Partial lists would relink titles with only some of their genres
	if err != nil {
		s.sweepLogf("warn", "Maintenance: genres were not translated, they could not be read: %v", err)
		return
	}

	apply := metadata.ApplyContext{Context: ctx, DB: s.db}
	changed := 0
	for _, id := range order {
		title := titles[id]
		localized := metadata.LocalizeGenres(title.names, title.language, metadata.GenreKindFor(title.mediaType))
		if sameGenreKeys(title.names, localized) {
			continue
		}
		if err := apply.ApplyGenres(id, localized, true); err != nil {
			s.sweepLogf("warn", "Maintenance: genres of %s were not translated: %v", id, err)
			continue
		}
		s.rewriteNFOIfEnabled(id, metadata.FillNFO)
		changed++
	}
	if changed > 0 {
		s.sweepLogf("info", "Maintenance: brought the genres of %d titles into their library language and genre list", changed)
	}
}

func sameGenreKeys(a, b []string) bool {
	keys := func(names []string) []string {
		out := make([]string, len(names))
		for i, name := range names {
			out[i] = metadata.GenreFoldKey(name)
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	return slices.Equal(keys(a), keys(b))
}
