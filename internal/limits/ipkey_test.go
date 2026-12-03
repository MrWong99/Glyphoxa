package limits_test

import (
	"net/netip"
	"testing"

	"github.com/MrWong99/Glyphoxa/internal/limits"
)

func TestClientKey(t *testing.T) {
	t.Parallel()
	addr := netip.MustParseAddr
	cases := []struct {
		name      string
		peer      netip.Addr
		forwarded string
		wantKey   string
		wantOK    bool
	}{
		// An exposed pod: a forged X-Forwarded-For must not pick the bucket.
		{"PublicPeerIgnoresForwarded", addr("203.0.113.7"), "10.0.0.1", "203.0.113.7/32", true},
		{"PublicPeerNoForwarded", addr("203.0.113.7"), "", "203.0.113.7/32", true},
		// The trusted ingress / tunnel shape.
		{"PrivatePeerUsesForwarded", addr("10.42.0.5"), "198.51.100.9", "198.51.100.9/32", true},
		{"LoopbackPeerUsesForwarded", addr("127.0.0.1"), " 198.51.100.9 ", "198.51.100.9/32", true},
		// An in-cluster caller: no public address to key on.
		{"PrivatePeerPrivateForwardedSkips", addr("10.42.0.5"), "10.42.0.6", "", false},
		{"PrivatePeerNoForwardedSkips", addr("10.42.0.5"), "", "", false},
		{"PrivatePeerGarbageForwardedSkips", addr("10.42.0.5"), "not-an-ip", "", false},
		{"IPv6SameSlash64OneKey", addr("2001:db8:1:2:aaaa::1"), "", "2001:db8:1:2::/64", true},
		{"IPv6ForwardedSlash64", addr("fd00::1"), "2001:db8:1:2:ffff::9", "2001:db8:1:2::/64", true},
		{"IPv4Mapped", addr("::ffff:203.0.113.7"), "", "203.0.113.7/32", true},
		{"IPv4MappedForwarded", addr("::ffff:10.0.0.1"), "::ffff:198.51.100.9", "198.51.100.9/32", true},
		{"LinkLocalPeerUsesForwarded", addr("fe80::1"), "198.51.100.9", "198.51.100.9/32", true},
		{"InvalidPeer", netip.Addr{}, "198.51.100.9", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key, ok := limits.ClientKey(tc.peer, tc.forwarded)
			if key != tc.wantKey || ok != tc.wantOK {
				t.Fatalf("ClientKey(%v, %q) = %q, %v; want %q, %v", tc.peer, tc.forwarded, key, ok, tc.wantKey, tc.wantOK)
			}
		})
	}
	a, _ := limits.ClientKey(addr("2001:db8:1:2::1"), "")
	b, _ := limits.ClientKey(addr("2001:db8:1:2:ffff:ffff:ffff:ffff"), "")
	if a != b {
		t.Fatalf("one /64 gave two keys: %q, %q", a, b)
	}
}
