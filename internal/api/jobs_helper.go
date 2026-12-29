// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Library-job row scanning and job progress broadcasts over the websockets

package api

import (
	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// The row carries the log only once the job completes
func (s *Server) withLiveJobLog(job models.LibraryJob) models.LibraryJob {
	if job.Status != "running" || s.jobs == nil {
		return job
	}
	if live, entries, ok := s.jobs.JobLog(job.ID); ok {
		job.Logs = &live
		job.LogEntries = entries
	}
	return job
}

func (s *Server) fetchJobByID(id uuid.UUID) (models.LibraryJob, error) {
	return scanner.ScanJob(s.db.QueryRow(`SELECT `+scanner.JobColumns+` FROM `+scanner.JobTables+` WHERE j.id = $1`, id))
}

// Readers that opened the log since the previous broadcast skip the entries they have by the from position
func (s *Server) broadcastJobByID(id uuid.UUID) {
	if s.jobHub == nil {
		return
	}
	// Sockets that connect later read the log over REST, so with nobody listening only the position moves
	listening := !s.jobHub.empty()
	var entries []string
	from, running := 0, false
	if s.jobs != nil {
		s.jobLogMu.Lock()
		from = s.jobLogSent[id]
		var total int
		if listening {
			entries, total, running = s.jobs.JobLogSince(id, from)
		} else {
			_, total, running = s.jobs.JobLog(id)
		}
		if running {
			if s.jobLogSent == nil {
				s.jobLogSent = map[uuid.UUID]int{}
			}
			s.jobLogSent[id] = total
		} else {
			delete(s.jobLogSent, id)
		}
		s.jobLogMu.Unlock()
	}
	if !listening {
		return
	}
	if job, err := s.fetchJobByID(id); err == nil {
		s.broadcastEvent("job_update", gin.H{"job": job})
	}
	if running && len(entries) > 0 {
		s.broadcastEvent("job_log", gin.H{"job_id": id, "from": from, "entries": entries})
	}
}
