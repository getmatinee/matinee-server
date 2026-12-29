// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Plugin sign-in providers, either a password directory or a browser-redirect identity provider that issues one-time login tickets

package plugins

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/getmatinee/matinee-server/internal/randtoken"
)

// ID is the stable key the local account stays linked to, such as an objectGUID or an OIDC subject. Nil Admin leaves the admin flag alone
type Identity struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	Email     string `json:"email,omitempty"`
	FirstName string `json:"first_name,omitempty"`
	LastName  string `json:"last_name,omitempty"`
	Admin     *bool  `json:"admin,omitempty"`
}

// Authenticate errors other than ErrAuthUnknownUser and ErrAuthRejected mean the directory could not be asked
type AuthProvider struct {
	PluginID     string
	Name         string
	Redirect     bool
	Authenticate func(username, password string) (*Identity, error)
}

var (
	ErrAuthUnknownUser = errors.New("the directory does not know this user")
	ErrAuthRejected    = errors.New("the directory refused the password")
)

const authTicketLifetime = 2 * time.Minute

type authTicket struct {
	providerID string
	identity   Identity
	expires    time.Time
	redeeming  bool
	challenge  string
}

var (
	authMu        sync.RWMutex
	authProviders = map[string]*AuthProvider{}
	authTickets   = map[string]authTicket{}
)

// Only one provider of each kind, because the login endpoint could not tell which directory to ask
func RegisterAuthProvider(p *AuthProvider) error {
	if p == nil || p.PluginID == "" {
		return errors.New("auth provider needs a plugin id")
	}
	if !p.Redirect && p.Authenticate == nil {
		return errors.New("a password provider needs an authenticate function")
	}
	authMu.Lock()
	defer authMu.Unlock()
	for id, other := range authProviders {
		if id != p.PluginID && other.Redirect == p.Redirect {
			return fmt.Errorf("plugin %s already provides this kind of sign-in", id)
		}
	}
	authProviders[p.PluginID] = p
	return nil
}

func UnregisterAuthProvider(pluginID string) {
	authMu.Lock()
	delete(authProviders, pluginID)
	for ticket, entry := range authTickets {
		if entry.providerID == pluginID {
			delete(authTickets, ticket)
		}
	}
	authMu.Unlock()
}

func PasswordAuthProvider() (*AuthProvider, bool) {
	authMu.RLock()
	defer authMu.RUnlock()
	for _, p := range authProviders {
		if !p.Redirect {
			return p, true
		}
	}
	return nil, false
}

func RedirectAuthProviders() []*AuthProvider {
	authMu.RLock()
	defer authMu.RUnlock()
	out := []*AuthProvider{}
	for _, p := range authProviders {
		if p.Redirect {
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Any running provider locks self-registration and password reset
func SSOActive() bool {
	authMu.RLock()
	defer authMu.RUnlock()
	return len(authProviders) > 0
}

// The browser trades the ticket for a session within authTicketLifetime
func IssueAuthTicket(pluginID string, identity Identity) string {
	ticket := randtoken.New("")
	now := time.Now()
	authMu.Lock()
	for key, entry := range authTickets {
		if now.After(entry.expires) {
			delete(authTickets, key)
		}
	}
	authTickets[ticket] = authTicket{providerID: pluginID, identity: identity, expires: now.Add(authTicketLifetime)}
	authMu.Unlock()
	return ticket
}

// Binds the ticket to a secret of the app that started the sign-in, so no other app can redeem it
func BindAuthTicket(ticket, challenge string) bool {
	authMu.Lock()
	defer authMu.Unlock()
	entry, ok := authTickets[ticket]
	if !ok || entry.redeeming || entry.challenge != "" || time.Now().After(entry.expires) {
		return false
	}
	entry.challenge = challenge
	authTickets[ticket] = entry
	return true
}

func verifierMatches(challenge, verifier string) bool {
	sum := sha256.Sum256([]byte(verifier))
	return subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(challenge)) == 1
}

// Locks the ticket while one exchange runs, so two requests cannot both use it
func ClaimAuthTicket(ticket, verifier string) (string, Identity, bool) {
	authMu.Lock()
	defer authMu.Unlock()
	entry, ok := authTickets[ticket]
	if !ok || entry.redeeming || time.Now().After(entry.expires) {
		return "", Identity{}, false
	}
	if entry.challenge != "" && !verifierMatches(entry.challenge, verifier) {
		return "", Identity{}, false
	}
	entry.redeeming = true
	authTickets[ticket] = entry
	return entry.providerID, entry.identity, true
}

// Spent tickets are gone, while any other outcome such as a pending second factor leaves the ticket for the next attempt
func ReleaseAuthTicket(ticket string, spent bool) {
	authMu.Lock()
	defer authMu.Unlock()
	entry, ok := authTickets[ticket]
	if !ok {
		return
	}
	if spent {
		delete(authTickets, ticket)
		return
	}
	entry.redeeming = false
	authTickets[ticket] = entry
}

// Refuses at once when the plugin is busy, since a sign-in cannot wait behind a long-running job
func (i *Instance) callJSOrBusy(fn goja.Callable, args ...any) (any, error) {
	type outcome struct {
		value any
		err   error
	}
	ch := make(chan outcome, 1)
	job := func() {
		i.guarded("auth call timed out", func() {
			values := make([]goja.Value, len(args))
			for idx, arg := range args {
				values[idx] = i.vm.ToValue(arg)
			}
			v, err := fn(goja.Undefined(), values...)
			if err != nil {
				ch <- outcome{err: err}
				return
			}
			var result any
			if v != nil && !goja.IsUndefined(v) && !goja.IsNull(v) {
				result = v.Export()
			}
			ch <- outcome{value: result}
		}, func(r any) {
			ch <- outcome{err: fmt.Errorf("plugin panicked: %v", r)}
		})
	}
	select {
	case i.jobs <- job:
	case <-i.ctx.Done():
		return nil, ErrPluginNotRunning
	default:
		return nil, ErrPluginBusy
	}
	select {
	case out := <-ch:
		return out.value, out.err
	case <-i.ctx.Done():
		return nil, ErrPluginNotRunning
	case <-time.After(jsCallTimeout + 10*time.Second):
		return nil, fmt.Errorf("auth call did not complete in time")
	}
}

// The plugin answers an identity, null for an unknown user, false for a refused password, or throws
func (i *Instance) jsAuthenticate(fn goja.Callable) func(username, password string) (*Identity, error) {
	return func(username, password string) (*Identity, error) {
		raw, err := i.callJSOrBusy(fn, username, password)
		if err != nil {
			i.appendLog("error", "authenticate failed: "+err.Error())
			return nil, err
		}
		switch v := raw.(type) {
		case nil:
			return nil, ErrAuthUnknownUser
		case bool:
			if !v {
				return nil, ErrAuthRejected
			}
			return nil, fmt.Errorf("authenticate returned true instead of an identity")
		}
		var identity Identity
		if err := decodeInto(raw, &identity); err != nil {
			return nil, fmt.Errorf("authenticate returned an invalid identity: %w", err)
		}
		identity.ID = strings.TrimSpace(identity.ID)
		identity.Username = strings.TrimSpace(identity.Username)
		if identity.ID == "" || identity.Username == "" {
			return nil, fmt.Errorf("authenticate returned an identity without id or username")
		}
		return &identity, nil
	}
}

func (i *Instance) installAuthAPI(host *goja.Object) {
	if !i.manifest.HasScope("auth") {
		return
	}
	auth := i.vm.NewObject()
	_ = auth.Set("registerProvider", func(def *goja.Object) {
		name := i.manifest.Name
		if raw := def.Get("name"); raw != nil && !goja.IsUndefined(raw) && !goja.IsNull(raw) {
			if text := strings.TrimSpace(raw.String()); text != "" {
				name = text
			}
		}
		redirect := false
		if raw := def.Get("redirect"); raw != nil {
			redirect, _ = raw.Export().(bool)
		}
		fn, isFn := goja.AssertFunction(def.Get("authenticate"))
		if !redirect && !isFn {
			panic(i.vm.ToValue("auth.registerProvider: an authenticate function or redirect: true is required"))
		}
		provider := &AuthProvider{PluginID: i.manifest.ID, Name: name, Redirect: redirect}
		if !redirect {
			provider.Authenticate = i.jsAuthenticate(fn)
		}
		if err := RegisterAuthProvider(provider); err != nil {
			panic(i.vm.ToValue("auth.registerProvider: " + err.Error()))
		}
		i.mu.Lock()
		i.authProvider = true
		i.mu.Unlock()
		i.appendLog("info", "registered sign-in provider: "+name)
	})
	_ = auth.Set("issueTicket", func(def map[string]any) string {
		var identity Identity
		if err := decodeInto(def, &identity); err != nil {
			panic(i.vm.ToValue("auth.issueTicket: " + err.Error()))
		}
		identity.ID = strings.TrimSpace(identity.ID)
		identity.Username = strings.TrimSpace(identity.Username)
		if identity.ID == "" || identity.Username == "" {
			panic(i.vm.ToValue("auth.issueTicket: id and username are required"))
		}
		return IssueAuthTicket(i.manifest.ID, identity)
	})
	_ = host.Set("auth", auth)
}
