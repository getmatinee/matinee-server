// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Diagnostic capture retains the newest bytes without retaining the full process log

package ffmpegrun

import (
	"strings"
	"testing"
)

func TestDiagnosticsRetainBoundedTail(t *testing.T) {
	var tail TailBuffer
	expected := ""
	for _, chunk := range []string{"first warning\n", strings.Repeat("a", diagnosticBytes-5), "over the boundary", strings.Repeat("b", 2*diagnosticBytes), "last failure\n"} {
		n, err := tail.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("write returned %d, %v", n, err)
		}
		expected += chunk
		if len(expected) > diagnosticBytes {
			expected = expected[len(expected)-diagnosticBytes:]
		}
		if got := tail.String(); got != expected {
			t.Fatalf("capture retained %d bytes, expected the final %d", len(got), len(expected))
		}
	}
}

// The cause is the first line of a failure and everything after it is noise
func TestStderrTailKeepsTheLineThatNamesTheCause(t *testing.T) {
	cause := "[Parsed_scale_cuda_0 @ 0x1] cu->cuTexObjectCreate failed -> CUDA_ERROR_INVALID_VALUE: invalid argument\n"
	consequences := strings.Repeat("[vost#0:0/h264_nvenc @ 0x2] Could not open encoder before EOF\n", 12)
	if tail := stderrTail(cause + consequences); !strings.Contains(tail, "cuTexObjectCreate") {
		t.Errorf("the tail dropped the line that names the cause, keeping %d of %d bytes", len(tail), len(cause+consequences))
	}
	if got := len(stderrTail(strings.Repeat("x", 3*diagnosticBytes))); got != diagnosticBytes {
		t.Errorf("an endless stderr was kept as %d bytes, want the buffer size %d", got, diagnosticBytes)
	}
}
