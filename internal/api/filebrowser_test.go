// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests the file-browser path jailing against traversal and symlink escapes

package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/getmatinee/matinee-server/internal/config"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

func newFileBrowserTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "movies", "Some Movie"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "movies", "Some Movie", "movie.nfo"), []byte("<movie><title>x</title></movie>"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Server{config: &config.Config{MediaPath: root}}, root
}

func TestResolveJailedPathTraversal(t *testing.T) {
	s, root := newFileBrowserTestServer(t)

	if _, _, err := s.resolveJailedPath("../../etc"); err == nil {
		t.Fatal("expected traversal to be rejected")
	}
	if _, _, err := s.resolveJailedPath("movies/../../etc"); err == nil {
		t.Fatal("expected nested traversal to be rejected")
	}

	resolved, rel, err := s.resolveJailedPath("movies/Some Movie")
	if err != nil {
		t.Fatalf("expected valid path to resolve, got %v", err)
	}
	wantRoot, _ := filepath.EvalSymlinks(root)
	if !mediapath.Within(wantRoot, resolved) {
		t.Fatalf("resolved path %q escaped root %q", resolved, wantRoot)
	}
	if rel != filepath.Join("movies", "Some Movie") {
		t.Fatalf("unexpected relative path %q", rel)
	}

	_, rel, err = s.resolveJailedPath("")
	if err != nil || rel != "" {
		t.Fatalf("root resolution failed: rel=%q err=%v", rel, err)
	}
}

func TestResolveJailedPathSymlinkEscape(t *testing.T) {
	s, root := newFileBrowserTestServer(t)

	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "secret-link.txt")); err != nil {
		t.Fatal(err)
	}

	if _, _, err := s.resolveJailedPath("escape"); err == nil {
		t.Fatal("expected symlinked-directory escape to be rejected")
	}
	if _, _, err := s.resolveJailedPath("escape/secret.txt"); err == nil {
		t.Fatal("expected file access through symlinked directory to be rejected")
	}
	if _, _, err := s.resolveJailedPath("secret-link.txt"); err == nil {
		t.Fatal("expected symlinked-file escape to be rejected")
	}

	target, rel, err := s.resolveJailedPathNoFollow("secret-link.txt")
	if err != nil {
		t.Fatalf("expected NoFollow to address the link itself, got %v", err)
	}
	if rel != "secret-link.txt" {
		t.Fatalf("unexpected relative path %q", rel)
	}
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected %q to be the symlink entry, err=%v", target, err)
	}
	if _, _, err := s.resolveJailedPathNoFollow("../outside"); err == nil {
		t.Fatal("expected NoFollow traversal to be rejected")
	}
	if _, _, err := s.resolveJailedPathNoFollow("escape/secret.txt"); err == nil {
		t.Fatal("expected NoFollow parent symlink escape to be rejected")
	}
}

// The library folder picker asks for directories only and stores paths under the absolute root it is told
func TestTheFolderPickerListingHoldsDirectoriesAndTheRoot(t *testing.T) {
	s, root := newFileBrowserTestServer(t)
	if err := os.WriteFile(filepath.Join(root, "movies", "loose.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("GET", "/api/admin/files?path=movies&dirs=1", nil)
	s.browseFiles(c)

	var body struct {
		Root    string      `json:"root"`
		Entries []fileEntry `json:"entries"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("%d %s", recorder.Code, recorder.Body.String())
	}
	if body.Root != root {
		t.Errorf("root = %q, want %q", body.Root, root)
	}
	if len(body.Entries) != 1 || body.Entries[0].Name != "Some Movie" || !body.Entries[0].IsDir {
		t.Errorf("entries = %+v, want only the Some Movie directory", body.Entries)
	}
}

func TestFileDeleteTakesTheDirectoryPasswordOfADirectoryAdmin(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	target := filepath.Join(root, "old.mkv")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	(&fakeDirectory{users: map[string]plugins.Identity{"diradmin": {ID: "guid-diradmin", Username: "diradmin"}}, password: "directory-pass"}).register(t)
	admin := uuid.New()
	f.exec(`INSERT INTO users (id, username, email, password_hash, is_admin, auth_provider, auth_external_id) VALUES ($1, 'diradmin', 'diradmin@example.test', 'x', TRUE, 'test-directory', 'guid-diradmin')`, admin)
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM users WHERE id = $1`, admin) })
	token := issueTestSession(t, f.server, admin, "diradmin", true, "").Token

	if rec := f.do(t, http.MethodDelete, "/api/admin/files", `{"path":"old.mkv","password":"wrong"}`, token, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("a wrong password answered %d, want 401", rec.Code)
	}
	if rec := f.do(t, http.MethodDelete, "/api/admin/files", `{"path":"old.mkv","password":"directory-pass"}`, token, false); rec.Code != http.StatusOK {
		t.Fatalf("the directory password answered %d: %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("the file survived the delete: %v", err)
	}
}

// Deleting the folder of a library would take every title in it, so only what is inside can go
func TestDeletingTheFolderOfALibraryIsRefused(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	library := f.seedLibrary(t, true)
	f.exec(`INSERT INTO library_paths (library_id, path) VALUES ($1, '/video/movies')`, library)
	for _, folder := range []string{"video/movies/Heat (1995)", "loose"} {
		if err := os.MkdirAll(filepath.Join(root, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := bcrypt.GenerateFromPassword([]byte("admin-pass"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET password_hash = $2 WHERE id = $1`, f.admin, string(hash))
	for _, c := range []struct {
		path   string
		status int
	}{
		{"video/movies", http.StatusConflict},
		{"video", http.StatusConflict},
		{"video/movies/Heat (1995)", http.StatusOK},
		{"loose", http.StatusOK},
	} {
		rec := f.do(t, http.MethodDelete, "/api/admin/files", fmt.Sprintf(`{"path":%q,"password":"admin-pass"}`, c.path), f.adminToken, false)
		if rec.Code != c.status {
			t.Errorf("deleting %s answered %d, want %d: %s", c.path, rec.Code, c.status, rec.Body)
		}
		if _, err := os.Stat(filepath.Join(root, c.path)); (err == nil) != (c.status == http.StatusConflict) {
			t.Errorf("after deleting %s: %v", c.path, err)
		}
	}
}

// Admins paste what a log, a share or the host shows, so the folder must be found without knowing how the server names its root
func TestATypedPathOpensItsFolderUnderTheMediaRoot(t *testing.T) {
	s, root := newFileBrowserTestServer(t)
	if err := os.MkdirAll(filepath.Join(filepath.Dir(root), "outside"), 0o755); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name, typed, folder, file string
		status                    int
	}{
		{name: "a folder below the root", typed: "movies/Some Movie", folder: "movies/Some Movie", status: http.StatusOK},
		{name: "a file answers its folder and its name", typed: "movies/Some Movie/movie.nfo", folder: "movies/Some Movie", file: "movie.nfo", status: http.StatusOK},
		{name: "the server's own absolute path", typed: root + "/movies/Some Movie/movie.nfo", folder: "movies/Some Movie", file: "movie.nfo", status: http.StatusOK},
		{name: "a host path that names the root differently", typed: "/srv/nas/video/movies/Some Movie", folder: "movies/Some Movie", status: http.StatusOK},
		{name: "a share path with backslashes and quotes", typed: `"\\nas\video\movies\Some Movie\movie.nfo"`, folder: "movies/Some Movie", file: "movie.nfo", status: http.StatusOK},
		{name: "an empty path is the root", typed: "", folder: "", status: http.StatusOK},
		{name: "a path that exists nowhere", typed: "movies/Other Movie", status: http.StatusNotFound},
		{name: "a climb out of the root", typed: "../outside", status: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(recorder)
			c.Request = httptest.NewRequest("GET", "/api/admin/files/locate", nil)
			query := c.Request.URL.Query()
			query.Set("path", tc.typed)
			c.Request.URL.RawQuery = query.Encode()
			s.locateFile(c)

			var body struct {
				Path string `json:"path"`
				File string `json:"file"`
			}
			_ = json.Unmarshal(recorder.Body.Bytes(), &body)
			if recorder.Code != tc.status || body.Path != tc.folder || body.File != tc.file {
				t.Errorf("locate answered %d with folder %q and file %q, want %d, %q and %q", recorder.Code, body.Path, body.File, tc.status, tc.folder, tc.file)
			}
		})
	}
}

func TestAListedFileNamesTheTitleItBelongsTo(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	folder := filepath.Join(root, "movies", "Heat (1995)")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Heat (1995).mkv", "Heat (1995).nfo"} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	libraryID := f.seedLibrary(t, false)
	mediaID := uuid.New()
	f.exec(`INSERT INTO media (id, library_id, title, media_type) VALUES ($1, $2, 'Heat', 'movie')`, mediaID, libraryID)
	f.exec(`INSERT INTO media_files (media_id, file_path) VALUES ($1, 'movies/Heat (1995)/Heat (1995).mkv')`, mediaID)

	rec := f.do(t, http.MethodGet, "/api/admin/files?path=movies/Heat%20(1995)", "", f.adminToken, false)
	var body struct {
		Entries []fileEntry `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || len(body.Entries) != 2 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	for _, entry := range body.Entries {
		want := fileEntry{}
		if entry.Name == "Heat (1995).mkv" {
			want = fileEntry{MediaID: mediaID.String(), MediaType: "movie", MediaTitle: "Heat"}
		}
		if entry.MediaID != want.MediaID || entry.MediaType != want.MediaType || entry.MediaTitle != want.MediaTitle {
			t.Errorf("%s names title %q %q %q, want %q %q %q", entry.Name, entry.MediaID, entry.MediaType, entry.MediaTitle, want.MediaID, want.MediaType, want.MediaTitle)
		}
	}
}

func TestADownloadLinkOpensOneFileForALiveAdmin(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	if err := os.WriteFile(filepath.Join(root, "notes.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "folder"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := func(t *testing.T, body, token string) (int, string) {
		t.Helper()
		rec := f.do(t, http.MethodPost, "/api/admin/files/download-link", body, token, false)
		var answer struct {
			Token string `json:"token"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &answer)
		return rec.Code, answer.Token
	}
	download := func(token string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.server.router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/files/download?token="+token, nil))
		return rec
	}

	for name, body := range map[string]string{"a folder": `{"path":"folder"}`, "a path outside the root": `{"path":"../outside"}`, "a missing file": `{"path":"gone.txt"}`} {
		if code, token := link(t, body, f.adminToken); code == http.StatusOK || token != "" {
			t.Errorf("%s got a link, status %d", name, code)
		}
	}
	if code, _ := link(t, `{"path":"notes.txt"}`, f.viewerToken); code != http.StatusForbidden {
		t.Errorf("a plain user asking for a link answered %d, want 403", code)
	}

	code, token := link(t, `{"path":"notes.txt"}`, f.adminToken)
	if code != http.StatusOK || token == "" {
		t.Fatalf("the link answered %d", code)
	}
	rec := download(token)
	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Fatalf("the download answered %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Disposition"); got != "attachment; filename=notes.txt" {
		t.Errorf("Content-Disposition = %q", got)
	}

	if _, _, ok := f.server.sessionTokenUser(token); ok {
		t.Error("a download link passed as a session")
	}
	if _, ok := f.server.assetTokenViewer(token); ok {
		t.Error("a download link passed as an asset token")
	}
	for name, other := range map[string]string{"a session token": f.adminToken, "no token": ""} {
		if rec := download(other); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s downloaded with status %d", name, rec.Code)
		}
	}

	f.exec(`UPDATE users SET is_admin = FALSE WHERE id = $1`, f.admin)
	if rec := download(token); rec.Code != http.StatusUnauthorized {
		t.Errorf("a demoted admin's link still answered %d", rec.Code)
	}
}

func TestRenamingAnEntryOfTheMediaFolder(t *testing.T) {
	f := newAuthzFixture(t)
	root := t.TempDir()
	f.server.config.MediaPath = root
	deps := f.server.scannerDeps()
	deps.BroadcastJobByID = func(uuid.UUID) {}
	f.server.jobs = scanner.New(deps)
	libraryID := f.seedLibrary(t, false)
	f.exec(`INSERT INTO library_paths (id, library_id, path) VALUES ($1, $2, '/video/movies')`, uuid.New(), libraryID)
	for _, folder := range []string{"video/movies/Heat (1995)", "video/movies/Taken", "loose"} {
		if err := os.MkdirAll(filepath.Join(root, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"video/movies/Heat (1995)/heat.mkv", "video/movies/Heat (1995)/heat.nfo", "loose/a.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cases := []struct {
		name, path, to string
		status         int
		code           string
		at, scan       string
	}{
		{name: "a file keeps its folder and scans it", path: "video/movies/Heat (1995)/heat.mkv", to: " Heat.mkv ", status: http.StatusOK, at: "video/movies/Heat (1995)/Heat.mkv", scan: `["video/movies/Heat (1995)"]`},
		{name: "a folder scans both names", path: "video/movies/Heat (1995)", to: "Heat", status: http.StatusOK, at: "video/movies/Heat", scan: `["video/movies/Heat","video/movies/Heat (1995)"]`},
		{name: "a file outside of every library starts no scan", path: "loose/a.txt", to: "b.txt", status: http.StatusOK, at: "loose/b.txt"},
		{name: "the same name changes nothing", path: "loose/b.txt", to: "b.txt", status: http.StatusOK, at: "loose/b.txt"},
		{name: "a taken name is never replaced", path: "video/movies/Heat", to: "Taken", status: http.StatusConflict, code: ErrFileNameTaken, at: "video/movies/Heat"},
		{name: "a taken file name is never replaced", path: "video/movies/Heat/Heat.mkv", to: "heat.nfo", status: http.StatusConflict, code: ErrFileNameTaken, at: "video/movies/Heat/Heat.mkv"},
		{name: "the folder of a library stays", path: "video/movies", to: "films", status: http.StatusConflict, code: ErrLibraryFolder, at: "video/movies"},
		{name: "a folder above a library stays", path: "video", to: "films", status: http.StatusConflict, code: ErrLibraryFolder, at: "video/movies"},
		{name: "a name is no path", path: "loose/b.txt", to: "../b.txt", status: http.StatusBadRequest, code: ErrFileNameInvalid, at: "loose/b.txt"},
		{name: "a backslash is refused for shares", path: "loose/b.txt", to: `c\b.txt`, status: http.StatusBadRequest, code: ErrFileNameInvalid, at: "loose/b.txt"},
		{name: "a hidden name would leave the listing", path: "loose/b.txt", to: ".b.txt", status: http.StatusBadRequest, code: ErrFileNameInvalid, at: "loose/b.txt"},
		{name: "an empty name", path: "loose/b.txt", to: "  ", status: http.StatusBadRequest, code: ErrFileNameInvalid, at: "loose/b.txt"},
		{name: "a line break", path: "loose/b.txt", to: "b\n.txt", status: http.StatusBadRequest, code: ErrFileNameInvalid, at: "loose/b.txt"},
		{name: "the media folder itself", path: "", to: "media", status: http.StatusBadRequest, at: "loose/b.txt"},
		{name: "a climb out of the media folder", path: "../outside", to: "inside", status: http.StatusBadRequest, at: "loose/b.txt"},
		{name: "an entry that is gone", path: "loose/gone.txt", to: "back.txt", status: http.StatusNotFound, at: "loose/b.txt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.exec(`DELETE FROM library_jobs WHERE library_id = $1`, libraryID)
			body, err := json.Marshal(map[string]string{"path": tc.path, "name": tc.to})
			if err != nil {
				t.Fatal(err)
			}
			rec := f.do(t, http.MethodPatch, "/api/admin/files", string(body), f.adminToken, false)
			var answer struct {
				Path string `json:"path"`
				Code string `json:"code"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &answer)
			if rec.Code != tc.status || answer.Code != tc.code {
				t.Fatalf("answered %d %s", rec.Code, rec.Body)
			}
			if _, err := os.Stat(filepath.Join(root, tc.at)); err != nil {
				t.Errorf("%s is not there: %v", tc.at, err)
			}
			if tc.status == http.StatusOK && answer.Path != tc.at {
				t.Errorf("the new path is %q, want %q", answer.Path, tc.at)
			}
			var payload string
			_ = f.db.QueryRow(`SELECT payload FROM library_jobs WHERE library_id = $1`, libraryID).Scan(&payload)
			var job struct {
				Paths json.RawMessage `json:"paths"`
			}
			_ = json.Unmarshal([]byte(payload), &job)
			var scanned bytes.Buffer
			_ = json.Compact(&scanned, job.Paths)
			if scanned.String() != tc.scan {
				t.Errorf("the scan covers %s, want %s", scanned.String(), tc.scan)
			}
		})
	}
	if rec := f.do(t, http.MethodPatch, "/api/admin/files", `{"path":"loose/b.txt","name":"c.txt"}`, f.viewerToken, false); rec.Code != http.StatusForbidden {
		t.Errorf("a plain user renamed with status %d", rec.Code)
	}
}
