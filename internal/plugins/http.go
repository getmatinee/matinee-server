// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Inbound HTTP for plugins, admin-authenticated hooks from matinee.http.onRequest and the one public OAuth callback from matinee.http.onCallback

package plugins

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/dop251/goja"
)

// Cookies holds only the plugin's own callback cookies, without their prefix
type HookRequest struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"`
	Query   map[string]string `json:"query"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
	BaseURL string            `json:"baseUrl"`
	WebURL  string            `json:"webUrl"`
	Cookies map[string]string `json:"cookies"`
}

// Negative MaxAge deletes the cookie and zero keeps it for the browser session
type HookCookie struct {
	Name   string `json:"name"`
	Value  string `json:"value"`
	MaxAge int    `json:"maxAge"`
}

type HookResponse struct {
	Status      int          `json:"status,omitempty"`
	Body        string       `json:"body,omitempty"`
	ContentType string       `json:"contentType,omitempty"`
	Redirect    string       `json:"redirect,omitempty"`
	Cookies     []HookCookie `json:"cookies,omitempty"`
}

const hookCookiesMax = 4

var hookCookieNamePattern = regexp.MustCompile(`^[A-Za-z0-9_]{1,32}$`)

// Prefixing by plugin id keeps plugins from reading or setting each other's cookies
func CookiePrefix(pluginID string) string {
	return "mtp_" + pluginID + "_"
}

func validHookCookies(cookies []HookCookie) error {
	if len(cookies) > hookCookiesMax {
		return fmt.Errorf("at most %d cookies", hookCookiesMax)
	}
	for _, cookie := range cookies {
		if !hookCookieNamePattern.MatchString(cookie.Name) {
			return fmt.Errorf("cookie name %q must be 1 to 32 letters, digits or underscores", cookie.Name)
		}
		if len(cookie.Value) > 1024 || strings.ContainsAny(cookie.Value, " \",;") {
			return fmt.Errorf("cookie %q needs a value of at most 1024 characters without spaces, quotes, commas or semicolons", cookie.Name)
		}
	}
	return nil
}

var (
	ErrHookNotFound     = errors.New("hook not registered")
	ErrPluginBusy       = errors.New("plugin busy")
	ErrPluginNotRunning = errors.New("plugin not running")
)

// Enqueues without blocking, because a wedged plugin must return 503 rather than hang HTTP workers
func (i *Instance) callHTTPHook(kind string, fn goja.Callable, req HookRequest) (HookResponse, error) {
	type outcome struct {
		resp HookResponse
		err  error
	}
	ch := make(chan outcome, 1)
	job := func() {
		i.guarded(kind+" timed out", func() {
			payload := i.vm.ToValue(map[string]any{
				"method":  req.Method,
				"path":    req.Path,
				"query":   req.Query,
				"headers": req.Headers,
				"body":    req.Body,
				"baseUrl": req.BaseURL,
				"webUrl":  req.WebURL,
				"cookies": req.Cookies,
			})
			v, err := fn(goja.Undefined(), payload)
			if err != nil {
				ch <- outcome{err: err}
				return
			}
			var resp HookResponse
			if v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				if err := decodeInto(v.Export(), &resp); err != nil {
					ch <- outcome{err: fmt.Errorf("%s returned an invalid response: %w", kind, err)}
					return
				}
			}
			if err := validHookCookies(resp.Cookies); err != nil {
				ch <- outcome{err: fmt.Errorf("%s set an invalid cookie: %w", kind, err)}
				return
			}
			if resp.Redirect != "" && !SafeRedirect(resp.Redirect) {
				ch <- outcome{err: fmt.Errorf("%s redirects to %q, which is neither http, https nor a relative path", kind, resp.Redirect)}
				return
			}
			ch <- outcome{resp: resp}
		}, func(r any) {
			ch <- outcome{err: fmt.Errorf("%s panicked: %v", kind, r)}
		})
	}

	select {
	case i.jobs <- job:
	case <-i.ctx.Done():
		return HookResponse{}, ErrPluginNotRunning
	default:
		return HookResponse{}, ErrPluginBusy
	}

	select {
	case out := <-ch:
		return out.resp, out.err
	case <-i.ctx.Done():
		return HookResponse{}, ErrPluginNotRunning
	case <-time.After(jsCallTimeout + 10*time.Second):
		return HookResponse{}, fmt.Errorf("hook did not complete in time")
	}
}

func (i *Instance) dispatchHook(name string, req HookRequest) (HookResponse, error) {
	i.mu.Lock()
	fn := i.httpHooks[strings.ToLower(strings.TrimSpace(name))]
	i.mu.Unlock()
	if fn == nil {
		return HookResponse{}, ErrHookNotFound
	}
	return i.callHTTPHook("http hook "+name, fn, req)
}

func (i *Instance) dispatchCallback(req HookRequest) (HookResponse, error) {
	i.mu.Lock()
	fn := i.callbackHook
	i.mu.Unlock()
	if fn == nil {
		return HookResponse{}, ErrHookNotFound
	}
	return i.callHTTPHook("oauth callback", fn, req)
}

func (m *Manager) DispatchHook(pluginID, name string, req HookRequest) (HookResponse, error) {
	m.mu.RLock()
	inst, ok := m.instances[pluginID]
	m.mu.RUnlock()
	if !ok {
		return HookResponse{}, ErrPluginNotRunning
	}
	return inst.dispatchHook(name, req)
}

func (m *Manager) DispatchCallback(pluginID string, req HookRequest) (HookResponse, error) {
	m.mu.RLock()
	inst, ok := m.instances[pluginID]
	m.mu.RUnlock()
	if !ok {
		return HookResponse{}, ErrPluginNotRunning
	}
	return inst.dispatchCallback(req)
}

// Anything but http, https or a relative path would run in the Matinee origin
func SafeRedirect(target string) bool {
	parsed, err := url.Parse(target)
	if err != nil {
		return false
	}
	return parsed.Scheme == "" || parsed.Scheme == "http" || parsed.Scheme == "https"
}
