// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Admin file browser jailed to the media root, with listing, preview, renaming, delete stats and password-verified delete

package api

import (
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/logbuffer"
	"github.com/getmatinee/matinee-server/internal/mediapath"
	"github.com/getmatinee/matinee-server/internal/scanner"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

var errPathOutsideRoot = errors.New("path outside media root")

// Keeps the delete endpoint from becoming a way to brute-force an admin password
var fileDeleteLimiter = newRateLimiter(5, time.Minute)

// The fully symlink-resolved result must still live inside the media root
func (s *Server) resolveJailedPath(requested string) (string, string, error) {
	base, err := filepath.EvalSymlinks(filepath.Clean(s.config.MediaPath))
	if err != nil {
		return "", "", err
	}
	requested = strings.TrimSpace(requested)
	target := filepath.Clean(filepath.Join(base, requested))
	if !mediapath.Within(base, target) {
		return "", "", errPathOutsideRoot
	}
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", "", err
	}
	if !mediapath.Within(base, resolved) {
		return "", "", errPathOutsideRoot
	}
	rel, err := filepath.Rel(base, resolved)
	if err != nil || rel == "." {
		rel = ""
	}
	return resolved, rel, nil
}

// The final element is not followed, so delete removes the link itself. Parents are still resolved and jail-checked
func (s *Server) resolveJailedPathNoFollow(requested string) (string, string, error) {
	base, err := filepath.EvalSymlinks(filepath.Clean(s.config.MediaPath))
	if err != nil {
		return "", "", err
	}
	requested = strings.TrimSpace(requested)
	target := filepath.Clean(filepath.Join(base, requested))
	if !mediapath.Within(base, target) {
		return "", "", errPathOutsideRoot
	}
	if target == base {
		return base, "", nil
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(target))
	if err != nil {
		return "", "", err
	}
	if !mediapath.Within(base, parent) {
		return "", "", errPathOutsideRoot
	}
	final := filepath.Join(parent, filepath.Base(target))
	rel, err := filepath.Rel(base, final)
	if err != nil || rel == "." {
		rel = ""
	}
	return final, rel, nil
}

type fileEntry struct {
	Name       string `json:"name"`
	IsDir      bool   `json:"is_dir"`
	Size       int64  `json:"size,omitempty"`
	Mode       string `json:"mode,omitempty"`
	ModTime    string `json:"mod_time,omitempty"`
	BirthTime  string `json:"birth_time,omitempty"`
	Owner      string `json:"owner,omitempty"`
	Group      string `json:"group,omitempty"`
	MediaID    string `json:"media_id,omitempty"`
	MediaType  string `json:"media_type,omitempty"`
	MediaTitle string `json:"media_title,omitempty"`
}

const titleLinkChunk = 400

// Names the title each listed file belongs to. File paths are stored relative to the media root with forward slashes
func (s *Server) linkListedTitles(folder string, files []fileEntry) error {
	byPath := map[string]int{}
	paths := []any{}
	for i, file := range files {
		if file.IsDir {
			continue
		}
		stored := filepath.ToSlash(filepath.Join(folder, file.Name))
		byPath[stored] = i
		paths = append(paths, stored)
	}
	for start := 0; start < len(paths); start += titleLinkChunk {
		chunk := paths[start:min(start+titleLinkChunk, len(paths))]
		marks := make([]string, len(chunk))
		for i := range chunk {
			marks[i] = fmt.Sprintf("$%d", i+1)
		}
		rows, err := s.db.Query(`
			SELECT mf.file_path, m.id, m.media_type, m.title
			FROM media_files mf
			JOIN media m ON m.id = mf.media_id
			WHERE mf.file_path IN (`+strings.Join(marks, ",")+`)`, chunk...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var stored, id, mediaType, title string
			if err := rows.Scan(&stored, &id, &mediaType, &title); err != nil {
				rows.Close()
				return err
			}
			if i, ok := byPath[stored]; ok {
				files[i].MediaID, files[i].MediaType, files[i].MediaTitle = id, mediaType, title
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// dirs=1 lists directories only for the library folder picker, and root is the absolute media root it stores paths under
func (s *Server) browseFiles(c *gin.Context) {
	dirsOnly := c.Query("dirs") == "1"
	target, relative, err := s.resolveJailedPath(c.Query("path"))
	if err != nil {
		if errors.Is(err, errPathOutsideRoot) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Path outside media root"})
		} else {
			c.JSON(http.StatusNotFound, gin.H{"error": "Directory not readable"})
		}
		return
	}

	entries, err := os.ReadDir(target)
	if errors.Is(err, fs.ErrPermission) {
		c.JSON(http.StatusForbidden, gin.H{"error": fsdiag.ReadError("read directory", target, err)})
		return
	}
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Directory not readable"})
		return
	}

	names := ownerNameCache{}
	files := []fileEntry{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || (dirsOnly && !entry.IsDir()) {
			continue
		}
		item := fileEntry{Name: entry.Name(), IsDir: entry.IsDir()}
		full := filepath.Join(target, entry.Name())
		// Lstat so symlinks are described as symlinks instead of their targets
		if info, infoErr := os.Lstat(full); infoErr == nil {
			if !entry.IsDir() {
				item.Size = info.Size()
			}
			item.Mode = info.Mode().String()
			item.ModTime = info.ModTime().UTC().Format(time.RFC3339)
			item.Owner, item.Group = names.lookup(info)
		}
		if btime, ok := fileBirthTime(full); ok {
			item.BirthTime = btime.UTC().Format(time.RFC3339)
		}
		files = append(files, item)
	}
	if !dirsOnly {
		if err := s.linkListedTitles(relative, files); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load titles"})
			return
		}
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i].IsDir != files[j].IsDir {
			return files[i].IsDir
		}
		return strings.ToLower(files[i].Name) < strings.ToLower(files[j].Name)
	})

	c.JSON(http.StatusOK, gin.H{"path": relative, "root": filepath.Clean(s.config.MediaPath), "entries": files})
}

// Paths copied from the host or a share start differently, so every shorter tail is tried as well
func locateCandidates(typed, root string) []string {
	typed = strings.Trim(strings.TrimSpace(typed), `"'`)
	cleaned := strings.TrimPrefix(path.Clean("/"+strings.ReplaceAll(typed, `\`, "/")), "/")
	candidates := []string{}
	if below, ok := strings.CutPrefix("/"+cleaned+"/", filepath.ToSlash(filepath.Clean(root))+"/"); ok {
		candidates = append(candidates, strings.Trim(below, "/"))
	}
	parts := strings.Split(cleaned, "/")
	for i := range parts {
		candidates = append(candidates, strings.Join(parts[i:], "/"))
	}
	return candidates
}

// Answers the folder to open for a typed or pasted path, and for a file its folder with the file name
func (s *Server) locateFile(c *gin.Context) {
	for _, candidate := range locateCandidates(c.Query("path"), s.config.MediaPath) {
		target, relative, err := s.resolveJailedPath(candidate)
		if err != nil {
			continue
		}
		info, err := os.Stat(target)
		if err != nil {
			continue
		}
		if info.IsDir() {
			c.JSON(http.StatusOK, gin.H{"path": filepath.ToSlash(relative), "file": ""})
			return
		}
		folder := filepath.ToSlash(filepath.Dir(relative))
		if folder == "." {
			folder = ""
		}
		c.JSON(http.StatusOK, gin.H{"path": folder, "file": filepath.Base(relative)})
		return
	}
	c.JSON(http.StatusNotFound, gin.H{"error": "Path not found"})
}

const (
	previewTextMaxBytes  = 2 << 20
	previewImageMaxBytes = 20 << 20
)

var previewImageTypes = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".gif":  "image/gif",
}

var previewTextExts = map[string]bool{
	".nfo":  true,
	".xml":  true,
	".srt":  true,
	".vtt":  true,
	".ass":  true,
	".lrc":  true,
	".txt":  true,
	".json": true,
	".log":  true,
	".md":   true,
	".yaml": true,
	".yml":  true,
}

// Text is always served as text/plain so a crafted file can never execute in the browser
func (s *Server) previewFile(c *gin.Context) {
	target, _, err := s.resolveJailedPath(c.Query("path"))
	if err != nil {
		if errors.Is(err, errPathOutsideRoot) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Path outside media root"})
		} else {
			c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		}
		return
	}

	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Not a regular file"})
		return
	}

	ext := strings.ToLower(filepath.Ext(target))
	imageType, isImage := previewImageTypes[ext]
	isText := previewTextExts[ext]
	switch {
	case isImage:
		if info.Size() > previewImageMaxBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "File too large for preview"})
			return
		}
		c.Header("Content-Type", imageType)
	case isText:
		if info.Size() > previewTextMaxBytes {
			c.JSON(http.StatusRequestEntityTooLarge, gin.H{"error": "File too large for preview"})
			return
		}
		c.Header("Content-Type", "text/plain; charset=utf-8")
	default:
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "Preview not supported"})
		return
	}
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Disposition", fmt.Sprintf("inline; filename=%q", filepath.Base(target)))

	f, err := os.Open(target)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not readable"})
		return
	}
	defer f.Close()
	http.ServeContent(c.Writer, c.Request, "", info.ModTime(), f)
}

const fileLinkLifetime = time.Minute

// Names one file, so a download link that leaks opens nothing else and dies with the credential it came from
type fileLinkClaims struct {
	UserID        string `json:"user_id"`
	Purpose       string `json:"purpose"`
	Path          string `json:"path"`
	AuthSessionID string `json:"auth_session_id,omitempty"`
	DeviceTokenID string `json:"device_token_id,omitempty"`
	jwt.RegisteredClaims
}

// Browsers send no session header with a download they start themselves, so the link carries a token for this one file
func (s *Server) issueFileDownloadLink(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if !bindJSON(c, &req) {
		return
	}
	target, relative, err := s.resolveJailedPath(req.Path)
	if err != nil {
		if errors.Is(err, errPathOutsideRoot) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Path outside media root"})
		} else {
			c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		}
		return
	}
	if info, err := os.Stat(target); err != nil || !info.Mode().IsRegular() {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Not a regular file"})
		return
	}
	claims := fileLinkClaims{
		UserID:        userID.String(),
		Purpose:       tokenPurposeFile,
		Path:          relative,
		AuthSessionID: c.GetString("session_id"),
		DeviceTokenID: c.GetString("device_token_id"),
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(fileLinkLifetime)),
			IssuedAt:  jwt.NewNumericDate(time.Now()),
		},
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(s.config.JWTSecret))
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not sign token"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"token": token})
}

// The account is read again, so a link issued to an admin who was demoted or locked since opens nothing
func (s *Server) fileLinkPath(token string) (string, bool) {
	claims := &fileLinkClaims{}
	if !s.parseJWT(token, claims) || claims.Purpose != tokenPurposeFile {
		return "", false
	}
	userID, err := uuid.Parse(claims.UserID)
	if err != nil || !s.credentialLive(claims.UserID, claims.AuthSessionID, claims.DeviceTokenID) {
		return "", false
	}
	var admin, locked bool
	if err := s.db.QueryRow(`SELECT is_admin, locked FROM users WHERE id = $1`, userID).Scan(&admin, &locked); err != nil || !admin || locked {
		return "", false
	}
	return claims.Path, true
}

func (s *Server) downloadFile(c *gin.Context) {
	relative, ok := s.fileLinkPath(c.Query("token"))
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid token"})
		return
	}
	target, _, err := s.resolveJailedPath(relative)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}
	f, err := os.Open(target)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not readable"})
		return
	}
	defer f.Close()
	c.Header("Content-Type", "application/octet-stream")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(target)}))
	http.ServeContent(c.Writer, c.Request, "", info.ModTime(), f)
}

const statFileMaxItems = 10000

func (s *Server) statFile(c *gin.Context) {
	target, _, err := s.resolveJailedPath(c.Query("path"))
	if err != nil {
		if errors.Is(err, errPathOutsideRoot) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Path outside media root"})
		} else {
			c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		}
		return
	}

	info, err := os.Lstat(target)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}
	if !info.IsDir() {
		c.JSON(http.StatusOK, gin.H{"is_dir": false, "items": 1, "total_size": info.Size(), "items_truncated": false})
		return
	}

	var items int
	var totalSize int64
	truncated := false
	_ = filepath.WalkDir(target, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if path == target {
			return nil
		}
		items++
		if items > statFileMaxItems {
			truncated = true
			return fs.SkipAll
		}
		if !d.IsDir() {
			if fi, infoErr := d.Info(); infoErr == nil {
				totalSize += fi.Size()
			}
		}
		return nil
	})
	if truncated {
		items = statFileMaxItems
	}
	c.JSON(http.StatusOK, gin.H{"is_dir": true, "items": items, "total_size": totalSize, "items_truncated": truncated})
}

const fileNameMaxBytes = 255

// Hidden names are refused because the listing leaves them out, so the entry would vanish from the browser
func validFileName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") || len(name) > fileNameMaxBytes || strings.ContainsAny(name, `/\`) {
		return false
	}
	return !strings.ContainsFunc(name, unicode.IsControl)
}

// Names the library whose folder is the given one or lies below it, since renaming it would leave the library without its files
func (s *Server) libraryRootedIn(folder string) (string, error) {
	rows, err := s.db.Query(`SELECT l.name, lp.path FROM library_paths lp JOIN libraries l ON l.id = lp.library_id`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	found := ""
	for rows.Next() {
		var name, path string
		if err := rows.Scan(&name, &path); err != nil {
			return "", err
		}
		root := filepath.Clean(mediapath.Resolve(s.config.MediaPath, path))
		if resolved, err := filepath.EvalSymlinks(root); err == nil {
			root = resolved
		}
		if mediapath.Within(folder, root) {
			found = name
		}
	}
	return found, rows.Err()
}

// Answers the request when a library names this folder or one below it
func (s *Server) refusedLibraryFolder(c *gin.Context, folder string) bool {
	library, err := s.libraryRootedIn(folder)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load libraries"})
		return true
	}
	if library != "" {
		jsonError(c, http.StatusConflict, ErrLibraryFolder, fmt.Sprintf("The folder belongs to the library %q", library))
	}
	return library != ""
}

// The rename of a cataloged file or folder is followed by a scan, which keeps the watch history on the new path
func (s *Server) renameFile(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}
	var req struct {
		Path string `json:"path"`
		Name string `json:"name"`
	}
	if !bindJSON(c, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validFileName(name) {
		jsonError(c, http.StatusBadRequest, ErrFileNameInvalid, "Invalid name")
		return
	}
	target, relative, err := s.resolveJailedPathNoFollow(req.Path)
	if errors.Is(err, errPathOutsideRoot) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Path outside media root"})
		return
	}
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}
	if relative == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Cannot rename the media root"})
		return
	}
	info, err := os.Lstat(target)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}
	if info.IsDir() && s.refusedLibraryFolder(c, target) {
		return
	}

	renamed := filepath.Join(filepath.Dir(target), name)
	next := filepath.ToSlash(filepath.Join(filepath.Dir(relative), name))
	if renamed == target {
		c.JSON(http.StatusOK, gin.H{"path": next})
		return
	}
	if err := renameEntry(target, renamed, info); err != nil {
		if errors.Is(err, fs.ErrExist) {
			jsonError(c, http.StatusConflict, ErrFileNameTaken, "The name is already taken")
			return
		}
		logbuffer.Append("warn", "backend", fsdiag.WriteError("rename", target, err))
		if errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.EROFS) {
			jsonError(c, http.StatusForbidden, ErrFolderReadOnly, "The folder is not writable")
			return
		}
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not rename"})
		return
	}

	var username string
	_ = s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username)
	logbuffer.Append("info", "backend", fmt.Sprintf("admin %s renamed %q to %q in the media library", username, relative, name))
	s.scanRenamed(filepath.ToSlash(relative), next, info.IsDir())
	c.JSON(http.StatusOK, gin.H{"path": next})
}

// File systems that ignore case report the new spelling of a name as taken by the entry itself
func renameEntry(from, to string, info fs.FileInfo) error {
	if existing, err := os.Lstat(to); err == nil && os.SameFile(info, existing) && strings.EqualFold(from, to) {
		return os.Rename(from, to)
	}
	return renameNoReplace(from, to)
}

// Both names are scanned, the old one so its rows are free to follow and the new one so they are found again
func (s *Server) scanRenamed(from, to string, isDir bool) {
	if s.jobs == nil {
		return
	}
	library, ok := s.libraryOfPath(mediapath.Resolve(s.config.MediaPath, to))
	if !ok {
		return
	}
	paths := []string{from, to}
	if !isDir {
		paths = []string{s.titleFolder(library, to)}
	}
	if _, _, err := s.jobs.EnqueueScan(s.bgCtx(), library, scanner.ScanRequest{Source: "changes", Paths: paths}); err != nil {
		s.logDebug("file browser: could not queue a scan after a rename of %s: %v", from, err)
	}
}

// Re-verifies the admin password on every call against an unattended session, and writes an audit line
func (s *Server) deleteFile(c *gin.Context) {
	userID, ok := s.currentUserID(c)
	if !ok {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
		return
	}

	var req struct {
		Path     string `json:"path"`
		Password string `json:"password"`
	}
	if !bindJSON(c, &req) {
		return
	}
	if strings.TrimSpace(req.Path) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Path is required"})
		return
	}

	if !fileDeleteLimiter.allow("filedelete:" + userID.String()) {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "Too many attempts, try again later"})
		return
	}

	var username string
	if err := s.db.QueryRow(`SELECT username FROM users WHERE id = $1`, userID).Scan(&username); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not load user"})
		return
	}
	if !s.answerPasswordCheck(c, s.verifyAccountPassword(userID, req.Password)) {
		return
	}

	target, relative, err := s.resolveJailedPathNoFollow(req.Path)
	if err != nil {
		if errors.Is(err, errPathOutsideRoot) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Path outside media root"})
		} else {
			c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		}
		return
	}
	if relative == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Cannot delete the media root"})
		return
	}

	info, err := os.Lstat(target)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "File not found"})
		return
	}

	if info.IsDir() {
		if s.refusedLibraryFolder(c, target) {
			return
		}
		err = os.RemoveAll(target)
	} else {
		err = os.Remove(target)
	}
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not delete"})
		return
	}

	logbuffer.Append("warn", "backend", fmt.Sprintf("admin %s deleted %q from the media library", username, relative))
	c.JSON(http.StatusOK, gin.H{"message": "deleted", "deleted": relative})
}
