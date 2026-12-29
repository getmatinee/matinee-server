// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Log sink a running scan job writes through, carrying each line to the per-job log and the server log

package scanner

import "fmt"

// Every line states its level at the call site, since a level read from the text takes "Failed to Launch" for a failure
type jobLogger func(level, message string)

func (l jobLogger) Debugf(format string, args ...any) {
	l("debug", fmt.Sprintf(format, args...))
}

func (l jobLogger) Infof(format string, args ...any) {
	l("info", fmt.Sprintf(format, args...))
}

func (l jobLogger) Warnf(format string, args ...any) {
	l("warn", fmt.Sprintf(format, args...))
}

func (l jobLogger) Errorf(format string, args ...any) {
	l("error", fmt.Sprintf(format, args...))
}

// Indexing nothing while items failed is the shape of an unreadable library, so that summary is an error
func (l jobLogger) Summaryf(failed, indexed int, format string, args ...any) {
	level := "info"
	if failed > 0 && indexed == 0 {
		level = "error"
	}
	l(level, fmt.Sprintf(format, args...))
}
