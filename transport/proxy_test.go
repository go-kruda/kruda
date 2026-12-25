package transport

import (
	"fmt"
	"testing"
)

type proxyTestRequest struct {
	Request
	peer, xff, xri string
	n, m           int
}

func (r *proxyTestRequest) PeerAddr() string { return r.peer }
func (r *proxyTestRequest) ForwardedHeaders() (string, int, string, int) {
	return r.xff, r.n, r.xri, r.m
}

func TestProxyPolicy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		peer    string
		trusted []string
		xff     string
		n       int
		xri     string
		m       int
		want    string
	}{
		{name: "empty allowlist", peer: "127.0.0.1:8", xff: "192.0.2.1", n: 1, want: "127.0.0.1"},
		{name: "untrusted peer", peer: "198.51.100.1:8", trusted: []string{"127.0.0.1"}, xff: "192.0.2.1", n: 1, want: "198.51.100.1"},
		{name: "nearest untrusted", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1", "10.0.0.2"}, xff: "attacker, 192.0.2.1, 10.0.0.2", n: 1, want: "192.0.2.1"},
		{name: "all trusted", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1", "10.0.0.2"}, xff: "10.0.0.2, 127.0.0.1", n: 1, want: "10.0.0.2"},
		{name: "invalid visited hop", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1"}, xff: "192.0.2.1, invalid", n: 1, xri: "192.0.2.2", m: 1, want: "127.0.0.1"},
		{name: "empty present", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1"}, n: 1, xri: "192.0.2.2", m: 1, want: "127.0.0.1"},
		{name: "duplicates", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1"}, xff: "192.0.2.1", n: 2, want: "127.0.0.1"},
		{name: "xri duplicate", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1"}, xri: "192.0.2.2", m: 2, want: "127.0.0.1"},
		{name: "xri", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1"}, xri: "192.0.2.2", m: 1, want: "192.0.2.2"},
		{name: "mapped", peer: "127.0.0.1:8", trusted: []string{"::ffff:127.0.0.1"}, xff: "::ffff:192.0.2.1", n: 1, want: "192.0.2.1"},
		{name: "ipv6", peer: "[::1]:8", trusted: []string{"::1"}, xff: "2001:0db8:0:0:0:0:0:1", n: 1, want: "2001:db8::1"},
		{name: "zone denied", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1"}, xff: "fe80::1%en0", n: 1, want: "127.0.0.1"},
		{name: "invalid config", peer: "127.0.0.1:8", trusted: []string{"127.0.0.1/8", "bad"}, xff: "192.0.2.1", n: 1, want: "127.0.0.1"},
		{name: "range peer", peer: "10.1.2.3:8", trusted: []string{"10.0.0.0/8"}, xff: "192.0.2.1", n: 1, want: "192.0.2.1"},
		{name: "range spoofed xff from outside", peer: "11.0.0.1:8", trusted: []string{"10.0.0.0/8"}, xff: "192.0.2.1, 10.0.0.2", n: 1, want: "11.0.0.1"},
		{name: "range spoofed xri from outside", peer: "11.0.0.1:8", trusted: []string{"10.0.0.0/8"}, xri: "10.0.0.2", m: 1, want: "11.0.0.1"},
		{name: "range stops at nearest outside hop", peer: "10.0.0.1:8", trusted: []string{"10.0.0.0/8"}, xff: "10.9.9.9, 192.0.2.1, 10.0.0.2", n: 1, want: "192.0.2.1"},
		{name: "range and exact ip", peer: "127.0.0.1:8", trusted: []string{"10.0.0.0/8", "127.0.0.1"}, xff: "192.0.2.1, 10.0.0.2", n: 1, want: "192.0.2.1"},
		{name: "ipv6 range", peer: "[2001:db8::5]:8", trusted: []string{"2001:db8::/32"}, xff: "192.0.2.1", n: 1, want: "192.0.2.1"},
		{name: "ipv6 range spoofed from outside", peer: "[2001:db9::5]:8", trusted: []string{"2001:db8::/32"}, xff: "192.0.2.1", n: 1, want: "2001:db9::5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := NewProxyPolicy(tc.trusted)
			r := &proxyTestRequest{peer: tc.peer, xff: tc.xff, n: tc.n, xri: tc.xri, m: tc.m}
			if got := p.ClientIP(r); got != tc.want {
				t.Fatalf("got=%q want=%q", got, tc.want)
			}
		})
	}
	if got := NewProxyPolicy(nil).ClientIP(nil); got != "" {
		t.Fatalf("nil request: %q", got)
	}
	if got := NewProxyPolicy(nil).ClientIP(directPeerOnlyRequest{}); got != "127.0.0.1" {
		t.Fatalf("no raw peer: %q", got)
	}
}

func TestProxyPolicyTrustedPeer(t *testing.T) {
	for _, tc := range []struct {
		entry, peer string
		want        bool
	}{
		{"10.0.0.0/8", "10.0.0.0", true},
		{"10.0.0.0/8", "10.255.255.255:80", true},
		{"10.0.0.0/8", "9.255.255.255", false},
		{"10.0.0.0/8", "11.0.0.0", false},
		{"10.0.0.0/8", "[::ffff:10.1.2.3]:80", true},
		{"10.0.0.0/8", "[::ffff:11.1.2.3]:80", false},
		{"10.0.0.1/32", "10.0.0.1", true},
		{"10.0.0.1/32", "10.0.0.2", false},
		{"0.0.0.0/0", "198.51.100.1", true},
		{"0.0.0.0/0", "2001:db8::1", false},
		{"2001:db8::/32", "[2001:db8:ffff::1]:80", true},
		{"2001:db8::/32", "[2001:db9::1]:80", false},
		{"2001:db8::1/128", "2001:db8::1", true},
		{"::/0", "2001:db8::1", true},
		{"::/0", "198.51.100.1", false},
		{"::/0", "::ffff:198.51.100.1", false},
		{"::ffff:10.0.0.0/104", "10.1.2.3", true},
		{"::ffff:10.0.0.0/104", "::ffff:10.1.2.3", true},
		{"::ffff:10.0.0.0/104", "11.1.2.3", false},
		{"::ffff:0:0/96", "198.51.100.1", true},
		{"::ffff:0:0/96", "2001:db8::1", false},
		{"fe80::/10", "fe80::1%eth0", false},
	} {
		if got := NewProxyPolicy([]string{tc.entry}).IsTrustedPeer(tc.peer); got != tc.want {
			t.Errorf("entry %q peer %q: trusted=%v want %v", tc.entry, tc.peer, got, tc.want)
		}
	}
	if (ProxyPolicy{}).IsTrustedPeer("127.0.0.1") {
		t.Error("zero policy trusted a peer")
	}
}

// An entry that is not an address or a network must be dropped without
// affecting the entries beside it.
func TestProxyPolicyIgnoresInvalidRanges(t *testing.T) {
	entries := []string{
		"", "/", "/8", "10.0.0.0/", "10.0.0.0/33", "10.0.0.0/-1", "10.0.0.0/08",
		"10.0.0.0/255.0.0.0", "10.0.0/8", "10.0.0.5/8", " 10.0.0.0/8", "10.0.0.0/8 ",
		"10.0.0.0/8,11.0.0.0/8", "10.0.0.0/8/8", "10.0.0.0-10.0.0.9", "10.0.0.*",
		"2001:db8::1/32", "2001:db8::/129", "fe80::%eth0/10",
	}
	// A mapped network shorter than /96 has no IPv4 form.
	for bits := range 96 {
		entries = append(entries, fmt.Sprintf("::ffff:0:0/%d", bits), fmt.Sprintf("::ffff:10.0.0.0/%d", bits))
	}
	peers := []string{"0.0.0.0", "10.0.0.0", "10.0.0.5", "11.0.0.1", "2001:db8::1", "fe80::1", "::", "::1"}
	for _, entry := range entries {
		p := NewProxyPolicy([]string{entry, "192.0.2.10", "198.51.100.0/24"})
		for _, peer := range peers {
			if p.IsTrustedPeer(peer) {
				t.Errorf("invalid entry %q trusted %q", entry, peer)
			}
		}
		if !p.IsTrustedPeer("192.0.2.10") || !p.IsTrustedPeer("198.51.100.7") {
			t.Errorf("invalid entry %q dropped the valid entries", entry)
		}
	}
}

type directPeerOnlyRequest struct{ Request }

func (directPeerOnlyRequest) RemoteAddr() string { return "127.0.0.1:1234" }
