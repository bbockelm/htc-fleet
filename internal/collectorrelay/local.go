package collectorrelay

import (
	"net"
	"slices"
	"strings"
)

// LocalAdvertisers wraps an authorizer so that only a peer on this host may
// advertise: the relay's commands at their ADVERTISE levels.
func LocalAdvertisers(authorize func(perm, peerAddr, user string) bool) func(perm, peerAddr, user string) bool {
	perms := Perms()
	return func(perm, peerAddr, user string) bool {
		if slices.Contains(perms, perm) && !localPeer(peerAddr) {
			return false
		}
		return authorize(perm, peerAddr, user)
	}
}

// localPeer reports whether peerAddr, "host:port", is on this host: a
// loopback address, one of this host's own, or a Unix socket.
func localPeer(peerAddr string) bool {
	host, _, err := net.SplitHostPort(peerAddr)
	if err != nil {
		host = peerAddr
	}
	if host == "" || strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") {
		return true
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}
