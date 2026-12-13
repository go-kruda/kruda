//go:build linux || darwin

package kruda

import "testing"

// BenchmarkWingQueryBinding measures typed binding from a real wingRequest
// with a plain (unescaped) query, the common case the decoding fix must not slow.
func BenchmarkWingQueryBinding(b *testing.B) {
	const raw = "id=9&page=3&active=false&score=2.5&name=alice"
	app := New()
	parser := buildInputParser[generatedBinderInput]()
	generated := bindGeneratedBinderInputAttested()
	for label, parse := range map[string]func(*Ctx) (any, error){
		"reflection": func(c *Ctx) (any, error) {
			v, err := parser.parse(c)
			return v, err
		},
		"generated": func(c *Ctx) (any, error) { v, err := generated(c); return v, err },
	} {
		b.Run(label, func(b *testing.B) {
			resp := acquireResponse()
			defer releaseResponse(resp)
			c := newCtx(app)
			c.resetWing(resp, &wingRequest{method: "GET", path: "/users/42", query: raw, keepAlive: true})
			b.ReportAllocs()
			for b.Loop() {
				if _, err := parse(c); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("QueryParam", func(b *testing.B) {
		req := &wingRequest{query: raw}
		b.ReportAllocs()
		for b.Loop() {
			if req.QueryParam("name") != "alice" {
				b.Fatal("lookup")
			}
		}
	})
}
