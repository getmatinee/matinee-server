// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// LDAP access for sign-in plugins, since the JavaScript runtime has no sockets of its own

package plugins

import (
	"crypto/tls"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"
	"github.com/go-ldap/ldap/v3"
)

const (
	ldapTimeout    = 10 * time.Second
	ldapMaxConns   = 4
	ldapMaxEntries = 500
)

type ldapConnectOptions struct {
	URL      string `json:"url"`
	BindDN   string `json:"bindDn"`
	Password string `json:"password"`
	Insecure bool   `json:"insecure"`
	StartTLS bool   `json:"startTls"`
}

type ldapSearchOptions struct {
	BaseDN     string   `json:"baseDn"`
	Filter     string   `json:"filter"`
	Attributes []string `json:"attributes"`
	Scope      string   `json:"scope"`
	SizeLimit  int      `json:"sizeLimit"`
}

func (i *Instance) installLDAPAPI(host *goja.Object) {
	if !i.manifest.HasScope("ldap") {
		return
	}
	obj := i.vm.NewObject()
	_ = obj.Set("connect", i.ldapConnect)
	_ = obj.Set("escapeFilter", ldap.EscapeFilter)
	_ = obj.Set("escapeDN", ldap.EscapeDN)
	_ = host.Set("ldap", obj)
}

// Refused bind answers null so the plugin can tell a wrong password from an unreachable directory
func (i *Instance) ldapConnect(def map[string]any) goja.Value {
	var opts ldapConnectOptions
	if err := decodeInto(def, &opts); err != nil {
		panic(i.vm.ToValue("ldap.connect: " + err.Error()))
	}
	parsed, err := url.Parse(strings.TrimSpace(opts.URL))
	if err != nil || (parsed.Scheme != "ldap" && parsed.Scheme != "ldaps") || parsed.Hostname() == "" {
		panic(i.vm.ToValue("ldap.connect: url must start with ldap:// or ldaps://"))
	}
	i.mu.Lock()
	open := len(i.ldapConns)
	i.mu.Unlock()
	if open >= ldapMaxConns {
		panic(i.vm.ToValue(fmt.Sprintf("ldap.connect: close earlier connections first, %d are open", open)))
	}
	// Bind DN without a password would be an unauthenticated bind, which many directories accept
	if opts.BindDN != "" && opts.Password == "" {
		return goja.Null()
	}

	tlsConfig := &tls.Config{ServerName: parsed.Hostname(), InsecureSkipVerify: opts.Insecure}
	dialer := &net.Dialer{Timeout: ldapTimeout, Control: blockRestrictedAddr}
	start := time.Now()
	conn, err := ldap.DialURL(parsed.String(), ldap.DialWithDialer(dialer), ldap.DialWithTLSConfig(tlsConfig))
	if err != nil {
		i.appendLog("debug", fmt.Sprintf("ldap connect %s failed: %v", parsed.Host, err))
		panic(i.vm.ToValue("ldap.connect: " + err.Error()))
	}
	conn.SetTimeout(ldapTimeout)
	if opts.StartTLS && parsed.Scheme == "ldap" {
		if err := conn.StartTLS(tlsConfig); err != nil {
			conn.Close()
			panic(i.vm.ToValue("ldap.connect: StartTLS failed: " + err.Error()))
		}
	}
	if opts.BindDN == "" {
		err = conn.UnauthenticatedBind("")
	} else {
		err = conn.Bind(opts.BindDN, opts.Password)
	}
	if err != nil {
		conn.Close()
		if ldap.IsErrorWithCode(err, ldap.LDAPResultInvalidCredentials) {
			i.appendLog("debug", fmt.Sprintf("ldap bind %s as %s refused (%dms)", parsed.Host, opts.BindDN, time.Since(start).Milliseconds()))
			return goja.Null()
		}
		panic(i.vm.ToValue("ldap.connect: bind failed: " + err.Error()))
	}
	i.appendLog("debug", fmt.Sprintf("ldap bind %s as %s ok (%dms)", parsed.Host, opts.BindDN, time.Since(start).Milliseconds()))

	i.mu.Lock()
	if i.ldapConns == nil {
		i.ldapConns = map[*ldap.Conn]struct{}{}
	}
	i.ldapConns[conn] = struct{}{}
	i.mu.Unlock()

	handle := i.vm.NewObject()
	_ = handle.Set("search", func(def map[string]any) []map[string]any {
		return i.ldapSearch(conn, def)
	})
	_ = handle.Set("close", func() {
		i.closeLDAPConn(conn)
	})
	return handle
}

func (i *Instance) ldapSearch(conn *ldap.Conn, def map[string]any) []map[string]any {
	var opts ldapSearchOptions
	if err := decodeInto(def, &opts); err != nil {
		panic(i.vm.ToValue("ldap.search: " + err.Error()))
	}
	if opts.Filter == "" {
		panic(i.vm.ToValue("ldap.search: filter is required"))
	}
	scope := ldap.ScopeWholeSubtree
	switch opts.Scope {
	case "one":
		scope = ldap.ScopeSingleLevel
	case "base":
		scope = ldap.ScopeBaseObject
	}
	limit := opts.SizeLimit
	if limit <= 0 || limit > ldapMaxEntries {
		limit = ldapMaxEntries
	}
	req := ldap.NewSearchRequest(opts.BaseDN, scope, ldap.NeverDerefAliases, limit, int(ldapTimeout.Seconds()), false,
		opts.Filter, opts.Attributes, nil)
	res, err := conn.Search(req)
	// Truncated result set is still the answer the caller asked for with the size limit
	if err != nil && !(res != nil && ldap.IsErrorWithCode(err, ldap.LDAPResultSizeLimitExceeded)) {
		panic(i.vm.ToValue("ldap.search: " + err.Error()))
	}
	out := make([]map[string]any, 0, len(res.Entries))
	for _, entry := range res.Entries {
		attrs := map[string]any{}
		for _, attr := range entry.Attributes {
			values := make([]string, 0, len(attr.ByteValues))
			for _, raw := range attr.ByteValues {
				values = append(values, ldapAttributeText(raw))
			}
			attrs[attr.Name] = values
		}
		out = append(out, map[string]any{"dn": entry.DN, "attributes": attrs})
	}
	return out
}

// Binary values such as objectGUID become lowercase hex, stable for the same bytes and safe to store as an external id
func ldapAttributeText(raw []byte) string {
	if utf8.Valid(raw) {
		return string(raw)
	}
	return hex.EncodeToString(raw)
}

func (i *Instance) closeLDAPConn(conn *ldap.Conn) {
	i.mu.Lock()
	_, open := i.ldapConns[conn]
	delete(i.ldapConns, conn)
	i.mu.Unlock()
	if open {
		conn.Close()
	}
}

func (i *Instance) closeLDAPConns() {
	i.mu.Lock()
	conns := i.ldapConns
	i.ldapConns = nil
	i.mu.Unlock()
	for conn := range conns {
		conn.Close()
	}
}
