// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Conditions an admin has to fix, pushed to the admin banner, where each check replaces its own set so a fixed problem clears at once

package api

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/gin-gonic/gin"
)

const (
	problemKindTrickplayCache = "trickplay_cache"
	problemKindLibraryStorage = "library_storage"
	problemKindDiskSpace      = "disk_space"
	problemKindDataDir        = "data_dir"
	problemKindEmail          = "email"
	problemKindLibraryWatch   = "library_watch"
	problemKindDatabaseBackup = "database_backup"
)

// Kind names the settings page that fixes it, and Log is the English server log line the banner never shows
type Problem struct {
	ID     string            `json:"id"`
	Level  string            `json:"level"`
	Kind   string            `json:"kind"`
	Code   string            `json:"code"`
	Params map[string]string `json:"params,omitempty"`
	Since  time.Time         `json:"since"`
	Log    string            `json:"-"`
}

type problemRegistry struct {
	mu     sync.Mutex
	owners map[string][]Problem
}

var problemFeed = newWSHub(4)

// Problems already there keep their first-seen time, and admins only hear about a set that actually changed
func (s *Server) replaceProblems(owner string, next []Problem) {
	r := &s.problems
	r.mu.Lock()
	if r.owners == nil {
		r.owners = map[string][]Problem{}
	}
	previous := map[string]Problem{}
	for _, p := range r.owners[owner] {
		previous[p.ID] = p
	}
	now := time.Now().UTC()
	var appeared []Problem
	for i := range next {
		if old, ok := previous[next[i].ID]; ok {
			next[i].Since = old.Since
			continue
		}
		next[i].Since = now
		appeared = append(appeared, next[i])
	}
	changed := len(next) != len(previous) || len(appeared) > 0
	for i := 0; !changed && i < len(next); i++ {
		changed = !maps.Equal(next[i].Params, previous[next[i].ID].Params) || next[i].Level != previous[next[i].ID].Level
	}
	if len(next) == 0 {
		delete(r.owners, owner)
	} else {
		r.owners[owner] = next
	}
	r.mu.Unlock()

	for _, p := range appeared {
		logbuffer.Logf(p.Level, "backend", "%s", p.Log)
	}
	if changed {
		s.publishProblems()
	}
}

func (s *Server) currentProblems() []Problem {
	r := &s.problems
	r.mu.Lock()
	defer r.mu.Unlock()
	all := []Problem{}
	for _, problems := range r.owners {
		all = append(all, problems...)
	}
	slices.SortFunc(all, func(a, b Problem) int {
		if c := a.Since.Compare(b.Since); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return all
}

func (s *Server) hasProblems(owner string) bool {
	r := &s.problems
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.owners[owner]) > 0
}

func (s *Server) problemsFrame() []byte {
	frame, _ := json.Marshal(gin.H{
		"type":          "problems",
		"problems":      s.currentProblems(),
		"banner_hidden": s.currentServerSettings().ProblemBannerHidden,
	})
	return frame
}

func (s *Server) publishProblems() {
	if !problemFeed.empty() {
		problemFeed.publish(s.problemsFrame())
	}
}
