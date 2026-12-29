// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the audit of albums sharing one catalog id, which has to name them well enough for an admin to open both

package scanner

import (
	"strings"
	"testing"
)

// Two albums of one release carry the same title, so the line needs the folder, the track count and a link
func TestDuplicateCatalogMatchLogNamesEachAlbum(t *testing.T) {
	r, library, root := newMusicScanner(t)
	const release = "78c4271f-a733-41e3-85bc-5cc7f38bc8dc"
	loose := seedMatchedAlbum(t, r, library, root, "music/Wiz Khalifa", "Rolling Papers", "Wiz Khalifa", release, 3)
	real := seedMatchedAlbum(t, r, library, root, "music/Wiz Khalifa/Rolling Papers (2011)", "Rolling Papers", "Wiz Khalifa", release, 2)

	var lines []string
	r.reportDuplicateAlbumIDs(library, jobLogger(func(_, message string) { lines = append(lines, message) }))

	log := strings.Join(lines, "\n")
	for _, want := range []string{
		"music/Wiz Khalifa,", "music/Wiz Khalifa/Rolling Papers (2011),",
		"3 tracks", "2 tracks",
		"/media/detail?id=" + loose.String(), "/media/detail?id=" + real.String(),
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log is missing %q:\n%s", want, log)
		}
	}
}
