// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the device line on the playback settings page

package transcode

import (
	"reflect"
	"testing"
)

func TestDeviceSummariesNameTheVendorOnceAndOnlyReportProblems(t *testing.T) {
	c := &Capabilities{}
	c.Host.Nodes = []RenderNode{
		{Path: "/dev/dri/renderD128", VendorID: vendorNVIDIA, Driver: "nvidia", Openable: true},
		{Path: "/dev/dri/renderD129", VendorID: vendorIntel, Driver: "i915"},
	}
	want := []string{
		"/dev/dri/renderD128 (NVIDIA)",
		"/dev/dri/renderD129 (Intel i915), cannot be opened by this process",
	}
	if got := c.DeviceSummaries(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
