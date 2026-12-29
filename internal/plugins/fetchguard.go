// Copyright (C) 2024-2026 Swissmakers GmbH
// Author: Michael André Reber
// License: AGPL-3.0-or-later
// https://github.com/getmatinee/matinee

// Plugin fetches are checked at dial time, after DNS, and reach loopback and LAN but never link-local, unspecified or metadata addresses

package plugins

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"syscall"
)

var awsMetadataV6 = netip.MustParseAddr("fd00:ec2::254")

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
	if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() || addr == awsMetadataV6 {
		return fmt.Errorf("address %s is not allowed for plugins", addr)
	}
	return nil
}
