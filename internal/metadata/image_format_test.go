// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Stored artwork is named for what it is, since Cover Art Archive and fanart.tv serve PNG and a .jpg name makes every reader misread it

package metadata

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func encodedImage(t *testing.T, format string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			img.Set(x, y, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		}
	}
	var buf bytes.Buffer
	var err error
	if format == "png" {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, nil)
	}
	if err != nil {
		t.Fatalf("encode %s: %v", format, err)
	}
	return buf.Bytes()
}

func serving(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestDownloadedArtworkIsNamedForItsBytes(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		format  string
		wantExt string
	}{
		{"a JPEG keeps the default name", "jpeg", ".jpg"},
		{"a PNG is stored as a PNG rather than under a jpg name", "png", ".png"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := encodedImage(t, tc.format)
			source := serving(t, body)
			dest := filepath.Join(dir, tc.format+".poster.jpg")

			written, err := DownloadImage(context.Background(), source.URL, dest, MaxImageBytes)
			if err != nil {
				t.Fatalf("download: %v", err)
			}
			if got := filepath.Ext(written); got != tc.wantExt {
				t.Errorf("stored as %q, want a %s", filepath.Base(written), tc.wantExt)
			}
			stored, err := os.ReadFile(written)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			// The provider's bytes are stored as they arrived, so a lossless source is never re-encoded into a lossy one
			if !bytes.Equal(stored, body) {
				t.Errorf("the stored file is %d bytes, want the %d the provider sent", len(stored), len(body))
			}
		})
	}
}

func TestStoredArtworkIsFoundWhateverItsFormat(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "Some Album", "track.flac")
	if err := os.MkdirAll(filepath.Dir(mediaPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	if got := FindImagePath(mediaPath, "poster", "", ""); got != "" {
		t.Errorf("nothing is stored yet but %q was found", got)
	}

	source := serving(t, encodedImage(t, "png"))
	written, err := DownloadImage(context.Background(), source.URL, GetImagePath(mediaPath, "poster", "", ""), MaxImageBytes)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if got := FindImagePath(mediaPath, "poster", "", ""); got != written {
		t.Errorf("the lookup found %q, want %q", got, written)
	}
}

// Otherwise the lookup keeps answering with the stale image
func TestRefetchInAnotherFormatReplacesTheOldFile(t *testing.T) {
	dir := t.TempDir()
	mediaPath := filepath.Join(dir, "movie.mkv")
	base := GetImagePath(mediaPath, "poster", "", "")

	first := serving(t, encodedImage(t, "jpeg"))
	asJPEG, err := DownloadImage(context.Background(), first.URL, base, MaxImageBytes)
	if err != nil {
		t.Fatalf("first download: %v", err)
	}

	second := serving(t, encodedImage(t, "png"))
	asPNG, err := DownloadImage(context.Background(), second.URL, base, MaxImageBytes)
	if err != nil {
		t.Fatalf("second download: %v", err)
	}
	if asPNG == asJPEG {
		t.Fatalf("both downloads landed on %q", asPNG)
	}
	if _, err := os.Stat(asJPEG); !os.IsNotExist(err) {
		t.Errorf("the replaced %q is still on disk", filepath.Base(asJPEG))
	}
	if got := FindImagePath(mediaPath, "poster", "", ""); got != asPNG {
		t.Errorf("the lookup answers %q, want the newly stored %q", got, asPNG)
	}
}

// The variant cache would key a partial file by mtime and serve half an image
func TestARefusedFormatLeavesNothingBehind(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "movie.poster.jpg")
	source := serving(t, []byte("this is not an image at all"))

	if written, err := DownloadImage(context.Background(), source.URL, base, MaxImageBytes); err == nil {
		t.Fatalf("a non-image was stored as %q, want a refusal", written)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("the refused download left %d files behind", len(entries))
	}
}

func TestImagePathWithExtKeepsTheSidecarType(t *testing.T) {
	if got := ImagePathWithExt("/x/cover.poster.jpg", ".png"); got != "/x/cover.poster.png" {
		t.Errorf("the sidecar type segment was lost: %q", got)
	}
	if got := ImagePathWithExt("/x/images/poster/name.jpg", ".webp"); got != "/x/images/poster/name.webp" {
		t.Errorf("a cached path came back as %q", got)
	}
}
