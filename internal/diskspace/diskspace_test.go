// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests that a real directory reports a plausible volume

package diskspace

import "testing"

func TestTwoPathsOnOneVolumeShareItsName(t *testing.T) {
	base := t.TempDir()
	first, err := Of(base)
	if err != nil {
		t.Fatal(err)
	}
	if first.Total == 0 || first.Free > first.Total || first.Volume == "" {
		t.Fatalf("usage = %+v, want free within a known total on a named volume", first)
	}
	nested := t.TempDir()
	second, err := Of(nested)
	if err != nil {
		t.Fatal(err)
	}
	if second.Volume != first.Volume {
		t.Errorf("two temp directories on one disk named volumes %q and %q", first.Volume, second.Volume)
	}
	if _, err := Of(base + "/missing"); err == nil {
		t.Error("a missing path reported usage")
	}
}
