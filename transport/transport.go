package transport

import (
	"context"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Transport defines the network layer interface.
// Implementations can be net/http, fasthttp, or custom transports.
type Transport interface {
	ListenAndServe(addr string, handler Handler) error
	Serve(ln net.Listener, handler Handler) error
	Shutdown(ctx context.Context) error
}

// TLSServer is implemented by transports that can apply configured TLS to a listener.
type TLSServer interface {
	ServeTLS(ln net.Listener, handler Handler) error
}

// Handler is the core request handler interface that transports call.
type Handler interface {
	ServeKruda(w ResponseWriter, r Request)
}

// FastHTTPHandler is an optional interface that Handler implementations can
// satisfy to enable zero-allocation fasthttp serving. FastHTTPTransport
// checks for this at startup and calls ServeFast directly, bypassing the
// generic ServeKruda path (which allocates adapter objects per request).
type FastHTTPHandler interface {
	ServeFastHTTP(ctx interface{}) // accepts *fasthttp.RequestCtx as interface{} to avoid import cycle
}

// HandlerFunc is an adapter to allow use of ordinary functions as Handler.
type HandlerFunc func(w ResponseWriter, r Request)

// ServeKruda calls f(w, r).
func (f HandlerFunc) ServeKruda(w ResponseWriter, r Request) {
	f(w, r)
}

// Request abstracts an incoming HTTP request.
type Request interface {
	Method() string
	Path() string
	Header(key string) string
	Body() ([]byte, error)
	QueryParam(key string) string
	// RemoteAddr is the socket peer unless PeerAddr exposes it separately.
	RemoteAddr() string
	Cookie(name string) string
	RawRequest() any // underlying *http.Request or *fasthttp.RequestCtx
	Context() context.Context
	MultipartForm(maxBytes int64) (*multipart.Form, error)
}

// ResponseWriter abstracts the HTTP response writer.
type ResponseWriter interface {
	WriteHeader(statusCode int)
	Header() HeaderMap
	Write(data []byte) (int, error)
}

// StaticResponder is an optional interface for ResponseWriters that support
// pre-built static responses (e.g., Wing transport). When SetStaticResponse
// is called, the transport skips normal response serialization and writes
// the pre-built bytes directly.
type StaticResponder interface {
	SetStaticResponse(data []byte)
}

// FileSender is an optional interface for ResponseWriters that support
// sendfile(2) zero-copy file transfer (e.g., Wing transport). SetSendFile
// transfers ownership of fd to the ResponseWriter, which must close it.
type FileSender interface {
	SetSendFile(fd int32, size int64)
}

// FileStreamer is an optional response capability for bounded-memory file delivery.
// SetFileStream transfers ownership of file. The transport sends exactly size bytes
// after the response headers and closes file on completion, replacement, or failure.
type FileStreamer interface {
	SetFileStream(file io.ReadCloser, size int64)
}

// JSONResponder is an optional interface for ResponseWriters that support
// a zero-copy JSON fast path — bypasses header interface overhead.
// Implement SetJSON(status int, data []byte) to write status + Content-Type:json + body in one shot.
// An implementation may reference data until the response is sent, so the
// caller must not change it, and may never write to it.
type JSONResponder interface {
	SetJSON(status int, data []byte)
}

// StringResponder is an optional interface for ResponseWriters that support
// a zero-copy string-body fast path (e.g., Wing transport). SetStringBody
// writes status + Content-Type + Content-Length + body in one shot; the
// body string is referenced, never copied, which is safe because Go strings
// are immutable.
type StringResponder interface {
	SetStringBody(status int, contentType, body string)
}

// PresetConfigurator is an optional interface for transports that support
// per-route tuning (e.g., Wing transport). SetRoutePreset is called during
// route registration to configure dispatch/buffer/response modes per route.
type PresetConfigurator interface {
	SetRoutePreset(method, path string, preset any)
}

// HeaderMap abstracts response header manipulation.
type HeaderMap interface {
	Set(key, value string)
	Add(key, value string) // appends a value (for multi-value headers like Set-Cookie)
	Get(key string) string
	Del(key string)
}

// DirectHeaderAccess is an optional interface that HeaderMap implementations
// can implement to provide direct access to the underlying http.Header for optimization.
type DirectHeaderAccess interface {
	DirectHeader() http.Header
}

// AllHeadersProvider is implemented by transports that can enumerate all headers.
type AllHeadersProvider interface {
	AllHeaders() map[string]string
}

// AllQueryProvider is implemented by transports that can enumerate all query params.
type AllQueryProvider interface {
	AllQuery() map[string]string
}

// --- Static response cache ---

var staticCache sync.Map // staticKey → *staticEntry

type staticKey struct {
	status      int
	contentType string
	body        string
}

type staticEntry struct {
	resp []byte
}

// Pre-computed status lines for static responses.
var staticStatusLines [600][]byte

func init() {
	for code := range staticStatusLines {
		if text := http.StatusText(code); text != "" {
			staticStatusLines[code] = []byte("HTTP/1.1 " + strconv.Itoa(code) + " " + text + "\r\n")
		}
	}
	// RFC 9110 renamed 413; http.StatusText keeps the older phrase.
	staticStatusLines[413] = []byte("HTTP/1.1 413 Content Too Large\r\n")
}

// GetStaticResponse returns a cached pre-built HTTP response.
// The Date header is captured when the response is first built. Cached response
// bytes are immutable so they can be shared safely across workers.
func GetStaticResponse(status int, contentType string, body []byte) []byte {
	key := staticKey{status: status, contentType: contentType, body: string(body)}
	if v, ok := staticCache.Load(key); ok {
		return v.(*staticEntry).resp
	}
	b := buildStaticPrefix(status, contentType, len(body))
	if status != 204 && status != 304 {
		b = append(b, body...)
	}
	return storeStaticResponse(key, b)
}

// GetStaticResponseString is like GetStaticResponse but avoids []byte(s) allocation.
func GetStaticResponseString(status int, contentType, body string) []byte {
	key := staticKey{status: status, contentType: contentType, body: body}
	if v, ok := staticCache.Load(key); ok {
		return v.(*staticEntry).resp
	}
	b := buildStaticPrefix(status, contentType, len(body))
	if status != 204 && status != 304 {
		b = append(b, body...)
	}
	return storeStaticResponse(key, b)
}

func buildStaticPrefix(status int, contentType string, bodyLen int) []byte {
	if status < 200 || status > 999 {
		status = 200 // cannot head a final response; Wing sends these as 200 too
	}
	var b []byte
	if status > 0 && status < len(staticStatusLines) && staticStatusLines[status] != nil {
		b = append(b, staticStatusLines[status]...)
	} else {
		b = append(b, "HTTP/1.1 "...)
		b = strconv.AppendInt(b, int64(status), 10)
		b = append(b, " Unknown\r\n"...)
	}
	b = append(b, "Date: "...)
	b = append(b, time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT")...)
	b = append(b, "\r\n"...)
	if contentType != "" {
		b = append(b, "Content-Type: "...)
		b = append(b, contentType...)
		b = append(b, "\r\n"...)
	}
	if status == 204 || status == 304 {
		return append(b, "\r\n"...)
	}
	b = append(b, "Content-Length: "...)
	b = strconv.AppendInt(b, int64(bodyLen), 10)
	b = append(b, "\r\n\r\n"...)
	return b
}

func storeStaticResponse(key staticKey, b []byte) []byte {
	entry := &staticEntry{resp: b}
	actual, _ := staticCache.LoadOrStore(key, entry)
	return actual.(*staticEntry).resp
}
