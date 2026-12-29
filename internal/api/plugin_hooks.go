// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Inbound plugin HTTP, with admin-only named hooks for the config UI and one public OAuth callback per plugin

package api

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/getmatinee/matinee-server/internal/plugins"
	"github.com/gin-gonic/gin"
)

const hookBodyMax = 1 << 20

var pluginCallbackLimiter = newRateLimiter(30, 5*time.Minute)

const (
	appSignInCookie = "matinee_app_sso"
	appSignInReturn = "matinee://sso?ticket="
)

var appChallengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)

// Remembers app_challenge in a cookie. A sign-in without one drops the cookie, or it would end up in the app
func appSignInChallenge(c *gin.Context, secure bool) string {
	if c.Query("start") != "1" {
		challenge, _ := c.Cookie(appSignInCookie)
		if !appChallengeRe.MatchString(challenge) {
			return ""
		}
		return challenge
	}
	challenge := c.Query("app_challenge")
	cookie := &http.Cookie{Name: appSignInCookie, Value: challenge, MaxAge: 600, HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode}
	if !appChallengeRe.MatchString(challenge) {
		challenge, cookie.Value, cookie.MaxAge = "", "", -1
	}
	http.SetCookie(c.Writer, cookie)
	return challenge
}

// Sends a sign-in that an app started back to the app with its ticket bound to the challenge. Every other redirect passes through
func appSignInRedirect(target, challenge string) string {
	if challenge == "" {
		return target
	}
	parsed, err := url.Parse(target)
	if err != nil {
		return target
	}
	ticket := parsed.Query().Get("sso_ticket")
	if ticket == "" || !plugins.BindAuthTicket(ticket, challenge) {
		return target
	}
	return appSignInReturn + url.QueryEscape(ticket)
}

func (s *Server) buildHookRequest(c *gin.Context) plugins.HookRequest {
	query := map[string]string{}
	for k, v := range c.Request.URL.Query() {
		if len(v) > 0 {
			query[k] = v[0]
		}
	}
	headers := map[string]string{}
	for k := range c.Request.Header {
		lk := strings.ToLower(k)
		// Never leak caller credentials into plugin JS
		if lk == "authorization" || lk == "cookie" {
			continue
		}
		headers[lk] = c.Request.Header.Get(k)
	}
	cookies := map[string]string{}
	prefix := plugins.CookiePrefix(c.Param("pluginId"))
	for _, cookie := range c.Request.Cookies() {
		if name, ok := strings.CutPrefix(cookie.Name, prefix); ok && name != "" {
			cookies[name] = cookie.Value
		}
	}
	body, _ := io.ReadAll(io.LimitReader(c.Request.Body, hookBodyMax))
	return plugins.HookRequest{
		Method:  c.Request.Method,
		Path:    c.Request.URL.Path,
		Query:   query,
		Headers: headers,
		Body:    string(body),
		BaseURL: s.configuredPublicAPIURL(c),
		WebURL:  s.configuredPublicWebURL(),
		Cookies: cookies,
	}
}

// Without a Path attribute the browser scopes the cookies to the plugin's own URL, even behind a sub-path proxy
func setHookCookies(c *gin.Context, pluginID string, req plugins.HookRequest, cookies []plugins.HookCookie) {
	for _, cookie := range cookies {
		http.SetCookie(c.Writer, &http.Cookie{
			Name:     plugins.CookiePrefix(pluginID) + cookie.Name,
			Value:    cookie.Value,
			MaxAge:   cookie.MaxAge,
			HttpOnly: true,
			Secure:   strings.HasPrefix(req.BaseURL, "https://"),
			SameSite: http.SameSiteLaxMode,
		})
	}
}

func (s *Server) pluginHook(c *gin.Context) {
	resp, err := s.plugins.DispatchHook(c.Param("pluginId"), c.Param("name"), s.buildHookRequest(c))
	if err != nil {
		writeHookError(c, err)
		return
	}
	// Redirects surface as JSON because an XHR caller would follow a real 302 instead of navigating the browser
	if resp.Redirect != "" {
		c.JSON(http.StatusOK, gin.H{"redirect": resp.Redirect})
		return
	}
	writeHookBody(c, resp, "application/json")
}

// Top-level navigation carries no Bearer token, so the callback relies on the plugin's state nonce and a rate limit
func (s *Server) pluginCallback(c *gin.Context) {
	// The plugin id stays out of the key, since a caller may put anything there and would get a new budget with it
	if !pluginCallbackLimiter.allow(clientKey(c)) {
		c.String(http.StatusTooManyRequests, "rate limited")
		return
	}
	req := s.buildHookRequest(c)
	challenge := appSignInChallenge(c, strings.HasPrefix(req.BaseURL, "https://"))
	resp, err := s.plugins.DispatchCallback(c.Param("pluginId"), req)
	if err != nil {
		// Uniform 404 whether the plugin is missing, stopped or has no callback, so a probe learns nothing
		if errors.Is(err, plugins.ErrHookNotFound) || errors.Is(err, plugins.ErrPluginNotRunning) {
			c.String(http.StatusNotFound, "not found")
			return
		}
		writeHookError(c, err)
		return
	}
	setHookCookies(c, c.Param("pluginId"), req, resp.Cookies)
	if resp.Redirect != "" {
		c.Redirect(http.StatusFound, appSignInRedirect(resp.Redirect, challenge))
		return
	}
	writeHookBody(c, resp, "text/html; charset=utf-8")
}

func writeHookError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, plugins.ErrHookNotFound), errors.Is(err, plugins.ErrPluginNotRunning):
		c.JSON(http.StatusNotFound, gin.H{"error": "Plugin hook not available"})
	case errors.Is(err, plugins.ErrPluginBusy):
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Plugin is busy, try again"})
	case strings.Contains(err.Error(), "did not complete in time"):
		c.JSON(http.StatusGatewayTimeout, gin.H{"error": "Plugin hook timed out"})
	default:
		c.JSON(http.StatusBadGateway, gin.H{"error": err.Error()})
	}
}

func writeHookBody(c *gin.Context, resp plugins.HookResponse, defaultContentType string) {
	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}
	contentType := resp.ContentType
	if contentType == "" {
		contentType = defaultContentType
	}
	// Plugin markup shares the Matinee origin and its stored session, so it renders without scripts or same-origin access
	c.Header("Content-Security-Policy", "sandbox")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Data(status, contentType, []byte(resp.Body))
}
