// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Shared path rules distinguish directory boundaries and retain configured sibling roots

package mediapath

import (
	"path/filepath"
	"testing"
)

func TestRootBoundariesAndRoundTrips(t *testing.T) {
	base := filepath.Join(t.TempDir(), "media")
	for _, suffix := range []string{"", "movies/film.mkv", "../other/film.mkv"} {
		path := filepath.Join(base, filepath.FromSlash(suffix))
		rel := Relative(base, path)
		if got := Resolve(base, rel); got != path {
			t.Errorf("round trip %q: %q", path, got)
		}
	}
	if Within(base, base+"-old") || Within(base, filepath.Join(base, "..", "private")) {
		t.Fatal("a sibling matched the root")
	}
	if !Within(base, base) || !Within(base, filepath.Join(base, "movie")) {
		t.Fatal("a child did not match the root")
	}
	if got := Resolve(base, string(filepath.Separator)+"movies"); got != filepath.Join(base, "movies") {
		t.Fatalf("folder-picker path: %q", got)
	}
	if got := Resolve(base, base+"-old"); got == base+"-old" {
		t.Fatal("a prefix sibling was accepted as an absolute path within the root")
	}
}
