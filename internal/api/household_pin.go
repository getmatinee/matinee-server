// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// The two household PINs, the kids exit PIN and the profile PIN, stored and checked the same way

package api

import (
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

var householdPINPattern = regexp.MustCompile(`^[0-9]{4,6}$`)

// Five wrong guesses in fifteen minutes lock that PIN of the account on the server, so restarting an app or switching devices buys no new tries
var pinFailures = newRateLimiter(5, 15*time.Minute)

// Wrong PINs per client address over every PIN route and account, so one device cannot work through the accounts in turn
var pinAddressFailures = newRateLimiter(20, 15*time.Minute)

func kidsPinKey(userID uuid.UUID) string {
	return "kids:" + userID.String()
}

func profilePinKey(userID uuid.UUID) string {
	return "profile:" + userID.String()
}

func pinAddressLocked(c *gin.Context) bool {
	return pinAddressFailures.exhausted(clientKey(c))
}

func countPINAddressFailure(c *gin.Context) {
	pinAddressFailures.allow(clientKey(c))
}

// Writes the 400 or 500 itself, and the hash is bcrypt like the account password
func hashHouseholdPIN(c *gin.Context, pin string) (string, bool) {
	if !householdPINPattern.MatchString(pin) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Pin must be 4-6 digits"})
		return "", false
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.DefaultCost)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not hash PIN"})
		return "", false
	}
	return string(hash), true
}

func householdPINMatches(hash *string, pin string) bool {
	return hash != nil && *hash != "" && pin != "" && bcrypt.CompareHashAndPassword([]byte(*hash), []byte(pin)) == nil
}
