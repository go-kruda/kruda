package transport

import "testing"

func BenchmarkProxyPolicyClientIP(b *testing.B) {
	for _, bc := range []struct {
		name    string
		trusted []string
	}{
		{"exact", []string{"127.0.0.1", "10.0.0.2"}},
		{"range", []string{"127.0.0.0/8", "10.0.0.0/8"}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			p := NewProxyPolicy(bc.trusted)
			r := &proxyTestRequest{peer: "127.0.0.1:8", xff: "192.0.2.1, 10.0.0.2", n: 1}
			b.ReportAllocs()
			for b.Loop() {
				_ = p.ClientIP(r)
			}
		})
	}
}
