//go:build linux || darwin

package kruda

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/go-kruda/kruda/transport"
)

// Compile-time interface assertions.
var (
	_ transport.Request        = (*wingRequest)(nil)
	_ transport.ResponseWriter = (*wingResponse)(nil)
	_ transport.HeaderMap      = (*wingHeaders)(nil)
)

// ----------------------------- HTTP parser -----------------------------

// parseHTTPRequest parses a raw HTTP/1.1 request from buf.
// All strings are safe copies (no reference to buf after return).
// Returns (nil, 0, false) if the request is incomplete or exceeds limits.
// On success, consumed is the number of bytes used by the parsed request,
// allowing callers to preserve any pipelined data that follows.
func parseHTTPRequest(data []byte, limits parserLimits) (*wingRequest, int, bool) {
	return parseHTTPRequestInternal(data, limits, false, nil)
}

func parseHTTPRequestFast(data []byte, limits parserLimits) (*wingRequest, int, bool) {
	return parseHTTPRequestInternal(data, limits, true, nil)
}

// parseHTTPRequestOwnedBody parses a complete header block whose body was
// accumulated separately. The request takes body as its own, so the body is
// not joined to the header and copied again. body must be exactly the
// declared Content-Length and must not be reused by the caller.
func parseHTTPRequestOwnedBody(header, body []byte, limits parserLimits) (*wingRequest, bool) {
	if len(body) == 0 {
		return nil, false
	}
	r, _, ok := parseHTTPRequestInternal(header, limits, false, body)
	if ok && len(r.body) == 0 {
		// The header declared no body, so the accumulated bytes are not its body.
		releaseRequest(r)
		return nil, false
	}
	return r, ok
}

// wingExtraHeader is one request header outside the knownHeader fast-path
// set, stored lowercase-keyed for case-insensitive lookup in Header().
type wingExtraHeader struct{ k, v string }

func parseHTTPRequestInternal(data []byte, limits parserLimits, unsafePath bool, ownedBody []byte) (*wingRequest, int, bool) {
	// RFC 7230 §3.5: skip leading CRLF before request-line.
	skip := 0
	for skip+1 < len(data) && data[skip] == '\r' && data[skip+1] == '\n' {
		skip += 2
	}
	if skip > 0 {
		data = data[skip:]
	}

	// Find end of headers.
	headerEnd := bytes.Index(data, crlfcrlf)
	if headerEnd < 0 {
		return nil, 0, false
	}
	bodyStart := headerEnd + 4

	// Parse request line: "METHOD /path HTTP/1.x\r\n"
	lineEnd := bytes.IndexByte(data, '\n')
	if lineEnd < 0 {
		return nil, 0, false
	}
	line := data[:lineEnd]
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}

	sp1 := bytes.IndexByte(line, ' ')
	if sp1 <= 0 {
		return nil, 0, false
	}
	sp2 := bytes.IndexByte(line[sp1+1:], ' ')
	if sp2 < 0 {
		return nil, 0, false
	}
	sp2 += sp1 + 1
	if sp2 <= sp1+1 {
		return nil, 0, false
	}

	// Validate request line format — version must be exactly "HTTP/X.Y"
	// (mirrors net/http's ParseHTTPVersion: 8 bytes, single digits, dot at
	// index 6). A bare "HTTP/" or a truncated/oversized version string is
	// malformed and must be rejected, not accepted (anti-smuggling: a front
	// proxy validating strictly would see a different verdict than Wing).
	version := line[sp2+1:]
	if !isValidHTTPVersion(version) {
		return nil, 0, false
	}
	http11OrLater := requiresHostHeader(version)
	http10 := version[5] == '1' && version[7] == '0'

	// Method must be a valid RFC 7230 token (net/http's isToken rule); a
	// method containing a delimiter/CTL byte (e.g. a quote) is rejected so
	// Wing never accepts a request line a strict reader would reject
	// (anti-smuggling).
	rawMethod := line[:sp1]
	if !isValidTokenName(rawMethod) {
		return nil, 0, false
	}

	// Safe copies via string().
	method := wingInternMethod(rawMethod)
	rawPath := line[sp1+1 : sp2]

	// Request-target must start with '/' or be exactly '*'.
	if len(rawPath) == 0 || (rawPath[0] != '/' && !bytes.Equal(rawPath, bStar)) {
		return nil, 0, false
	}

	var path, query string
	if qi := bytes.IndexByte(rawPath, '?'); qi >= 0 {
		path = copyOrUnsafeString(rawPath[:qi], unsafePath)
		query = string(rawPath[qi+1:])
	} else if len(rawPath) == 1 && rawPath[0] == '/' {
		path = "/"
	} else {
		path = copyOrUnsafeString(rawPath, unsafePath)
	}

	pathUnsafe := unsafePath && path != "/"
	if len(path) > 1 && !limits.keepRawPath {
		if first := strings.IndexByte(path, '%'); first >= 0 {
			// Preserve the original path if any escape is malformed.
			if decoded, ok := decodeWingPath(path, first); ok {
				path = decoded
				pathUnsafe = false
			}
		}
	}

	// Parse headers (only fields we need).
	contentLength := 0
	contentType := ""
	cookie := ""
	host := ""
	accept := ""
	connection := ""
	forwardedFor := ""
	realIP := ""
	forwardedForSeen := false // first header wins even if its value is empty (net/http Get)
	forwardedForCount := 0
	realIPCount := 0
	realIPSeen := false
	hostSeen := false
	hostUnsafe := false
	acceptUnsafe := false
	connectionUnsafe := false
	connectionSeen := false
	connectionClose := false
	connectionKeepAlive := false
	headerCount := 0
	contentLengthSeen := false
	hasTE := false
	hasCL := false
	var extraHdrs [8]wingExtraHeader
	extraN := 0
	var extraOverflow []wingExtraHeader // spills only when a request carries >8 non-fast headers

	pos := lineEnd + 1
	for pos < headerEnd {
		nlIdx := bytes.IndexByte(data[pos:headerEnd], '\n')
		var hline []byte
		if nlIdx < 0 {
			// Last header line: its own "\r\n" was already consumed as the
			// first half of the crlfcrlf terminator, so this window must
			// hold ONLY the line content — no '\r' at all. A '\r' here is a
			// stray/doubled CR that net/http's line reader keeps as part of
			// the line and rejects on; silently stripping it here would
			// make Wing looser than a strict reader (anti-smuggling).
			hline = data[pos:headerEnd]
			if bytes.IndexByte(hline, '\r') >= 0 {
				return nil, 0, false
			}
			pos = headerEnd
		} else {
			// Reject bare LF (without preceding CR) as line terminator.
			absIdx := pos + nlIdx
			if absIdx == 0 || data[absIdx-1] != '\r' {
				return nil, 0, false
			}
			hline = data[pos : pos+nlIdx]
			pos += nlIdx + 1
		}
		if len(hline) > 0 && hline[len(hline)-1] == '\r' {
			hline = hline[:len(hline)-1]
		}

		// RFC 9112 §5.2: obs-fold (a continuation line starting with SP/HTAB)
		// is unconditionally illegal in a request, on EVERY header line, not
		// just the first — there is no such thing as a legal continuation
		// here. A front proxy that unfolds this onto the previous line's
		// value would see a corrupted combined value (e.g. a mangled
		// Content-Length) and reject; parsing it here as a separate header
		// would silently diverge from that stricter reader (anti-smuggling).
		if len(hline) > 0 && (hline[0] == ' ' || hline[0] == '\t') {
			return nil, 0, false
		}

		colon := bytes.IndexByte(hline, ':')
		if colon < 0 {
			// RFC 9112 §5: every field line must contain a colon; a line
			// without one is either obs-fold (forbidden in requests) or
			// garbage. Rejecting keeps Wing's view identical to any
			// front proxy's (anti-smuggling).
			return nil, 0, false
		}

		// R1: header count limit (only when configured > 0).
		headerCount++
		if limits.maxHeaderCount > 0 && headerCount > limits.maxHeaderCount {
			return nil, 0, false
		}

		// R1: header size limit — full line (key + ":" + value).
		if limits.maxHeaderSize > 0 && len(hline) > limits.maxHeaderSize {
			return nil, 0, false
		}

		key := hline[:colon]
		val := trimHTTPSpaces(hline[colon+1:])

		// RFC 9112 §5.1: no whitespace is allowed between the field-name and
		// the colon. net/http's textproto reader rejects this outright rather
		// than tolerating it, precisely because implementations disagree on
		// whether to strip it — accepting it here would silently normalize
		// "Content-Length\t: 5" to a real Content-Length header while a
		// stricter reader (or front proxy) rejects the request outright
		// (anti-smuggling). Check the RAW key's last byte before any
		// trimming, since trimming would erase the evidence.
		if len(key) > 0 && (key[len(key)-1] == ' ' || key[len(key)-1] == '\t') {
			return nil, 0, false
		}

		// Reject CTL bytes in header values (CRLF injection + anti-smuggling:
		// net/http rejects any CTL byte other than HTAB in a header value).
		if hasInvalidHeaderValueByte(val) {
			return nil, 0, false
		}

		switch knownHeader(key) {
		case headerContentLength:
			// Reject duplicate Content-Length headers.
			if contentLengthSeen {
				return nil, 0, false
			}
			contentLengthSeen = true
			hasCL = true

			// Reject non-numeric Content-Length values.
			if !isAllDigits(val) {
				return nil, 0, false
			}
			contentLength = btoi(val)
			continue
		case headerContentType:
			contentType = string(val)
			continue
		case headerConnection:
			hasClose, hasKeepAlive := scanConnectionTokens(val)
			connectionClose = connectionClose || hasClose
			connectionKeepAlive = connectionKeepAlive || hasKeepAlive
			// Retain the FIRST Connection value so Header("Connection") works
			// (e.g. a WebSocket "Connection: Upgrade" check). First-wins matches
			// net/http's http.Header.Get, so c.Header("Connection") is identical
			// across transports; persistence detection above still scans every
			// line. Zero-copy like host/accept.
			if !connectionSeen {
				connectionSeen = true
				connection = copyOrUnsafeString(val, unsafePath)
				connectionUnsafe = unsafePath && len(val) > 0
			}
			continue
		case headerTransferEncoding:
			hasTE = true
			continue
		case headerCookie:
			cookie = string(val)
			continue
		case headerHost:
			// RFC 7230 §5.4: a server MUST reject any request message that
			// contains more than one Host header field — net/http's
			// ReadRequest enforces this ("too many Host headers"). Silently
			// keeping the last value here would let Wing accept a request a
			// strict reader rejects (anti-smuggling: two Host-aware
			// intermediaries could route the same bytes differently).
			if hostSeen {
				return nil, 0, false
			}
			if !isValidHostHeader(val) {
				return nil, 0, false
			}
			hostSeen = true
			host = copyOrUnsafeString(val, unsafePath)
			hostUnsafe = unsafePath && len(val) > 0
			continue
		case headerAccept:
			accept = copyOrUnsafeString(val, unsafePath)
			acceptUnsafe = unsafePath && len(val) > 0
			continue
		case headerForwardedFor:
			forwardedForCount++
			if !forwardedForSeen {
				forwardedForSeen = true
				forwardedFor = string(val)
			}
			continue
		case headerRealIP:
			realIPCount++
			if !realIPSeen {
				realIPSeen = true
				realIP = string(val)
			}
			continue
		}

		key = trimHTTPSpaces(key)

		// Validate header name characters (RFC 7230 token set).
		if !isValidTokenName(key) {
			return nil, 0, false
		}

		switch knownHeader(key) {
		case headerContentLength:
			// Reject duplicate Content-Length headers.
			if contentLengthSeen {
				return nil, 0, false
			}
			contentLengthSeen = true
			hasCL = true

			// Reject non-numeric Content-Length values.
			if !isAllDigits(val) {
				return nil, 0, false
			}
			contentLength = btoi(val)
		case headerContentType:
			contentType = string(val)
		case headerConnection:
			hasClose, hasKeepAlive := scanConnectionTokens(val)
			connectionClose = connectionClose || hasClose
			connectionKeepAlive = connectionKeepAlive || hasKeepAlive
			// Retain the FIRST Connection value (first-wins, matching net/http) —
			// see the fast-path case above for the rationale.
			if !connectionSeen {
				connectionSeen = true
				connection = copyOrUnsafeString(val, unsafePath)
				connectionUnsafe = unsafePath && len(val) > 0
			}
		case headerTransferEncoding:
			hasTE = true
		case headerCookie:
			cookie = string(val)
		case headerHost:
			// Mirror the fast-path check above: reject a duplicate Host
			// header rather than silently keeping the last value (RFC 7230
			// §5.4, anti-smuggling).
			if hostSeen {
				return nil, 0, false
			}
			if !isValidHostHeader(val) {
				return nil, 0, false
			}
			hostSeen = true
			host = copyOrUnsafeString(val, unsafePath)
			hostUnsafe = unsafePath && len(val) > 0
		case headerAccept:
			accept = copyOrUnsafeString(val, unsafePath)
			acceptUnsafe = unsafePath && len(val) > 0
		case headerForwardedFor:
			forwardedForCount++
			if !forwardedForSeen {
				forwardedForSeen = true
				forwardedFor = string(val)
			}
		case headerRealIP:
			realIPCount++
			if !realIPSeen {
				realIPSeen = true
				realIP = string(val)
			}
		default:
			lk := make([]byte, len(key))
			for i, c := range key {
				if c >= 'A' && c <= 'Z' {
					lk[i] = byte(c + 32)
				} else {
					lk[i] = byte(c)
				}
			}
			h := wingExtraHeader{string(lk), string(val)}
			if extraN < len(extraHdrs) {
				extraHdrs[extraN] = h
				extraN++
			} else {
				if extraOverflow == nil {
					wingHeaderSpills.Add(1)
				}
				extraOverflow = append(extraOverflow, h)
			}
		}
	}
	if http11OrLater && !hostSeen {
		return nil, 0, false
	}

	// HTTP/1.0 closes by default and requires an explicit keep-alive token.
	// HTTP/1.1 and later persist by default. A close token always wins,
	// including when it appears on another Connection field line.
	keepAlive := !connectionClose && (http11OrLater || http10 && connectionKeepAlive)

	// Reject requests with both Transfer-Encoding and Content-Length (RFC 7230 §3.3.3).
	if hasTE && hasCL {
		return nil, 0, false
	}

	// Reject any Transfer-Encoding: Wing does not decode chunked request bodies,
	// and refusing them closes off TE-based smuggling.
	if hasTE {
		return nil, 0, false
	}

	// Verify body completeness.
	if contentLength > maxContentLength {
		return nil, 0, false // reject oversized requests
	}
	if contentLength > 0 {
		// Over BodyLimit — reject here so the slow-path classifier emits a 413.
		// Catches complete in-buffer bodies that fit the read buffer but exceed
		// the limit (the slow path alone only sees bodies larger than the buffer).
		if limits.bodyLimit > 0 && contentLength > limits.bodyLimit {
			return nil, 0, false
		}
		var body []byte
		consumed := bodyStart + contentLength
		if ownedBody == nil {
			if bodyStart+contentLength > len(data) {
				return nil, 0, false // incomplete body
			}
			body = make([]byte, contentLength) // safe copy
			copy(body, data[bodyStart:bodyStart+contentLength])
		} else {
			// The header block must end exactly where the owned body begins.
			if contentLength != len(ownedBody) || bodyStart != len(data) {
				return nil, 0, false
			}
			body = ownedBody
		}
		r := acquireRequest()
		r.method = method
		r.path = path
		r.query = query
		r.body = body
		r.contentType = contentType
		r.cookie = cookie
		r.host = host
		r.accept = accept
		r.connection = connection
		r.forwardedFor = forwardedFor
		r.forwardedForCount = forwardedForCount
		r.realIPCount = realIPCount
		r.realIP = realIP
		r.hostUnsafe = hostUnsafe
		r.acceptUnsafe = acceptUnsafe
		r.connectionUnsafe = connectionUnsafe
		// Copy only the populated inline slots; a full value-array copy would
		// move the whole array every request even when there are no extra
		// headers. Slots past extraN are never read (Header scans [0:extraN]),
		// so leaving their stale (bounded) contents is harmless.
		copy(r.extraHdrs[:extraN], extraHdrs[:extraN])
		r.extraN = extraN
		r.extraOverflow = extraOverflow
		r.keepAlive = keepAlive
		r.pathUnsafe = pathUnsafe
		return r, skip + consumed, true
	}

	r := acquireRequest()
	r.method = method
	r.path = path
	r.query = query
	r.contentType = contentType
	r.cookie = cookie
	r.host = host
	r.accept = accept
	r.connection = connection
	r.forwardedFor = forwardedFor
	r.forwardedForCount = forwardedForCount
	r.realIPCount = realIPCount
	r.realIP = realIP
	r.hostUnsafe = hostUnsafe
	r.acceptUnsafe = acceptUnsafe
	r.connectionUnsafe = connectionUnsafe
	// Copy only the populated inline slots (see the with-body path above for
	// why a full value-array copy is avoided on the hot path).
	copy(r.extraHdrs[:extraN], extraHdrs[:extraN])
	r.extraN = extraN
	r.extraOverflow = extraOverflow
	r.keepAlive = keepAlive
	r.pathUnsafe = pathUnsafe
	return r, skip + bodyStart, true
}

func copyOrUnsafeString(b []byte, unsafeOK bool) string {
	if !unsafeOK {
		return string(b)
	}
	if len(b) == 0 {
		return ""
	}
	return unsafe.String(&b[0], len(b))
}

var pathHex = func() [256]byte {
	var h [256]byte
	for i := range h {
		h[i] = 0xff
	}
	for i, c := range "0123456789abcdef" {
		h[c] = byte(i)
	}
	for i, c := range "ABCDEF" {
		h[c] = byte(i + 10)
	}
	return h
}()

// decodeWingPath starts at the first percent sign. The stack buffer keeps
// short paths to one pass and one allocation for the owned string.
func decodeWingPath(path string, first int) (string, bool) {
	var buf [128]byte
	if len(path) > len(buf) {
		decoded, err := url.PathUnescape(path)
		return decoded, err == nil
	}
	n := copy(buf[:], path[:first])
	for i := first; i < len(path); i++ {
		b := path[i]
		if b == '%' {
			if i+2 >= len(path) {
				return "", false
			}
			hi, lo := pathHex[path[i+1]], pathHex[path[i+2]]
			if hi|lo == 0xff {
				return "", false
			}
			b = hi<<4 | lo
			i += 2
		}
		buf[n] = b
		n++
	}
	return string(buf[:n]), true
}

func finalizeRequestPath(r *wingRequest, f Preset) {
	if !r.pathUnsafe {
		return
	}
	if f.path != "" && r.path == f.path {
		r.path = f.path
	} else {
		r.path = strings.Clone(r.path)
	}
	r.pathUnsafe = false
}

func finalizeRequestCommonHeaders(r *wingRequest) {
	if r.hostUnsafe {
		r.host = strings.Clone(r.host)
		r.hostUnsafe = false
	}
	if r.acceptUnsafe {
		r.accept = strings.Clone(r.accept)
		r.acceptUnsafe = false
	}
	if r.connectionUnsafe {
		r.connection = strings.Clone(r.connection)
		r.connectionUnsafe = false
	}
}

var (
	crlfcrlf          = []byte("\r\n\r\n")
	bContentLength    = []byte("content-length")
	bContentType      = []byte("content-type")
	bConnection       = []byte("connection")
	bClose            = []byte("close")
	bKeepAlive        = []byte("keep-alive")
	bTransferEncoding = []byte("transfer-encoding")
	bExpect           = []byte("expect")
	bCookie           = []byte("cookie")
	bHost             = []byte("host")
	bAccept           = []byte("accept")
	bForwardedFor     = []byte("x-forwarded-for")
	bRealIP           = []byte("x-real-ip")
	bStar             = []byte("*")
	wing100Continue   = []byte("HTTP/1.1 100 Continue\r\n\r\n")
)

const (
	headerUnknown uint8 = iota
	headerContentLength
	headerContentType
	headerConnection
	headerTransferEncoding
	headerCookie
	headerHost
	headerAccept
	headerForwardedFor
	headerRealIP
)

func knownHeader(key []byte) uint8 {
	switch len(key) {
	case 4:
		if asciiEqualFold(key, bHost) {
			return headerHost
		}
	case 6:
		if asciiEqualFold(key, bCookie) {
			return headerCookie
		}
		if asciiEqualFold(key, bAccept) {
			return headerAccept
		}
	case 9:
		if asciiEqualFold(key, bRealIP) {
			return headerRealIP
		}
	case 15:
		if asciiEqualFold(key, bForwardedFor) {
			return headerForwardedFor
		}
	case 10:
		if asciiEqualFold(key, bConnection) {
			return headerConnection
		}
	case 12:
		if asciiEqualFold(key, bContentType) {
			return headerContentType
		}
	case 14:
		if asciiEqualFold(key, bContentLength) {
			return headerContentLength
		}
	case 17:
		if asciiEqualFold(key, bTransferEncoding) {
			return headerTransferEncoding
		}
	}
	return headerUnknown
}

// noLimits is a zero-value parserLimits (all unlimited).
var noLimits = parserLimits{}

type parseStatus uint8

const (
	parseNeedHeaderMore parseStatus = iota // headers not complete, buffer not full
	parseHeaderTooLarge                    // headers exceed limit / buffer
	parseMalformed                         // protocol error
	parseBadRequest                        // invalid, duplicate, or missing required Host
	parseChunked                           // Transfer-Encoding: chunked body (unsupported)
	parseBodyTooLarge                      // Content-Length > bodyLimit
	parseNeedBody                          // valid headers, body incomplete; need N body bytes total
)

// classifyIncomplete inspects a buffer for which parseHTTPRequestFast returned
// ok==false and decides why. It validates the request line + headers but does
// not allocate a request. need is the total Content-Length when status==parseNeedBody.
// expectContinue is true if the request has "Expect: 100-continue" header.
func classifyIncomplete(data []byte, limits parserLimits) (status parseStatus, need int, expectContinue bool) {
	// strip leading CRLF (mirror parseHTTPRequestInternal)
	for len(data) >= 2 && data[0] == '\r' && data[1] == '\n' {
		data = data[2:]
	}
	headerEnd := bytes.Index(data, crlfcrlf)
	if headerEnd < 0 {
		// Headers still arriving: wait for more. Don't reject on accumulated
		// bytes here — that made the verdict depend on TCP segmentation (a
		// small-line/large-total header block was served when it arrived in one
		// read but 431'd when split). Oversized headers are caught per-line once
		// the block is complete, or by the buffer-full path (ReadBufSize is the
		// total backstop).
		return parseNeedHeaderMore, 0, false
	}
	// Request line must be well-formed.
	// Include the first CRLF of the header terminator so a request with no
	// fields still exposes its complete request line for Host classification.
	lineEnd := bytes.IndexByte(data[:headerEnd+2], '\n')
	if lineEnd <= 0 {
		return parseMalformed, 0, false
	}
	line := data[:lineEnd]
	if line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	sp1 := bytes.IndexByte(line, ' ')
	if sp1 <= 0 {
		return parseMalformed, 0, false
	}
	sp2 := bytes.IndexByte(line[sp1+1:], ' ')
	if sp2 < 0 {
		return parseMalformed, 0, false
	}
	sp2 += sp1 + 1
	if sp2 <= sp1+1 {
		return parseMalformed, 0, false
	}
	version := line[sp2+1:]
	if !isValidHTTPVersion(version) {
		return parseMalformed, 0, false
	}
	requireHost := requiresHostHeader(version)
	hasTE := false
	hasCL := false
	hostSeen := false
	cl := 0
	pos := lineEnd + 1
	for pos < headerEnd {
		nl := bytes.IndexByte(data[pos:headerEnd], '\n')
		var hline []byte
		if nl < 0 {
			// Mirror parseHTTPRequestInternal: the last header line's own
			// "\r\n" was already consumed by the crlfcrlf terminator match,
			// so a '\r' surviving in this window is a stray/doubled CR —
			// reject rather than silently accept (anti-smuggling).
			hline = data[pos:headerEnd]
			if bytes.IndexByte(hline, '\r') >= 0 {
				return parseMalformed, 0, false
			}
			pos = headerEnd
		} else {
			hline = data[pos : pos+nl]
			pos += nl + 1
		}
		if n := len(hline); n > 0 && hline[n-1] == '\r' {
			hline = hline[:n-1]
		}
		// Mirror parseHTTPRequestInternal: obs-fold is illegal on EVERY
		// header line of a request, not just the first (RFC 9112 §5.2).
		if len(hline) > 0 && (hline[0] == ' ' || hline[0] == '\t') {
			return parseMalformed, 0, false
		}
		// A single over-limit header line is 431, not a silent close — mirror
		// the parser's per-line check so the client learns why it was rejected.
		if limits.maxHeaderSize > 0 && len(hline) > limits.maxHeaderSize {
			return parseHeaderTooLarge, 0, false
		}
		colon := bytes.IndexByte(hline, ':')
		if colon <= 0 {
			return parseMalformed, 0, false
		}
		// RFC 9112 §5.1: mirror parseHTTPRequestInternal's rejection of
		// whitespace between the field-name and the colon (anti-smuggling —
		// see the comment there for the full rationale). Check the raw
		// key's last byte before trimming.
		if raw := hline[:colon]; len(raw) > 0 && (raw[len(raw)-1] == ' ' || raw[len(raw)-1] == '\t') {
			return parseMalformed, 0, false
		}
		name := trimHTTPSpaces(hline[:colon])
		val := trimHTTPSpaces(hline[colon+1:])
		// Mirror parseHTTPRequestInternal's header-value byte validation.
		if hasInvalidHeaderValueByte(val) {
			return parseMalformed, 0, false
		}
		switch knownHeader(name) {
		case headerContentLength:
			if hasCL {
				return parseMalformed, 0, false // duplicate CL
			}
			hasCL = true
			n, err := strconv.Atoi(string(val))
			if err != nil || n < 0 {
				return parseMalformed, 0, false
			}
			cl = n
		case headerTransferEncoding:
			hasTE = true
		case headerHost:
			if hostSeen || !isValidHostHeader(val) {
				return parseBadRequest, 0, false
			}
			hostSeen = true
		default:
			if asciiEqualFold(name, bExpect) {
				if asciiEqualFold(val, []byte("100-continue")) {
					expectContinue = true
				}
			}
		}
	}
	if requireHost && !hostSeen {
		return parseBadRequest, 0, false
	}
	if hasTE && hasCL {
		return parseMalformed, 0, false
	}
	if hasTE {
		return parseChunked, 0, false
	}
	if !hasCL || cl == 0 {
		return parseMalformed, 0, false
	}
	// The parser's own ceiling holds without a BodyLimit too.
	if cl > maxContentLength || limits.bodyLimit > 0 && cl > limits.bodyLimit {
		return parseBodyTooLarge, 0, expectContinue
	}
	return parseNeedBody, cl, expectContinue
}

// tokenTable is a lookup table for RFC 7230 token characters.
// token = 1*tchar
// tchar = "!" / "#" / "$" / "%" / "&" / "'" / "*" / "+" / "-" / "." /
//
//	"^" / "_" / "`" / "|" / "~" / DIGIT / ALPHA
var tokenTable [128]bool

func init() {
	// DIGIT
	for c := '0'; c <= '9'; c++ {
		tokenTable[c] = true
	}
	// ALPHA
	for c := 'A'; c <= 'Z'; c++ {
		tokenTable[c] = true
	}
	for c := 'a'; c <= 'z'; c++ {
		tokenTable[c] = true
	}
	// Special tchar
	for _, c := range "!#$%&'*+-.^_`|~" {
		tokenTable[c] = true
	}
}

func asciiEqualFold(a []byte, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 32
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 32
		}
		if ca != cb {
			return false
		}
	}
	return true
}

// scanConnectionTokens reports persistence directives in a comma-separated
// Connection field value. It compares byte slices in place so the request
// parser's fast path remains allocation-free.
func scanConnectionTokens(value []byte) (hasClose, hasKeepAlive bool) {
	for {
		comma := bytes.IndexByte(value, ',')
		token := value
		if comma >= 0 {
			token = value[:comma]
		}
		token = trimHTTPSpaces(token)
		if len(token) == len(bClose) {
			hasClose = hasClose || asciiEqualFold(token, bClose)
		} else if len(token) == len(bKeepAlive) {
			hasKeepAlive = hasKeepAlive || asciiEqualFold(token, bKeepAlive)
		}
		if hasClose && hasKeepAlive || comma < 0 {
			return hasClose, hasKeepAlive
		}
		value = value[comma+1:]
	}
}

const maxContentLength = 10 << 20 // 10 MB — reject absurd values

func btoi(b []byte) int {
	n := 0
	for _, c := range b {
		if c < '0' || c > '9' {
			break
		}
		if n > maxContentLength/10 {
			return maxContentLength + 1
		}
		n = n*10 + int(c-'0')
		if n > maxContentLength {
			return maxContentLength + 1
		}
	}
	return n
}

func trimHTTPSpaces(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	for len(b) > 0 {
		last := b[len(b)-1]
		if last != ' ' && last != '\t' {
			break
		}
		b = b[:len(b)-1]
	}
	return b
}

// isValidTokenName checks that every byte in name is a valid RFC 7230 token character.
// Uses the pre-computed tokenTable for O(1) per character lookup.
func isValidTokenName(name []byte) bool {
	if len(name) == 0 {
		return false
	}
	for _, c := range name {
		if c >= 128 || !tokenTable[c] {
			return false
		}
	}
	return true
}

// hasInvalidHeaderValueByte reports whether b contains a byte that
// net/http's textproto reader rejects in a header value: any CTL byte
// (0x00-0x1F, 0x7F) other than HTAB (0x09). SP, VCHAR, and obs-text
// (0x80-0xFF) are all permitted. Matching this exactly (rather than only
// checking for CR/LF) closes the anti-smuggling gap where Wing accepted a
// value byte (e.g. DEL, a raw control char) that a strict reader rejects.
func hasInvalidHeaderValueByte(b []byte) bool {
	for _, c := range b {
		if c == '\t' {
			continue
		}
		if c < 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

// isAllDigits returns true if b is non-empty and every byte is an ASCII digit.
func isAllDigits(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// isValidHTTPVersion reports whether v is exactly "HTTP/X.Y" where X and Y
// are single ASCII digits — mirrors net/http's ParseHTTPVersion (RFC 7230
// §2.6). A bare "HTTP/", a missing minor version, or trailing garbage after
// the version must be rejected so Wing never accepts a request line a
// strict front proxy would reject (anti-smuggling).
func isValidHTTPVersion(v []byte) bool {
	if len(v) != 8 {
		return false
	}
	if v[0] != 'H' || v[1] != 'T' || v[2] != 'T' || v[3] != 'P' || v[4] != '/' || v[6] != '.' {
		return false
	}
	return v[5] >= '0' && v[5] <= '9' && v[7] >= '0' && v[7] <= '9'
}

// requiresHostHeader reports whether a request version is HTTP/1.1 or later.
// HTTP/1.0 and earlier permit the Host field to be absent.
func requiresHostHeader(version []byte) bool {
	return len(version) == 8 && (version[5] > '1' || version[5] == '1' && version[7] >= '1')
}

// isValidHostHeader matches httpguts.ValidHostHeader's deliberately lenient
// byte set without converting host to a string or allocating. An explicitly
// empty Host field is valid; callers enforce whether the field itself is
// required for the request version.
func isValidHostHeader(host []byte) bool {
	for _, c := range host {
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			continue
		}
		switch c {
		case '!', '$', '%', '&', '\'', '(', ')', '*', '+', ',', '-', '.', ':', ';', '=', '[', ']', '_', '~':
			continue
		}
		return false
	}
	return true
}

// ----------------------------- request adapter -----------------------------

var reqPool = sync.Pool{
	New: func() any { return &wingRequest{} },
}

func acquireRequest() *wingRequest {
	return reqPool.Get().(*wingRequest)
}

func releaseRequest(r *wingRequest) {
	// Soft reset — keep allocated slices, clear values only
	r.method = ""
	r.path = ""
	r.query = ""
	r.body = nil // a fresh body is copied per request; keeping it would pin the last upload
	r.contentType = ""
	r.cookie = ""
	r.host = ""
	r.accept = ""
	r.connection = ""
	r.forwardedFor = ""
	r.forwardedForCount = 0
	r.realIPCount = 0
	r.realIP = ""
	r.hostUnsafe = false
	r.acceptUnsafe = false
	r.connectionUnsafe = false
	r.remoteAddr = ""
	r.remoteAddrRef = nil
	r.trustProxy = false
	r.proxyPolicy = transport.ProxyPolicy{}
	r.keepAlive = false
	r.pathUnsafe = false
	r.fd = 0
	r.extraN = 0
	r.extraOverflow = nil
	r.ctx = nil
	reqPool.Put(r)
}

// parseCookieValue finds the value of a named cookie in a Cookie header string.
// e.g. "session=abc; user=tiger" → parseCookieValue(..., "session") = "abc"
func parseCookieValue(cookie, name string) string {
	for len(cookie) > 0 {
		var pair string
		if i := strings.IndexByte(cookie, ';'); i >= 0 {
			pair = strings.TrimSpace(cookie[:i])
			cookie = strings.TrimSpace(cookie[i+1:])
		} else {
			pair = strings.TrimSpace(cookie)
			cookie = ""
		}
		if eq := strings.IndexByte(pair, '='); eq >= 0 && pair[:eq] == name {
			return pair[eq+1:]
		}
	}
	return ""
}

// wingRequest implements transport.Request with safe-copied strings.
type wingRequest struct {
	method            string
	path              string
	query             string
	body              []byte
	contentType       string
	cookie            string
	host              string
	accept            string
	connection        string
	forwardedFor      string
	forwardedForCount int
	realIPCount       int
	realIP            string
	remoteAddr        string
	remoteAddrRef     *string
	trustProxy        bool
	proxyPolicy       transport.ProxyPolicy
	keepAlive         bool
	pathUnsafe        bool
	hostUnsafe        bool
	acceptUnsafe      bool
	connectionUnsafe  bool
	fd                int32 // connection fd — for RawRequest().Fd()
	extraHdrs         [8]wingExtraHeader
	extraN            int
	extraOverflow     []wingExtraHeader
	ctx               context.Context
}

func (r *wingRequest) Method() string        { return r.method }
func (r *wingRequest) Path() string          { return r.path }
func (r *wingRequest) Body() ([]byte, error) { return r.body, nil }
func (r *wingRequest) RemoteAddr() string {
	if r.trustProxy {
		return r.proxyPolicy.ClientIP(r)
	}
	return r.PeerAddr()
}

func (r *wingRequest) ForwardedHeaders() (string, int, string, int) {
	return r.forwardedFor, r.forwardedForCount, r.realIP, r.realIPCount
}

func (r *wingRequest) PeerAddr() string {
	if r.remoteAddr != "" {
		return r.remoteAddr
	}
	if r.remoteAddrRef != nil {
		if *r.remoteAddrRef == "" && r.fd > 0 {
			*r.remoteAddrRef = getPeerAddr(r.fd)
		}
		r.remoteAddr = *r.remoteAddrRef
		return r.remoteAddr
	}
	if r.fd > 0 {
		r.remoteAddr = getPeerAddr(r.fd)
	}
	return r.remoteAddr
}
func (r *wingRequest) RawRequest() any { return r }
func (r *wingRequest) Context() context.Context {
	if r.ctx != nil {
		return r.ctx
	}
	return context.Background()
}
func (r *wingRequest) Cookie(name string) string { return parseCookieValue(r.cookie, name) }
func (r *wingRequest) MultipartForm(maxBytes int64) (*multipart.Form, error) {
	if maxBytes > 0 && int64(len(r.body)) > maxBytes {
		return nil, transport.ErrBodyTooLarge
	}
	ct := r.contentType
	if ct == "" {
		return nil, fmt.Errorf("missing Content-Type")
	}
	// Extract boundary from Content-Type: multipart/form-data; boundary=xxx
	_, params, err := mime.ParseMediaType(ct)
	if err != nil {
		return nil, err
	}
	boundary, ok := params["boundary"]
	if !ok {
		return nil, fmt.Errorf("no boundary in Content-Type")
	}
	if maxBytes <= 0 {
		maxBytes = 32 << 20 // 32 MB default
	}
	mr := multipart.NewReader(io.LimitReader(bytes.NewReader(r.body), maxBytes), boundary)
	return mr.ReadForm(maxBytes)
}

func (r *wingRequest) Header(key string) string {
	if key == "Content-Type" || key == "content-type" {
		return r.contentType
	}
	if key == "Cookie" || key == "cookie" {
		return r.cookie
	}
	if key == "Host" || key == "host" {
		if r.hostUnsafe {
			r.host = strings.Clone(r.host)
			r.hostUnsafe = false
		}
		return r.host
	}
	if key == "Accept" || key == "accept" {
		if r.acceptUnsafe {
			r.accept = strings.Clone(r.accept)
			r.acceptUnsafe = false
		}
		return r.accept
	}
	if key == "Connection" || key == "connection" {
		if r.connectionUnsafe {
			r.connection = strings.Clone(r.connection)
			r.connectionUnsafe = false
		}
		return r.connection
	}
	if strings.EqualFold(key, "x-forwarded-for") {
		return r.forwardedFor
	}
	if strings.EqualFold(key, "x-real-ip") {
		return r.realIP
	}
	lk := strings.ToLower(key)
	switch lk {
	case "content-type", "cookie", "host", "accept", "connection":
		// Known headers live in their own fields, matched above only in the
		// two usual spellings.
		return r.Header(lk)
	}
	for i := range r.extraN {
		if r.extraHdrs[i].k == lk {
			return r.extraHdrs[i].v
		}
	}
	for i := range r.extraOverflow {
		if r.extraOverflow[i].k == lk {
			return r.extraOverflow[i].v
		}
	}
	return ""
}

func (r *wingRequest) RawQuery() string { return r.query }

func (r *wingRequest) bindingQuery() string { return r.query }

// QueryParam returns the first value for name, with keys and values decoded
// as url.ParseQuery does. A pair with an invalid escape is skipped, as the
// net/http transport skips it. Bare tokens without '=' are ignored.
func (r *wingRequest) QueryParam(name string) string {
	q := r.query
	escaped := queryNeedsUnescape(q)
	for len(q) > 0 {
		var kv string
		if i := strings.IndexByte(q, '&'); i >= 0 {
			kv = q[:i]
			q = q[i+1:]
		} else {
			kv = q
			q = ""
		}
		eq := strings.IndexByte(kv, '=')
		if eq < 0 {
			continue
		}
		if !escaped {
			if kv[:eq] == name {
				return kv[eq+1:]
			}
			continue
		}
		key, err := url.QueryUnescape(kv[:eq])
		if err != nil || key != name {
			continue
		}
		if value, err := url.QueryUnescape(kv[eq+1:]); err == nil {
			return value
		}
	}
	return ""
}

// queryNeedsUnescape reports whether a raw query holds '%' or '+', the only
// bytes url.QueryUnescape changes.
func queryNeedsUnescape(q string) bool {
	return strings.IndexByte(q, '%') >= 0 || strings.IndexByte(q, '+') >= 0
}

// ----------------------------- response adapter -----------------------------

var respPool = sync.Pool{
	New: func() any {
		return &wingResponse{
			buf:  make([]byte, 0, 2048),
			body: make([]byte, 0, 512),
		}
	},
}

func acquireResponse() *wingResponse {
	r := respPool.Get().(*wingResponse)
	r.status = 200
	r.headers.reset()
	r.body = r.body[:0]
	r.buf = r.buf[:0]
	r.out = nil
	r.staticResp, r.staticClose = nil, false
	r.rawHeaders = false
	r.jsonFast, r.jsonBody = false, nil
	r.sendFileEnabled = false
	r.fileFd = 0
	r.fileSize = 0
	r.fileStream = nil
	r.responseMode = responseGeneric
	r.stringFast = false
	r.stringBody = ""
	r.stringContentType = ""
	r.headRequest = false
	return r
}

// acquireResponseFor is acquireResponse for req; a HEAD request gets no body.
func acquireResponseFor(req *wingRequest) *wingResponse {
	r := acquireResponse()
	r.headRequest = req.method == "HEAD"
	return r
}

func releaseResponse(r *wingResponse) {
	r.fileStream.close()
	if r.fileFd > 0 {
		closeFd(int(r.fileFd))
	}
	if r.sendFileRelease != nil {
		r.sendFileRelease()
		r.sendFileRelease = nil
	}
	r.status = 0
	r.headRequest = false
	r.staticResp, r.staticClose = nil, false
	r.rawHeaders = false
	r.jsonFast, r.jsonBody = false, nil
	r.responseMode = responseGeneric
	r.stringFast = false
	r.stringBody = ""
	r.stringContentType = ""
	r.sendFileEnabled = false
	r.fileFd = 0
	r.fileSize = 0
	r.fileStream = nil
	r.headers.reset()
	r.out = nil
	if cap(r.buf) > 65536 {
		r.buf = make([]byte, 0, 2048)
	} else {
		r.buf = r.buf[:0]
	}
	if cap(r.body) > 65536 {
		r.body = make([]byte, 0, 512)
	} else {
		r.body = r.body[:0]
	}
	if r.jsonBuf.Cap() > 65536 {
		r.jsonBuf = bytes.Buffer{}
	} else {
		r.jsonBuf.Reset()
	}
	respPool.Put(r)
}

// wingResponse implements transport.ResponseWriter.
type wingResponse struct {
	status            int
	headers           wingHeaders
	body              []byte
	buf               []byte // scratch buffer for serialization
	out               []byte // output the response is appended to, when known before the handler runs; see setJSONCopy
	jsonBuf           bytes.Buffer
	staticResp        []byte // pre-built full response (if set, buildZeroCopy returns this)
	staticClose       bool   // staticResp asks to close the connection
	rawHeaders        bool   // Header() was handed out: fields are checked when sent
	jsonFast          bool   // SetJSON fast path — skip header interface, write status+json directly
	jsonBody          []byte // body of the JSON fast path; can be the caller's, so never write to it
	responseMode      responseMode
	stringFast        bool
	stringBody        string
	stringContentType string
	sendFileEnabled   bool
	sendFileRelease   func()
	fileFd            int32 // sendfile fd (0 = not a file response)
	fileSize          int64 // file response byte count
	fileStream        *fileStream
	headRequest       bool // HEAD: send the headers and length a GET would, never the body
}

func (r *wingResponse) WriteHeader(code int)        { r.status = code }
func (r *wingResponse) Header() transport.HeaderMap { r.rawHeaders = true; return &r.headers }

// ctxHeader is Header for Ctx, whose fields are clean already: Ctx checks
// names and removes line breaks from values when they are set.
func (r *wingResponse) ctxHeader() transport.HeaderMap { return &r.headers }

// Headers set through ResponseWriter bypass Ctx. Deleting the first eight
// can leave fields only in the overflow slice.
func (c *Ctx) hasWingHeaders() bool {
	r, ok := c.writer.(*wingResponse)
	return ok && (r.headers.count != 0 || len(r.headers.extra) != 0)
}

func (r *wingResponse) Write(data []byte) (int, error) {
	if r.jsonFast {
		// Written after a JSON body: continue it in a buffer this response owns.
		r.body = append(append(r.body[:0], r.jsonBody...), data...)
		r.jsonBody = r.body
		return len(data), nil
	}
	r.body = append(r.body, data...)
	return len(data), nil
}
func (r *wingResponse) SetStaticResponse(data []byte) {
	r.setStatic(data, staticResponseCloses(data))
}

// setStatic is SetStaticResponse for a preset, whose close flag is known.
func (r *wingResponse) setStatic(data []byte, close bool) {
	r.staticResp, r.staticClose = data, close
}

// SetStringBody implements transport.StringResponder — the zero-copy string
// fast lane (twin of SetJSON). The response is serialized in one pass as
// status + Date + Content-Type + Content-Length + body; the body string is
// referenced until serialization, never copied.
func (r *wingResponse) SetStringBody(status int, contentType, body string) {
	if strings.ContainsAny(contentType, "\r\n") {
		contentType = strings.Trim(sanitizeHeaderValue(contentType), " \t") // a caller of this interface may skip Ctx
	}
	r.ctxStringBody(status, contentType, body)
}

// ctxStringBody is SetStringBody for Ctx, which passes its own constant
// content types. rawHeaders stays as it is: a header map already handed out
// can still be filled, and a later file response would send it.
func (r *wingResponse) ctxStringBody(status int, contentType, body string) {
	r.status = status
	r.headers.reset()
	r.body = r.body[:0]
	r.staticResp, r.staticClose = nil, false
	r.jsonFast, r.jsonBody = false, nil
	r.stringFast = true
	r.stringBody = body
	r.stringContentType = contentType
}

type fileStream struct {
	reader    io.ReadCloser
	remaining int64
	reading   bool
	buf       []byte // chunk buffer, reused once the previous chunk is sent
	mu        sync.Mutex
	active    bool
	closing   bool
	closeOnce sync.Once
	done      chan struct{}
}

func (s *fileStream) closeReader() {
	s.closeOnce.Do(func() {
		defer func() {
			_ = recover()
		}()
		_ = s.reader.Close()
	})
}

func (s *fileStream) close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.closing = true
	if s.done == nil {
		s.done = make(chan struct{})
	}
	close(s.done)
	active := s.active
	s.mu.Unlock()
	if !active {
		go s.closeReader()
	}
}

func (s *fileStream) beginRead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return false
	}
	if s.done == nil {
		s.done = make(chan struct{})
	}
	s.active = true
	return true
}

func (s *fileStream) finishRead() {
	s.mu.Lock()
	s.active = false
	closing := s.closing
	s.mu.Unlock()
	if closing {
		go s.closeReader()
	}
}

// SetFileStream transfers file ownership to the response send path.
func (r *wingResponse) SetFileStream(file io.ReadCloser, size int64) {
	if r.fileFd > 0 {
		closeFd(int(r.fileFd))
		r.fileFd = 0
	}
	if r.sendFileRelease != nil {
		r.sendFileRelease()
		r.sendFileRelease = nil
	}
	r.fileStream.close()
	r.fileStream = nil
	if size < 0 {
		// The size goes out as Content-Length, so an unknown size cannot be
		// framed: answer 500 rather than send an invalid header. Close off the
		// event loop, as other stream closes do, so a slow Close cannot stall it.
		(&fileStream{reader: file}).close()
		r.fileSize = 0
		r.status = 500
		r.body, r.jsonBody = r.body[:0], nil
		return
	}
	r.fileStream = &fileStream{reader: file, remaining: size}
	r.fileSize = size
}

// SetSendFile configures the response to use sendfile(2) for zero-copy file transfer.
func (r *wingResponse) SetSendFile(fd int32, size int64) {
	r.fileStream.close()
	r.fileStream = nil
	if r.fileFd > 0 && r.fileFd != fd {
		closeFd(int(r.fileFd))
		if r.sendFileRelease != nil {
			r.sendFileRelease()
			r.sendFileRelease = nil
		}
	}
	r.fileFd = fd
	r.fileSize = size
}
func (r *wingResponse) supportsStaticSendfile() bool { return r.sendFileEnabled }

// SetJSON references data until the response is serialized. It is for bytes
// nothing changes before then: static data or a fresh encoding.
func (r *wingResponse) SetJSON(status int, data []byte) {
	r.status = status
	r.jsonFast, r.jsonBody = true, data
}

// setJSONCopy is SetJSON for bytes the caller may reuse once it returns. The
// copy goes behind r.out, where appendJSONTo would put it, so the body is
// copied once. The header waits for appendJSONTo: the status or the body can
// still change.
func (r *wingResponse) setJSONCopy(status int, data []byte) {
	if r.headRequest || statusHasNoBody(status) {
		// Not sent, so it must not grow a buffer the connection keeps.
		r.body = append(r.body[:0], data...)
		r.SetJSON(status, r.body)
		return
	}
	// A nil r.out gets a buffer of its own. r.buf would go back to the pool
	// with this response while a connection still sends from it.
	header := jsonHeaderLen(wingStatusLine(status), dateHdr(), len(data))
	r.out = growForAppend(r.out, header+len(data))
	start := len(r.out) + header
	body := r.out[start : start+len(data) : start+len(data)]
	copy(body, data)
	r.SetJSON(status, body)
}
func (r *wingResponse) SetJSONStream(status int, enc func(buf *bytes.Buffer, v any) error, v any) error {
	r.jsonBuf.Reset()
	if err := enc(&r.jsonBuf, v); err != nil {
		return err
	}
	r.SetJSON(status, r.jsonBuf.Bytes())
	return nil
}

// ctxJSONBuffer returns nil after SetJSON or SetJSONStream, because jsonBody
// can still point into jsonBuf.
func (r *wingResponse) ctxJSONBuffer() *bytes.Buffer {
	if r.jsonFast {
		return nil
	}
	r.jsonBuf.Reset()
	return &r.jsonBuf
}

// Pre-computed status lines to avoid strconv per response.
var statusLines [600][]byte

func init() {
	for code := range statusLines {
		if text := http.StatusText(code); text != "" {
			statusLines[code] = []byte("HTTP/1.1 " + strconv.Itoa(code) + " " + text + "\r\n")
		} else if code >= 200 {
			statusLines[code] = unknownStatusLine(code)
		}
	}
	// RFC 9110 renamed 413; http.StatusText keeps the older phrase.
	statusLines[413] = []byte("HTTP/1.1 413 Content Too Large\r\n")

	// Pre-build status-close responses to avoid any lazy-init races.
	for _, code := range []int{400, 413, 431, 500, 501, 503} {
		if statusLines[code] == nil {
			continue
		}
		b := append([]byte{}, statusLines[code]...)
		b = append(b, "Content-Length: 0\r\nConnection: close\r\n\r\n"...)
		statusCloseCache[code] = b
	}
}

// statusCloseCache holds pre-computed minimal status-close responses.
var statusCloseCache [600][]byte

// wingStatusClose returns a minimal HTTP/1.1 error response with an empty body
// and Connection: close. Safe to call concurrently; responses are pre-built in init().
func wingStatusClose(status int) []byte {
	if status > 0 && status < len(statusCloseCache) && statusCloseCache[status] != nil {
		return statusCloseCache[status]
	}
	// Fallback: build on the fly (won't be called in normal operation).
	b := append([]byte{}, wingStatusLine(status)...)
	b = append(b, "Content-Length: 0\r\nConnection: close\r\n\r\n"...)
	return b
}

// buildZeroCopy serialises the HTTP response into r.buf and returns
// the buf slice directly (no copy). The caller must hold a reference to
// the returned data (via conn.sendBuf) until the send completes.
// SAFETY: The wingResponse is returned to pool AFTER conn.sendBuf is set,
// but the underlying array is NOT reused until releaseResponse is called
// on the NEXT request cycle, by which time the send has completed.
// cachedDateHdr holds "Date: <RFC1123>\r\n" updated every second.
var cachedDateHdr atomic.Pointer[[]byte]

const jsonHeaderContentLength = "Content-Type: application/json; charset=utf-8\r\nContent-Length: "

// jsonHeaderContentType ends the JSON header block of a response with no body.
const jsonHeaderContentType = "Content-Type: application/json; charset=utf-8\r\n\r\n"

func init() {
	updateDateHdr()
	go func() {
		for range time.Tick(time.Second) {
			updateDateHdr()
		}
	}()
}

// methodTable uses XOR hash for O(1) method lookup (silverlining technique).
var methodTable [256]string

func init() {
	methodTable['G'^'E'+'T'] = "GET"
	methodTable['P'^'U'+'T'] = "PUT"
	methodTable['P'^'O'+'S'] = "POST"
	methodTable['H'^'E'+'A'] = "HEAD"
	methodTable['P'^'A'+'T'] = "PATCH"
	methodTable['D'^'E'+'L'] = "DELETE"
}

func wingInternMethod(b []byte) string {
	if len(b) >= 3 {
		// The XOR/add hash is not collision-free (e.g. "0.00" hashes to the
		// same slot as "HEAD" with equal length): a length match alone is
		// not proof of identity. Verify the actual bytes before returning
		// the interned constant, or a hash collision silently substitutes
		// the wrong method (a real correctness bug — routing, method-based
		// middleware, and audit logs all trust Method()). The comparison is
		// a handful of bytes and does not allocate, so the fast path stays
		// zero-alloc for genuine GET/POST/PUT/DELETE/HEAD/PATCH.
		if m := methodTable[b[0]^b[1]+b[2]]; m != "" && len(m) == len(b) && m == string(b) {
			return m
		}
	}
	return string(b)
}

func updateDateHdr() {
	b := []byte("Date: " + time.Now().UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT") + "\r\n")
	cachedDateHdr.Store(&b)
}

// dateHdr returns the cached Date header chunk.
func dateHdr() []byte {
	return *cachedDateHdr.Load()
}

func (r *wingResponse) buildZeroCopy() []byte {
	if r.staticResp != nil {
		r.dropFileBody() // the static bytes are the whole response
		if r.headRequest {
			return staticHeadersOnly(r.staticResp)
		}
		return r.staticResp
	}

	// Sendfile path: build headers only, body sent via sendfile(2).
	if r.fileFd > 0 || r.fileStream != nil {
		if r.fileFd > 0 && !r.sendFileEnabled {
			// Only the inline path sends with sendfile(2); every path sends a stream.
			r.fileStream = &fileStream{reader: os.NewFile(uintptr(r.fileFd), "sendfile"), remaining: r.fileSize}
			r.fileFd = 0
		}
		b := r.buildHeadersOnly()
		if r.omitBody() {
			r.dropFileBody()
		}
		return b
	}
	b := r.buf[:0]

	if r.stringFast {
		b = r.appendStringTo(b)
		r.buf = nil
		return b
	}

	if r.jsonFast {
		if r.out != nil {
			b = r.out
		}
		b = r.appendJSONTo(b)
		r.buf, r.out = nil, nil
		return b
	}

	b = r.appendTo(b)

	// Detach buf from response — caller owns this memory now.
	r.buf = nil
	return b
}

// appendTo appends a buffered response after the string, JSON, and sendfile
// paths have been handled. The destination owns all serialized bytes.
func (r *wingResponse) appendTo(b []byte) []byte {
	if r.staticResp != nil {
		if r.headRequest {
			return append(b, staticHeadersOnly(r.staticResp)...)
		}
		return append(b, r.staticResp...)
	}
	// The body is buffered, so its length is known; a handler value only
	// stands for a HEAD that wrote no body.
	keepCL := r.headRequest && len(r.body) == 0
	b, hasCL := appendStatusAndHeaders(b, r.status, &r.headers, keepCL, r.rawHeaders)
	if !(keepCL && hasCL) && !statusHasNoBody(r.status) {
		b = append(b, "Content-Length: "...)
		b = appendContentLengthValue(b, len(r.body))
		b = append(b, "\r\n"...)
	}
	b = append(b, "\r\n"...)
	if !r.omitBody() {
		b = append(b, r.body...)
	}
	return b
}

// appendStatusAndHeaders appends the HTTP/1.1 status line, the Date header,
// and all user-set headers in h to b. It does NOT append a Content-Length or
// the blank line that terminates the header section; callers are responsible
// for those (allowing both buffered responses and streaming writers to reuse
// this helper without a Content-Length being injected). hasCL reports whether
// a Content-Length header was already present in h, detected in the same walk
// so buffered callers avoid a second scan. A Content-Length in h is sent only
// when keepCL is set, once and only if it is unambiguous, and never for 204
// and 304, which must not carry one; a
// caller that knows the body length passes false and writes its own. A
// Transfer-Encoding in h is always left out: Wing never chunk-encodes, so the
// body would not match it.
func appendStatusAndHeaders(b []byte, status int, h *wingHeaders, keepCL, raw bool) (out []byte, hasCL bool) {
	b = append(b, wingStatusLine(status)...)
	b = append(b, dateHdr()...)
	noBody := statusHasNoBody(status)
	var length string
	if keepCL && !noBody {
		length = h.contentLength()
	}
	for i := 0; i < h.count; i++ {
		if headerIs(h.keys[i], "Content-Length") {
			hasCL = true
			if length == "" {
				continue
			}
			length = "" // send it once
		} else if headerIs(h.keys[i], "Transfer-Encoding") {
			continue
		}
		b = appendHeaderField(b, h.keys[i], h.vals[i], raw)
	}
	for i := 0; i < len(h.extra); i++ {
		if headerIs(h.extra[i].key, "Content-Length") {
			hasCL = true
			if length == "" {
				continue
			}
			length = "" // send it once
		} else if headerIs(h.extra[i].key, "Transfer-Encoding") {
			continue
		}
		b = appendHeaderField(b, h.extra[i].key, h.extra[i].val, raw)
	}
	return b, hasCL
}

// appendHeaderField appends one header field. A raw field is checked as
// net/http does: a field whose name is not a token is dropped and each line
// break in a value becomes a space, so it cannot start a field of its own.
func appendHeaderField(b []byte, key, val string, raw bool) []byte {
	if raw {
		if !isValidHeaderKey(key) {
			return b
		}
		if strings.IndexByte(val, '\n') >= 0 || strings.IndexByte(val, '\r') >= 0 {
			val = strings.Trim(sanitizeHeaderValue(val), " \t")
		}
	}
	b = append(b, key...)
	b = append(b, ": "...)
	b = append(b, val...)
	return append(b, "\r\n"...)
}

// contentLength returns the length every Content-Length in h agrees on, or ""
// when there is none, they conflict, or it is not a length. A message that
// states two lengths can be framed differently by a proxy and a client.
func (h *wingHeaders) contentLength() string {
	var value string
	var seen, conflict bool
	check := func(key, val string) {
		if headerIs(key, "Content-Length") {
			conflict = conflict || seen && val != value
			value, seen = val, true
		}
	}
	for i := 0; i < h.count; i++ {
		check(h.keys[i], h.vals[i])
	}
	for i := range h.extra {
		check(h.extra[i].key, h.extra[i].val)
	}
	if !seen || conflict {
		return ""
	}
	if _, err := strconv.ParseUint(strings.Trim(value, " \t"), 10, 63); err != nil {
		return ""
	}
	return value
}

// connectionClose reports whether a Connection header in h lists close.
func (h *wingHeaders) connectionClose() bool {
	closes := func(val string) bool {
		if strings.IndexByte(val, '\n') >= 0 || strings.IndexByte(val, '\r') >= 0 {
			val = sanitizeHeaderValue(val) // as appendHeaderField sends it
		}
		hasClose, _ := scanConnectionTokens([]byte(val))
		return hasClose
	}
	for i := 0; i < h.count; i++ {
		if headerIs(h.keys[i], "Connection") && closes(h.vals[i]) {
			return true
		}
	}
	for i := range h.extra {
		if headerIs(h.extra[i].key, "Connection") && closes(h.extra[i].val) {
			return true
		}
	}
	return false
}

// closeRequested reports whether the response as sent asks to end the
// connection. The fast lanes and static responses send none of r.headers.
func (r *wingResponse) closeRequested() bool {
	if r.staticResp != nil {
		return r.staticClose
	}
	if r.fileFd > 0 || r.fileStream != nil {
		return r.headers.connectionClose() // sent ahead of the string and JSON lanes, as in buildZeroCopy
	}
	return !r.stringFast && !r.jsonFast && r.headers.connectionClose()
}

// headerIs matches a header key case-insensitively. Keys set through Ctx are
// canonical, but ResponseWriter().Header() stores them as given.
func headerIs(key, name string) bool {
	return len(key) == len(name) && (key == name || strings.EqualFold(key, name))
}

func (r *wingResponse) appendStringTo(b []byte) []byte {
	b = growForAppend(b, 128+len(r.stringContentType)+r.sentBodyLen(len(r.stringBody)))
	b = append(b, wingStatusLine(r.status)...)
	b = append(b, dateHdr()...)
	if r.stringContentType != "" {
		b = append(b, "Content-Type: "...)
		b = append(b, r.stringContentType...)
		b = append(b, "\r\n"...)
	}
	if statusHasNoBody(r.status) {
		return append(b, "\r\n"...)
	}
	b = append(b, "Content-Length: "...)
	b = appendContentLengthValue(b, len(r.stringBody))
	b = append(b, "\r\n\r\n"...)
	if !r.headRequest {
		b = append(b, r.stringBody...)
	}
	return b
}

// jsonHeaderLen is the length of the header appendJSONTo writes for a body of n bytes.
func jsonHeaderLen(statusLine, date []byte, n int) int {
	return len(statusLine) + len(date) + len(jsonHeaderContentLength) + contentLengthValueLen(n) + 4
}

// appendJSONTo appends status + Date + Content-Type + Content-Length + body.
func (r *wingResponse) appendJSONTo(b []byte) []byte {
	statusLine := wingStatusLine(r.status)
	date := dateHdr()
	header, sent := jsonHeaderLen(statusLine, date, len(r.jsonBody)), r.sentBodyLen(len(r.jsonBody))
	b = growForAppend(b, header+sent)
	if sent > 0 {
		// Body first: setJSONCopy has often put it here already, and a header
		// longer than the one it allowed for would overwrite its start.
		start := len(b) + header
		if body := b[start : start+sent]; &body[0] != &r.jsonBody[0] {
			copy(body, r.jsonBody)
		}
	}
	b = append(b, statusLine...)
	b = append(b, date...)
	if statusHasNoBody(r.status) {
		return append(b, jsonHeaderContentType...)
	}
	b = append(b, jsonHeaderContentLength...)
	b = appendContentLengthValue(b, len(r.jsonBody))
	b = append(b, "\r\n\r\n"...)
	return b[:len(b)+sent]
}

// wingStatusLine returns the status line for status. A code without a standard
// name keeps its number, so a custom status is never reported as success.
func wingStatusLine(status int) []byte {
	if status >= 200 && status < len(statusLines) {
		return statusLines[status]
	}
	return statusLineOutsideTable(status)
}

// statusLineOutsideTable sends codes that cannot head a final response (below
// 200 or above 999) as 200, as fasthttp does for 0 and -1.
//
//go:noinline
func statusLineOutsideTable(status int) []byte {
	if status < 200 || status > 999 {
		return statusLines[200]
	}
	return unknownStatusLine(status)
}

func unknownStatusLine(status int) []byte {
	return []byte("HTTP/1.1 " + strconv.Itoa(status) + " Unknown\r\n")
}

func growForAppend(b []byte, extra int) []byte {
	if cap(b)-len(b) >= extra {
		return b
	}
	out := make([]byte, len(b), len(b)+extra)
	copy(out, b)
	return out
}

func appendContentLengthValue(b []byte, n int) []byte {
	if n >= 0 && n < len(contentLengthStrings) {
		return append(b, contentLengthStrings[n]...)
	}
	return strconv.AppendInt(b, int64(n), 10)
}

func contentLengthValueLen(n int) int {
	if n >= 0 && n < len(contentLengthStrings) {
		return len(contentLengthStrings[n])
	}
	if n == 0 {
		return 1
	}
	if n < 0 {
		return 1 + decimalLen(-n)
	}
	return decimalLen(n)
}

func decimalLen(n int) int {
	digits := 0
	for n > 0 {
		digits++
		n /= 10
	}
	return digits
}

// build serialises the HTTP response with a safe copy (for async dispatch).
func (r *wingResponse) build() []byte {
	b := r.buildZeroCopy()
	out := make([]byte, len(b))
	copy(out, b)
	r.buf = b
	return out
}

// buildHeadersOnly builds HTTP headers without body (for sendfile responses).
func (r *wingResponse) buildHeadersOnly() []byte {
	b, _ := appendStatusAndHeaders(r.buf[:0], r.status, &r.headers, false, r.rawHeaders)
	if !statusHasNoBody(r.status) {
		b = append(b, "Content-Length: "...)
		b = strconv.AppendInt(b, r.fileSize, 10)
		b = append(b, "\r\n"...)
	}
	b = append(b, "\r\n"...)
	r.buf = nil
	return b
}

// statusHasNoBody reports the codes whose responses never carry a body or a
// Content-Length (1xx never reaches here; wingStatusLine sends it as 200).
func statusHasNoBody(status int) bool { return status == 204 || status == 304 }

// omitBody reports whether the body must stay off the wire. Sending one would
// make a keep-alive client read it as the start of the next response.
func (r *wingResponse) omitBody() bool { return r.headRequest || statusHasNoBody(r.status) }

// sentBodyLen is the payload space to reserve: none when the body is not sent.
func (r *wingResponse) sentBodyLen(n int) int {
	if r.omitBody() {
		return 0
	}
	return n
}

// dropFileBody closes a pending sendfile or stream body without sending it.
func (r *wingResponse) dropFileBody() {
	r.fileStream.close()
	r.fileStream = nil
	if r.fileFd > 0 {
		closeFd(int(r.fileFd))
		r.fileFd = 0
	}
	if r.sendFileRelease != nil {
		r.sendFileRelease()
		r.sendFileRelease = nil
	}
}

// ----------------------------- header adapter -----------------------------

// wingHeaders implements transport.HeaderMap with zero-alloc fixed array.
type wingHeaders struct {
	keys  [8]string
	vals  [8]string
	extra []wingHeader
	count int
}

type wingHeader struct {
	key string
	val string
}

func (h *wingHeaders) reset() {
	h.count = 0
	for i := range h.extra {
		h.extra[i] = wingHeader{}
	}
	h.extra = h.extra[:0]
}

func (h *wingHeaders) Set(key, value string) {
	for i := 0; i < h.count; i++ {
		if headerIs(h.keys[i], key) {
			h.vals[i] = value
			return
		}
	}
	for i := 0; i < len(h.extra); i++ {
		if headerIs(h.extra[i].key, key) {
			h.extra[i].val = value
			return
		}
	}
	if h.count < len(h.keys) {
		h.keys[h.count] = key
		h.vals[h.count] = value
		h.count++
		return
	}
	h.extra = append(h.extra, wingHeader{key: key, val: value})
}

// Add appends a new key-value pair without replacing existing keys.
// Required for multi-value headers such as Set-Cookie.
func (h *wingHeaders) Add(key, value string) {
	if h.count < len(h.keys) {
		h.keys[h.count] = key
		h.vals[h.count] = value
		h.count++
		return
	}
	h.extra = append(h.extra, wingHeader{key: key, val: value})
}

func (h *wingHeaders) Get(key string) string {
	for i := 0; i < h.count; i++ {
		if headerIs(h.keys[i], key) {
			return h.vals[i]
		}
	}
	for i := 0; i < len(h.extra); i++ {
		if headerIs(h.extra[i].key, key) {
			return h.extra[i].val
		}
	}
	return ""
}

func (h *wingHeaders) Del(key string) {
	for i := 0; i < h.count; {
		if headerIs(h.keys[i], key) {
			h.count--
			h.keys[i] = h.keys[h.count]
			h.vals[i] = h.vals[h.count]
			// Don't increment — recheck swapped element.
		} else {
			i++
		}
	}
	for i := 0; i < len(h.extra); {
		if headerIs(h.extra[i].key, key) {
			last := len(h.extra) - 1
			h.extra[i] = h.extra[last]
			h.extra[last] = wingHeader{}
			h.extra = h.extra[:last]
		} else {
			i++
		}
	}
}

func (r *wingResponse) setStaticSendfileRelease(release func()) { r.sendFileRelease = release }
