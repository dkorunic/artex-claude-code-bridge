// SPDX-FileCopyrightText: 2026 Dinko Korunic
// SPDX-License-Identifier: MIT

// Package netguard decides who may talk to the bridge: client addresses
// (loopback, Docker bridges, -allow) and browser/DNS-rebinding requests.
package netguard

import (
	"net"
	"net/netip"
	"regexp"
	"slices"
	"sync"
	"time"
)

// Guard decides which clients and requests may reach the bridge.
type Guard struct {
	Allow      []netip.Prefix // extra private client CIDRs (-allow)
	AllowHosts []string       // extra Host names (-allow-host), lower-case
	Docker     bool           // also accept Docker/Podman bridge subnets (-docker)
}

// dockerIface matches Docker and Podman bridge interfaces on Linux hosts.
// Docker Desktop (macOS/Windows) has none: its containers arrive via loopback.
var dockerIface = regexp.MustCompile(`^(docker\d+|docker_gwbridge|br-[0-9a-f]{12}|podman\d+|cni-podman\d+)$`)

// DockerNets returns the host's address on each Docker/Podman bridge, with
// that bridge's prefix length (e.g. 172.17.0.1/16).
func DockerNets() []netip.Prefix {
	ifs, _ := net.Interfaces()
	var out []netip.Prefix
	for _, i := range ifs {
		if !dockerIface.MatchString(i.Name) {
			continue
		}
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			if n, ok := a.(*net.IPNet); ok {
				if p, err := netip.ParsePrefix(n.String()); err == nil {
					out = append(out, p)
				}
			}
		}
	}

	return out
}

// dockerNetsTTL bounds how stale the cached bridge list may be, so networks
// created after startup (compose) are still picked up quickly.
const dockerNetsTTL = 5 * time.Second

var dockerNetsCache struct {
	at   time.Time
	nets []netip.Prefix
	mu   sync.Mutex
}

// cachedDockerNets returns DockerNets, re-read at most every dockerNetsTTL:
// listing interfaces is a netlink dump on Linux, and ClientAllowed runs before
// authentication, so any private-network client could otherwise trigger one
// per request. The returned slice is shared: callers must not modify it.
func cachedDockerNets() []netip.Prefix {
	dockerNetsCache.mu.Lock()
	defer dockerNetsCache.mu.Unlock()
	if time.Since(dockerNetsCache.at) > dockerNetsTTL {
		dockerNetsCache.nets, dockerNetsCache.at = DockerNets(), time.Now()
	}

	return dockerNetsCache.nets
}

// ClientAllowed admits loopback, and private addresses inside a Docker bridge
// subnet or an -allow CIDR. Public addresses are always refused.
func (g *Guard) ClientAllowed(ip netip.Addr) bool {
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() {
		return true
	}
	if !ip.IsPrivate() {
		return false
	}
	in := func(p netip.Prefix) bool { return p.Masked().Contains(ip) }

	// Two scans, not append(nets, allow...): nets is shared and must stay read-only.
	return (g.Docker && slices.ContainsFunc(cachedDockerNets(), in)) || slices.ContainsFunc(g.Allow, in)
}
