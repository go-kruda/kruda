package transport

import (
	"net"
	"net/netip"
	"strings"
)

// ProxyConfigProvider exposes transport forwarding settings for application
// defaults. Explicit application proxy options take precedence.
type ProxyConfigProvider interface {
	ProxyConfig() (bool, []string)
}

// ProxyPolicy resolves client IPs through an allowlist of proxy IPs and CIDR
// ranges. Invalid entries are ignored, so an empty or invalid list trusts no
// peer. The zero value trusts no peer.
type ProxyPolicy struct{ list *proxyList }

// proxyList sits behind a pointer so that ProxyPolicy, which transports copy
// into every request, stays one word.
type proxyList struct {
	ips    map[netip.Addr]struct{}
	ranges []netip.Prefix
}

// NewProxyPolicy builds a policy from IPv4 or IPv6 addresses such as
// "10.0.0.1" and CIDR ranges such as "10.0.0.0/8". IPv4-mapped IPv6 entries
// match as IPv4, and an IPv6 range never matches an IPv4 peer. A range must be
// written as its network address: "10.0.0.5/8" is invalid and ignored.
func NewProxyPolicy(entries []string) ProxyPolicy {
	l := &proxyList{ips: make(map[netip.Addr]struct{}, len(entries))}
	for _, raw := range entries {
		if ip, ok := proxyIP(raw); ok {
			l.ips[ip] = struct{}{}
		} else if r, ok := proxyRange(raw); ok {
			l.ranges = append(l.ranges, r)
		}
	}
	return ProxyPolicy{list: l}
}

// trusts reports whether an unmapped address is in the allowlist.
func (p ProxyPolicy) trusts(ip netip.Addr) bool {
	if p.list == nil {
		return false
	}
	if _, ok := p.list.ips[ip]; ok {
		return true
	}
	for _, r := range p.list.ranges {
		if r.Contains(ip) {
			return true
		}
	}
	return false
}

// ClientIP returns the canonical socket peer or a validated forwarded client.
// Without PeerAddr, RemoteAddr is treated as the direct peer and forwarding
// headers are ignored.
func (p ProxyPolicy) ClientIP(r Request) string {
	if r == nil {
		return ""
	}
	peer, hasPeer := r.(interface{ PeerAddr() string })
	raw := ""
	if hasPeer {
		raw = peer.PeerAddr()
	} else {
		raw = r.RemoteAddr()
	}
	ip, ok := proxyPeerIP(raw)
	if !ok {
		return ""
	}
	remote := ip.String()
	if !hasPeer {
		return remote
	}
	if !p.trusts(ip) {
		return remote
	}
	h, ok := r.(interface {
		ForwardedHeaders() (string, int, string, int)
	})
	if !ok {
		return remote
	}
	xff, n, xri, m := h.ForwardedHeaders()
	if n > 1 || m > 1 {
		return remote
	}
	if n == 1 {
		rest := xff
		for {
			i := strings.LastIndexByte(rest, ',')
			part := rest
			if i >= 0 {
				part = rest[i+1:]
			}
			hop, ok := proxyIP(strings.TrimSpace(part))
			if !ok {
				return remote
			}
			if i < 0 || !p.trusts(hop) {
				return hop.String()
			}
			rest = rest[:i]
		}
	}
	if m == 1 {
		if hop, ok := proxyIP(strings.TrimSpace(xri)); ok {
			return hop.String()
		}
	}
	return remote
}

// IsTrustedPeer reports whether the supplied socket address is in the proxy allowlist.
func (p ProxyPolicy) IsTrustedPeer(addr string) bool {
	ip, ok := proxyPeerIP(addr)
	return ok && p.trusts(ip)
}

func proxyPeerIP(raw string) (netip.Addr, bool) {
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	return proxyIP(raw)
}

func proxyIP(raw string) (netip.Addr, bool) {
	ip, err := netip.ParseAddr(raw)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

// proxyRange parses a CIDR range. Host bits must be zero: "10.0.0.5/8" more
// likely means one proxy than 16 million addresses, so it is not trusted.
func proxyRange(raw string) (netip.Prefix, bool) {
	r, err := netip.ParsePrefix(raw)
	if err != nil || r != r.Masked() {
		return netip.Prefix{}, false
	}
	// Peers are unmapped before matching, so the range must be too. A zero-host
	// range with a mapped address always has at least 96 bits.
	if r.Addr().Is4In6() {
		r = netip.PrefixFrom(r.Addr().Unmap(), r.Bits()-96)
	}
	return r, true
}
