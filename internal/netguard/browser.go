// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package netguard

import (
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"

	"github.com/dkorunic/artex-claude-code-bridge/internal/textutil"
)

// BrowserCheck blocks web pages from driving the bridge. Without it, any site
// open in a browser on this machine could POST a text/plain "simple" request
// to 127.0.0.1:9898 (spending quota and injecting a prompt), or read responses
// via DNS rebinding. API clients such as ARTEX send no Origin, send JSON, and
// address the bridge by IP, localhost or host.docker.internal.
func (g *Guard) BrowserCheck(r *http.Request) (string, int) {
	if r.Header.Get("Origin") != "" {
		return "browser (cross-origin) requests are not allowed", http.StatusForbidden
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if _, err := netip.ParseAddr(host); err != nil && host != "localhost" &&
		host != "host.docker.internal" && !slices.Contains(g.AllowHosts, host) {
		return fmt.Sprintf("Host %q not allowed (DNS rebinding guard); use an IP, localhost, host.docker.internal or -allow-host", textutil.Truncate(host, 100)),
			http.StatusForbidden
	}
	if r.Method == http.MethodPost {
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			return "Content-Type must be application/json", http.StatusUnsupportedMediaType
		}
	}

	return "", 0
}
