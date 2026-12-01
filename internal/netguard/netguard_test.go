// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

package netguard

import (
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientAllowed(t *testing.T) {
	g := &Guard{Allow: []netip.Prefix{netip.MustParsePrefix("192.168.65.0/24")}}
	for ip, want := range map[string]bool{
		"127.0.0.1":        true,
		"::1":              true,
		"::ffff:127.0.0.1": true,
		"192.168.65.3":     true,  // -allow
		"192.168.1.10":     false, // private LAN, not allowed
		"10.0.0.5":         false,
		"8.8.8.8":          false, // public
		"2001:db8::1":      false,
	} {
		if got := g.ClientAllowed(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: got %v want %v", ip, got, want)
		}
	}
}

// Web pages must not be able to drive the bridge (CSRF, DNS rebinding).
func TestBrowserCheck(t *testing.T) {
	g := &Guard{AllowHosts: []string{"bridge.lan"}}
	for _, tc := range []struct {
		name, method, host, origin, ctype string
		want                              int
	}{
		{"artex via docker", "POST", "host.docker.internal:9898", "", "application/json", 200},
		{"loopback ip", "POST", "127.0.0.1:9898", "", "application/json; charset=utf-8", 200},
		{"ipv6 literal", "GET", "[::1]:9898", "", "", 200},
		{"allow-host", "POST", "Bridge.LAN:9898", "", "application/json", 200},
		{"cross-site post", "POST", "127.0.0.1:9898", "https://evil.example", "application/json", 403},
		{"simple text/plain post", "POST", "127.0.0.1:9898", "", "text/plain", 415},
		{"form post", "POST", "localhost:9898", "", "application/x-www-form-urlencoded", 415},
		{"dns rebinding", "GET", "evil.example:9898", "", "", 403},
	} {
		r := httptest.NewRequest(tc.method, "http://"+tc.host+"/v1/models", nil)
		r.Host = tc.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.ctype != "" {
			r.Header.Set("Content-Type", tc.ctype)
		}
		_, code := g.BrowserCheck(r)
		if code == 0 {
			code = 200
		}
		if code != tc.want {
			t.Errorf("%s: got %d want %d", tc.name, code, tc.want)
		}
	}
}

// Without Docker (-docker=false) only loopback and -allow CIDRs pass.
func TestDockerDisabled(t *testing.T) {
	g := &Guard{Docker: false}
	if g.ClientAllowed(netip.MustParseAddr("172.17.0.2")) || !g.ClientAllowed(netip.MustParseAddr("127.0.0.1")) {
		t.Fatal("Docker=false must not admit bridge subnets")
	}
}

// Only Docker and Podman bridge interface names count as bridges.
func TestDockerIfaceNames(t *testing.T) {
	for name, want := range map[string]bool{
		"docker0": true, "docker_gwbridge": true, "br-0123456789ab": true, "podman1": true, "cni-podman0": true,
		"eth0": false, "br0": false, "br-0123": false, "docker0x": false, "xdocker0": false, "lo": false,
	} {
		if dockerIface.MatchString(name) != want {
			t.Errorf("%q: got %v", name, !want)
		}
	}
}

// The bridge list is re-read at most once per TTL (ClientAllowed runs before
// auth, so a client must not be able to force an interface dump per request).
func TestCachedDockerNetsTTL(t *testing.T) {
	cachedDockerNets()
	first := dockerNetsCache.at
	cachedDockerNets()
	if dockerNetsCache.at != first {
		t.Fatal("re-read within the TTL")
	}
	dockerNetsCache.mu.Lock()
	dockerNetsCache.at = first.Add(-2 * dockerNetsTTL)
	dockerNetsCache.mu.Unlock()
	cachedDockerNets()
	if !dockerNetsCache.at.After(first) {
		t.Fatal("not re-read after the TTL")
	}
	for _, p := range DockerNets() {
		if !p.IsValid() {
			t.Fatalf("invalid prefix %v", p)
		}
	}
}
