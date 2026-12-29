// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

package api

import (
	"os"
	"testing"

	"github.com/getmatinee/matinee-server/internal/models"
)

// No test reaches a provider through the bundled keys, and one that needs defaults sets its own
func TestMain(m *testing.M) {
	defaultProviderKeys = func() models.MetadataProviderKeys { return models.MetadataProviderKeys{} }
	os.Exit(m.Run())
}
