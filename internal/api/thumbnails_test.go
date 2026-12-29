// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests which artwork requests are worth rendering a variant for, at which width and in which format

package api

import (
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
)

// Go's PNG encoder records alpha only when the image needs it, so filling it opaque decides what the header says
func writeImage(t *testing.T, path string, width, height int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.Set(x, y, color.RGBA{R: 40, G: 40, B: 40, A: 255})
		}
	}
	writeEncoded(t, path, img)
}

func writeEncoded(t *testing.T, path string, img image.Image) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	defer f.Close()
	if filepath.Ext(path) == ".png" {
		if err := png.Encode(f, img); err != nil {
			t.Fatalf("encode png: %v", err)
		}
		return
	}
	if err := jpeg.Encode(f, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
}

// Sources narrower than the request are served as they are, since a render would be bigger than the source
func TestArtworkIsNeverUpscaled(t *testing.T) {
	dir := t.TempDir()
	server := &Server{config: &config.Config{MetadataCachePath: dir}}

	portrait := filepath.Join(dir, "portrait.jpg")
	writeImage(t, portrait, 185, 278)
	for _, width := range []string{"240", "320", "480", "960"} {
		if got := server.thumbnailFor(portrait, width); got != "" {
			t.Errorf("a 185px source asked for %s rendered %q, want the original", width, got)
		}
	}

	cases := []struct {
		name      string
		source    int
		requested int
		want      bool
	}{
		{"a portrait asked for more than it has stays as it is", 185, 240, false},
		{"the same width is already the answer", 240, 240, false},
		{"a poster wider than the request is worth rendering", 2000, 480, true},
		{"one pixel wider still counts", 481, 480, true},
		{"an unreadable header renders rather than serves the source", 0, 480, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsResize(tc.source, tc.requested); got != tc.want {
				t.Errorf("needsResize(%d, %d) = %v, want %v", tc.source, tc.requested, got, tc.want)
			}
		})
	}
}

// Non-image sources report no width and are rendered rather than trusted
func TestSourceInfoReadsTheHeader(t *testing.T) {
	dir := t.TempDir()
	portrait := filepath.Join(dir, "portrait.jpg")
	writeImage(t, portrait, 185, 278)
	if got, _ := sourceInfo(portrait); got != 185 {
		t.Errorf("jpeg width = %d, want 185", got)
	}
	shot := filepath.Join(dir, "still.png")
	writeImage(t, shot, 640, 360)
	if got, _ := sourceInfo(shot); got != 640 {
		t.Errorf("png width = %d, want 640", got)
	}
	junk := filepath.Join(dir, "notes.jpg")
	if err := os.WriteFile(junk, []byte("not an image"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, _ := sourceInfo(junk); got != 0 {
		t.Errorf("unreadable width = %d, want 0", got)
	}
	if got, _ := sourceInfo(filepath.Join(dir, "missing.jpg")); got != 0 {
		t.Errorf("missing width = %d, want 0", got)
	}
}

func TestUnknownWidthSnapsToTheNearestRendered(t *testing.T) {
	cases := []struct {
		requested int
		want      int
	}{
		{256, 240},
		{97, 96},
		{2400, 1920},
		{1, 96},
		{480, 480},
		{200, 240},
		{0, 0},
		{-10, 0},
	}
	for _, tc := range cases {
		if got := nearestThumbWidth(tc.requested); got != tc.want {
			t.Errorf("nearestThumbWidth(%d) = %d, want %d", tc.requested, got, tc.want)
		}
	}
}

func TestOnlyTransparentPngKeepsItsFormat(t *testing.T) {
	dir := t.TempDir()

	opaque := filepath.Join(dir, "opaque.png")
	writeImage(t, opaque, 64, 64)

	transparent := filepath.Join(dir, "logo.png")
	withHole := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			withHole.Set(x, y, color.RGBA{R: 40, G: 40, B: 40, A: 255})
		}
	}
	withHole.Set(0, 0, color.RGBA{})
	writeEncoded(t, transparent, withHole)

	paletted := filepath.Join(dir, "paletted.png")
	pal := image.NewPaletted(image.Rect(0, 0, 64, 64), color.Palette{
		color.RGBA{R: 40, G: 40, B: 40, A: 255},
		color.RGBA{},
	})
	writeEncoded(t, paletted, pal)

	photo := filepath.Join(dir, "cover.jpg")
	writeImage(t, photo, 64, 64)

	cases := []struct {
		name string
		path string
		want bool
	}{
		{"a PNG storing only opaque pixels needs no alpha", opaque, false},
		{"a PNG with a transparent pixel does", transparent, true},
		{"a palette carrying a transparent entry does", paletted, true},
		{"a JPEG never does", photo, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, model := sourceInfo(tc.path)
			if got := hasAlphaChannel(model); got != tc.want {
				t.Errorf("hasAlphaChannel for %s = %v, want %v", filepath.Base(tc.path), got, tc.want)
			}
		})
	}

	// An unreadable header reports no model at all, which must not be read as transparency
	if hasAlphaChannel(nil) {
		t.Error("an unknown colour model reads as transparent, want opaque")
	}
}

func TestOnlyKnownFormatsRender(t *testing.T) {
	dir := t.TempDir()
	server := &Server{config: &config.Config{MetadataCachePath: dir}}
	poster := filepath.Join(dir, "big.jpg")
	writeImage(t, poster, 2000, 3000)

	// No width asked for still means the original, since there is no "?w=" to snap
	for _, width := range []string{"", "abc", "0"} {
		if got := server.thumbnailFor(poster, width); got != "" {
			t.Errorf("width %q rendered %q, want nothing", width, got)
		}
	}
	other := filepath.Join(dir, "art.gif")
	writeEncoded(t, other, image.NewRGBA(image.Rect(0, 0, 10, 10)))
	if got := server.thumbnailFor(other, "480"); got != "" {
		t.Errorf("an unsupported format rendered %q, want nothing", got)
	}
}
