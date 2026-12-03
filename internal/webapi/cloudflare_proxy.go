// Copyright 2026 Sakura-Bot
// SPDX-License-Identifier: AGPL-3.0-or-later

package webapi

import (
	"net/http"
	"net/netip"
	"strings"
)

// Official Cloudflare origin proxy ranges, verified 2026-12-03.
// https://www.cloudflare.com/ips/
var cloudflareOriginProxies = ParseTrustedProxies(
	"173.245.48.0/20,103.21.244.0/22,103.22.200.0/22,103.31.4.0/22,141.101.64.0/18," +
		"108.162.192.0/18,190.93.240.0/20,188.114.96.0/20,197.234.240.0/22,198.41.128.0/17," +
		"162.158.0.0/15,104.16.0.0/13,104.24.0.0/14,172.64.0.0/13,131.0.72.0/22," +
		"2400:cb00::/32,2606:4700::/32,2803:f800::/32,2405:b500::/32,2405:8100::/32,2a06:98c0::/29,2c0f:f248::/32")

func cloudflareClientIP(r *http.Request, edge string) string {
	values := r.Header.Values("CF-Connecting-IP")
	if len(values) != 1 {
		return edge
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(values[0]))
	if err != nil || addr.Zone() != "" || !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return edge
	}
	return addr.Unmap().String()
}
