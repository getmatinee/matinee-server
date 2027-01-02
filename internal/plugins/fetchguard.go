// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Plugin fetches are checked at dial time, after DNS, and reach loopback, the LAN and the container's host but never other link-local, unspecified or metadata addresses

package plugins

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
)

var (
	metadataV4    = netip.MustParseAddr("169.254.169.254")
	awsMetadataV6 = netip.MustParseAddr("fd00:ec2::254")
)

// Rootless Podman reaches the host itself only under a link-local address, which it writes into the container's hosts file
var containerHost = sync.OnceValue(func() netip.Addr {
	hosts, _ := os.ReadFile("/etc/hosts")
	return namedAddr(string(hosts), "host.containers.internal")
})

func namedAddr(hosts, name string) netip.Addr {
	for line := range strings.Lines(hosts) {
		entry, _, _ := strings.Cut(line, "#")
		fields := strings.Fields(entry)
		if len(fields) > 1 && slices.Contains(fields[1:], name) {
			addr, _ := netip.ParseAddr(fields[0])
			return addr
		}
	}
	return netip.Addr{}
}

// Proxy stays nil because a proxy would make the connection and the dial guard would only see the proxy's address
func guardedTransport(insecure bool) *http.Transport {
	tr := &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Control: blockRestrictedAddr,
		}).DialContext,
	}
	if insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	return tr
}

var guardedFetchClient = &http.Client{
	Timeout:   httpFetchTimeout,
	Transport: guardedTransport(false),
}

var guardedInsecureFetchClient = &http.Client{
	Timeout:   httpFetchTimeout,
	Transport: guardedTransport(true),
}

func blockRestrictedAddr(network, address string, _ syscall.RawConn) error {
	addrPort, err := netip.ParseAddrPort(address)
	if err != nil {
		return fmt.Errorf("refusing to dial %q: %w", address, err)
	}
	addr := addrPort.Addr().Unmap()
	if addr == containerHost() && addr.IsLinkLocalUnicast() && addr != metadataV4 {
		return nil
	}
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() || addr == awsMetadataV6 {
		return fmt.Errorf("address %s is not allowed for plugins", addr)
	}
	return nil
}
