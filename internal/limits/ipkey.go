package limits

import (
	"net/netip"
	"strings"
)

// ClientKey is the per-address bucket key of a request (ADR-0069):
//
//   - a PUBLIC socket peer is the key, and forwarded is ignored: on a pod
//     reachable directly, any client can type X-Forwarded-For, so it must not
//     choose its own bucket;
//   - a loopback, private, link-local or ULA peer is the deployment's own
//     proxy (the ingress, the Cloudflare Tunnel), so the forwarded address it
//     vouches for is the key, when that is public;
//   - otherwise (an in-cluster caller) ok is false and the caller skips the
//     per-address bucket.
//
// The key is the address's prefix: IPv4 /32, IPv6 /64 (one subscriber
// usually holds a whole /64). IPv4-mapped IPv6 is unmapped first.
func ClientKey(peer netip.Addr, forwarded string) (key string, ok bool) {
	if !peer.IsValid() {
		return "", false
	}
	peer = peer.Unmap()
	if public(peer) {
		return prefix(peer), true
	}
	fwd, err := netip.ParseAddr(strings.TrimSpace(forwarded))
	if err != nil {
		return "", false
	}
	fwd = fwd.Unmap()
	if !public(fwd) {
		return "", false
	}
	return prefix(fwd), true
}

func public(a netip.Addr) bool {
	return a.IsValid() && !a.IsLoopback() && !a.IsPrivate() && !a.IsLinkLocalUnicast() &&
		!a.IsUnspecified() && !a.IsLinkLocalMulticast() && !a.IsMulticast()
}

func prefix(a netip.Addr) string {
	bits := 32
	if a.Is6() {
		bits = 64
	}
	p, _ := a.Prefix(bits)
	return p.String()
}
