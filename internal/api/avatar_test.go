// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for profile picture uploads and who may change them

package api

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

var (
	avatarRed  = color.RGBA{R: 220, A: 255}
	avatarBlue = color.RGBA{B: 220, A: 255}
)

// One half red and the other blue, split left and right or top and bottom
func halves(width, height int, topAndBottom bool) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	first, second := image.Rect(0, 0, width/2, height), image.Rect(width/2, 0, width, height)
	if topAndBottom {
		first, second = image.Rect(0, 0, width, height/2), image.Rect(0, height/2, width, height)
	}
	draw.Draw(img, first, image.NewUniform(avatarRed), image.Point{}, draw.Src)
	draw.Draw(img, second, image.NewUniform(avatarBlue), image.Point{}, draw.Src)
	return img
}

func pngOf(t *testing.T, img image.Image) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// Adds the Exif segment a camera writes when the phone was held in the given orientation
func jpegWithOrientation(t *testing.T, img image.Image, orientation uint16) []byte {
	t.Helper()
	var plain bytes.Buffer
	if err := jpeg.Encode(&plain, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01")
	tiff = binary.BigEndian.AppendUint16(tiff, orientation)
	tiff = append(tiff, 0, 0, 0, 0, 0, 0)
	exif := append([]byte("Exif\x00\x00"), tiff...)
	segment := binary.BigEndian.AppendUint16([]byte{0xFF, 0xE1}, uint16(len(exif)+2))
	segment = append(segment, exif...)
	return append(append(append([]byte{}, plain.Bytes()[:2]...), segment...), plain.Bytes()[2:]...)
}

func isRed(c color.Color) bool {
	r, _, b, _ := c.RGBA()
	return r>>8 > 150 && b>>8 < 90
}

func isBlue(c color.Color) bool {
	r, _, b, _ := c.RGBA()
	return b>>8 > 150 && r>>8 < 90
}

func TestAProfilePictureBecomesAnUprightSquare(t *testing.T) {
	decode := func(t *testing.T, data []byte) image.Image {
		t.Helper()
		out, err := squareAvatar(data)
		if err != nil {
			t.Fatal(err)
		}
		img, format, err := image.Decode(bytes.NewReader(out))
		if err != nil || format != "jpeg" || img.Bounds().Dx() != avatarSize || img.Bounds().Dy() != avatarSize {
			t.Fatalf("output is %s %v, err %v, want a %d pixel square JPEG", format, img.Bounds(), err, avatarSize)
		}
		if bytes.Contains(out, []byte("Exif")) {
			t.Error("the output still carries the camera's metadata")
		}
		return img
	}
	t.Run("a wide picture keeps its middle", func(t *testing.T) {
		img := decode(t, pngOf(t, halves(800, 400, false)))
		if !isRed(img.At(60, 256)) || !isBlue(img.At(450, 256)) {
			t.Errorf("left %v right %v, want red and blue", img.At(60, 256), img.At(450, 256))
		}
	})
	t.Run("a photo taken with the phone on its side stands upright", func(t *testing.T) {
		img := decode(t, jpegWithOrientation(t, halves(400, 400, true), 6))
		if !isBlue(img.At(60, 256)) || !isRed(img.At(450, 256)) {
			t.Errorf("left %v right %v, want the top of the sensor picture on the right", img.At(60, 256), img.At(450, 256))
		}
	})
	t.Run("a photo taken upside down is turned around", func(t *testing.T) {
		img := decode(t, jpegWithOrientation(t, halves(400, 400, true), 3))
		if !isBlue(img.At(256, 60)) || !isRed(img.At(256, 450)) {
			t.Errorf("top %v bottom %v, want blue over red", img.At(256, 60), img.At(256, 450))
		}
	})
	t.Run("an upright photo stays as it is", func(t *testing.T) {
		img := decode(t, jpegWithOrientation(t, halves(400, 400, true), 1))
		if !isRed(img.At(256, 60)) || !isBlue(img.At(256, 450)) {
			t.Errorf("top %v bottom %v, want red over blue", img.At(256, 60), img.At(256, 450))
		}
	})
	t.Run("transparent parts turn white", func(t *testing.T) {
		img := decode(t, pngOf(t, image.NewRGBA(image.Rect(0, 0, 300, 300))))
		if r, g, b, _ := img.At(256, 256).RGBA(); r>>8 < 240 || g>>8 < 240 || b>>8 < 240 {
			t.Errorf("a transparent picture gave %v, want white", img.At(256, 256))
		}
	})
}

func TestAnUploadThatIsNoPictureIsRefused(t *testing.T) {
	var animation bytes.Buffer
	if err := gif.Encode(&animation, halves(40, 40, false), nil); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"text":    []byte("not a picture"),
		"an SVG":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"a GIF":   animation.Bytes(),
		"nothing": nil,
	}
	for name, data := range cases {
		if _, err := squareAvatar(data); err != errAvatarFormat {
			t.Errorf("%s: err = %v, want the format refusal", name, err)
		}
	}
}

// Every picture here is a whole, valid file of a few kilobytes that only its size keeps from being decoded
func TestAPictureLargerThanTheLimitsIsNotDecoded(t *testing.T) {
	cases := []struct {
		name    string
		picture image.Image
		want    error
	}{
		{"more pixels than the limit", image.NewGray(image.Rect(0, 0, 6400, 6400)), errAvatarPixels},
		{"one side above the limit", image.NewGray(image.Rect(0, 0, avatarMaxSide+1, 8)), errAvatarPixels},
		{"16 bits per channel count twice", image.NewGray16(image.Rect(0, 0, 4600, 4600)), errAvatarPixels},
		{"the same size with 8 bits fits", image.NewGray(image.Rect(0, 0, 4600, 4600)), nil},
		{"a side at the limit fits", image.NewGray(image.Rect(0, 0, avatarMaxSide, 8)), nil},
	}
	for _, tc := range cases {
		if _, err := squareAvatar(pngOf(t, tc.picture)); err != tc.want {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func (f *authzFixture) avatarRequest(t *testing.T, method, path, token string, kids bool, picture []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	contentType := "application/json"
	if picture != nil {
		form := multipart.NewWriter(&body)
		part, err := form.CreateFormFile("image", "me.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(picture); err != nil {
			t.Fatal(err)
		}
		if err := form.Close(); err != nil {
			t.Fatal(err)
		}
		contentType = form.FormDataContentType()
	}
	req := httptest.NewRequest(method, path, &body)
	req.Header.Set("Content-Type", contentType)
	if token != "" {
		if kids {
			token = f.kidsViewerToken
			req.Header.Set(deviceHeader, f.kidsDevice)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	f.server.router.ServeHTTP(recorder, req)
	return recorder
}

func avatarAddress(t *testing.T, recorder *httptest.ResponseRecorder) string {
	t.Helper()
	var answer struct {
		AvatarURL *string `json:"avatar_url"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
		t.Fatalf("answer %d %s: %v", recorder.Code, recorder.Body.String(), err)
	}
	if answer.AvatarURL == nil {
		return ""
	}
	return *answer.AvatarURL
}

func TestAnAccountSetsReplacesAndRemovesItsPicture(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.BrandingPath = t.TempDir()
	picture := pngOf(t, halves(300, 200, false))
	stored := func() []string {
		entries, _ := os.ReadDir(filepath.Join(f.server.config.BrandingPath, avatarDir))
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}

	uploaded := f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.viewerToken, false, picture)
	first := avatarAddress(t, uploaded)
	if uploaded.Code != http.StatusOK || !strings.HasPrefix(first, "/api/avatars/") {
		t.Fatalf("upload answered %d %s", uploaded.Code, uploaded.Body.String())
	}
	served := f.avatarRequest(t, http.MethodGet, first, "", false, nil)
	if served.Code != http.StatusOK || served.Header().Get("Content-Type") != "image/jpeg" || !strings.Contains(served.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("the picture answered %d as %q with %q, want a JPEG any cache may keep, without sign-in", served.Code, served.Header().Get("Content-Type"), served.Header().Get("Cache-Control"))
	}
	if got := avatarAddress(t, f.do(t, http.MethodGet, "/api/me/account", "", f.viewerToken, false)); got != first {
		t.Errorf("the account names %q, want %q", got, first)
	}
	if got := avatarAddress(t, f.do(t, http.MethodGet, "/api/me/account", "", f.adminToken, false)); got != "" {
		t.Errorf("another account names %q, want no picture", got)
	}
	var listed struct {
		Users []struct {
			ID        string  `json:"id"`
			AvatarURL *string `json:"avatar_url"`
		} `json:"users"`
	}
	if err := json.Unmarshal(f.do(t, http.MethodGet, "/api/admin/users", "", f.adminToken, false).Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	for _, user := range listed.Users {
		if want := user.ID == f.viewer.String(); (user.AvatarURL != nil) != want {
			t.Errorf("the admin list has a picture for %s: %v, want %v", user.ID, user.AvatarURL != nil, want)
		}
	}

	second := avatarAddress(t, f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.viewerToken, false, picture))
	if second == first || second == "" {
		t.Fatalf("the second upload is at %q, want a new address so no cache shows the old picture", second)
	}
	if code := f.avatarRequest(t, http.MethodGet, first, "", false, nil).Code; code != http.StatusNotFound {
		t.Errorf("the replaced picture answered %d, want 404", code)
	}
	if names := stored(); len(names) != 1 {
		t.Errorf("stored files = %v, want only the current picture", names)
	}

	if recorder := f.avatarRequest(t, http.MethodDelete, "/api/me/avatar", f.viewerToken, false, nil); recorder.Code != http.StatusOK || avatarAddress(t, recorder) != "" {
		t.Errorf("removal answered %d %s", recorder.Code, recorder.Body.String())
	}
	if names := stored(); len(names) != 0 {
		t.Errorf("stored files after removal = %v, want none", names)
	}
}

func TestAProfilePictureUploadKeepsItsLimits(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.BrandingPath = t.TempDir()
	picture := pngOf(t, halves(300, 200, false))
	cases := []struct {
		name    string
		token   string
		kids    bool
		picture []byte
		want    int
	}{
		{"without sign-in", "", false, picture, http.StatusUnauthorized},
		{"in kids mode", f.viewerToken, true, picture, http.StatusForbidden},
		{"a file that is no picture", f.viewerToken, false, []byte("<svg onload=alert(1)>"), http.StatusBadRequest},
		{"a picture above the JSON cap reaches the handler", f.viewerToken, false, append(append([]byte{}, picture...), make([]byte, 2<<20)...), http.StatusOK},
		{"a file above the limit", f.viewerToken, false, make([]byte, avatarMax+(1<<20)), http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		if recorder := f.avatarRequest(t, http.MethodPost, "/api/me/avatar", tc.token, tc.kids, tc.picture); recorder.Code != tc.want {
			t.Errorf("%s answered %d, want %d: %.200s", tc.name, recorder.Code, tc.want, recorder.Body.String())
		}
	}
	if recorder := f.avatarRequest(t, http.MethodDelete, "/api/me/avatar", f.viewerToken, true, nil); recorder.Code != http.StatusForbidden {
		t.Errorf("removal in kids mode answered %d, want 403", recorder.Code)
	}
	for _, path := range []string{"/api/avatars/..%2F..%2Fsecret.jpg", "/api/avatars/logo.png", "/api/avatars/" + strings.Repeat("a", 32) + ".jpg"} {
		if code := f.avatarRequest(t, http.MethodGet, path, "", false, nil).Code; code != http.StatusNotFound {
			t.Errorf("%s answered %d, want 404", path, code)
		}
	}
}

func TestAnAdminRemovesAPictureAndADeletedAccountTakesItsFileAlong(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.BrandingPath = t.TempDir()
	picture := pngOf(t, halves(300, 200, false))
	upload := func() string {
		t.Helper()
		address := avatarAddress(t, f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.viewerToken, false, picture))
		if address == "" {
			t.Fatal("the upload gave no address")
		}
		return address
	}
	gone := func(address string) bool {
		return f.avatarRequest(t, http.MethodGet, address, "", false, nil).Code == http.StatusNotFound
	}

	address := upload()
	path := "/api/admin/users/" + f.viewer.String() + "/avatar"
	if code := f.avatarRequest(t, http.MethodDelete, path, f.viewerToken, false, nil).Code; code != http.StatusForbidden {
		t.Errorf("a plain account removing a picture through the admin route answered %d, want 403", code)
	}
	if gone(address) {
		t.Fatal("the refused removal took the picture")
	}
	if code := f.avatarRequest(t, http.MethodDelete, path, f.adminToken, false, nil).Code; code != http.StatusOK || !gone(address) {
		t.Errorf("the admin removal answered %d, picture gone: %v", code, gone(address))
	}
	if code := f.avatarRequest(t, http.MethodDelete, "/api/admin/users/00000000-0000-4000-8000-000000000000/avatar", f.adminToken, false, nil).Code; code != http.StatusNotFound {
		t.Errorf("removing the picture of an unknown account answered %d, want 404", code)
	}

	address = upload()
	if recorder := f.do(t, http.MethodDelete, "/api/admin/users/"+f.viewer.String(), "", f.adminToken, false); recorder.Code != http.StatusOK {
		t.Fatalf("deleting the account answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if !gone(address) {
		t.Error("the picture of a deleted account is still served")
	}
}

func TestAnAccountThatDeletesItselfTakesItsPictureAlong(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.BrandingPath = t.TempDir()
	hash, err := bcrypt.GenerateFromPassword([]byte("a long enough password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.viewer, string(hash))
	address := avatarAddress(t, f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.viewerToken, false, pngOf(t, halves(300, 200, false))))
	if address == "" {
		t.Fatal("the upload gave no address")
	}
	if recorder := f.do(t, http.MethodDelete, "/api/me/account", `{"password":"a long enough password"}`, f.viewerToken, false); recorder.Code != http.StatusOK {
		t.Fatalf("deleting the own account answered %d: %s", recorder.Code, recorder.Body.String())
	}
	if code := f.avatarRequest(t, http.MethodGet, address, "", false, nil).Code; code != http.StatusNotFound {
		t.Errorf("the picture of the deleted account answered %d, want 404", code)
	}
}

func TestProfilePictureUploadsAreLimitedPerAccount(t *testing.T) {
	f := newAuthzFixture(t)
	f.server.config.BrandingPath = t.TempDir()
	picture := pngOf(t, halves(64, 64, false))
	for attempt := 1; attempt <= 10; attempt++ {
		if code := f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.viewerToken, false, picture).Code; code != http.StatusOK {
			t.Fatalf("upload %d answered %d, want 200", attempt, code)
		}
	}
	if code := f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.viewerToken, false, picture).Code; code != http.StatusTooManyRequests {
		t.Errorf("the eleventh upload within a minute answered %d, want 429", code)
	}
	if code := f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.adminToken, false, picture).Code; code != http.StatusOK {
		t.Errorf("another account answered %d while the first one is limited, want 200", code)
	}
}

func TestAStoragePathNeverReachesTheAccountThatUploads(t *testing.T) {
	f := newAuthzFixture(t)
	blocked := filepath.Join(t.TempDir(), "branding")
	if err := os.WriteFile(blocked, []byte("a file where the directory should be"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.server.config.BrandingPath = blocked
	recorder := f.avatarRequest(t, http.MethodPost, "/api/me/avatar", f.viewerToken, false, pngOf(t, halves(64, 64, false)))
	if recorder.Code != http.StatusInternalServerError || strings.Contains(recorder.Body.String(), blocked) || !strings.Contains(recorder.Body.String(), "Could not save the picture") {
		t.Errorf("a server that cannot store the picture answered %d %s", recorder.Code, recorder.Body.String())
	}
}
