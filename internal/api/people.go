// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Person details beyond the credits, fetched once by the first page open or the cast sync and stored under person_details

package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/getmatinee/matinee-server/internal/metadata"
	"github.com/google/uuid"
)

// Empty lookups are asked again after this long, since TMDB pages gain biographies over time
const personDetailsRetry = 30 * 24 * time.Hour

type personDetailsResponse struct {
	Biography    string  `json:"biography,omitempty"`
	Birthday     *string `json:"birthday,omitempty"`
	Deathday     *string `json:"deathday,omitempty"`
	PlaceOfBirth string  `json:"place_of_birth,omitempty"`
	KnownFor     string  `json:"known_for,omitempty"`
	IMDBID       string  `json:"imdb_id,omitempty"`
	Homepage     string  `json:"homepage,omitempty"`
}

// Due at once when the library language changed, and after the retry window when the last lookup found nothing
func detailsDue(lookupLanguage, wantedLanguage, biography string, fetchedAt, now time.Time, retry time.Duration) bool {
	if lookupLanguage != wantedLanguage {
		return true
	}
	return biography == "" && now.Sub(fetchedAt) >= retry
}

// The bool is false when nobody looked the person up yet or the lookup is due again
func (s *Server) loadPersonDetails(ctx context.Context, personID uuid.UUID) (personDetailsResponse, bool, error) {
	var d personDetailsResponse
	var birthday, deathday sql.NullTime
	var lookupLanguage string
	var fetchedAt time.Time
	err := s.db.QueryRowContext(ctx, `
		SELECT biography, birthday, deathday, place_of_birth, known_for, imdb_id, homepage, lookup_language, fetched_at
		FROM person_details WHERE person_id = $1`, personID).
		Scan(&d.Biography, &birthday, &deathday, &d.PlaceOfBirth, &d.KnownFor, &d.IMDBID, &d.Homepage, &lookupLanguage, &fetchedAt)
	if err == sql.ErrNoRows {
		return d, false, nil
	}
	if err != nil {
		return d, false, err
	}
	d.Birthday = isoDate(birthday)
	d.Deathday = isoDate(deathday)
	wanted := ""
	if libraryID, ok := s.personLibrary(ctx, personID); ok {
		if id, err := uuid.Parse(libraryID); err == nil {
			wanted = s.metadataSettingsForLibraryID(id).ProviderLanguage
		}
	}
	return d, !detailsDue(lookupLanguage, wanted, d.Biography, fetchedAt, time.Now(), personDetailsRetry), nil
}

func isoDate(value sql.NullTime) *string {
	if !value.Valid {
		return nil
	}
	formatted := value.Time.Format("2006-01-02")
	return &formatted
}

// The library of one title the person appears in, whose language and provider settings the lookup follows
func (s *Server) personLibrary(ctx context.Context, personID uuid.UUID) (string, bool) {
	var libraryID sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT CAST(m.library_id AS TEXT) FROM media_cast mc
		JOIN media m ON m.id = mc.media_id
		WHERE mc.person_id = $1 AND m.library_id IS NOT NULL
		ORDER BY mc.cast_order, m.created_at LIMIT 1`, personID).Scan(&libraryID)
	return libraryID.String, err == nil && libraryID.Valid
}

var errLookupUnanswered = errors.New("the provider gave no answer")

// Keeps pages fast while the provider is out of reach, since every open would wait for the same timeout
type lookupPause struct {
	until atomic.Int64
}

const lookupPauseFor = 5 * time.Minute

func (p *lookupPause) start() { p.until.Store(time.Now().Add(lookupPauseFor).UnixNano()) }

func (p *lookupPause) active() bool { return time.Now().UnixNano() < p.until.Load() }

// Stores an empty row for a person the provider does not know, so the next page open costs no request until the retry window passes
func (s *Server) fetchPersonDetails(ctx context.Context, personID uuid.UUID, tmdbID int64) error {
	libraryID, ok := s.personLibrary(ctx, personID)
	if !ok {
		return errEnrichmentDisabled
	}
	tmdb, settings, err := s.tmdbForMedia(ctx, libraryID)
	if err != nil {
		return err
	}
	details, err := tmdb.GetPerson(tmdbID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if metadata.Unanswered(err) {
		return fmt.Errorf("%w: %w", errLookupUnanswered, err)
	}
	if err != nil {
		if _, storeErr := s.db.ExecContext(ctx, `
			INSERT INTO person_details (person_id, lookup_language, fetched_at) VALUES ($1, $2, NOW())
			ON CONFLICT (person_id) DO UPDATE SET fetched_at = excluded.fetched_at`, personID, settings.ProviderLanguage); storeErr != nil {
			return storeErr
		}
		return err
	}
	if _, storeErr := s.db.ExecContext(ctx, `
		INSERT INTO person_details (person_id, biography, lookup_language, birthday, deathday, place_of_birth,
		                            known_for, imdb_id, homepage, fetched_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NOW())
		ON CONFLICT (person_id) DO UPDATE SET
		    biography = excluded.biography, lookup_language = excluded.lookup_language,
		    birthday = excluded.birthday, deathday = excluded.deathday, place_of_birth = excluded.place_of_birth,
		    known_for = excluded.known_for, imdb_id = excluded.imdb_id, homepage = excluded.homepage,
		    fetched_at = excluded.fetched_at`,
		personID, details.Biography, settings.ProviderLanguage, details.Birthday, details.Deathday,
		details.PlaceOfBirth, details.KnownFor, details.IMDBID, details.Homepage); storeErr != nil {
		return storeErr
	}
	return nil
}

type personTarget struct {
	id     uuid.UUID
	tmdbID int64
}

func (s *Server) pendingPersonDetails(ctx context.Context) ([]personTarget, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.tmdb_person_id
		FROM people p
		LEFT JOIN person_details d ON d.person_id = p.id
		WHERE p.tmdb_person_id IS NOT NULL
		  AND (d.person_id IS NULL OR (d.biography = '' AND d.fetched_at < $1))
		  AND EXISTS (SELECT 1 FROM media_cast mc WHERE mc.person_id = p.id)
		ORDER BY p.created_at, p.id
		LIMIT $2`, time.Now().Add(-personDetailsRetry), castSweepBatch)
	if err != nil {
		return nil, err
	}
	var targets []personTarget
	err = scanRows(rows, func(rows *sql.Rows) error {
		var item personTarget
		if err := rows.Scan(&item.id, &item.tmdbID); err != nil {
			return err
		}
		targets = append(targets, item)
		return nil
	})
	return targets, err
}

// Answers how many people were processed, so the caller can loop until a pass comes back short
func (s *Server) fillPersonDetails(ctx context.Context) int {
	if !metadata.ProviderConfigured("tmdb", s.currentMetadataSettings().Providers) {
		return 0
	}
	targets, err := s.pendingPersonDetails(ctx)
	if err != nil {
		return 0
	}
	processed, silent := 0, 0
	for _, item := range targets {
		if ctx.Err() != nil {
			break
		}
		err := s.fetchPersonDetails(ctx, item.id, item.tmdbID)
		if err != nil && ctx.Err() == nil {
			s.logDebug("person details for %s not fetched: %v", item.id, err)
		}
		if errors.Is(err, errLookupUnanswered) {
			// Nobody was stored, so another pass would take the same people again
			if silent++; silent == metadata.UnansweredLimit {
				s.sweepLogf("warn", "cast: TMDB gives no answer, the remaining people wait for the next run: %v", err)
				return 0
			}
			continue
		}
		silent = 0
		processed++
	}
	if processed > 0 {
		s.sweepLogf("info", "cast: fetched the details of %d people", processed)
	}
	return processed
}
