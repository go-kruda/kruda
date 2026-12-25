package ratelimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-kruda/kruda"
)

// TestDefaultKeyFollowsAppTrustedProxies trusts a proxy on the app only. Two
// clients behind it must get their own buckets instead of sharing the proxy's.
func TestDefaultKeyFollowsAppTrustedProxies(t *testing.T) {
	app := kruda.New(kruda.NetHTTP(), kruda.WithTrustProxy(true), kruda.WithTrustedProxies("192.0.2.10"))
	app.Use(New(Config{Max: 1, Window: time.Minute}))
	app.Get("/", func(c *kruda.Ctx) error { return c.Text("ok") })
	do := func(client string) int {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "192.0.2.10:1234"
		req.Header.Set("X-Forwarded-For", client)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := do("198.51.100.1"); got != 200 {
		t.Fatalf("first client: %d, want 200", got)
	}
	if got := do("198.51.100.2"); got != 200 {
		t.Fatalf("second client behind the same proxy: %d, want 200", got)
	}
	if got := do("198.51.100.1"); got != http.StatusTooManyRequests {
		t.Fatalf("first client again: %d, want 429", got)
	}
}

// TestTrustedProxyRange trusts 10.0.0.0/8, either on the app or on the limiter.
// Clients behind a proxy in the range keep their own buckets. A peer outside it
// cannot get a fresh bucket by changing its forwarding headers.
func TestTrustedProxyRange(t *testing.T) {
	const network = "10.0.0.0/8"
	for _, tc := range []struct {
		name    string
		options []kruda.Option
		limiter []string
	}{
		{"app", []kruda.Option{kruda.WithTrustProxy(true), kruda.WithTrustedProxies(network)}, nil},
		{"limiter", nil, []string{network}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewMemoryStore(time.Minute, 2*time.Minute)
			defer store.Stop()
			app := kruda.New(append([]kruda.Option{kruda.NetHTTP()}, tc.options...)...)
			app.Use(New(Config{Max: 1, Window: time.Minute, Store: store, TrustedProxies: tc.limiter}))
			app.Get("/", func(c *kruda.Ctx) error { return c.Text("ok") })
			for _, step := range []struct {
				peer, header, client string
				want                 int
			}{
				{"10.0.0.1:1", "X-Forwarded-For", "198.51.100.1", 200},
				{"10.200.0.9:1", "X-Forwarded-For", "198.51.100.2", 200},
				{"10.200.0.9:1", "X-Forwarded-For", "198.51.100.1", 429},
				{"[::ffff:10.0.0.7]:1", "X-Forwarded-For", "198.51.100.1", 429},
				{"11.0.0.1:1", "X-Forwarded-For", "198.51.100.3", 200},
				{"11.0.0.1:1", "X-Forwarded-For", "198.51.100.4", 429},
				{"11.0.0.1:1", "X-Forwarded-For", "198.51.100.5, 10.0.0.1", 429},
				{"11.0.0.1:1", "X-Real-IP", "198.51.100.6", 429},
			} {
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				req.RemoteAddr = step.peer
				req.Header.Set(step.header, step.client)
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, req)
				if rec.Code != step.want {
					t.Fatalf("peer %s, %s %q: status %d, want %d", step.peer, step.header, step.client, rec.Code, step.want)
				}
			}
		})
	}
}
