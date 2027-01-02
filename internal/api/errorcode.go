// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Error responses with a catalog key beside the English text, so clients can show the user's language

package api

import "maps"

import "github.com/gin-gonic/gin"

// Every value must exist in locales/en_US.json of matinee-translations, which errorcode_test.go asserts
const (
	ErrTooManyAttempts       = "errors.tooManyAttempts"
	ErrInvalidCredentials    = "errors.invalidCredentials"
	ErrAccountLocked         = "errors.accountLocked"
	ErrInvalidAuthCode       = "errors.invalidAuthCode"
	ErrUserExists            = "errors.userExists"
	ErrEmailRegistered       = "errors.emailRegistered"
	ErrSelfRegisterOff       = "errors.selfRegisterOff"
	ErrInvalidSecret         = "errors.invalidSecret"
	ErrSecretRequired        = "errors.secretRequired"
	ErrSessionExpired        = "errors.sessionExpired"
	ErrInvalidPIN            = "errors.invalidPin"
	ErrVerificationMailFail  = "errors.verificationMailFailed"
	ErrPasswordTooShort      = "errors.passwordTooShort"
	ErrPasswordTooLong       = "errors.passwordTooLong"
	ErrEmailInvalid          = "errors.emailInvalid"
	ErrMailNotConfigured     = "errors.mailNotConfigured"
	ErrResetLinkInvalid      = "errors.resetLinkInvalid"
	ErrDirectoryAccount      = "errors.directoryAccount"
	ErrDirectoryUnavailable  = "errors.directoryUnavailable"
	ErrDirectoryConflict     = "errors.directoryConflict"
	ErrDirectoryLocalAccount = "errors.directoryLocalAccount"
	ErrSSOLocked             = "errors.ssoLocked"
	ErrSSOTicketInvalid      = "errors.ssoTicketInvalid"
	ErrFileNameInvalid       = "errors.fileNameInvalid"
	ErrFileNameTaken         = "errors.fileNameTaken"
	ErrLibraryFolder         = "errors.libraryFolder"
	ErrFolderReadOnly        = "errors.folderReadOnly"
	ErrStoppedByAdmin        = "player.stoppedByAdmin"
	ErrKidsWrongPIN          = "kids.wrongPin"
	ErrProfilePINRequired    = "errors.profilePinRequired"
	ErrProfileWrongPIN       = "errors.profileWrongPin"
	ErrPluginScopeConsent    = "plugins.scopeConsentRequired"
	ErrStreamLimitReached    = "player.streamLimitReached"
	ErrFileMissing           = "detailCommon.fileMissing"
	ErrFileUnreadable        = "player.fileUnreadable"
	ErrFileDamaged           = "player.fileDamaged"
	ErrStorageFull           = "player.storageFull"
	ErrStorageOffline        = "player.storageOffline"
	ErrTranscodeFailed       = "player.transcodeFailed"
	ErrServerBusy            = "player.serverBusy"
)

func jsonError(c *gin.Context, status int, code, message string, extra ...gin.H) {
	body := gin.H{"error": message, "code": code}
	for _, kv := range extra {
		maps.Copy(body, kv)
	}
	c.JSON(status, body)
}
