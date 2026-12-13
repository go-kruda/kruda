//go:build linux || darwin

package kruda

import (
	"net/url"
	"testing"
)

// TestWingQueryParamDecodesLikeNetHTTP pins Wing's query lookup to the
// net/http transport, which reads url.ParseQuery(raw).Get(key).
func TestWingQueryParamDecodesLikeNetHTTP(t *testing.T) {
	for _, tt := range []struct{ raw, key string }{
		{"name=plain", "name"},
		{"name=a%20b", "name"},
		{"name=a+b", "name"},
		{"name=100%25", "name"},
		{"name=%E0%B9%84%E0%B8%97%E0%B8%A2", "name"},
		{"na%6De=encoded-key", "name"},
		{"na+me=x", "na me"},
		{"name=%zz&name=ok", "name"},
		{"na%zz=x&name=ok", "name"},
		{"name=%2", "name"},
		{"id=1&name=a%2Bb", "name"},
		{"name=x%26y%3Dz&id=2", "id"},
	} {
		want, _ := url.ParseQuery(tt.raw) // keeps the valid pairs, like the net/http transport
		req := &wingRequest{query: tt.raw}
		if got := req.QueryParam(tt.key); got != want.Get(tt.key) {
			t.Errorf("QueryParam(%q) on %q = %q, net/http gives %q", tt.key, tt.raw, got, want.Get(tt.key))
		}
	}
}

// TestRawQueryDeclinesEscapedQueries proves escaped queries leave the raw
// scanner, so generated binders fall back to the decoding per-field path.
func TestRawQueryDeclinesEscapedQueries(t *testing.T) {
	app := New()
	for raw, wantBound := range map[string]bool{
		"id=8&name=bob": true,
		"":              true,
		"name=a%20b":    false,
		"name=a+b":      false,
	} {
		resp := acquireResponse()
		c := newCtx(app)
		c.resetWing(resp, &wingRequest{method: "GET", path: "/", query: raw, keepAlive: true})
		got, bound := c.RawQuery()
		if bound != wantBound || (bound && got != raw) {
			t.Errorf("RawQuery on %q = (%q, %t), want bound=%t", raw, got, bound, wantBound)
		}
		releaseResponse(resp)
	}
}

// TestTypedBindingDecodesQueryOnWing checks both binders end to end on a
// Wing request: the reflection parser and the generated binder must agree
// on decoded values.
func TestTypedBindingDecodesQueryOnWing(t *testing.T) {
	app := New()
	parser := buildInputParser[generatedBinderInput]()
	for raw, wantName := range map[string]string{
		"name=a%20b":                       "a b",
		"name=a+b&id=3":                    "a b",
		"na%6De=key&page=2":                "key",
		"name=%E0%B9%84%E0%B8%97%E0%B8%A2": "ไทย",
	} {
		for label, bind := range map[string]func(*Ctx) (any, error){
			"reflection": func(c *Ctx) (any, error) { v, err := parser.parse(c); return v.Interface(), err },
			"generated":  func(c *Ctx) (any, error) { v, err := mustBindGeneratedBinder(t)(c); return v.Interface(), err },
		} {
			resp := acquireResponse()
			c := newCtx(app)
			c.resetWing(resp, &wingRequest{method: "GET", path: "/users/42", query: raw, keepAlive: true})
			got, err := bind(c)
			releaseResponse(resp)
			if err != nil {
				t.Fatalf("%s %q: %v", label, raw, err)
			}
			if name := got.(generatedBinderInput).Name; name != wantName {
				t.Errorf("%s %q: Name=%q, want %q", label, raw, name, wantName)
			}
		}
	}
}
