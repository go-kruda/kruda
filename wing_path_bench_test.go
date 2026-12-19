//go:build linux || darwin

package kruda

import (
	"strings"
	"testing"
)

// BenchmarkWingPath times request parsing and path ownership without routing or file I/O.
func BenchmarkWingPath(b *testing.B) {
	for _, tc := range []struct{ name, raw, decoded string }{
		{"Thai", "/item/%E0%B9%84%E0%B8%97%E0%B8%A2", "/item/ไทย"},
		{"Multi", "/item/a%20b%2Fc%25d", "/item/a b/c%d"},
		{"Malformed", "/item/a%20b%ZZ", "/item/a%20b%ZZ"},
		{"Fallback", "/files/" + strings.Repeat("a", 128) + "%20b.txt", "/files/" + strings.Repeat("a", 128) + " b.txt"},
		{"Long", "/files/this-is-a-longer-path-with-a-directory-and-more-than-64-bytes/a%20b.txt", "/files/this-is-a-longer-path-with-a-directory-and-more-than-64-bytes/a b.txt"},
		{"Root", "/", "/"},
		{"Plain", "/item/abc123", "/item/abc123"},
		{"Space", "/item/a%20b", "/item/a b"},
		{"Static", "/files/a%20b.txt", "/files/a b.txt"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			data := []byte("GET " + tc.raw + " HTTP/1.1\r\nHost: localhost\r\n\r\n")
			b.ReportAllocs()
			for b.Loop() {
				r, n, ok := parseHTTPRequestFast(data, noLimits)
				if !ok || n != len(data) {
					b.Fatal("parse")
				}
				finalizeRequestPath(r, Preset{})
				if r.path != tc.decoded {
					b.Fatal(r.path)
				}
				releaseRequest(r)
			}
		})
	}
}

// BenchmarkWingParam includes dispatch through ServeKruda and the handler.
func BenchmarkWingParam(b *testing.B) {
	app := New(Wing())
	app.Get("/item/:id", func(c *Ctx) error { return c.Text(c.Param("id")) })
	app.Compile()
	for _, tc := range []struct{ name, raw, decoded string }{
		{"Plain", "abc123", "abc123"},
		{"Space", "a%20b", "a b"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			data := []byte("GET /item/" + tc.raw + " HTTP/1.1\r\nHost: localhost\r\n\r\n")
			b.ReportAllocs()
			for b.Loop() {
				r, n, ok := parseHTTPRequestFast(data, noLimits)
				if !ok || n != len(data) {
					b.Fatal("parse")
				}
				finalizeRequestPath(r, Preset{})
				w := acquireResponseFor(r)
				app.ServeKruda(w, r)
				if w.status != 200 || (w.stringBody != tc.decoded && string(w.body) != tc.decoded) {
					b.Fatalf("%d %q %q", w.status, w.stringBody, w.body)
				}
				releaseResponse(w)
				releaseRequest(r)
			}
		})
	}
}
