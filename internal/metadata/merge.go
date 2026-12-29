// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Field-level merge of local NFO and provider details, where the first argument wins every field it has, which is how PreferLocal decides

package metadata

import "strings"

func fillMovieDetails(acc, next *MovieDetails) *MovieDetails {
	if acc == nil {
		return next
	}
	if next == nil {
		return acc
	}
	merged := mergeMovieDetails(acc, next)
	merged.ID = acc.ID
	return merged
}

// Same gap fill as fillMovieDetails, also keeping accumulated seasons
func fillTVDetails(acc, next *TVDetails) *TVDetails {
	if acc == nil {
		return next
	}
	if next == nil {
		return acc
	}
	merged := mergeTVDetails(acc, next)
	merged.ID = acc.ID
	if len(acc.Seasons) > 0 {
		merged.Seasons = acc.Seasons
	}
	return merged
}

func fillAlbumDetails(acc, next *AlbumDetails) *AlbumDetails {
	if acc == nil {
		return next
	}
	if next == nil {
		return acc
	}
	merged := *acc
	if merged.Title == "" {
		merged.Title = next.Title
	}
	if merged.Artist == "" {
		merged.Artist = next.Artist
	}
	if merged.Overview == "" {
		merged.Overview = next.Overview
	}
	if merged.ReleaseDate == nil {
		merged.ReleaseDate = next.ReleaseDate
	}
	if merged.PosterURL == nil {
		merged.PosterURL = next.PosterURL
	}
	if merged.BackdropURL == nil {
		merged.BackdropURL = next.BackdropURL
	}
	if len(merged.Genres) == 0 {
		merged.Genres = next.Genres
	}
	if merged.Series == "" {
		merged.Series = next.Series
	}
	if merged.SeriesSequence == "" {
		merged.SeriesSequence = next.SeriesSequence
	}
	if merged.Narrator == "" {
		merged.Narrator = next.Narrator
	}
	return &merged
}

// The chain asks before any provider answered, so both take nil
func isMovieDetailsRich(d *MovieDetails) bool {
	return d != nil && d.rich()
}

func isTVDetailsRich(d *TVDetails) bool {
	return d != nil && d.rich()
}

func (d *TitleDetails) rich() bool {
	return strings.TrimSpace(d.Title) != "" && strings.TrimSpace(d.Overview) != "" && d.PosterURL != nil
}

func isAlbumDetailsRich(d *AlbumDetails, kind string) bool {
	if d == nil || d.Title == "" || d.PosterURL == nil || len(d.Genres) == 0 {
		return false
	}
	return kind != "audiobook" || d.Overview != ""
}

func mergeMovieDetails(local, remote *MovieDetails) *MovieDetails {
	if local == nil || remote == nil {
		if remote != nil {
			return remote
		}
		return local
	}
	merged := *remote
	merged.TitleDetails = mergeTitleDetails(local.TitleDetails, remote.TitleDetails)
	if local.Runtime != nil {
		merged.Runtime = local.Runtime
	}
	return &merged
}

// Seasons come from the remote side whenever it has any
func mergeTVDetails(local, remote *TVDetails) *TVDetails {
	if local == nil || remote == nil {
		if remote != nil {
			return remote
		}
		return local
	}
	merged := *remote
	merged.TitleDetails = mergeTitleDetails(local.TitleDetails, remote.TitleDetails)
	if len(merged.Seasons) == 0 {
		merged.Seasons = local.Seasons
	}
	if len(local.SeasonNames) > 0 {
		merged.SeasonNames = local.SeasonNames
	}
	return &merged
}

// Ratings travel with their vote count, and the result is locked when either side is
func mergeTitleDetails(local, remote TitleDetails) TitleDetails {
	merged := remote
	localFacts := local.TitleFacts
	merged.TitleFacts = localFacts.OrElse(remote.TitleFacts)
	if local.Title != "" {
		merged.Title = local.Title
	}
	if local.Overview != "" {
		merged.Overview = local.Overview
	}
	if local.ReleaseDate != nil {
		merged.ReleaseDate = local.ReleaseDate
	}
	if local.PosterURL != nil {
		merged.PosterURL = local.PosterURL
	}
	if local.BackdropURL != nil {
		merged.BackdropURL = local.BackdropURL
	}
	if len(local.Genres) > 0 {
		merged.Genres = local.Genres
	}
	if len(local.Keywords) > 0 {
		merged.Keywords = local.Keywords
	}
	if local.Rating != nil {
		merged.Rating = local.Rating
		merged.RatingVotes = local.RatingVotes
	}
	if local.IMDBID != nil {
		merged.IMDBID = local.IMDBID
	}
	if local.TMDBID != "" {
		merged.TMDBID = local.TMDBID
	}
	if local.TVDBID != "" {
		merged.TVDBID = local.TVDBID
	}
	// The label is the sidecar's own certification and outranks the country table of the other side
	if local.Certification != "" {
		merged.Certification, merged.Certifications = local.Certification, nil
	} else if len(local.Certifications) > 0 {
		merged.Certifications = local.Certifications
	}
	if len(local.Cast) > 0 {
		merged.Cast = local.Cast
	}
	if local.DateAdded != nil {
		merged.DateAdded = local.DateAdded
	}
	if local.SidecarTrailer != "" {
		merged.SidecarTrailer = local.SidecarTrailer
	}
	merged.Locked = local.Locked || remote.Locked
	return merged
}
