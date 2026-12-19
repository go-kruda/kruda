package kruda

import (
	"bytes"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
)

// Method returns the HTTP method (GET, POST, etc.).
func (c *Ctx) Method() string { return c.method }

// Path returns the request path.
func (c *Ctx) Path() string { return c.path }

// Route returns the matched route pattern (e.g. "/users/:id").
// Returns the raw path if no pattern was matched (static routes).
func (c *Ctx) Route() string {
	if c.params.pattern != "" {
		return c.params.pattern
	}
	return c.path
}

// Param returns a path parameter value by name.
func (c *Ctx) Param(name string) string {
	return c.params.get(name)
}

// ParamInt returns a path parameter parsed as int.
func (c *Ctx) ParamInt(name string) (int, error) {
	return strconv.Atoi(c.params.get(name))
}

// Query returns a query parameter value by name, with optional default.
// An empty query value (?flag= or ?flag) returns the default.
func (c *Ctx) Query(name string, def ...string) string {
	if c.request != nil {
		if v := c.request.QueryParam(name); v != "" {
			return v
		}
	} else if v := c.tryQueryFastHTTP(name); v != "" {
		return v
	}
	if len(def) > 0 {
		return def[0]
	}
	return ""
}

// RawQuery returns the raw query string for single-pass binding, and whether
// the transport supports it. Only transports whose QueryParam matches the
// scanner contract report true: first equals-bearing occurrence wins and
// bare tokens are ignored. A query holding '%' or '+' reports false, because
// the scanner does not unescape and Query does. Callers must fall back to
// per-field Query when ok is false.
//
// This is experimental API for generated binders (see cmd/bindgen);
// its shape may change before any release.
func (c *Ctx) RawQuery() (raw string, ok bool) {
	if c.request == nil {
		return "", false
	}
	if q, bound := c.request.(interface{ bindingQuery() string }); bound {
		raw = q.bindingQuery()
		return raw, strings.IndexByte(raw, '%') < 0 && strings.IndexByte(raw, '+') < 0
	}
	return "", false
}

// QueryInt returns a query parameter parsed as int.
func (c *Ctx) QueryInt(name string, def ...int) int {
	s := c.Query(name)
	if s == "" {
		if len(def) > 0 {
			return def[0]
		}
		return 0
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		if len(def) > 0 {
			return def[0]
		}
		return 0
	}
	return v
}

// Header returns a request header value (lazy parsed, cached).
// Keys are normalized to canonical form so lookups are case-insensitive.
func (c *Ctx) Header(name string) string {
	key := http.CanonicalHeaderKey(name)
	if v, ok := c.headers[key]; ok {
		return v
	}
	if r := c.Request(); r != nil {
		v := r.Header(name)
		if v != "" {
			c.dirty |= dirtyHeaders
			c.headers[key] = v
		}
		return v
	}
	return ""
}

// Cookie returns the value of the named cookie via the transport interface.
func (c *Ctx) Cookie(name string) string {
	if r := c.Request(); r != nil {
		return r.Cookie(name)
	}
	return ""
}

// IsTrustedProxy reports whether the immediate socket peer is a configured trusted proxy.
func (c *Ctx) IsTrustedProxy() bool {
	if !c.app.config.TrustProxy {
		return false
	}
	peer, ok := c.Request().(interface{ PeerAddr() string })
	return ok && c.app.proxyPolicy.IsTrustedPeer(peer.PeerAddr())
}

// IP returns the client's IP address.
func (c *Ctx) IP() string {
	if r := c.Request(); r != nil {
		if c.app.config.TrustProxy {
			return c.app.proxyPolicy.ClientIP(r)
		}
		addr := r.RemoteAddr()
		if peer, ok := r.(interface{ PeerAddr() string }); ok {
			addr = peer.PeerAddr()
		}
		if host, _, err := net.SplitHostPort(addr); err == nil {
			addr = host
		}
		if ip, err := netip.ParseAddr(addr); err == nil {
			return ip.Unmap().String()
		}
		return addr
	}
	return ""
}

// BodyBytes returns the raw request body as a safe copy.
func (c *Ctx) BodyBytes() ([]byte, error) {
	if !c.bodyParsed {
		if c.request != nil {
			data, err := c.request.Body()
			// A custom transport may have a higher limit than the app.
			if limit := c.app.config.BodyLimit; err == nil && limit > 0 && len(data) > limit {
				data, err = nil, ErrBodyTooLarge
			}
			c.bodyBytes = bytes.Clone(data)
			c.bodyErr = err
		} else if data, ok := c.tryBodyBytesFastHTTP(); ok {
			// fasthttp path — PostBody() never returns an error
			c.bodyBytes = bytes.Clone(data)
		}
		c.dirty |= dirtyBodyBytes
		c.bodyParsed = true
	}
	return c.bodyBytes, c.bodyErr
}

// BodyString returns the request body as a string.
// Discards body read errors for convenience — use BodyBytes() if you need error handling.
func (c *Ctx) BodyString() string {
	b, _ := c.BodyBytes()
	return string(b)
}

// Bind parses the request body into the given struct.
func (c *Ctx) Bind(v any) error {
	body, err := c.BodyBytes()
	if err != nil {
		if isBodyTooLarge(err) {
			return NewError(413, "request entity too large", err)
		}
		return BadRequest("failed to read request body")
	}
	if len(body) == 0 {
		return BadRequest("empty request body")
	}
	return c.app.config.JSONDecoder(body, v)
}
