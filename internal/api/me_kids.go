// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The account's kids profile with allowed libraries, max age and exit PIN, activated per device in device_kids_mode

package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

type kidsSettingsResponse struct {
	KidsProfileEnabled bool     `json:"kids_profile_enabled"`
	MaxAge             int      `json:"max_age"`
	PinSet             bool     `json:"pin_set"`
	LibraryIDs         []string `json:"library_ids"`
}

// Children cannot change settings, credentials or the kids profile itself
func (s *Server) blockInKidsMode(c *gin.Context) {
	if requestKidsModeActive(c) {
		c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "kids_mode_active"})
		return
	}
	c.Next()
}

func (s *Server) loadKidsSettings(userID uuid.UUID) (kidsSettingsResponse, error) {
	var resp kidsSettingsResponse
	var pinHash *string
	err := s.db.QueryRow(`
		SELECT kids_profile_enabled, kids_max_age, kids_pin_hash
		FROM users WHERE id = $1
	`, userID).Scan(&resp.KidsProfileEnabled, &resp.MaxAge, &pinHash)
	if err != nil {
		return resp, err
	}
	resp.PinSet = pinHash != nil && *pinHash != ""
	resp.LibraryIDs = []string{}
	rows, err := s.db.Query(`SELECT library_id FROM kids_library_permissions WHERE user_id = $1`, userID)
	if err != nil {
		return resp, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			s.logDebug("kids mode: skipped a row that failed to scan: %v", err)
			continue
		}
		resp.LibraryIDs = append(resp.LibraryIDs, id.String())
	}
	if err := rows.Err(); err != nil {
		return resp, err
	}
	return resp, nil
}

func (s *Server) getMeKids(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	resp, err := s.loadKidsSettings(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load the kids settings"})
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (s *Server) updateMeKids(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		KidsProfileEnabled bool        `json:"kids_profile_enabled"`
		MaxAge             *int        `json:"max_age"`
		Pin                secretField `json:"pin"`
		LibraryIDs         []string    `json:"library_ids"`
	}
	if !bindJSON(c, &req) {
		return
	}

	current, err := s.loadKidsSettings(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load the kids settings"})
		return
	}

	maxAge := current.MaxAge
	if req.MaxAge != nil {
		if *req.MaxAge < 0 || *req.MaxAge > 18 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "max_age must be between 0 and 18"})
			return
		}
		maxAge = *req.MaxAge
	}

	// Null PIN clears the hash, which the UPDATE below writes as NULL
	clearPin := clearsSecret(req.Pin.present, req.Pin.value)
	var newPinHash *string
	if pin := req.Pin.resolve(""); pin != "" {
		hash, ok := hashHouseholdPIN(c, pin)
		if !ok {
			return
		}
		newPinHash = &hash
	}

	if req.KidsProfileEnabled && newPinHash == nil && (clearPin || !current.PinSet) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "pin_required"})
		return
	}

	// Children may only ever see a subset of what the account itself can see
	libraryIDs := make([]uuid.UUID, 0, len(req.LibraryIDs))
	for _, raw := range req.LibraryIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			continue
		}
		if isAdminContext(c) {
			var exists bool
			if s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM libraries WHERE id = $1)`, id).Scan(&exists) != nil || !exists {
				continue
			}
		} else if !s.canAccess(userID, kindLibrary, id, false, true, false) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Library not accessible"})
			return
		}
		libraryIDs = append(libraryIDs, id)
	}

	tx, err := s.db.Begin()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the kids settings"})
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if newPinHash != nil || clearPin {
		_, err = tx.Exec(`
			UPDATE users SET kids_profile_enabled = $2, kids_max_age = $3, kids_pin_hash = $4, updated_at = NOW()
			WHERE id = $1
		`, userID, req.KidsProfileEnabled, maxAge, newPinHash)
	} else {
		_, err = tx.Exec(`
			UPDATE users SET kids_profile_enabled = $2, kids_max_age = $3, updated_at = NOW()
			WHERE id = $1
		`, userID, req.KidsProfileEnabled, maxAge)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the kids settings"})
		return
	}
	if err := replaceJoinRows(tx, "kids_library_permissions", "user_id", "library_id", userID, libraryIDs); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the kids settings"})
		return
	}
	if err := tx.Commit(); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save the kids settings"})
		return
	}
	committed = true

	resp, err := s.loadKidsSettings(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load the kids settings"})
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (s *Server) activateKidsMode(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	deviceID, ok := requestDeviceID(c)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown_device"})
		return
	}
	settings, err := s.loadKidsSettings(userID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not activate Kids mode"})
		return
	}
	if !settings.KidsProfileEnabled || !settings.PinSet {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Parent mode is not configured"})
		return
	}
	if err := s.setDeviceKidsMode(deviceID, userID, true); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not activate Kids mode"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"kids_mode_active": true})
}

func (s *Server) deactivateKidsMode(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	deviceID, ok := requestDeviceID(c)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "unknown_device"})
		return
	}
	var req struct {
		Pin string `json:"pin"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if pinAddressLocked(c) || pinFailures.exhausted(kidsPinKey(userID)) {
		jsonError(c, http.StatusTooManyRequests, ErrTooManyAttempts, "Too many attempts, try again later")
		return
	}
	var pinHash *string
	if err := s.db.QueryRow(`SELECT kids_pin_hash FROM users WHERE id = $1`, userID).Scan(&pinHash); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load user"})
		return
	}
	if !householdPINMatches(pinHash, req.Pin) {
		pinFailures.allow(kidsPinKey(userID))
		countPINAddressFailure(c)
		jsonError(c, http.StatusUnauthorized, ErrKidsWrongPIN, "Wrong PIN")
		return
	}
	if err := s.setDeviceKidsMode(deviceID, userID, false); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not deactivate Kids mode"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"kids_mode_active": false})
}
