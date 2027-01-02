// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Every error code the server sends needs an English catalog entry

package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MATINEE_TRANSLATIONS names a matinee-translations checkout outside the workspace
func TestErrorCodesExistInCatalog(t *testing.T) {
	dir, named := os.LookupEnv("MATINEE_TRANSLATIONS")
	if !named {
		dir = filepath.Join("..", "..", "..", "matinee-translations")
	}
	path := filepath.Join(dir, "locales", "en_US.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if named {
			t.Fatalf("MATINEE_TRANSLATIONS names no catalog: %v", err)
		}
		t.Skipf("catalog not present, set MATINEE_TRANSLATIONS to check it: %v", err)
	}
	var catalog map[string]string
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}

	codes := []string{
		ErrTooManyAttempts, ErrInvalidCredentials, ErrAccountLocked, ErrInvalidAuthCode,
		ErrUserExists, ErrEmailRegistered, ErrSelfRegisterOff, ErrInvalidSecret,
		ErrSecretRequired, ErrSessionExpired, ErrInvalidPIN, ErrVerificationMailFail,
		ErrPasswordTooShort, ErrPasswordTooLong, ErrEmailInvalid, ErrMailNotConfigured, ErrResetLinkInvalid,
		ErrDirectoryAccount, ErrDirectoryUnavailable, ErrDirectoryConflict, ErrDirectoryLocalAccount, ErrSSOLocked, ErrSSOTicketInvalid,
		ErrStoppedByAdmin, ErrKidsWrongPIN, ErrPluginScopeConsent, ErrStreamLimitReached, ErrFileMissing,
		ErrFileUnreadable, ErrFileDamaged, ErrStorageFull, ErrStorageOffline, ErrTranscodeFailed, ErrServerBusy,
		ErrProfilePINRequired, ErrProfileWrongPIN, ErrFileNameInvalid, ErrFileNameTaken, ErrLibraryFolder, ErrFolderReadOnly,
	}
	// These live beside the strings the clients already show for the same situation
	shown := map[string]bool{ErrStoppedByAdmin: true, ErrKidsWrongPIN: true, ErrPluginScopeConsent: true, ErrStreamLimitReached: true, ErrFileMissing: true,
		ErrFileUnreadable: true, ErrFileDamaged: true, ErrStorageFull: true, ErrStorageOffline: true, ErrTranscodeFailed: true, ErrServerBusy: true}
	for _, code := range codes {
		if !strings.HasPrefix(code, "errors.") && !shown[code] {
			t.Errorf("%q does not live in the errors namespace", code)
		}
		if _, ok := catalog[code]; !ok {
			t.Errorf("en.json has no entry for %q", code)
		}
	}
}
