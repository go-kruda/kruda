//go:build !windows

package kruda

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"unsafe"

	"github.com/go-kruda/kruda/transport"
	"github.com/valyala/fasthttp"
)

// Pre-interned method strings avoid allocating a new string header per request.
// These are compile-time constants, so comparisons use pointer equality when possible.
var (
	methodStringGET     = "GET"
	methodStringPOST    = "POST"
	methodStringPUT     = "PUT"
	methodStringDELETE  = "DELETE"
	methodStringPATCH   = "PATCH"
	methodStringHEAD    = "HEAD"
	methodStringOPTIONS = "OPTIONS"
)

// internMethod returns a pre-interned string for standard HTTP methods,
// avoiding unsafe.String allocation on every request. Falls back to
// unsafe.String only for custom/non-standard methods.
func internMethod(b []byte) string {
	switch string(b) {
	case "GET":
		return methodStringGET
	case "PUT":
		return methodStringPUT
	case "POST":
		return methodStringPOST
	case "HEAD":
		return methodStringHEAD
	case "PATCH":
		return methodStringPATCH
	case "DELETE":
		return methodStringDELETE
	case "OPTIONS":
		return methodStringOPTIONS
	}
	return unsafe.String(unsafe.SliceData(b), len(b))
}

// ServeFastHTTP implements transport.FastHTTPHandler for zero-allocation fasthttp serving.
func (app *App) ServeFastHTTP(ctx interface{}) {
	app.ServeFast(ctx.(*fasthttp.RequestCtx))
}

// ServeFast handles a fasthttp request directly, bypassing transport selection.
// This is the fastest path for fasthttp-based benchmarks and production use.
func (app *App) ServeFast(ctx *fasthttp.RequestCtx) {
	c := app.ctxPool.Get().(*Ctx)

	// fasthttp does not recover handler panics, so without this a panic in a
	// handler or hook kills the process. A panicked Ctx is dropped, not pooled:
	// its state is whatever the panic left behind.
	defer func() {
		if rec := recover(); rec != nil {
			app.config.Logger.Error("unrecovered panic in ServeFast",
				"panic", fmt.Sprintf("%v", rec),
				"method", c.method,
				"path", c.path,
			)
			if !c.responded {
				ctx.Response.Header.Del("Content-Encoding")
				ctx.Response.Header.Set("Cache-Control", "no-store")
				ctx.SetStatusCode(500)
				ctx.SetContentType("application/json; charset=utf-8")
				ctx.SetBodyString(`{"code":500,"message":"internal server error"}`)
			}
		}
	}()

	// Only reset fields handlers actually read/write.
	// Cold fields use dirty flags — only cleaned when actually touched.
	c.app = app
	c.request = &c.embeddedFHReq
	c.writer = &c.embeddedFHResp
	c.ctx = nil
	c.method = internMethod(ctx.Method())
	c.status = 200
	c.responded = false
	c.dirty = 0
	c.routeIndex = 0

	c.embeddedFHResp.ctx = ctx
	c.embeddedFHReq.ctx = ctx

	// Reset params — just count=0, next find() overwrites used slots.
	c.params.count = 0

	// Reset fixed-slot headers from previous request to prevent stale data.
	c.contentType = ""
	c.contentLength = -1
	c.cacheControl = ""
	c.location = ""
	c.bodyParsed = false
	c.logger = nil // lazy-init in Log() — must nil to avoid stale request attributes

	// Fast path — skip cleanPath for simple paths (opt-in via WithPathTraversal or WithSecurity)
	pathBytes := ctx.Path()
	path := unsafe.String(unsafe.SliceData(pathBytes), len(pathBytes))
	if path == "" {
		c.path = "/"
	} else if app.config.PathTraversal && pathNeedsCleaning(path) {
		cleaned, err := cleanPath(path)
		if err != nil {
			ctx.SetStatusCode(400)
			ctx.SetBodyString("Bad Request")
			goto cleanup
		}
		c.path = cleaned
	} else {
		c.path = path
	}

	if len(app.secHeaders) > 0 {
		for _, kv := range app.secHeaders {
			ctx.Response.Header.Set(kv[0], kv[1])
		}
	}

	// === Lifecycle pipeline ===
	// When hasLifecycle=false (no hooks registered), this is a zero-cost branch —
	// the compiler sees a constant bool and the dead code is eliminated by PGO/inlining.

	// OnRequest hooks — fire before route matching.
	if app.hasLifecycle {
		for _, hook := range app.hooks.OnRequest {
			if err := hook(c); err != nil {
				app.handleError(c, err)
				goto response
			}
		}
	}

	{
		handlers := app.router.find(c.method, c.path, &c.params)
		if handlers == nil {
			if handlers = app.unrouted(c); handlers == nil {
				goto response
			}
		}

		c.handlers = handlers
		c.routeIndex = 0

		// BeforeHandle hooks — fire after middleware chain is set, before handler.
		if app.hasLifecycle {
			for _, hook := range app.hooks.BeforeHandle {
				if err := hook(c); err != nil {
					app.handleError(c, err)
					goto afterHandle
				}
			}
		}

		if err := c.handlers[0](c); err != nil {
			app.handleError(c, err)
		}
	}

afterHandle:
	// AfterHandle hooks — fire after handler, before response flush.
	if app.hasLifecycle {
		for _, hook := range app.hooks.AfterHandle {
			if err := hook(c); err != nil {
				app.handleError(c, err)
			}
		}
	}

	// Post-handler flush: only needed if handler used SetBody() lazy path.
	// Most handlers call Send*/SendBytes* which set responded=true, so this is rarely taken.
	if !c.responded && c.body != nil {
		c.responded = true
		fhCtx := c.embeddedFHResp.ctx
		if c.contentType != "" {
			fhCtx.Response.Header.SetContentType(c.contentType)
		}
		bodyLen := len(c.body)
		if c.contentLength >= 0 {
			fhCtx.Response.Header.SetContentLength(c.contentLength)
		} else {
			fhCtx.Response.Header.SetContentLength(bodyLen)
		}
		if c.cacheControl != "" {
			fhCtx.Response.Header.Set("Cache-Control", c.cacheControl)
		}
		if c.location != "" {
			fhCtx.Response.Header.Set("Location", c.location)
		}
		if len(c.respHeaders) > 0 {
			for k, vals := range c.respHeaders {
				for i, v := range vals {
					if i == 0 {
						fhCtx.Response.Header.Set(k, v)
					} else {
						fhCtx.Response.Header.Add(k, v)
					}
				}
			}
		}
		if len(c.cookies) > 0 {
			for _, cookie := range c.cookies {
				fhCtx.Response.Header.Add("Set-Cookie", formatCookie(cookie))
			}
		}
		fhCtx.SetStatusCode(c.status)
		fhCtx.Response.SetBody(c.body)
		c.body = nil
	}

response:
	// OnResponse hooks — fire after body flush so hooks can inspect final state.
	// Always runs — even on 404 and OnRequest errors — so metrics/logging hooks work.
	if app.hasLifecycle {
		for _, hook := range app.hooks.OnResponse {
			_ = hook(c) // errors are logged but don't affect the response
		}
	}

cleanup:
	// Cleanup before returning to pool.
	// Clear transport references — they're per-request from fasthttp.
	c.embeddedFHResp.ctx = nil
	c.embeddedFHReq.ctx = nil
	c.request = nil
	c.writer = nil
	c.ctx = nil
	c.handlers = nil

	// Dirty-flag cleanup: only clear fields that were actually touched.
	// On the typical plaintext/JSON hot path, dirty=0 and this entire block is skipped.
	if d := c.dirty; d != 0 {
		if d&dirtyHeaders != 0 {
			clear(c.headers)
		}
		if d&dirtyRespHdrs != 0 {
			clear(c.respHeaders)
		}
		if d&dirtyLocals != 0 {
			clear(c.locals)
		}
		// Shrink oversized maps to prevent unbounded pool memory growth.
		if d&(dirtyHeaders|dirtyRespHdrs|dirtyLocals) != 0 {
			c.shrinkMaps()
		}
		if d&dirtyCookies != 0 {
			c.cookies = c.cookies[:0]
		}
		if d&dirtyBody != 0 {
			c.body = nil
		}
		if d&dirtyBodyBytes != 0 {
			c.bodyBytes = nil
			c.bodyErr = nil
		}
		if d&dirtyCtx != 0 {
			c.ctx = nil
		}
		if d&dirtyMultipart != 0 {
			if c.multipartForm != nil {
				_ = c.multipartForm.RemoveAll()
				c.multipartForm = nil
			}
		}
	}

	app.ctxPool.Put(c)
}

type fhReqAdapter struct {
	ctx *fasthttp.RequestCtx
}

func (r *fhReqAdapter) Method() string               { return string(r.ctx.Method()) }
func (r *fhReqAdapter) Path() string                 { return string(r.ctx.Path()) }
func (r *fhReqAdapter) Header(key string) string     { return string(r.ctx.Request.Header.Peek(key)) }
func (r *fhReqAdapter) Body() ([]byte, error)        { return r.ctx.PostBody(), nil }
func (r *fhReqAdapter) QueryParam(key string) string { return string(r.ctx.QueryArgs().Peek(key)) }
func (r *fhReqAdapter) PeerAddr() string             { return r.ctx.RemoteAddr().String() }

func (r *fhReqAdapter) ForwardedHeaders() (string, int, string, int) {
	xff := r.ctx.Request.Header.PeekAll("X-Forwarded-For")
	n := len(xff)
	var a string
	if n > 0 {
		a = string(xff[0])
	}
	xri := r.ctx.Request.Header.PeekAll("X-Real-IP")
	m := len(xri)
	var b string
	if m > 0 {
		b = string(xri[0])
	}
	return a, n, b, m
}

func (r *fhReqAdapter) RemoteAddr() string        { return r.ctx.RemoteAddr().String() }
func (r *fhReqAdapter) Cookie(name string) string { return string(r.ctx.Request.Header.Cookie(name)) }
func (r *fhReqAdapter) RawQuery() string          { return string(r.ctx.URI().QueryString()) }

func (r *fhReqAdapter) RawRequest() any          { return r.ctx }
func (r *fhReqAdapter) Context() context.Context { return r.ctx }

func (r *fhReqAdapter) MultipartForm(maxBytes int64) (*multipart.Form, error) {
	// fasthttp can cache the parsed form before the app checks its own limit.
	if maxBytes > 0 && int64(r.ctx.Request.Header.ContentLength()) > maxBytes {
		return nil, transport.ErrBodyTooLarge
	}
	form, err := r.ctx.Request.MultipartFormWithLimit(int(maxBytes))
	if errors.Is(err, fasthttp.ErrBodyTooLarge) {
		return nil, transport.ErrBodyTooLarge
	}
	return form, err
}

func (w *fhRespAdapter) SetFileStream(file io.ReadCloser, size int64) {
	bodySize := int(size)
	if int64(bodySize) != size {
		bodySize = -1
	}
	w.ctx.SetBodyStream(file, bodySize)
}

type fhRespAdapter struct {
	ctx *fasthttp.RequestCtx
}

func (w *fhRespAdapter) WriteHeader(code int)           { w.ctx.SetStatusCode(code) }
func (w *fhRespAdapter) Write(data []byte) (int, error) { return w.ctx.Write(data) }
func (w *fhRespAdapter) Header() transport.HeaderMap    { return &fhHeaderAdapter{ctx: w.ctx} }

type fhHeaderAdapter struct {
	ctx *fasthttp.RequestCtx
}

// Set and Add drop a field whose name is not a token, as net/http does:
// fasthttp cleans line breaks out of values but writes names as given.
func (h *fhHeaderAdapter) Set(key, value string) {
	if isValidHeaderKey(key) {
		h.ctx.Response.Header.Set(key, value)
	}
}
func (h *fhHeaderAdapter) Get(key string) string { return string(h.ctx.Response.Header.Peek(key)) }
func (h *fhHeaderAdapter) Del(key string)        { h.ctx.Response.Header.Del(key) }
func (h *fhHeaderAdapter) Add(key, value string) {
	if isValidHeaderKey(key) {
		h.ctx.Response.Header.Add(key, value)
	}
}

// tryFastHTTPText attempts to send text response directly via fasthttp without transport interface.
// Returns true if successful (fasthttp context available), false otherwise.
func (c *Ctx) tryFastHTTPText(s string) bool {
	if c.embeddedFHResp.ctx != nil {
		if !c.canBypassHeaderWrite(false) {
			return false
		}
		c.responded = true
		ctx := c.embeddedFHResp.ctx
		ctx.SetStatusCode(c.status)
		ctx.Response.Header.SetContentType("text/plain; charset=utf-8")
		ctx.SetBodyString(s)
		return true
	}
	return false
}

// tryFastHTTPJSONDirect encodes v as JSON and writes it to the fasthttp response with zero-copy.
// Uses sonic.Marshal (allocates []byte) + SetBodyRaw (references without memcpy).
// This eliminates two sources of overhead vs the pooled-buffer path:
//   - jsonBufPool.Get/Put → pool contention at high concurrency
//   - SetBody memcpy → unnecessary copy into fasthttp's buffer
//
// Safety: fasthttp handlers are synchronous. The data slice lives from Marshal
// through response write (same goroutine), so SetBodyRaw is safe.
// After fasthttp writes the response, the slice becomes eligible for GC.
func (c *Ctx) tryFastHTTPJSONDirect(v any) bool {
	if c.embeddedFHResp.ctx == nil {
		return false
	}
	if !c.canBypassHeaderWrite(false) {
		return false
	}
	enc := c.app.config.JSONEncoder
	if enc == nil {
		return false
	}
	data, err := enc(v)
	if err != nil {
		return false
	}
	c.responded = true
	ctx := c.embeddedFHResp.ctx
	ctx.SetStatusCode(c.status)
	ctx.Response.Header.SetContentTypeBytes(jsonContentType)
	ctx.Response.SetBodyRaw(data) // zero-copy: reference only, no memcpy
	return true
}

// tryFastHTTPJSON attempts to send a JSON response directly via fasthttp without transport interface.
// Used by jsonSend() when data is already marshaled (e.g. custom encoder path).
// Returns true if successful (fasthttp context available), false otherwise.
func (c *Ctx) tryFastHTTPJSON(data []byte) bool {
	if c.embeddedFHResp.ctx != nil {
		if !c.canBypassHeaderWrite(false) {
			return false
		}
		c.responded = true
		ctx := c.embeddedFHResp.ctx
		ctx.SetStatusCode(c.status)
		ctx.Response.Header.SetContentTypeBytes(jsonContentType)
		ctx.Response.SetBody(data)
		return true
	}
	return false
}
