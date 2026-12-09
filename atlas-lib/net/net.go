// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package net

import (
	"fmt"
	"net"
	"net/url"
)

// blockedIPNets contains IP ranges that must never be targeted by user-supplied URLs
// (SSRF protection: RFC-1918, loopback, link-local, cloud IMDS, IPv6 equivalents).
var blockedIPNets = func() []*net.IPNet {
	cidrs := []string{
		"127.0.0.0/8",
		"169.254.0.0/16",
		"0.0.0.0/8",
		"::1/128",
		"fe80::/10",
	}
	nets := make([]*net.IPNet, 0, len(cidrs))
	for _, cidr := range cidrs {
		_, n, _ := net.ParseCIDR(cidr)
		nets = append(nets, n)
	}
	return nets
}()

func IsBlockedIP(ip net.IP) bool {
	for _, n := range blockedIPNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ValidateExternalURL rejects URLs that are unsafe to forward to the backend:
// - Scheme must be `http` or `https`.
// - Host must not be a blocked IP literal (RFC-1918, loopback, link-local).
// - Hostname must resolve, and none of the resolved IPs may be blocked.
func ValidateExternalURL(rawURL string) error {
	if rawURL == "" {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("malformed URL: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("URL scheme must be http or https, got %q", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("URL must contain a hostname")
	}
	if ip := net.ParseIP(host); ip != nil {
		if IsBlockedIP(ip) {
			return fmt.Errorf("URL targets a restricted IP address (%s)", host)
		}
		return nil
	}
	addrs, err := net.LookupHost(host)
	if err != nil {
		return fmt.Errorf("cannot resolve host %q: %w", host, err)
	}
	for _, addr := range addrs {
		if ip := net.ParseIP(addr); ip != nil && IsBlockedIP(ip) {
			return fmt.Errorf("URL resolves to a restricted IP address (%s)", addr)
		}
	}
	return nil
}

// ValidateExternalHostPort is ValidateExternalURL's counterpart for an
// endpoint with no URL scheme, e.g. a KMIP server's host:port (KMIP is a
// binary TTLV protocol over TLS, not an HTTP API). Same SSRF checks: host
// must not be a blocked IP literal, and if it is a hostname, none of its
// resolved addresses may be blocked either.
func ValidateExternalHostPort(hostport string) error {
	if hostport == "" {
		return nil
	}
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		return fmt.Errorf("malformed host:port: %w", err)
	}
	if host == "" {
		return fmt.Errorf("host:port must contain a host")
	}
	if ip := net.ParseIP(host); ip != nil {
		if IsBlockedIP(ip) {
			return fmt.Errorf("endpoint targets a restricted IP address (%s)", host)
		}
		return nil
	}
	addrs, err := net.LookupHost(host)
	if err != nil {
		return fmt.Errorf("cannot resolve host %q: %w", host, err)
	}
	for _, addr := range addrs {
		if ip := net.ParseIP(addr); ip != nil && IsBlockedIP(ip) {
			return fmt.Errorf("endpoint resolves to a restricted IP address (%s)", addr)
		}
	}
	return nil
}
