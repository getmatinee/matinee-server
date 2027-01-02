// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Tests for the plugin fetch guard's dial-time address filtering

package plugins

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestBlockRestrictedAddr(t *testing.T) {
	blocked := []string{
		"169.254.169.254:80",
		"169.254.0.1:8080",
		"[fe80::1]:80",
		"[fd00:ec2::254]:80",
		"[::ffff:169.254.169.254]:80",
		"0.0.0.0:8080",
		"[::]:8080",
		"224.0.0.1:80",
	}
	for _, addr := range blocked {
		if err := blockRestrictedAddr("tcp", addr, nil); err == nil {
			t.Errorf("address %q: expected to be blocked", addr)
		}
	}

	allowed := []string{
		"127.0.0.1:8096",
		"192.168.1.10:8096",
		"10.0.0.5:32400",
		"[fd12:3456::10]:8096",
		"93.184.216.34:443",
	}
	for _, addr := range allowed {
		if err := blockRestrictedAddr("tcp", addr, nil); err != nil {
			t.Errorf("address %q: unexpected block: %v", addr, err)
		}
	}
}

func TestOnlyTheContainerHostIsReachableAmongLinkLocalAddresses(t *testing.T) {
	previous := containerHost
	t.Cleanup(func() { containerHost = previous })
	named := func(hosts string) {
		containerHost = func() netip.Addr { return namedAddr(hosts, "host.containers.internal") }
	}

	named("127.0.0.1\tlocalhost\n169.254.1.2\thost.containers.internal host.docker.internal # podman\n")
	if err := blockRestrictedAddr("tcp", "169.254.1.2:8686", nil); err != nil {
		t.Errorf("the host is refused: %v", err)
	}
	for _, addr := range []string{"169.254.1.1:53", "169.254.169.254:80", "0.0.0.0:80"} {
		if blockRestrictedAddr("tcp", addr, nil) == nil {
			t.Errorf("address %q: expected to be blocked", addr)
		}
	}

	named("169.254.169.254 host.containers.internal\n")
	if blockRestrictedAddr("tcp", "169.254.169.254:80", nil) == nil {
		t.Error("the metadata service is reachable under the name of the host")
	}
	named("# 169.254.1.2 host.containers.internal\n")
	if blockRestrictedAddr("tcp", "169.254.1.2:8686", nil) == nil {
		t.Error("an address that only a comment names is reachable")
	}
}

func TestGuardedFetchClientAllowsLoopbackAndLAN(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	resp, err := guardedFetchClient.Get(srv.URL)
	if err != nil {
		t.Fatalf("loopback fetch failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

func TestGuardedTransportIgnoresProxyEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	for _, insecure := range []bool{false, true} {
		if guardedTransport(insecure).Proxy != nil {
			t.Fatalf("insecure=%v: transport must not honour proxy environment", insecure)
		}
	}
}

// Registry URLs come from the admin and redirects from the registry, so neither may reach the cloud metadata service
func TestRegistryFetchesCannotReachTheMetadataService(t *testing.T) {
	_, err := registryHTTPClient(2 * time.Second).Get("https://169.254.169.254/latest/meta-data/")
	if err == nil || !strings.Contains(err.Error(), "not allowed for plugins") {
		t.Fatalf("registry fetch of a link-local address answered %v", err)
	}
}
