// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the change detection banner, which only a watch shortage raises

package api

import (
	"testing"

	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/google/uuid"
)

func TestWatchLimitRaisesAProblemNamingTheSysctl(t *testing.T) {
	limited := scanner.LibraryWatch{LibraryID: uuid.New(), LibraryName: "Serien", Mode: "poll", Reason: "watch_limit", Needed: 262144}
	polled := scanner.LibraryWatch{LibraryID: uuid.New(), LibraryName: "Filme", Mode: "poll", Reason: "network", FS: "NFS"}
	problems := changeDetectionProblems([]scanner.LibraryWatch{limited, polled}, 5)
	if len(problems) != 1 {
		t.Fatalf("problems = %+v, want one for the library that ran out of watches", problems)
	}
	p := problems[0]
	if p.Kind != problemKindLibraryWatch || p.Code != "problems.libraryWatchLimit" {
		t.Errorf("problem = %+v", p)
	}
	if p.Params["library"] != "Serien" || p.Params["minutes"] != "5" || p.Params["needed"] != "262144" {
		t.Errorf("params = %v, want the library, the poll interval and the limit that covers it", p.Params)
	}
	if got := changeDetectionProblems([]scanner.LibraryWatch{polled}, 5); len(got) != 0 {
		t.Errorf("a network share that polls raised %+v", got)
	}
	instances := changeDetectionProblems([]scanner.LibraryWatch{{LibraryID: uuid.New(), Reason: "instance_limit"}, {LibraryID: uuid.New(), Reason: "instance_limit"}}, 10)
	if len(instances) != 1 || instances[0].Code != "problems.libraryWatchInstances" {
		t.Errorf("instance shortage raised %+v, want one problem for all libraries", instances)
	}
}
