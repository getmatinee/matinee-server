// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the request body caps, which stop one oversized request from exhausting memory

package api

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func logoUpload(t *testing.T, size int) (io.Reader, string) {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("logo", "logo.png")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("x"), size)); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return &body, form.FormDataContentType()
}

// Readers without a length reach the handler as a chunked body, which only the reader cap can stop
type unsizedReader struct{ io.Reader }

func TestOversizedBodiesAnswer413AndUploadsKeepTheirOwnCap(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.BrandingPath = t.TempDir()
	hugePassword := `{"username":"someone","password":"` + strings.Repeat("x", 2<<20) + `"}`

	cases := []struct {
		name        string
		path        string
		body        func() (io.Reader, string)
		token       string
		wantAnswers int
	}{
		{"declared oversized login", "/api/auth/login", func() (io.Reader, string) {
			return strings.NewReader(hugePassword), "application/json"
		}, "", http.StatusRequestEntityTooLarge},
		{"chunked oversized login", "/api/auth/login", func() (io.Reader, string) {
			return unsizedReader{strings.NewReader(hugePassword)}, "application/json"
		}, "", http.StatusRequestEntityTooLarge},
		{"logo above the JSON cap reaches the handler", "/api/settings/branding/logo", func() (io.Reader, string) {
			return logoUpload(t, 2<<20)
		}, f.adminToken, http.StatusBadRequest},
		{"logo above its own cap", "/api/settings/branding/logo", func() (io.Reader, string) {
			return logoUpload(t, brandLogoMax+(1<<20))
		}, f.adminToken, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		resetLoginLimiter()
		body, contentType := tc.body()
		req := httptest.NewRequest(http.MethodPost, tc.path, body)
		req.Header.Set("Content-Type", contentType)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		recorder := httptest.NewRecorder()
		f.server.router.ServeHTTP(recorder, req)
		if recorder.Code != tc.wantAnswers {
			t.Errorf("%s answered %d, want %d: %.200s", tc.name, recorder.Code, tc.wantAnswers, recorder.Body.String())
		}
	}
}
