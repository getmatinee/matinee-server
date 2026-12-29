// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Library job rows read one way by the job runner, the REST answers and the jobs socket

package scanner

import (
	"database/sql"
	"encoding/json"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/getmatinee/matinee-server/internal/settingsval"
)

// Selects a library_jobs row as j beside its library as l, in the order ScanJob reads them
const JobColumns = `j.id, j.library_id, COALESCE(l.name, ''), j.job_type, j.status,
	COALESCE(j.progress, 0), COALESCE(j.current_item, ''), j.payload, j.result,
	j.created_at, j.updated_at, j.started_at, j.completed_at`

const JobTables = `library_jobs j LEFT JOIN libraries l ON l.id = j.library_id`

// Extra destinations take the columns a query selects after JobColumns
func ScanJob(row interface{ Scan(...any) error }, extra ...any) (models.LibraryJob, error) {
	var job models.LibraryJob
	var payload, result []byte
	var startedAt, completedAt sql.NullTime
	dest := append([]any{
		&job.ID, &job.LibraryID, &job.LibraryName, &job.JobType, &job.Status,
		&job.Progress, &job.CurrentItem, &payload, &result,
		&job.CreatedAt, &job.UpdatedAt, &startedAt, &completedAt,
	}, extra...)
	if err := row.Scan(dest...); err != nil {
		return job, err
	}
	job.Payload = settingsval.JSONMap(payload)
	if len(result) > 0 {
		var scan models.ScanResult
		if err := json.Unmarshal(result, &scan); err == nil {
			job.Result = &scan
		}
	}
	if startedAt.Valid {
		job.StartedAt = &startedAt.Time
	}
	if completedAt.Valid {
		job.CompletedAt = &completedAt.Time
	}
	return job, nil
}
