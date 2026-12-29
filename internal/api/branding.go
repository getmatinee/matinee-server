// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Instance branding, the public name and URL settings and the brand logo

package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/fsdiag"
	"github.com/getmatinee/matinee-server/internal/product"
	"github.com/getmatinee/matinee-server/internal/transcode"
	"github.com/gin-gonic/gin"
)

func (s *Server) instanceDisplayName() string {
	settings := s.currentServerSettings()
	if name := strings.TrimSpace(settings.BrandName); name != "" {
		return name
	}
	return product.Name
}

func normalizePublicURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	path := strings.TrimRight(u.Path, "/")
	if path == "" {
		return u.Scheme + "://" + u.Host
	}
	return u.Scheme + "://" + u.Host + path
}

// Ends in /api exactly once, since an admin may enter the bare site address
func normalizePublicAPIURL(raw string) string {
	u := normalizePublicURL(raw)
	if u == "" || strings.HasSuffix(u, "/api") {
		return u
	}
	return u + "/api"
}

func (s *Server) configuredPublicWebURL() string {
	return normalizePublicURL(s.currentServerSettings().PublicWebURL)
}

// Forwarded headers count only from a TRUSTED_PROXIES proxy, since the result lands in mails and sign-in redirects
func (s *Server) configuredPublicAPIURL(c *gin.Context) string {
	if u := normalizePublicAPIURL(s.currentServerSettings().PublicAPIURL); u != "" {
		return u
	}
	host := c.Request.Host
	if s.fromTrustedProxy(c) {
		if fwd := c.GetHeader("X-Forwarded-Host"); fwd != "" {
			host = strings.TrimSpace(strings.Split(fwd, ",")[0])
		}
	}
	if host == "" {
		return "http://localhost:" + s.config.Port + "/api"
	}
	return fmt.Sprintf("%s://%s/api", s.requestScheme(c), host)
}

func (s *Server) requestScheme(c *gin.Context) string {
	scheme := "http"
	if c.Request.TLS != nil {
		scheme = "https"
	}
	if s.fromTrustedProxy(c) {
		if proto := c.GetHeader("X-Forwarded-Proto"); proto != "" {
			scheme = strings.TrimSpace(strings.Split(proto, ",")[0])
		}
	}
	return scheme
}

func (s *Server) fromTrustedProxy(c *gin.Context) bool {
	peer, err := netip.ParseAddr(c.RemoteIP())
	if err != nil {
		return false
	}
	peer = peer.Unmap()
	for _, entry := range s.config.TrustedProxies {
		if prefix, err := netip.ParsePrefix(entry); err == nil && prefix.Contains(peer) {
			return true
		}
		if addr, err := netip.ParseAddr(entry); err == nil && addr.Unmap() == peer {
			return true
		}
	}
	return false
}

func (s *Server) brandLogoURL() string {
	settings := s.currentServerSettings()
	if settings.BrandLogoPath == "" {
		return ""
	}
	full := filepath.Join(s.config.BrandingPath, settings.BrandLogoPath)
	if _, err := os.Stat(full); err != nil {
		return ""
	}
	return "/api/branding/logo"
}

// Where the render failed, as with an SVG this ffmpeg cannot decode, the logo itself stands in
const brandIconName = "icon.png"

func (s *Server) brandIconPath() string {
	if s.brandLogoURL() == "" {
		return ""
	}
	icon := filepath.Join(s.config.BrandingPath, brandIconName)
	if _, err := os.Stat(icon); err == nil {
		return icon
	}
	return filepath.Join(s.config.BrandingPath, s.currentServerSettings().BrandLogoPath)
}

func (s *Server) brandIconURL() string {
	if s.brandLogoURL() == "" {
		return ""
	}
	return "/api/branding/icon"
}

func (s *Server) renderBrandIcon(logoPath string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dest := filepath.Join(s.config.BrandingPath, brandIconName)
	if err := transcode.RenderSquareIcon(ctx, transcode.FFmpegBin, logoPath, dest, 512); err != nil {
		_ = os.Remove(dest)
		s.logDebug("branding: icon not rendered from %s: %v", logoPath, err)
	}
}

func (s *Server) serveBrandIcon(c *gin.Context) {
	path := s.brandIconPath()
	if path == "" {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "public, max-age=3600")
	http.ServeFile(c.Writer, c.Request, path)
}

func (s *Server) getPublicConfig(c *gin.Context) {
	settings := s.currentServerSettings()
	displayName := strings.TrimSpace(settings.BrandName)
	c.JSON(http.StatusOK, gin.H{
		"brand_name":     displayName,
		"display_name":   s.instanceDisplayName(),
		"brand_logo_url": s.brandLogoURL(),
		"brand_icon_url": s.brandIconURL(),
		"public_web_url": s.configuredPublicWebURL(),
		"public_api_url": s.configuredPublicAPIURL(c),
	})
}

func (s *Server) serveBrandLogo(c *gin.Context) {
	settings := s.currentServerSettings()
	if settings.BrandLogoPath == "" {
		c.Status(http.StatusNotFound)
		return
	}
	full := filepath.Join(s.config.BrandingPath, settings.BrandLogoPath)
	if _, err := os.Stat(full); err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "public, max-age=3600")
	http.ServeFile(c.Writer, c.Request, full)
}

const brandLogoMax = 5 << 20

var allowedLogoExtensions = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".webp": "image/webp",
	".svg":  "image/svg+xml",
}

// SVG is XML text, so it is matched by content rather than by the sniffer's binary signatures
func logoContentMatches(ext string, head []byte) bool {
	sniffed := http.DetectContentType(head)
	switch ext {
	case ".png":
		return sniffed == "image/png"
	case ".jpg", ".jpeg":
		return sniffed == "image/jpeg"
	case ".webp":
		return sniffed == "image/webp"
	case ".svg":
		if !strings.HasPrefix(sniffed, "text/xml") && !strings.HasPrefix(sniffed, "text/plain") && !strings.HasPrefix(sniffed, "image/svg") {
			return false
		}
		return strings.Contains(strings.ToLower(string(head)), "<svg")
	default:
		return false
	}
}

func (s *Server) deleteBrandLogo(c *gin.Context) {
	for ext := range allowedLogoExtensions {
		_ = os.Remove(filepath.Join(s.config.BrandingPath, "logo"+ext))
	}
	_ = os.Remove(filepath.Join(s.config.BrandingPath, brandIconName))
	settings := s.currentServerSettings()
	if settings.BrandLogoPath != "" {
		settings.BrandLogoPath = ""
		if err := s.persistServerSettings(settings); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save settings"})
			return
		}
	}
	c.JSON(http.StatusOK, gin.H{"message": "Logo removed"})
}

func (s *Server) uploadBrandLogo(c *gin.Context) {
	file, err := c.FormFile("logo")
	if bodyTooLarge(err) {
		answerBodyTooLarge(c)
		return
	}
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Logo file required"})
		return
	}
	if file.Size > brandLogoMax {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Logo file too large (max 5MB)"})
		return
	}
	ext := strings.ToLower(filepath.Ext(file.Filename))
	contentType, ok := allowedLogoExtensions[ext]
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Unsupported logo format (use png, jpg, webp, or svg)"})
		return
	}

	if err := os.MkdirAll(s.config.BrandingPath, 0o755); err != nil {
		msg, code, params := fsdiag.WriteAlert("create branding directory", s.config.BrandingPath, err)
		s.alertCoded("error", msg, code, params)
		c.JSON(http.StatusInternalServerError, gin.H{"error": msg})
		return
	}

	storedName := "logo" + ext
	dest := filepath.Join(s.config.BrandingPath, storedName)

	src, err := file.Open()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read upload"})
		return
	}
	defer src.Close()

	head := make([]byte, 512)
	n, _ := io.ReadFull(src, head)
	head = head[:n]
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not read upload"})
		return
	}
	if !logoContentMatches(ext, head) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Logo content does not match its file extension"})
		return
	}

	out, err := os.Create(dest)
	if err != nil {
		msg, code, params := fsdiag.WriteAlert("write logo", dest, err)
		s.alertCoded("error", msg, code, params)
		c.JSON(http.StatusInternalServerError, gin.H{"error": msg})
		return
	}
	defer out.Close()

	if _, err := io.Copy(out, src); err != nil {
		msg, code, params := fsdiag.WriteAlert("write logo", dest, err)
		s.alertCoded("error", msg, code, params)
		c.JSON(http.StatusInternalServerError, gin.H{"error": msg})
		return
	}

	// The previous logo's icon must not outlive it, whatever the render below does
	_ = out.Close()
	_ = os.Remove(filepath.Join(s.config.BrandingPath, brandIconName))
	s.renderBrandIcon(dest)

	settings := s.currentServerSettings()
	settings.BrandLogoPath = storedName
	if err := s.persistServerSettings(settings); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Could not save settings"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"brand_logo_path": storedName,
		"brand_logo_url":  "/api/branding/logo",
		"brand_icon_url":  "/api/branding/icon",
		"content_type":    contentType,
	})
}
