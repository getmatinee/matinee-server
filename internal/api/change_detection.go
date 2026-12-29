// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// How each library follows folder changes, for the settings page and the banner raised when the system runs out of file watches

package api

import (
	"fmt"
	"strconv"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
)

func (s *Server) reloadWatches() {
	if s.jobs != nil {
		s.jobs.ReloadWatches()
	}
}

func (s *Server) libraryWatches() []scanner.LibraryWatch {
	if s.jobs == nil {
		return nil
	}
	return s.jobs.WatchStatus()
}

func (s *Server) libraryWatchChanged() {
	s.replaceProblems(problemKindLibraryWatch, changeDetectionProblems(s.libraryWatches(), s.currentScannerSettings().ChangeDetectionPollMinutes))
	s.notifySchedules()
}

// Polling a network share is how it works and raises nothing, only a watch shortage the admin can lift does
func changeDetectionProblems(watches []scanner.LibraryWatch, pollMinutes int) []Problem {
	var problems []Problem
	instances := false
	for _, watch := range watches {
		switch watch.Reason {
		case "watch_limit":
			problems = append(problems, Problem{
				ID: "library_watch:" + watch.LibraryID.String(), Level: "warn", Kind: problemKindLibraryWatch, Code: "problems.libraryWatchLimit",
				Params: map[string]string{"library": watch.LibraryName, "minutes": strconv.Itoa(pollMinutes), "needed": strconv.Itoa(watch.Needed)},
				Log:    fmt.Sprintf("Library %q needs more file watches than fs.inotify.max_user_watches leaves, so its folders are compared every %d minutes. A limit of %d would cover it", watch.LibraryName, pollMinutes, watch.Needed),
			})
		case "instance_limit":
			instances = true
		}
	}
	if instances {
		problems = append(problems, Problem{
			ID: "library_watch:instances", Level: "warn", Kind: problemKindLibraryWatch, Code: "problems.libraryWatchInstances",
			Params: map[string]string{"minutes": strconv.Itoa(pollMinutes)},
			Log:    fmt.Sprintf("The system allows too few inotify instances, so library folders are compared every %d minutes. Raise fs.inotify.max_user_instances", pollMinutes),
		})
	}
	return problems
}

func (s *Server) changeDetectionPayload(settings models.ScannerSettings) gin.H {
	libraries := s.libraryWatches()
	if libraries == nil {
		libraries = []scanner.LibraryWatch{}
	}
	return gin.H{
		"enabled":      settings.ChangeDetectionEnabled(),
		"poll_minutes": settings.ChangeDetectionPollMinutes,
		"libraries":    libraries,
	}
}
