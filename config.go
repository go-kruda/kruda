package kruda

import (
	"bytes"
	"log/slog"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	krudajson "github.com/go-kruda/kruda/json"
	"github.com/go-kruda/kruda/transport"
)

// Config holds the server configuration.
type Config struct {
	ReadTimeout  time.Duration // default: 30s
	WriteTimeout time.Duration // default: 30s
	IdleTimeout  time.Duration // default: 120s

	BodyLimit   int // default: 4MB
	HeaderLimit int // default: 8KB

	ShutdownTimeout time.Duration // default: 10s

	Transport     transport.Transport
	TransportName string // "wing" (default on Linux), "fasthttp" (default on macOS), "nethttp" (default on Windows)
	TLSCertFile   string
	TLSKeyFile    string

	// TrustProxy enables forwarding headers only from TrustedProxies. Default: false.
	TrustProxy        bool
	TrustedProxies    []string // proxy IPs and CIDR ranges; empty trusts no peer
	trustProxySet     bool
	trustedProxiesSet bool

	// MaxConns is the total accepted-connection cap for the Wing transport.
	// <0 = unset (derive default from fd ulimit); 0 = unlimited; >0 = explicit total.
	MaxConns         int
	MaxConnsPerIP    int // 0 = off
	AcceptRatePerSec int // 0 = off
	AcceptRateBurst  int

	JSONEncoder func(v any) ([]byte, error)
	JSONDecoder func(data []byte, v any) error

	// JSONStreamEncoder encodes v as JSON into the provided buffer.
	// When non-nil, c.JSON() uses this with a sync.Pool'd bytes.Buffer
	// instead of JSONEncoder, eliminating one allocation per response.
	// Set automatically when using the default encoder; cleared by WithJSONEncoder.
	JSONStreamEncoder func(buf *bytes.Buffer, v any) error

	Security        SecurityConfig
	SecurityHeaders bool
	PathTraversal   bool
	DevMode         bool
	DevModeEnvVars  bool // show env vars on dev error page (opt-in)
	devModeSet      bool

	Logger       *slog.Logger
	ErrorHandler func(c *Ctx, err *KrudaError)
	problemJSON  bool
	Validator    *Validator

	// Views is the template engine for c.Render(). Nil = c.Render() returns error.
	Views ViewEngine

	openAPIInfo            openAPIInfo
	openAPIPath            string
	openAPITags            []openAPITagDef
	openAPISecuritySchemes map[string]OpenAPISecurityScheme
}

// SecurityConfig controls security headers and behavior.
type SecurityConfig struct {
	// Security header values (applied when WithSecureHeaders() or WithSecurity() is used)
	XSSProtection         string // default: "0" (disabled per modern best practice)
	ContentTypeNosniff    string // default: "nosniff"
	XFrameOptions         string // default: "DENY"
	HSTSMaxAge            int    // default: 0 (disabled), recommended: 31536000
	ContentSecurityPolicy string // default: ""
	ReferrerPolicy        string // default: "strict-origin-when-cross-origin"
}

// defaultConfig returns the default configuration.
func defaultConfig() Config {
	return Config{
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		BodyLimit:         4 * 1024 * 1024, // 4MB
		HeaderLimit:       8 * 1024,        // 8KB
		MaxConns:          -1,              // unset → derive from fd ulimit at Wing startup
		ShutdownTimeout:   10 * time.Second,
		JSONEncoder:       krudajson.Marshal,
		JSONDecoder:       krudajson.Unmarshal,
		JSONStreamEncoder: krudajson.MarshalToBuffer,
		Validator:         NewValidator(),
		Logger:            slog.Default(),
		SecurityHeaders:   false,
		Security: SecurityConfig{
			XSSProtection:      "0",
			ContentTypeNosniff: "nosniff",
			XFrameOptions:      "DENY",
			ReferrerPolicy:     "strict-origin-when-cross-origin",
		},
	}
}

// Option is a functional option for configuring the App.
type Option func(*App)

// WithReadTimeout sets the read timeout.
func WithReadTimeout(d time.Duration) Option {
	return func(a *App) { a.config.ReadTimeout = d }
}

// WithWriteTimeout sets the write timeout.
func WithWriteTimeout(d time.Duration) Option {
	return func(a *App) { a.config.WriteTimeout = d }
}

// WithIdleTimeout sets the idle timeout.
func WithIdleTimeout(d time.Duration) Option {
	return func(a *App) { a.config.IdleTimeout = d }
}

// WithBodyLimit sets the maximum request body size.
func WithBodyLimit(limit int) Option {
	return func(a *App) { a.config.BodyLimit = limit }
}

// WithMaxBodySize sets the maximum request body size in bytes.
// Alias for WithBodyLimit. When a request body exceeds this limit, the framework responds with HTTP 413.
func WithMaxBodySize(size int) Option {
	return WithBodyLimit(size)
}

// WithHeaderLimit sets the maximum total request-header size in bytes (default 8 KB).
// Requests whose headers exceed this limit get HTTP 431. Raise it for clients that
// send large Authorization/Cookie headers (e.g. big JWTs); 0 disables the limit.
func WithHeaderLimit(limit int) Option {
	return func(a *App) { a.config.HeaderLimit = limit }
}

// WithDevMode enables or disables development mode.
// When enabled, the framework relaxes X-Frame-Options to SAMEORIGIN
// and activates the dev error page. Profiling routes also require the
// kruda_pprof build tag and the net/http transport.
// Default: false (production mode). KRUDA_ENV=development enables dev error pages.
func WithDevMode(enabled bool) Option {
	return func(a *App) {
		a.config.DevMode = enabled
		a.config.devModeSet = true
	}
}

// WithDevModeEnvVars enables showing environment variables on the dev error page.
// Default: false — environment variables are hidden even in DevMode to prevent
// accidental exposure of secrets (DATABASE_URL, API keys, etc.).
// Only takes effect when DevMode is also enabled.
func WithDevModeEnvVars(enabled bool) Option {
	return func(a *App) {
		a.config.DevModeEnvVars = enabled
	}
}

// WithSecurity enables all security features: security headers and path traversal prevention.
// Equivalent to using both WithSecureHeaders() and WithPathTraversal().
// Recommended for production deployments.
func WithSecurity() Option {
	return func(a *App) {
		a.config.SecurityHeaders = true
		a.config.PathTraversal = true
	}
}

// WithSecureHeaders enables default security headers on all responses.
// Headers include X-Content-Type-Options, X-Frame-Options, X-XSS-Protection,
// and Referrer-Policy.
func WithSecureHeaders() Option {
	return func(a *App) { a.config.SecurityHeaders = true }
}

// WithPathTraversal enables path traversal prevention.
// Requests with path traversal patterns (../, encoded dots) are rejected.
func WithPathTraversal() Option {
	return func(a *App) { a.config.PathTraversal = true }
}

// WithLegacySecurityHeaders restores Phase 1-4 security header defaults
// for backward compatibility. Sets:
//   - X-XSS-Protection: "1; mode=block"
//   - X-Frame-Options: "SAMEORIGIN"
//   - Referrer-Policy: "no-referrer"
//   - X-Content-Type-Options: "nosniff" (unchanged)
func WithLegacySecurityHeaders() Option {
	return func(a *App) {
		a.config.SecurityHeaders = true
		a.config.Security = SecurityConfig{
			XSSProtection:      "1; mode=block",
			ContentTypeNosniff: "nosniff",
			XFrameOptions:      "SAMEORIGIN",
			ReferrerPolicy:     "no-referrer",
		}
	}
}

// WithTransport sets a custom transport. When used with WithTLS, Listen
// requires the transport to implement transport.TLSServer. Serve continues to
// use the caller-supplied listener as-is.
func WithTransport(t transport.Transport) Option {
	return func(a *App) { a.config.Transport = t }
}

// FastHTTP selects the fasthttp transport.
// Use when you need fasthttp's battle-tested HTTP/1.1 handling.
func FastHTTP() Option {
	return func(a *App) { a.config.TransportName = "fasthttp" }
}

// NetHTTP selects the net/http transport for HTTP/2, TLS, and Windows compatibility.
// Use this when you need HTTP/2 auto-negotiation, TLS, or are running on Windows.
func NetHTTP() Option {
	return func(a *App) { a.config.TransportName = "nethttp" }
}

// Wing selects the Wing transport (epoll+eventfd on Linux, kqueue on macOS).
// This is the default on Linux — calling Wing() is optional but explicit.
// On unsupported platforms (Windows), falls back to fasthttp.
func Wing() Option {
	return func(a *App) { a.config.TransportName = "wing" }
}

// WithLogger sets a custom logger.
func WithLogger(l *slog.Logger) Option {
	return func(a *App) { a.config.Logger = l }
}

// WithLogEnricher registers a function that appends attributes to the
// per-request logger returned by c.Log(). The function runs once per log
// record at emit time (not when the logger is constructed), so attributes
// that become available after c.Log() was first called — such as a trace_id
// set by an observability middleware — still appear on every line.
//
// The function MUST be allocation-frugal and nil-safe: return nil when there
// is nothing to add; never panic. It receives the live request *Ctx and MUST
// NOT retain it beyond the call (the *Ctx is pooled and reused).
func WithLogEnricher(fn func(c *Ctx) []slog.Attr) Option {
	return func(a *App) { a.logEnricher = fn }
}

// SetLogEnricher sets the per-request log enricher after construction. It is the
// setter half of the WithLogEnricher seam, for plugins that receive an
// already-built *App (e.g. observability.Enable). Replaces any prior enricher.
func (a *App) SetLogEnricher(fn func(c *Ctx) []slog.Attr) { a.logEnricher = fn }

// WithErrorHandler sets a custom error handler.
func WithErrorHandler(h func(c *Ctx, err *KrudaError)) Option {
	return func(a *App) { a.config.ErrorHandler = h }
}

// WithProblemJSON renders error responses as RFC 9457 application/problem+json.
// Off by default; the standard error shape is unchanged. WithErrorHandler still
// takes precedence when both are set.
func WithProblemJSON() Option {
	return func(a *App) { a.config.problemJSON = true }
}

// WithJSONEncoder sets a custom JSON encoder.
// This disables the default streaming buffer pool optimization.
// To re-enable pooling with a custom encoder, also call WithJSONStreamEncoder.
func WithJSONEncoder(enc func(v any) ([]byte, error)) Option {
	return func(a *App) {
		a.config.JSONEncoder = enc
		a.config.JSONStreamEncoder = nil // custom encoder — disable stream path
	}
}

// WithJSONStreamEncoder sets a streaming JSON encoder that writes into a
// provided bytes.Buffer. When set, c.JSON() uses a sync.Pool'd buffer with
// this encoder instead of JSONEncoder, avoiding one allocation per response.
func WithJSONStreamEncoder(enc func(buf *bytes.Buffer, v any) error) Option {
	return func(a *App) { a.config.JSONStreamEncoder = enc }
}

// WithJSONDecoder sets a custom JSON decoder.
func WithJSONDecoder(dec func(data []byte, v any) error) Option {
	return func(a *App) { a.config.JSONDecoder = dec }
}

// WithShutdownTimeout sets the graceful shutdown timeout.
func WithShutdownTimeout(d time.Duration) Option {
	return func(a *App) { a.config.ShutdownTimeout = d }
}

// WithTrustProxy enables proxy headers only for peers in WithTrustedProxies.
// Default is false. An empty allowlist trusts no proxy.
func WithTrustProxy(trust bool) Option {
	return func(a *App) { a.config.TrustProxy = trust; a.config.trustProxySet = true }
}

// WithTrustedProxies sets the proxies allowed to supply forwarding headers, as
// IPs ("10.0.0.1") or CIDR ranges ("10.0.0.0/8"). Use WithTrustProxy(true) to
// enable the policy. Every address in a range can choose the client IP the app
// sees, so list only networks where nothing but your proxies can connect.
// Invalid entries are ignored, including a range with host bits set such as
// "10.0.0.5/8".
func WithTrustedProxies(ips ...string) Option {
	values := append([]string(nil), ips...)
	return func(a *App) {
		a.config.TrustedProxies = append([]string(nil), values...)
		a.config.trustedProxiesSet = true
		a.proxyPolicy = transport.NewProxyPolicy(values)
	}
}

// WithMaxConns sets the total accepted-connection cap across the whole server
// (Wing only). 0 disables the cap; if never called, a default is derived from
// the file-descriptor soft limit.
func WithMaxConns(n int) Option { return func(a *App) { a.config.MaxConns = n } }

// WithMaxConnsPerIP caps concurrent connections per source IP (Wing only,
// per-worker/approximate; see docs). 0 (default) disables it.
func WithMaxConnsPerIP(n int) Option { return func(a *App) { a.config.MaxConnsPerIP = n } }

// WithMaxAcceptRate throttles new-connection accepts to perSec with burst slack
// (Wing only, per-worker/approximate). perSec 0 (default) disables it.
func WithMaxAcceptRate(perSec, burst int) Option {
	return func(a *App) { a.config.AcceptRatePerSec = perSec; a.config.AcceptRateBurst = burst }
}

// WithTLS configures TLS for HTTPS and HTTP/2 auto-negotiation.
func WithTLS(certFile, keyFile string) Option {
	return func(a *App) {
		a.config.TLSCertFile = certFile
		a.config.TLSKeyFile = keyFile
	}
}

// WithEnvPrefix reads config from environment variables with the given prefix.
// Maps CamelCase field names to SCREAMING_SNAKE_CASE env vars.
// Example: prefix="APP" reads APP_READ_TIMEOUT, APP_BODY_LIMIT, etc.
// Missing or unparseable env vars are silently ignored (defaults are kept).
func WithEnvPrefix(prefix string) Option {
	return func(a *App) {
		applyEnvConfig(prefix, &a.config)
	}
}

// applyEnvConfig reads environment variables with the given prefix and overrides
// the corresponding Config fields. If an env var is missing or cannot be parsed,
// the existing value is kept.
func applyEnvConfig(prefix string, cfg *Config) {
	if v := os.Getenv(prefix + "_READ_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.ReadTimeout = d
		}
	}
	if v := os.Getenv(prefix + "_WRITE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.WriteTimeout = d
		}
	}
	if v := os.Getenv(prefix + "_IDLE_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.IdleTimeout = d
		}
	}
	if v := os.Getenv(prefix + "_BODY_LIMIT"); v != "" {
		if n, err := parseSize(v); err == nil && n >= 0 && n <= math.MaxInt {
			cfg.BodyLimit = int(n)
		}
	}
	if v := os.Getenv(prefix + "_HEADER_LIMIT"); v != "" {
		if n, err := parseSize(v); err == nil && n >= 0 && n <= math.MaxInt {
			cfg.HeaderLimit = int(n)
		}
	}
	if v := os.Getenv(prefix + "_SHUTDOWN_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			cfg.ShutdownTimeout = d
		}
	}
	if v := os.Getenv(prefix + "_TRUST_PROXY"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.TrustProxy = b
			cfg.trustProxySet = true
		}
	}
	// Wing accept-side DoS limits — let K8s/ConfigMap deployments tune the safety
	// bundle without code changes.
	if v := os.Getenv(prefix + "_MAX_CONNS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.MaxConns = n
		}
	}
	if v := os.Getenv(prefix + "_MAX_CONNS_PER_IP"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.MaxConnsPerIP = n
		}
	}
	if v := os.Getenv(prefix + "_ACCEPT_RATE_PER_SEC"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.AcceptRatePerSec = n
		}
	}
	if v := os.Getenv(prefix + "_ACCEPT_RATE_BURST"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.AcceptRateBurst = n
		}
	}
}

// parseSize parses a human-readable size string into bytes.
// Supported suffixes: KB, MB, GB (case insensitive).
// Plain number strings are treated as bytes.
// Decimal values are not supported ("1.5MB" → error, use "1536KB" instead).
func parseSize(s string) (int64, error) {
	s = strings.TrimSpace(s)
	upper := strings.ToUpper(s)
	unit := int64(1)
	switch {
	case strings.HasSuffix(upper, "GB"):
		unit = 1 << 30
	case strings.HasSuffix(upper, "MB"):
		unit = 1 << 20
	case strings.HasSuffix(upper, "KB"):
		unit = 1 << 10
	}
	if unit != 1 {
		s = strings.TrimSpace(s[:len(s)-2])
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, err
	}
	if n < math.MinInt64/unit || n > math.MaxInt64/unit {
		return 0, strconv.ErrRange
	}
	return n * unit, nil
}

// WithValidator replaces the App's Validator, for registering custom rules or
// messages. A Validator is configured by default, so this is only needed to
// change one — not to switch validation on.
//
// Custom rules must be registered on the Validator before the typed routes that
// use them, because validators are compiled at registration time.
//
// Passing nil disables validation entirely; prefer WithoutValidation, which says
// so.
func WithValidator(v *Validator) Option {
	return func(a *App) { a.config.Validator = v }
}

// WithoutValidation turns validation off, leaving validate tags inert: input is
// parsed and bound, and nothing is checked.
//
// It exists as an escape hatch for upgrades. Validation became the default in
// v1.7.1; before that it ran only when a Validator was configured, so an
// application written against an earlier version may carry validate tags it never
// actually enforced. If enabling them rejects traffic that used to be accepted,
// this restores the old behaviour while the tags are reviewed.
func WithoutValidation() Option {
	return func(a *App) { a.config.Validator = nil }
}

// WithContainer attaches a DI container to the App.
// The container is optional — apps without it work identically to Phase 1-3.
// When configured, the container is accessible to handlers via Resolve[T]()
// and is automatically shut down when the App shuts down.
func WithContainer(c *Container) Option {
	return func(a *App) { a.container = c }
}

// OpenAPISecurityScheme describes an OpenAPI security scheme.
type OpenAPISecurityScheme struct {
	Type         string `json:"type"`
	Scheme       string `json:"scheme,omitempty"`
	BearerFormat string `json:"bearerFormat,omitempty"`
	Name         string `json:"name,omitempty"`
	In           string `json:"in,omitempty"`
}

// WithOpenAPIInfo enables OpenAPI spec generation with the given metadata.
// When configured, a GET handler is auto-registered at the OpenAPI path (default: /openapi.json).
func WithOpenAPIInfo(title, version, description string) Option {
	return func(a *App) {
		a.config.openAPIInfo = openAPIInfo{
			Title:       title,
			Version:     version,
			Description: description,
		}
		if a.config.openAPIPath == "" {
			a.config.openAPIPath = "/openapi.json"
		}
	}
}

// WithOpenAPIPath sets the path where the OpenAPI spec is served.
func WithOpenAPIPath(path string) Option {
	return func(a *App) { a.config.openAPIPath = path }
}

// WithOpenAPITag adds a tag definition to the OpenAPI spec.
func WithOpenAPITag(name, description string) Option {
	return func(a *App) {
		a.config.openAPITags = append(a.config.openAPITags, openAPITagDef{
			Name: name, Description: description,
		})
	}
}

// WithOpenAPISecurityScheme adds an OpenAPI security scheme to components.
func WithOpenAPISecurityScheme(name string, scheme OpenAPISecurityScheme) Option {
	return func(a *App) {
		if a.config.openAPISecuritySchemes == nil {
			a.config.openAPISecuritySchemes = make(map[string]OpenAPISecurityScheme)
		}
		a.config.openAPISecuritySchemes[name] = scheme
	}
}

// WithOpenAPIBearerAuth adds a standard HTTP bearer security scheme.
func WithOpenAPIBearerAuth(name string) Option {
	if name == "" {
		name = "bearerAuth"
	}
	return WithOpenAPISecurityScheme(name, OpenAPISecurityScheme{
		Type:   "http",
		Scheme: "bearer",
	})
}

// selectTransport chooses the transport based on config, env, and OS.
// Priority: explicit WithTransport() > Wing()/FastHTTP()/NetHTTP() > KRUDA_TRANSPORT env > default.
// Default is Wing on Linux (epoll+eventfd), fasthttp on macOS, net/http on Windows. Falls back to net/http when TLS is needed.
func selectTransport(cfg Config, logger *slog.Logger) (transport.Transport, string) {
	// If user provided a concrete Transport instance, use it directly
	if cfg.Transport != nil {
		return cfg.Transport, cfg.TransportName
	}

	name := cfg.TransportName
	if name == "" {
		if env := os.Getenv("KRUDA_TRANSPORT"); env != "" {
			name = env
		} else if runtime.GOOS == "linux" {
			name = "wing"
		} else if runtime.GOOS == "windows" {
			name = "nethttp"
		} else {
			name = "fasthttp"
		}
	}

	netHTTPCfg := transport.NetHTTPConfig{
		ReadTimeout:    cfg.ReadTimeout,
		WriteTimeout:   cfg.WriteTimeout,
		IdleTimeout:    cfg.IdleTimeout,
		MaxBodySize:    cfg.BodyLimit,
		MaxHeaderBytes: cfg.HeaderLimit,
		TrustProxy:     cfg.TrustProxy,
		TrustedProxies: cfg.TrustedProxies,
		TLSCertFile:    cfg.TLSCertFile,
		TLSKeyFile:     cfg.TLSKeyFile,
	}

	switch name {
	case "nethttp":
		logger.Debug("transport selected", "name", "nethttp")
		return transport.NewNetHTTP(netHTTPCfg), "nethttp"
	case "fasthttp":
		if cfg.TLSCertFile != "" {
			logger.Debug("transport selected", "name", "nethttp", "reason", "tls")
			return transport.NewNetHTTP(netHTTPCfg), "nethttp"
		}
		if runtime.GOOS == "windows" {
			logger.Debug("transport selected", "name", "nethttp", "reason", "windows")
			return transport.NewNetHTTP(netHTTPCfg), "nethttp"
		}
		return newFastHTTPTransport(cfg, logger), "fasthttp"
	default: // "wing" or any other value
		if cfg.TLSCertFile != "" {
			logger.Warn("Wing transport does not support TLS; falling back to net/http", "reason", "tls_override_wing")
			return transport.NewNetHTTP(netHTTPCfg), "nethttp"
		}
		return newWingTransport(cfg, logger), "wing"
	}
}
