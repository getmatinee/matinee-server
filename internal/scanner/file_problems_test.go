// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the list of files that need a person, and for the numbers of it that a scan leaves with its job

package scanner

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
	"github.com/google/uuid"
)

func scanJobOf(t *testing.T, r *Scanner, library *models.Library, paths ...string) models.FileProblemCounts {
	t.Helper()
	job := insertScanJob(t, r, library, "running")
	if len(paths) > 0 {
		job.Payload["paths"] = paths
	}
	r.processJob(job)
	if status, logs := jobState(t, r, job.ID); status != "completed" {
		t.Fatalf("job status = %q\n%s", status, logs)
	}
	stored, err := ScanJob(r.deps.DB.QueryRow(`SELECT `+JobColumns+` FROM `+JobTables+` WHERE j.id = $1`, job.ID))
	if err != nil || stored.Result == nil {
		t.Fatalf("job result = %+v, err = %v", stored.Result, err)
	}
	return stored.Result.Problems
}

func TestFileProblemsNameEveryFileThatNeedsAPerson(t *testing.T) {
	r, library, root := newScopedTVScanner(t, "tv")
	stubPickyFFprobe(t)
	r.deps.LoadLibrary = func(uuid.UUID) (*models.Library, error) { return library, nil }
	r.deps.BroadcastJobByID = func(uuid.UUID) {}
	r.deps.NotifySchedules = func() {}
	r.deps.DebugEnabled = func() bool { return false }

	const large, small = seasonFolder + "Show - S01E01 1080p.mkv", seasonFolder + "Show - S01E01 720p.mkv"
	const broken, copyOfBroken = seasonFolder + "Show - S01E02 broken.mkv", seasonFolder + "Show - S01E01 broken.mkv"
	const extra, otherExtra = seasonFolder + "Making Of.mkv", "tv/Other/Season 1/Interview.mkv"
	writeSized(t, root, large, 60)
	writeSized(t, root, small, 20)
	writeSized(t, root, broken, 30)
	writeSized(t, root, copyOfBroken, 10)
	writeSized(t, root, extra, 10)
	writeSized(t, root, "tv/Other/Season 1/Other - S01E01.mkv", 10)
	writeSized(t, root, otherExtra, 10)

	all := []models.FileProblem{
		{Kind: models.FileUnnumbered, Path: otherExtra},
		{Kind: models.FileUnnumbered, Path: extra},
		{Kind: models.FileDuplicate, Path: small, Plays: large},
		{Kind: models.FileUnreadable, Path: copyOfBroken},
		{Kind: models.FileUnreadable, Path: broken},
	}
	expect := func(when string, counts models.FileProblemCounts, want []models.FileProblem) {
		t.Helper()
		got, err := r.FileProblems(t.Context(), library.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s the files are\n%+v\nwant\n%+v", when, got, want)
		}
		var total models.FileProblemCounts
		for _, problem := range want {
			switch problem.Kind {
			case models.FileUnreadable:
				total.Unreadable++
			case models.FileDuplicate:
				total.Duplicates++
			case models.FileUnnumbered:
				total.Unnumbered++
			}
		}
		if counts != total {
			t.Errorf("%s the job counts %+v, want %+v", when, counts, total)
		}
	}
	expect("after a full scan", scanJobOf(t, r, library), all)

	if err := os.Remove(filepath.Join(root, extra)); err != nil {
		t.Fatal(err)
	}
	left := slices.DeleteFunc(slices.Clone(all), func(p models.FileProblem) bool { return p.Path == extra })
	expect("after a scan of one folder", scanJobOf(t, r, library, "tv/Show"), left)
}
