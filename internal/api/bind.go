// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Request body caps and the shared JSON binding that answers a generic 400 instead of echoing validator internals

package api

import (
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
)

const requestBodyMax = 1 << 20

// Keyed by gin route pattern, for the uploads that legitimately exceed requestBodyMax
var requestBodyCaps = map[string]int64{
	"/api/settings/branding/logo": brandLogoMax + 64<<10,
	"/api/me/avatar":              avatarMax + 64<<10,
}

// Routes with no entry in requestBodyCaps read at most requestBodyMax bytes and answer 413 beyond it
func capRequestBody(c *gin.Context) {
	limit, ok := requestBodyCaps[c.FullPath()]
	if !ok {
		limit = requestBodyMax
	}
	if c.Request.ContentLength > limit {
		answerBodyTooLarge(c)
		c.Abort()
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, limit)
	c.Next()
}

func bodyTooLarge(err error) bool {
	var tooLarge *http.MaxBytesError
	return errors.As(err, &tooLarge)
}

func answerBodyTooLarge(c *gin.Context) {
	c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "Request body too large"})
}

// Writes the 400 or 413 itself on failure, so the handler bails with a bare return
func bindJSON(c *gin.Context, out any) bool {
	if err := c.ShouldBindJSON(out); err != nil {
		if bodyTooLarge(err) {
			answerBodyTooLarge(c)
			return false
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid request body"})
		return false
	}
	return true
}
