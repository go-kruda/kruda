# Changelog

All notable changes to Kruda are documented in this file.
Format based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Check before upgrading

- Wing starts `runtime.GOMAXPROCS(0)` workers by default instead of
  `runtime.NumCPU()`. This affects apps in a container with a CPU limit, and
  apps that set `GOMAXPROCS`, unless they set `KRUDA_WORKERS` or
  `WingConfig.Workers`; those still win. Measured on a 4-CPU Linux host:

  | CPU limit | `GOMAXPROCS` set to | Workers before | after |
  |---|---|---|---|
  | none | not set | 4 | 4 |
  | 0.5, 1 or 2 CPUs | not set | 4 | 2 |
  | 2.5 or 3 CPUs | not set | 4 | 3 |
  | any | 1 | 4 | 1 |

  Go rounds the limit up and does not go below 2 unless the machine has one
  CPU. These follow the worker count down:
  - `kruda.Arrow` routes: `HandlerPoolSize` defaults to the worker count and
    applies to each worker, so going from 4 workers to 2 takes the handlers
    that can run at once from 16 to 4. When the pool and its queue are full,
    clients get a 503. Set `KRUDA_POOL_SIZE` if those handlers wait on I/O.
  - `WithMaxConnsPerIP` and `MaxInflightBodyBytes` are counted per worker, so
    the total for the whole server is lower.
  - An inline handler that blocks holds up a larger share of connections.

  To keep the old count, set `KRUDA_WORKERS` to the number of CPUs. The count is
  read once, when the app is created (`kruda.New`), so a later change to
  `GOMAXPROCS` or to the container's limit does not change it.

### Added

- Opt in to per-app Wing inline timing reports with `WithWingAdvisor()`.
  Inspect snapshots with `kruda doctor --performance` and compare two
  local test configurations with `kruda tune`.

### Changed

- Wing's default worker count respects container CPU limits on Linux.

### Fixed

- Wing now preserves headers set through `c.ResponseWriter().Header()`
  before JSON, text and HTML responses, including `Retry-After` on a 429.

- Typed routes, including group and X variants, now honor explicit Wing
  presets. Check static response presets before upgrading because they
  bypass the handler and middleware. On Linux, registering an async route
  alone no longer makes Wing yield on every empty poll. Open takeover
  connections still count as active work, including during keep-alive.

## [1.9.5] — 2026-12-26

### Check before upgrading

- Wing on Linux: if busy workers share their cores with other busy processes,
  p99 latency can rise while the median falls. With 16 workers and a load
  generator on the same 16 vCPUs, 32 clients saw p99 go from 196 to 344 µs and
  the median from 42 to 32 µs. With 4 workers there, p99 did not rise.
  Handlers that wait for another goroutine gained no throughput in the 16-worker
  case: it was about 5% lower and p99 about 19% higher, in 7 of 10 rounds each.
  The default is one worker per CPU, ignoring container CPU limits;
  `KRUDA_WORKERS` changes it.
- Wing on Linux: when all routes run inline, a stalled client can be closed up
  to about two seconds after its timeout instead of about one.

### Changed

- On Linux, Wing yields less often when all routes run inline. Compared with
  commit `1bbb632`, throughput rose from 46,400 to 68,400 requests per second
  for one keep-alive client sending small requests sequentially to 4 workers
  on a 16-vCPU host. While a file read is in flight, as when serving from an
  `embed.FS` without `sendfile`, the worker still yields after every empty poll.

### Fixed

- Wing no longer closes clients that sent their request in time when a handler
  holds the event loop past `ReadTimeout` and more than 128 connections are
  waiting behind it. Clients that never finish are closed once that backlog is
  handled.
- Wing no longer accepts a request completed after `ReadTimeout` because a
  handler was running when the time ran out and the event loop then went idle.
- Idle Wing workers on Linux no longer hold every Go processor. With the default
  of one worker per CPU and inline routes, timers and background goroutines in
  the same process could run 10 to 20 ms late. With more workers than
  processors, as in a container with a CPU limit, new connections could wait
  that long too. Clients that pause between requests now cost much less CPU: 32
  clients pausing 1 ms used 0.16 s instead of 0.94 s of it in the same test with
  4 workers. Workers that stay busy can still delay timers.
- `SendBytesWithType` and `SendBytesWithTypeBytes` with a JSON content type
  copy the body once on Wing instead of twice, and no longer allocate a new
  buffer for each inline response over 64 KiB. The caller can still reuse its
  slice as soon as the call returns.

## [1.9.4] — 2026-12-23

### Check before upgrading

- Wing now decodes percent escapes in the request path by default.
  For example, `/files/a%20b.txt` serves `a b.txt`, and `%2F` separates
  path segments. If your handler decodes `c.Path()` or `c.Param(...)`
  itself, remove that extra decoding. A literal `+` in the path stays `+`.
  `WithPathTraversal()` and `WithSecurity()` keep their existing normalization.

- `middleware.CSRF` keeps the token from the request's CSRF cookie
  (`CookieName`, default `_csrf`) on GET, HEAD, OPTIONS and TRACE instead of
  issuing a new one each time. A token rendered into a page and sent back
  as `X-CSRF-Token` still validates after the user opens another page.
  Code that expected a fresh token on every safe request now gets the same
  one until the cookie expires (each safe request refreshes `MaxAge`) or a
  POST, PUT, PATCH or DELETE passes validation, which still rotates it. A
  cookie value that is not `2*TokenLength` lowercase hex characters is
  replaced.

  | Request | `c.Get("csrf_token")` before | after |
  |---|---|---|
  | GET, no CSRF cookie | new token | new token |
  | GET, well-formed CSRF cookie | new token | the cookie's token |
  | GET, malformed CSRF cookie | new token | new token |
  | POST that passes validation | new token | new token |

- On Wing, a request that finishes arriving after `ReadTimeout` is now closed
  without running its handler. The timeout was only checked once a second, so
  a request up to about a second late was still served. If clients upload
  slowly, check that `WithReadTimeout` allows for the whole request.

- `WithResourceExcept` now removes GET routes. `"GET"`, `"LIST"` and
  `"GET_BY_ID"` each had no effect on their own: the endpoints stayed
  reachable and listed in OpenAPI. If you exclude any of them, those
  endpoints now answer 404 or 405. **If you relied on the exclusion to hide
  data, treat those endpoints as having been exposed.**

  | Option | GET routes before | after |
  |---|---|---|
  | `WithResourceExcept("GET")` | list and get-by-id | none |
  | `WithResourceExcept("LIST")` | list and get-by-id | get-by-id |
  | `WithResourceExcept("GET_BY_ID")` | list and get-by-id | list |

### Fixed

- On Wing, `SendBytesWithType` and `SendBytesWithTypeBytes` with a JSON content
  type could send bytes from another request when the caller reused its buffer
  after the call, for example through a `sync.Pool`. They now copy the data
  before returning, as `SendBytes` does.

- On Wing, a body sent with `SendStaticJSON`, or with `SendStaticWithTypeBytes`
  and a JSON content type, could be overwritten by a later response. Every
  client then received the changed bytes until the process restarted.

- On FastHTTP, the default on macOS, `c.Path()`, `c.Param(...)`, bound path
  parameters and non-standard methods now stay valid after the request. They
  pointed into a buffer that the next request on the connection overwrote, so
  a value kept in a goroutine, cache or log could change. This costs one small
  allocation per request with a path longer than `/`.

- On Linux, Wing no longer keeps a closed connection and its buffers in memory
  until another event reuses its slot.

- On Linux with `GOMAXPROCS=1` at startup, idle Wing workers now let Go
  run timers and other goroutines while waiting for socket events.

- Requests over `BodyLimit` now return HTTP 413 on fasthttp. JSON and
  multipart binding also honor the app limit when a custom transport
  accepts a larger body.

- A panic in a handler or lifecycle hook no longer kills the process on the
  FastHTTP transport (the default on macOS; also `kruda.FastHTTP()` and
  `KRUDA_TRANSPORT=fasthttp`) or when an app is mounted through
  `App.ServeFast` / `ServeFastHTTP`. Kruda logs it and answers a
  500 JSON error unless the handler had already responded, as Wing and
  `App.ServeHTTP` already did.

## [1.9.3] — 2026-12-13

### Check before upgrading

- Build with Go **1.26.12+** on the Go 1.26 release line or **1.27.5+** on the
  Go 1.27 release line. The `go` directive in every module now requires it;
  with `GOTOOLCHAIN=auto` the toolchain is downloaded on first build.
- On Wing (the Linux and macOS default), query keys and values are now
  decoded. Code that decoded `c.Query(...)` itself, or relied on receiving
  the raw `%XX` or `+` form, now decodes twice or sees different text.
  FastHTTP and net/http already decoded and do not change.

  | Request on Wing | `c.Query("name")` before | after |
  |---|---|---|
  | `?name=a%20b` | `a%20b` | `a b` |
  | `?name=a+b` | `a+b` | `a b` |
  | `?name=100%25` | `100%25` | `100%` |
  | `?na%6De=x` | `""` (key not matched) | `x` |
  | `?name=%zz&name=ok` | `%zz` | `ok` (invalid pair skipped) |
  | `?name=plain` | `plain` | `plain` |

### Security

- Raised the minimum Go version to **1.26.12** on the Go 1.26 release line and
  **1.27.5** on the Go 1.27 release line, which fix three standard-library
  advisories that govulncheck reports as reachable from Kruda:
  GO-2026-7037 (CVE-2026-97048, excessive allocations in media type parsing
  in `net/http` and `mime/multipart`), GO-2026-7039 (CVE-2026-97049, small
  field names can pin large `Content-Disposition` headers in memory in
  `mime/multipart`) and GO-2026-7052 (CVE-2026-97047, excessive CPU in
  `httputil.ReverseProxy` with many trailers). The new floor applies to
  modules, templates, examples, benchmarks, documentation, CI, and
  `kruda validate`.
- `contrib/observability` requires `golang.org/x/net` v0.64.0 (was v0.60.0),
  which fixes the same `ReverseProxy` trailer issue (GO-2026-7052) in its
  copy of the HTTP/2 code.

### Fixed

- Wing returned query values without percent-decoding, so `c.Query`,
  typed binding and generated binders saw different text on Wing than on
  FastHTTP and net/http. Wing now decodes keys and values as
  `url.ParseQuery` does and skips pairs with an invalid escape.
  `Ctx.RawQuery` reports `false` for a query containing `%` or `+`, so
  generated binders, including ones generated before this release, take
  the decoding per-field path for those requests; plain queries keep the
  single-pass scanner. Plain lookups stay allocation-free and cost about
  7 ns more each. ([#267](https://github.com/go-kruda/kruda/pull/267))

## [1.9.2] — 2026-11-29

### Check before upgrading

- Use non-negative values for `*_BODY_LIMIT` and `*_HEADER_LIMIT` with
  `WithEnvPrefix`. A negative value now leaves the configured limit in place.
- With `WithPathTraversal` or `WithSecurity`, invalid leading backslash
  prefixes return HTTP 400 across transports. Null bytes are removed after
  decoding and before route matching.

### Security

- Opt-in path normalization (`WithPathTraversal`, `WithSecurity`) let
  leading-backslash paths such as `/\\evil` reach routes and handlers on
  FastHTTP, net/http and `App.ServeHTTP`, because it only ran for paths
  containing `.` or `%`; the v1.9.1 prefix check sat behind the same gate.
  An app that builds a redirect from the request path could be sent to
  another host. Every transport now checks paths containing `.`, `%`, `\`
  or a NUL byte, and Wing sends the path error before selecting a static
  response. ([GHSA-5j6j-q7v8-365g](https://github.com/go-kruda/kruda/security/advisories/GHSA-5j6j-q7v8-365g))

### Fixed

- Keep the existing body and header limits when their environment values
  are negative, overflow during unit conversion, or exceed the platform's
  `int` range.

## [1.9.1] — 2026-11-29

### Check before upgrading

- Check `*_BODY_LIMIT` and `*_HEADER_LIMIT` where you use `WithEnvPrefix`.
  A size that overflows after unit conversion or cannot fit the platform's
  `int` now leaves the configured limit in place. Use a size that fits the
  deployment architecture.
- Check request paths if you use `WithPathTraversal` or `WithSecurity`. If
  normalization produces a path beginning with a backslash or a slash
  followed by a backslash, Kruda returns HTTP 400. Use forward-slash paths.

### Fixed

- Validate environment body and header limits before scaling KB, MB or GB
  and converting to `int`. Out-of-range values previously could wrap and
  apply a different limit. ([#257](https://github.com/go-kruda/kruda/pull/257))
- Reject malformed prefixes during opt-in request path normalization.
  This check applied to requests that reached the path normalizer.
  ([#257](https://github.com/go-kruda/kruda/pull/257))

## [1.9.0] — 2026-11-26

### Added

- **Wing on Linux: `kruda.Stream.With(kruda.StreamKeepAlive())`** keeps the
  connection after a streamed GET 200 or 206, for HLS segments and byte-range
  reads. The connection is reused only when the response states one valid,
  positive `Content-Length`, its body comes from `c.Stream`, and that copy
  writes exactly that many bytes. Anything else closes the connection, as
  `kruda.Stream` does: an unknown length, a short or failed copy, a handler
  that wrote the body outside `c.Stream` or panicked, HEAD, and a client that
  disconnects or shuts its write side. On other platforms and transports the
  option changes nothing. Measured on Linux with 5,120 simulated viewers at
  4 Mbps (3 MB segments, one proxy CPU, Go client and origin), each run five
  alternating 60 s rounds of Wing and net/http: the release tree (`aa4fc99`)
  met the gate in every round on both, with zero failed requests and every
  origin hit. Segment p99 was 8.0 ms median for Wing (6.3 to 8.9 ms) and
  6.2 ms for net/http (5.0 to 7.5 ms). Across the earlier runs on other
  revisions, Wing missed the gate in 2 of 50 rounds and net/http in 1 of 50,
  with the same overload pattern on both.

- `kruda generate binder` runs the generated-binding tool from the CLI:
  `kruda generate binder --input input.go --type SearchInput --output search_generated.go --func bindSearchInput`.
  It runs `cmd/bindgen` from the Kruda version your project's `go.mod`
  selects, so the generator always matches the runtime. The standalone
  `go run github.com/go-kruda/kruda/cmd/bindgen` command still works.
- `--routes` (`-routes` on standalone bindgen) also emits typed registration
  helpers such as `SearchInputGet` and `SearchInputGroupPost`. Each helper
  passes `WithGeneratedPlan` for you, so a route cannot be registered without
  its plan. It is off by default; without it the output is unchanged. See
  "Generated Binding" in the handlers guide.

- `contrib/session`: `Session.Save()` writes the session before the handler
  responds, so the handler can return an error when the store fails. The
  middleware still saves after the handler, but Kruda has already sent the
  response by then, so a failure there only reaches the logs.

### Changed

- **Wing stops reading while a connection's responses wait to be sent.** Check
  before upgrading. This is part of the denial-of-service fixes under Security.

  | Case | Before | Now |
  |---|---|---|
  | Client pipelines and reads slowly or not at all | every request read ran, and responses queued without limit | parsing pauses at 256 KiB unsent (one response may pass it), reading pauses until the send completes |
  | Request pipelined behind a response over 256 KiB | could run while that response was being sent | runs after it is sent |
  | `WriteTimeout` with a client that keeps sending but does not read | refreshed by each request, so it never fired | fires |
  | Client half-closes after complete requests, while their responses wait | cut the responses, or kept the connection until `IdleTimeout` | sends the responses, then closes |
  | `ReadTimeout` with part of the next request behind a response being sent | could cut that response | counts once the send completes |
  | Pipelining client that never pauses | one connection could keep its worker | yields after 16 rounds of sending and parsing |
  | Body over 10 MiB declared with `BodyLimit` 0 | waited for and buffered the body, then failed | `413` from the header; a length that does not fit an `int` closes the connection |

  A long pipeline of large responses takes longer to start its later handlers,
  and a client has to read responses for its later requests to run. A body
  already being uploaded is still read, under `ReadTimeout`, while an earlier
  response waits. With `WriteTimeout` 0, a connection whose client does not
  read waits without a limit, as any blocked send does.

- **Wing honours `Connection: close` on a response.** Check before upgrading.

  | Case | Before | Now |
  |---|---|---|
  | Response has `Connection: close` (Inline, Pool, Spawn, Takeover) | connection kept, next pipelined request ran | response sent, connection closed |
  | Request asked to close, more input arrived while the response drained | that request could run and keep the connection | input dropped, connection closed |
  | A `Static` preset response with `Connection: close` | connection kept, next pipelined request ran | response sent, connection closed |
  | Input still unread when the final response is sent (a pipelined request, the rest of a rejected upload, after a `Stream` response or a rejected `Hijack` upgrade) | the close could reset the connection and the client lose the response | Wing ends its write side, drops up to 256 KiB more input, and closes when the client does or after 0.5 s |

  In the last case the connection stays open until the client closes it, for
  0.5 s and, while the worker is not busy in a handler, at most about 1 s;
  this holds with every Wing timeout set to 0 too. Every route now ends its
  write side and waits for the client to close, 0.5 s at most, even with no
  unread input yet, because a request can still arrive before the close and
  reset the end of the response. A client that keeps its side open holds its
  connection slot, and a file descriptor, until then. Past 256 KiB of input
  Wing reads no more and stops watching the connection, but still keeps it
  until the 0.5 s are up, so a client still reading gets the whole response.

  Every `Connection: close` response now waits for the client's FIN, which
  raises tail latency for that traffic: p99 went from 732 to 880 µs, with no
  overlap between the runs (675 to 809 µs before, 777 to 960 µs after), and
  about 23 more descriptors stay open at 64 connections (69 to 92). Requests
  per second showed no measurable change (median 95,965 before, 100,861 after,
  ranges 90,135 to 109,377 and 92,877 to 108,569), and p50 went from 180 to
  182 µs. Measured on Linux with `wrk -t4 -c64 -d10s -H "Connection: close"`
  against a plaintext route (Wing, 8 workers, server and client on separate
  cores, 6 alternating runs per side, `main` at `fba66a1` against `82c65e4`). The same runs with keep-alive
  showed no change (median 607,310 and 618,176 requests per second).

  A proxy handler that copies upstream hop-by-hop headers now closes the
  client connection whenever the upstream closes. Do not copy `Connection`
  from an upstream response. `c.Text`, `c.HTML` and `c.JSON` with no custom
  headers are unaffected.

- **Wing drains behind a response whenever it ends a connection.** Check
  before upgrading. When a connection may still have a response in the
  socket, every close now ends the write side and waits for the client, as
  the final close above does, so input arriving behind the response cannot
  reset it before the client reads it.

  | Case | Before | Now |
  |---|---|---|
  | `ReadTimeout`, `IdleTimeout` or `WriteTimeout` fires after an earlier response | closed at once | drains, 0.5 s at most |
  | A malformed request, a body that fails to parse again, or a file response whose reader fails, after an earlier response | closed at once | drains, 0.5 s at most |
  | `Shutdown` with idle keep-alive connections, or Pool and Spawn connections that answered | closed at once; running Pool and Spawn sockets were shut both ways | each drains, 0.5 s at most; running ones lose only the write side |
  | The app closes a hijacked connection (`contrib/ws`, `http.Hijacker`) | both directions shut, fd reclaimed over unread input | write side shut, Wing drains, then closes |
  | `Shutdown` with a hijacked connection open | its read side was shut | its reads end, and it drains once the app or Shutdown closes it |

  Each worker closes its listener first, so no new connection waits in the
  backlog during `Shutdown`. Idle connections that may have a response in
  the socket start draining while handlers finish; a connection with a
  running handler starts when that handler returns. Wing waits for socket
  readiness and gives each drain up to 0.5 s from its start for the client
  to close, so `Shutdown` can end about 0.5 s after its slowest handler. A
  connection that never answered still closes at once.

  On a hijacked connection, after `Close` a `Read` returns `net.ErrClosed`
  and a `Write` returns `net.ErrClosed`. Once `Shutdown` begins, a `Read`
  returns `io.EOF`, and `SetReadDeadline` no longer changes anything, so a
  read loop that retries timeouts still ends. `contrib/ws` handles both.

- **`contrib/ws` accepts only the same origin by default.** Older versions
  accepted every origin when `AllowedOrigins` was empty. Now the origin must
  match the request scheme, host and port. Non-browser clients may omit it.
  TLS-terminating proxies can preserve `Host` and overwrite
  `X-Forwarded-Proto` with `https` after the app enables proxy trust for
  their socket IPs. Set `AllowedOrigins` to the public origins when the
  proxy rewrites the authority or the core lacks `Ctx.IsTrustedProxy`.
  `AllowedOrigins: []string{"*"}` restores the original allow-all policy.
- Dev-mode profiling routes require the `kruda_pprof` build tag and
  `WithDevMode(true)` with net/http. Default builds leave Go's default mux
  free of profiling routes. `kruda pgo` adds that tag to its profiling build.
- `contrib/cache` includes the request host in the default key. Existing
  persisted entries will miss until repopulated.
- `contrib/etag` uses weak tags with `New()`. When passing a `Config`,
  set `Weak: true` to keep weak tags.
- **`contrib/ratelimit` follows the app's trusted proxies.** The default key
  was the socket peer, independently of `WithTrustProxy`, so behind a proxy
  the app trusted every client shared one bucket. The key is now `c.IP()`.
  `Config.TrustedProxies` still overrides it for the limiter. The module now
  requires core v1.8.5.
- **`contrib/cache` `MemoryStore` has a byte budget.** It held up to 1000
  entries of any size, so distinct query strings on a 5 MB endpoint could
  keep 5 GB. It now also stops at `DefaultMaxBytes` (64 MiB), evicting the
  oldest entries first, and does not store a response larger than the whole
  budget. Change it with `NewMemoryStore(n).SetMaxBytes(bytes)`; 0 removes
  the limit. Eviction no longer scans every entry under the lock.

- Typed handlers bind `query` and `param` fields with fewer allocations. The
  input parser now picks a setter per field when the route is registered and
  writes scalar values straight into the input struct, and the handler no
  longer boxes the parsed input. Parsed values, error messages and status
  codes are unchanged. Measured on Linux amd64 (Go 1.26.11, 10 alternating
  runs): `BenchmarkTypedHandler` 5 to 3 allocs/op and 331 to 276 ns/op with
  `kruda_stdjson`, 8 to 6 allocs/op and 426 to 384 ns/op with Sonic. These are
  in-process benchmarks, not HTTP throughput or process memory.

- Fewer allocations and less retained memory on several paths. Responses,
  status codes and errors are unchanged. Measured with paired benchmarks
  against `fba66a1` (6 alternating rounds, macOS arm64, Go 1.26,
  `kruda_stdjson`; in-process). The same runs on Linux amd64 agree. Script
  and raw results: `bench/reproducible/results/2026-11-20-alloc-fixes/`.

  | Path | Before | After |
  | --- | --- | --- |
  | Validation, 6 fields with `required`/`oneof`/`len`/`gt`/`lte` | 371 ns, 8 allocs | 71 ns, 0 allocs |
  | Validation, `dive` over 100 strings and a 10-key map | 9.7 µs, 230 allocs | 1.7 µs, 20 allocs |
  | Typed handler with validation | 233 ns, 4 allocs | 191 ns, 3 allocs |
  | `Use` of a transient service | 6.0 µs | 3.0 µs |
  | net/http body read, 1 MiB | 389 µs, 5.0 MiB | 192 µs, 2.0 MiB |
  | Wing POST, 256 KiB body across many reads, inline route | 1.75 MiB, 191 µs | 508 KiB, 112 µs |
  | Wing POST, 256 KiB body, Takeover route | 524 KiB | 508 KiB, and the connection no longer keeps the upload's buffer |
  | Wing JSON response on a Takeover route | 1305 B, 16 allocs | 826 B, 12 allocs |
  | Wing streamed (non-sendfile) body, 1 MiB | 1038 KiB | 41 KiB |
  | Wing `HEAD` for a 1 MiB string body | 1.06 MB reserved | 144 B |
  | `contrib/session` `MemoryStore.Get`, 8 goroutines | 13.6 µs | 5.1 µs |

  Built-in `gt`, `gte`, `lt`, `lte`, `len`, `oneof` and `required` are now
  checked without boxing the value, as `min` and `max` already were; a
  failing or overridden rule still runs the original function. The net/http
  body reader and Wing's body accumulation no longer grow in small steps, and
  they still allocate only for bytes that arrive, never for a declared
  `Content-Length` alone. A pooled Wing request no longer keeps the last POST
  body it carried, and a Takeover connection no longer keeps an accumulator
  over 64 KiB, or a reused output buffer over 4 KiB, while it idles.

  One trade-off: the pooled JSON buffer behind `c.JSON` on net/http now drops
  buffers over 64 KiB. Each response over 64 KiB allocates a new buffer (a
  1 MiB response went from 1.2 to 2.5 MiB allocated), and after a burst of
  them the pool no longer holds onto them (whole-heap growth left after one
  GC, median of 6 runs: 2 MB before, 7 KB after, with wide run-to-run spread).

  On the paths every request takes, 20-sample runs show parse GET/POST, JSON
  responses and the full parse-to-response cycle unchanged within noise. On
  macOS plaintext responses were 3% faster and `BenchmarkCPUHandlerInline`
  1.6% (5 ns) slower; on Linux `BenchmarkCPUResponsePlaintext` was 10% (3 ns)
  slower, and the gap disappears when only the new test files are removed, so
  it comes from test-binary layout rather than the server code. HTTP
  throughput with `wrk` on Linux (Wing, 4 workers, 128 connections, 6
  alternating rounds) is unchanged within 1% for plaintext, JSON and a small
  JSON POST.

- **`HealthHandler` no longer sends a checker's error text.** Before, a
  failed check answered with its error, for example
  `{"status":"unhealthy","checks":{"DB":"dial tcp 10.0.0.5:5432: connect: connection refused"}}`,
  which shows internal hosts and ports to anyone who can reach the endpoint.
  Now the same check answers `{"status":"unhealthy","checks":{"DB":"unhealthy"}}`
  and the error is logged on the server (`health check failed`, with `check`
  and `error`). Status codes, `"ok"` and `"health check timed out"` are
  unchanged. If you read the error text from the response, read the server
  log instead.
- **`middleware.CORS` accepts an origin written with a trailing slash and
  rejects an origin with a path.** `AllowOrigins: []string{"https://app.example.com/"}`
  used to pass the startup check and then never match, because a browser's
  `Origin` has no path. It now matches `https://app.example.com`. An origin
  with a real path, a query, a fragment or user info, such as
  `https://app.example.com/app`, now panics at startup with the existing
  "CORS invalid origin" message, where before it silently matched nothing.
  Check your `AllowOrigins` before upgrading.
- **`middleware.Timeout` keeps a response that was already sent.** When a
  handler ignored the deadline and responded late, the client got the
  handler's response, but `Timeout` still returned a 503 error, so logs and
  metrics recorded a 503 the client never saw. It now returns the handler's
  own result and logs `handler finished after the request timeout`.
- **`contrib/ratelimit` keys IPv6 clients by their /64 network.** Before,
  each IPv6 address had its own limit, and one subscriber usually holds a
  whole /64, so a client could send every request from a new address and
  never be limited, while each address added an entry to the in-memory
  store. Now `2001:db8:1:2::1` and `2001:db8:1:2::ffff` share the key
  `2001:db8:1:2::/64`. IPv4 keys and a custom `KeyFunc` are unchanged. Clients
  behind one /64 now share one limit; raise `Max` if that is too tight.
- `contrib/cache` documents that the default key separates users only by the
  `Authorization` and `Cookie` headers. Apps that identify users another way
  need their own `KeyFunc`, or one user's cached response is replayed to
  another. The package doc's description of the default key was also out of
  date.

- **Global middleware now runs for an `OPTIONS` request to a path that has
  routes but no `OPTIONS` route.** Before, with the CORS setup from the
  security guide and only `app.Post("/users", ...)`, a browser preflight
  `OPTIONS /users` got `405` with no `Access-Control-Allow-*` headers,
  because middleware ran only after a route matched, so the browser blocked
  the `POST`. Now `middleware.CORS` answers the preflight with `204`.
  Without CORS the response is unchanged: `405` with an `Allow` header.
  Unknown paths still get `404` without middleware. Other global middleware
  (logger, request ID, rate limit, auth) now also sees these `OPTIONS`
  requests; an auth middleware placed before `CORS` answers `401` instead
  of `405`. Middleware added only to a `Group` still does not run for them,
  so register `CORS` with `app.Use`.

- **Wing answers `503` when an `Arrow` (Pool) route's handler pool is full.**
  Before, the network loop ran the handler itself, so a handler waiting on
  a database stopped that loop from serving its other connections, including
  inline routes, until it returned. Now the request gets
  `503 Service Unavailable` with `Connection: close`. The 503 is written by
  Wing before any middleware runs, so it has no CORS or security headers and
  a browser on another origin reports a network error. Each worker logs
  `Wing handler pool is full` once. The pool holds `HandlerPoolSize` running
  handlers (default: the worker count) plus twice that many queued. Only
  routes with `kruda.Arrow` (or `DefaultPreset: Arrow`) use the pool;
  `kruda.DB`, `Render` and `Spear` routes are unchanged. If you see the
  warning, raise `WingConfig.HandlerPoolSize` or move the route to
  `kruda.DB`.

- **A route with more than 8 path parameters panics at registration.**
  Before, `/:a/:b/:c/:d/:e/:f/:g/:h/:i` registered and matched, but the
  ninth value was dropped and `c.Param("i")` returned `""`. Now
  registration panics with the route and the count. `:id?`, `:id<regex>`
  and `*wildcard` each count as one; routes with 8 or fewer are unchanged.

### Removed

- `WithBrowse()` for static files. It never listed directories: a directory
  without an index answered `200` with the text "Directory listing not
  implemented". Remove the option from `Static`/`StaticFS` calls; such a
  directory now answers `404`, as it does without the option.

### Fixed

- Wing: a `Stream` route whose handler wrote no body (an empty `c.Stream`,
  `NoContent`) closed the connection without any response. It now sends the
  status and headers. A copy that failed before its first byte still closes
  without a response, so it is not mistaken for an empty success.
- Wing: a stream, or a HEAD without a body, could send conflicting
  `Content-Length` headers. An equal repeat is now sent once, and a
  conflicting or invalid value is not sent.
- Wing: a `StaticText` or `StaticJSON` route requested on a connection a
  Takeover route owned ran its handler. It now sends the static response, as
  on a fresh connection, so its handler and middleware no longer run there.
  A static response composed with `Stream` or `Hijack` is now always sent as
  is. It ran the handler after Takeover, and a `Hijack` one answered `400`
  when the request body arrived after its headers.
- Wing: a `Stream` handler that set `Content-Length: 5` and wrote nothing
  sent `200` with that length and closed, so the client waited for five
  bytes and saw a truncated body. It now closes without a response, as a
  failed copy does. `HEAD` still sends the length.
- Wing: `c.Stream` with an `io.WriterTo` source that wrote zero bytes and
  then failed sent an empty `200`. Empty writes during the copy no longer
  send the headers, so it closes without a response. After a preamble write
  that failed part-way, a later `Flush` or `Write` no longer sends it again.
- Wing on Linux: a client that sent a request and shut its write side at once
  got its response, then waited for the connection to close until
  `IdleTimeout`, or forever without one (4 to 8 of 30 such connections on
  loopback). Wing now closes after the response.
- Wing: when a client's input ended in the middle of an upload while an
  earlier response on the connection was still being sent, Wing closed the
  connection and cut that response. It now sends it under `WriteTimeout`,
  then closes. With `WriteTimeout` 0 it still closes at once, since a client
  that also stopped reading would otherwise hold the connection for good.
- Wing on macOS: closing a connection right after a read was re-armed left
  that registration queued for the next `kevent` call, which then watched
  whatever socket reused the fd number, with nothing set up to read it.
  Closing now drops queued changes for that fd.
- Wing: a raw socket read or write that a signal interrupted (`EINTR`) was
  taken for a failed connection, which closed it and could reset a response
  in the socket; a drain ended early the same way. They are now retried.
  Go installs its signal handlers with `SA_RESTART`, so this was unlikely in
  practice.
- Wing: calling `Shutdown` a second time woke the stopped workers again,
  which wrote to their closed wake descriptors, or to whatever reused those
  numbers. The first call could do the same to a worker that had already
  stopped. Only the first call wakes, and only workers still running; later
  calls wait.

- Bindgen preserves the source when the output resolves to the same file.
- `kruda new` handles explicit filesystem paths, and the MCP scaffolder keeps
  projects inside the working directory.
- WebSocket upgrades reject failed request-body reads.
- Wing leaves uploads in progress to the read timeout.
- OpenAPI keeps distinct anonymous schemas and uses Go field names for
  options-only JSON tags.
- `contrib/compress` emits zlib-wrapped HTTP deflate responses.
- `contrib/etag` matches lists of entity tags and sends 304 only for GET and HEAD.
- Swagger UI pins its assets with subresource integrity and preserves spec URLs.

- A CORS preflight to a path with routes for other methods runs the global
  middleware chain, where `c.Route()` returned the raw path. Metrics and
  tracing middleware then made a new label for every preflight path, which
  anyone could grow without limit. `c.Route()` now returns the matched route
  pattern there.
- Wing: the idle sweep closed a connection that was still sending a
  response. With `WriteTimeout` off or longer than `IdleTimeout`, a download
  longer than `IdleTimeout` was cut mid-body. A connection still sending is
  now bounded by `WriteTimeout` only, as in net/http, and idle time counts
  from the last byte sent. With `WriteTimeout` 0, a client that stops reading
  is not timed out; keep a `WriteTimeout` if that matters.
- net/http: `c.Header("Host")` returned an empty string, because net/http
  moves `Host` out of the header map. It now returns the Host, as Wing and
  fasthttp do.

- Wing: a POST to a Pool, Spawn or Takeover route (`Arrow`, `Spear`, `DB`,
  `Render`) whose body arrived after its header ran on the event loop, so a
  handler waiting on a database stalled every other connection on that
  worker. Such requests now keep their route's dispatch. They still run
  inline when another handler owns the connection, or, for Takeover, when
  earlier responses on it are not yet sent.
- Wing: a partial request that arrived in the same read as a complete one
  (`GET / ...\r\n\r\nGET / HTTP/1.1\r\nHost: te`) was never closed by
  `ReadTimeout`, so a client could hold the connection open indefinitely.
- Wing: presets on routes with `:param` or `*wildcard` were matched by the
  text before the first `:` and tried in map order. With both
  `/users/:id` (`DB`) and `/users/:id/avatar` (`Plaintext`), either could
  win depending on the run, and a preset could apply to a path its route
  does not match. They are now matched segment by segment, the most specific
  pattern first. A regex constraint on a param is still not checked when
  choosing the preset.
- Wing: `Header("HOST")`, `Header("CONTENT-TYPE")` and other spellings of
  `Host`, `Content-Type`, `Cookie`, `Accept` and `Connection` besides the
  canonical and lowercase ones returned an empty string.
- Wing: on a keep-alive connection that a Takeover route already owned, a
  later request to a `Stream` route got a buffered writer, so `c.SSE()`
  answered 500. A later `Stream` or `Hijack` request now gets its own writer.
- Wing: a param or wildcard preset answered for a more specific route that
  had no preset. With `StaticText` on `/files/*path`, a request to a guarded
  `/files/account` got the static response and skipped its middleware. Routes
  without a preset are now recorded, so the route the router picks decides.
- Wing: when the handler Pool was full, the worker sent its 503 through its
  own completion channel. With that channel full, the worker waited on itself
  and stopped serving. The 503 is now queued on the connection directly.
- Wing: a fragmented POST to a Takeover route ran inline on the event loop
  when an earlier pipelined reply on the same connection was still unsent. It
  now runs as Spawn, off the loop, and its reply follows the earlier one.
  Behind more than 256 KiB of unsent reply it waits for the send first.
- Wing: preset lookup ignored `:name<regex>` constraints, so a regex route's
  preset applied to values the router sent elsewhere. With `WithPathTraversal`,
  a percent-encoded path such as `/ev%65nts` reached the `/events` handler
  without its preset, so a Stream route answered 500. Lookup now checks the
  constraint and cleans the path the way the router does.
- Wing: presets for `OPTIONS` and custom methods matched exact paths only, so
  a param or wildcard preset on them never applied. They now match like GET,
  and their lookup no longer builds a string per request.
- Wing: a preset with a dispatch mode Wing does not define now runs inline.
  It previously ran on the Pool when one existed and otherwise on the event
  loop through an unchecked completion path.
- Wing: `Shutdown` waited for Pool handlers before cancelling their request
  contexts, so a handler waiting on `r.Context().Done()` held shutdown until
  it gave up on its own. Contexts are now cancelled first; Pool, Spawn and
  Takeover sockets stay open until the Pool finishes, so a handler that
  completes while the Pool drains still delivers a response it writes to the
  socket itself while the socket is still open for writing. Takeover
  handlers get at most one second of that while the Pool drains; then their
  write side is shut, so a Pool handler waiting on a Takeover write that is
  blocked on its client cannot stall Shutdown. A Pool handler waiting on
  other work still holds Shutdown until it returns or the deadline passes.
  Once a Takeover connection sees that shutdown began, it starts no further
  request and sends no error status or `100 Continue` for input it has
  buffered; a reply already past that check may still be attempted. Not covered: a response the stopped event loop would
  have sent, such as the rest of one the socket could not take at once or a
  Pool or Spawn response queued behind an earlier unsent reply, and, on a
  worker without a Pool, a Takeover response finished after the sockets are
  shut. A handler that ignores its context still holds
  shutdown until it returns or the `Shutdown` deadline passes.
- Wing: a file stream with a negative size sent `Content-Length: -1`. It now
  answers 500 and closes the reader off the event loop. Kruda's own callers always pass a known
  size.

- A typed handler input field whose type is a named `string` or `bool`
  (`type Status string`) with a `query`, `param` or `default` tag made the
  request panic inside the binder.
  Such fields now bind like plain `string` and `bool` fields. Named integer
  and float types already worked.
- The same named `string` types now also work as `form` fields, which
  panicked the same way, and with the `email`, `url`, `uuid`, `alpha`,
  `alphanum`, `numeric`, `contains`, `startswith` and `endswith` rules, which
  rejected every named value with 422. Custom rules still receive the field's
  own type.
- A panic inside a task passed to `kruda.Parallel`, `kruda.Each` or
  `kruda.Race`, or inside a `HealthChecker`, crashed the whole process: those
  run in their own goroutines, where `middleware.Recovery` cannot catch it.
  The panic now comes back as that task's error (`kruda: task panicked: ...`),
  and a panicking health check reports as failed.
- `kruda generate handler` wrote code for an API that no longer exists
  (`c.JSON(200, ...)`, and a typed handler without a return value), so the
  generated file did not compile. It now emits `c.JSON(...)` and a typed
  handler that returns `(*Response, error)`.

- **`contrib/session` reports a change that could not be stored because the
  session is gone.** Before, if a request changed its session and another
  request logged out, regenerated it, or it expired first, the change was
  dropped and the middleware returned no error. It still is not stored, so a
  logged-out session is never recreated, but the save now returns
  `session.ErrSessionNotFound`: from `Session.Save()` for the handler, or
  from the middleware, which logs it. The README now also says that
  overlapping requests from one browser follow last-save-wins.

### Security

- **Wing: an unauthenticated client could end the process or exhaust it.**
  Apps on Wing, the Linux default, were affected whatever their routes or
  presets. Upgrade, or run with `KRUDA_TRANSPORT=nethttp` until you can. That
  variable has no effect when the app selects a transport in code; use
  `kruda.NetHTTP()` there instead.

  | Problem | Effect | Confirmed in |
  |---|---|---|
  | A read into a full receive buffer while a response waited | panic, process exit | v1.8.2, v1.8.5 (Linux) |
  | Parsing and sending called each other without a bound | one client could hold a worker and grow its stack until the process exited | nesting without a bound in v1.4.0, v1.7.2 and v1.8.2 to v1.8.5; fatal stack overflow reproduced in v1.8.5 with the stack limited to 64 MiB |
  | Responses queued for a client that read none | unbounded memory, `WriteTimeout` never fired | v1.8.5 |
  | A partial request behind a complete one (see the `ReadTimeout` entry under Fixed) | no timeout applied, connection held | v1.8.5 |
  | No 10 MiB body ceiling when `BodyLimit` is 0 | memory follows the declared length | v1.8.5 |

  Versions not listed were not tested and should not be assumed safe. With
  `BodyLimit` 0 there is still no per-worker budget for bodies in flight, so
  each connection can buffer up to 10 MiB: keep a `BodyLimit`, or set
  `WingConfig.MaxInflightBodyBytes`.

- **Wing: raw response headers could add header fields.** A handler that
  passed untrusted text to `ResponseWriter().Header()`, or to the content
  type of the `transport.StringResponder` fast lane, could end a value with
  `\r\n` and start fields of its own, such as a second `Content-Length` or
  `Set-Cookie`, or end the header block and split the response. `c.SetHeader`
  and the other `Ctx` methods already cleaned their values. Wing now does
  what net/http does: a header whose name is not a valid token is dropped,
  and each `\r` or `\n` in a value becomes a space, so
  `"v\r\nX-Injected: 1"` is sent as `v  X-Injected: 1`. Wing checks the
  fields only on a response whose raw header map was handed out, as fields
  set through `Ctx` are clean already; `c.SendBytesWithType` and its
  variants now clean their content type too, as do static file MIME types
  and the configured security header values. On the fasthttp
  transport, the macOS default, values were already cleaned but a header name
  with a line break added a field the same way; such names are now dropped
  there too. A raw `Connection` value that becomes `close` once cleaned now
  also ends the connection. The net/http transport was not affected. Confirmed on Wing in
  v1.8.5; the fasthttp adapter and its fasthttp v1.70.0 are unchanged since.

- **The router matches the whole HTTP method name.** Before, it checked only
  the first two letters of 4- to 7-letter methods, so `POLL /users` or
  `POXX /users` ran the `POST /users` handler and answered 200. A rule in
  front of the app that blocks `POST` did not stop it. A route registered for
  a custom method such as `POLL` also replaced the `POST` tree. Now those
  requests get `405 Method Not Allowed`, and custom methods keep their own
  routes. Standard methods route exactly as before.

- `contrib/otel` and `contrib/observability` require OpenTelemetry Go
  v1.47.0 (contrib v0.72.0), which fixes GO-2026-6975 (memory amplification
  in W3C baggage parsing) and GO-2026-6974 (attribute length limit bypass).

- **The `kruda mcp` generator tools no longer overwrite files or write outside
  their folder.** Before, calling `kruda_add_handler` or `kruda_add_resource`
  a second time replaced `handlers/users.go` or `services/product_service.go`
  and any edits in it, and a resource `name` such as `../../evil` wrote
  `../evil_service.go` outside `services/`. Now a second call fails with
  "already exists" unless the new `force` argument is true, and names must be
  Go identifiers. `kruda generate handler` and `kruda generate resource` share
  the same code: they now reject a name that is not a Go identifier (an empty
  `--name` used to panic) and create the file only if it is still absent when
  writing, instead of checking first.

## [1.8.5] — 2026-11-16

### Fixed

- An `App` used directly as an `http.Handler` (`http.ListenAndServe(addr, app)`,
  a mux, `httptest`) now reports request body read errors. It used to stop
  reading at the first error and return what it had with no error. A client
  that dropped the connection halfway through a body handed the handler a
  truncated body: `c.BodyBytes()` returned the partial bytes with a nil error,
  and `c.Bind` parsed them. Now `c.BodyBytes()` returns the partial bytes
  together with the read error, and `c.Bind` answers 400 "failed to read
  request body". A clean end of body is unchanged. The change is limited to
  `App.ServeHTTP`; Wing, fasthttp, and Kruda's own NetHTTP transport use other
  code. If your handler reads `c.BodyBytes()` and ignores its error, check it.

## [1.8.4] — 2026-11-11

### Security

- Raised the minimum Go version to **1.26.11** on the Go 1.26 release line and
  **1.27.4** on the Go 1.27 release line, which fix GO-2026-6859
  (CVE-2026-97054): an HTTP/1 server crash caused by a header race in
  `net/http`'s `MaxBytesReader`. govulncheck reports it as reachable through
  the net/http transport. The new floor applies to modules, templates,
  examples, benchmarks, documentation, CI, and `kruda validate`.

### Notes

- v1.8.3 was tagged but has no GitHub release. The advisory was published on
  the day of tagging, and the release workflow stopped at its security scan.
  Upgrade from v1.8.2 straight to v1.8.4, and read the v1.8.3 Upgrading table
  first: it lists the behaviour changes that v1.8.4 also contains.

## [1.8.3] — 2026-11-10

### Upgrading

Most changes below are security fixes, so this release carries several behaviour
changes at once. Check these before upgrading:

| Grep for | If you do nothing | Do this |
| --- | --- | --- |
| `WithTrustProxy(true)` | Forwarded headers are ignored and `c.IP()` returns the proxy's address, so rate limiting puts every client in one bucket | Add `WithTrustedProxies("<proxy IP>", ...)` |
| `KRUDA_ENV=development` used for `/debug/pprof/` | Dev error pages stay on, but the pprof routes are not registered | Pass `WithDevMode(true)` where you want them |
| `contrib/cache` helpers | The handler runs on every request, including cache hits | Call `cache.Replay` after authorization to skip work on a hit |
| A custom `session.Store` | Requests with a loaded session fail before the handler | Implement the documented atomic operations |
| Wing `c.IP()` parsing | Nothing breaks; the value is `127.0.0.1` instead of `127.0.0.1:54869` | Remove any port-stripping code |
| Static routes serving many large files at once | Requests beyond 1024 open files per route get HTTP 503 | Raise it with `WithMaxOpenFiles` |

### Security

- `c.Redirect` and `c.SetContentType` now replace CR and LF in their values
  with a space. On Wing, a redirect URL containing `\r\n` could add a response
  header.
- `c.SetHeader` and `c.AddHeader` also replace CR and LF with a space instead
  of deleting them, as net/http does. On Wing and net/http, deleting joined
  the pieces: `c.SetHeader("Location", "/\n/evil.example")` sent
  `Location: //evil.example`, a link to another site. It now sends
  `Location: / /evil.example`. The fasthttp fast path already replaced them
  with a space.

### Fixed

- Wing `Shutdown` called right after the server became ready could return
  before the workers had started, while their listening sockets were still
  open. It now waits for every worker. The bug dates from v1.2.0.
- Preserve configured JSON encoding on cache misses and hits, including fasthttp, and avoid double serialization.
- Inherit direct transport proxy settings while preserving explicit application overrides; retain direct custom-request peer identities without trusting their forwarding headers.
- Isolate nested session containers between requests and copy only visible slice elements.
- Preserve existing Vary values when compressing responses on all adapters, and allow safe static filenames containing consecutive dots.

- Clear pooled request state and inactive adapter references between net/http, fasthttp, and generic transport serving paths.

- Preserve complete query strings in default response-cache keys and replay only after request authorization. Use `cache.Replay` after authorization to skip expensive work on a hit; cache helpers no longer skip the handler itself.
- Prevent stale session updates from recreating logged-out sessions with atomic store updates. Add `Session.Regenerate` for login ID rotation. Custom stores must implement the documented atomic operations; unsupported loaded sessions fail before the handler runs.
- Keep Wing fallback file reads and closes off the event loop, contain reader panics, and enforce write deadlines without unrelated socket activity. Limit open static files to 1024 per route by default with `WithMaxOpenFiles`; retain admission until cleanup completes.
- Keep rate limiting buildable with the declared core dependency instead of calling an unreleased proxy API.

- Stream static-file fallback responses instead of allocating the full file. Preserve Wing sendfile and bound fallback reads across net/http, fasthttp, and Wing. Close deferred files on completion, disconnect, and shutdown.

- Require an explicit proxy IP allowlist for `WithTrustProxy(true)` and direct transport configs. Add `WithTrustedProxies` with exact-IP matching; an empty list now ignores forwarded addresses. Framework and rate limiter share canonical IP validation, right-to-left trusted-hop parsing, and duplicate-header fallback. Existing proxy deployments must add their proxy IPs.

- Require explicit `WithDevMode(true)` for pprof routes; the development environment variable alone no longer exposes profiling endpoints. Log a development-mode warning at server startup.

- Read headers and cookies on the fasthttp fast path and return owned request body bytes.
- Avoid storing untouched new sessions, refresh existing in-memory sessions without overwriting values, make expiry removal atomic, and make session store Close safe to call repeatedly.

- Rate limiting uses the socket peer for proxy trust, checks forwarded chains from right to left, and falls back to the peer for invalid or duplicate forwarding headers. Custom transports without peer address support share an `unknown` key unless a custom `KeyFunc` is provided.
- Normalize client IP addresses across transports. Wing addresses such as `127.0.0.1:54869` now return `127.0.0.1`; the fasthttp fast path returns the peer IP instead of an empty string.
- Wing now sends the status code the handler set on every response path. A
  JSON response with a code outside its short status list, such as 202 or 504,
  was sent as 200. Text and header responses for those codes kept the number
  but said `Unknown`: `HTTP/1.1 202 Unknown` is now `HTTP/1.1 202 Accepted`.
  Codes with no standard name keep the `Unknown` label. `StaticText` and
  `StaticJSON` routes now use the same names; they sent `503 OK` before.
  A code that cannot start a final response (below 200 or above 999, such as
  `c.Status(0)`) is sent as `200 OK`, on handler and `StaticText` routes
  alike. Text and header responses used to send `HTTP/1.1 0 Unknown`, and
  `StaticText` routes `HTTP/1.1 0 OK`, which clients reject. JSON responses
  already sent `200 OK`.
- Wing no longer sends a body after a HEAD request or with a 204 or 304
  response. The stray bytes were read as the start of the next response on a
  keep-alive connection, so a proxy that reuses connections could hand one
  client's response to another. Before,
  `c.Status(204).JSON(kruda.Map{"x": 1})` sent `Content-Length: 7` and the
  JSON; now it sends neither. A HEAD response keeps the `Content-Length` a GET
  would send. A 204 or 304 sends no `Content-Length`, even one the handler
  set, as net/http does. `StaticText` and `StaticJSON` routes follow the same
  rules: one registered for HEAD (`app.Head`, or `app.All`, which also
  registers HEAD) sends its headers without the body, and one with 204 or 304
  has no body to send. A static `WingConfig.DefaultPreset` also sends only
  its headers for HEAD. A `Stream` route drops the body the same way and now
  sends `Connection: close`, since Wing closes a stream's connection when the
  handler returns; `c.SSE` used to say `keep-alive`. Hijack routes that
  answer without hijacking, and handlers that call `SetStaticResponse`
  directly, also send no body after HEAD.
- Wing drops a `Transfer-Encoding` header the handler sets. Wing never
  chunk-encodes, so `c.SetHeader("Transfer-Encoding", "chunked").Text("body")`
  used to send `Content-Length: 4`, `Transfer-Encoding: chunked` and the plain
  bytes `body`, which a client reads as a broken chunked body.
- Wing now matches response header names case-insensitively, as net/http and
  fasthttp do. `Set`, `Get` and `Del` on `c.ResponseWriter().Header()` treat
  `content-length` and `Content-Length` as one header. Before,
  `Header().Set("content-length", "10")` followed by `c.Text("body")` sent
  both `content-length: 10` and `Content-Length: 4`, two lengths that
  disagree. A lowercase `connection` header on a `Stream` route was sent next
  to Wing's `Connection: close` the same way. Comparing names this way costs
  about 2% (about 20 ns) on a generic response with secure headers and two
  handler headers, measured on Linux (`BenchmarkCPUHandlerGenericSecureHeaders`).
  The string and JSON fast paths do not use the header map.
- On Wing routes that do not run inline, such as `Arrow`, `Spear` and spawn
  routes, and on inline routes whose request body does not arrive with the
  headers (larger than the 8 KB read buffer, sent after
  `Expect: 100-continue`, or split across packets), a handler that called
  `SetSendFile` through `c.ResponseWriter()` sent the headers and
  `Content-Length` but never the file, so the next response on the
  connection was read as the body. Those routes now stream the file instead.
  `app.Static` was not affected, because it already streams off the inline
  path.
- Wing static presets (`StaticText`, `StaticJSON`, or `Static(...)` on any
  preset) now always run inline and answer every request with the static
  response. A static preset on `Arrow` or `Spear`, and an inline one whose
  request body did not arrive with the headers (such as a body larger than
  the 8 KB read buffer), went to the route's handler instead. With no handler
  that panicked into a 500. An inline route that also had a handler ran the
  handler and its middleware when the body arrived late; it now sends the
  static response, as it does for every other request. A HEAD request gets
  the headers only.
- A Wing handler that calls `SetStaticResponse` after attaching a file sends
  only the static response. A file attached with `SetFileStream` was written
  after the static bytes on every dispatch mode, and one attached with
  `SetSendFile` on inline routes, so the next request on the connection read
  the file as its response.
- Wing sends the real length of a buffered body or a file as
  `Content-Length`, replacing a value the handler set. Before,
  `Header().Set("Content-Length", "10")` followed by `Write([]byte("body"))`
  sent `Content-Length: 10` with 4 bytes, and the client read the next
  response as the rest of the body. A HEAD handler that sets
  `Content-Length` and writes no body keeps its value. `Stream` routes keep
  the handler's value, since Wing does not know a stream's length.
- The fasthttp fast path now compares the whole HTTP method. It used to check
  only the length and first letter, so `PUSH` ran as `POST` and `PURGE` as
  `PATCH`. Those methods now reach the router unchanged: a path with routes
  for other methods answers 405, and a path with no route answers 404.
  Wing's per-route preset lookup had the same loose match, so a `StaticText`
  route registered for `HEAD` or `POST` also answered `HACK` or `PUSH` with
  its prebuilt response. It now compares the whole method, and those requests
  answer 405.

## [1.8.2] — 2026-11-09

### Security

- Updated `github.com/andybalholm/brotli` to v1.2.8 and
  `github.com/klauspost/compress` to v1.20.3 in every module, clearing
  GO-2026-6888 (excessive memory allocation when decompressing crafted brotli
  streams) and GO-2026-6865 (a panic on two-block frames). govulncheck reports
  both as reachable from Kruda through fasthttp's dependencies.
- Raised the minimum Go version to **1.26.10** on the Go 1.26 release line and
  **1.27.3** on the Go 1.27 release line, which fix GO-2026-6809 (crypto/x509
  trusting compromised intermediate certificates). The new floor applies to
  modules, templates, examples, benchmarks, documentation, CI, and
  `kruda validate`.

## [1.8.1] — 2026-10-12

### Security

- Updated OpenTelemetry to v1.45.0 and the observability module's
  instrumentation and auto-export packages to v0.70.0. Its dependency graph now
  uses `golang.org/x/net` v0.60.0.
- Updated gRPC to v1.83.2 in the observability module and example, clearing
  GO-2026-6443. The affected server code was not reachable in Kruda.
- Updated the docs dependency lockfile to Vue 3.5.42 and
  `@vue/server-renderer` 3.5.42, fixing GHSA-g2v6-rqmx-r4w6, and
  `source-map-js` 1.2.2, fixing GHSA-68fv-2mgg-jv7q. VitePress remains
  1.6.4 with the existing Vite 6.4.3 override.

### Fixed

- Static directory requests now close each opened directory and index file
  exactly once, including missing-index and directory-browse responses.
- Added checksums for the published Kruda core dependency to contrib modules,
  so standalone builds and vulnerability scans can use their published
  dependency graphs without a local core replacement.

### Changed

- Raised the minimum Go version from 1.25.13 to **1.26.9** across modules,
  templates, examples, benchmarks, documentation, and CI. The CLI also requires
  at least **1.27.2** when using the Go 1.27 release line.
- Separated the Wing performance guard from race tests in Linux CI and added
  separate vulnerability scans for published dependencies and candidate-core
  integration.

### Documentation

- Redesigned the docs homepage, benchmark page, 404 page, favicon, and social
  preview. Published reproducible evidence for the existing v1.8.0 typed-binding
  benchmark.

## [1.8.0] — 2026-09-21

### Added

- Generated binding is now usable from external applications (experimental).
  The generator moved from `internal/bindgen` to the runnable
  `github.com/go-kruda/kruda/cmd/bindgen`, emits a `GeneratedPlan` per input
  with a descriptor-based validator factory, and no longer rejects validated
  inputs outside the framework. Select the plan on any typed route with the
  new `WithGeneratedPlan` route option. Stale shapes, custom rule overrides,
  and unsupported rules all fail closed to the generic parser and validation.
  See "Generated Binding" in the handlers guide.

## [1.7.2] — 2026-09-03

### Security

- TLS now fails closed when a custom transport cannot consume Kruda's TLS
  configuration. A transport used with `WithTLS` must implement
  `transport.TLSServer`; Kruda no longer risks starting that transport without
  the requested certificate and key.
- Hardened Wing connection ownership across takeover, pending reads, queued
  writes and static sendfile. Responses queued before `Takeover` remain ordered,
  Linux reads suppressed by backpressure resume, and file descriptors remain
  owned until asynchronous sendfile work completes instead of being eligible for
  reuse while a response is still in flight.
- Updated the released dependency graphs to clear newly published advisories:
  `fasthttp` v1.70.0 (GO-2026-4950), `klauspost/compress` v1.18.7
  (GO-2026-5841), `x/text` v0.39.0 (GO-2026-5970), `x/net` v0.56.0
  (GO-2026-5942), `x/sys` v0.46.0 (GO-2026-5024), and OpenTelemetry
  v1.44.0 (GO-2026-5158). The checked-in database benchmarks also use
  `pgx/v5` v5.9.2, clearing GO-2026-5004.

  Kruda does not call the affected fasthttp file-serving symbols or
  `compress/s2` directly. Applications that obtain a `*fasthttp.RequestCtx`
  through `RawRequest()` and serve an authorized filesystem path should use the
  v1.70 `SendFileLiteral`/`ServeFileLiteral` variants so a second URI decoding
  pass cannot reinterpret the checked path.
- Every tagged contrib module now requires Kruda core v1.7.2 or newer, so Go's
  minimum version selection cannot pair these updates with a core version that
  predates the transport and toolchain hardening above.

### Changed

- Raised the minimum Go patch level from 1.25.11 to **1.25.13** across the core,
  CLI, contrib modules, templates, examples, benchmarks, documentation and CI.
- The FastHTTP transport inherits v1.70's stricter request parsing. Requests with
  missing or duplicate `Host` headers, whitespace before a header colon, invalid
  request targets, or malformed chunk extensions or trailers may now be rejected;
  well-formed HTTP traffic is unchanged.

### Documentation

- Added a source-derived guard that rejects validation examples naming rules
  Kruda does not implement or register, covering the README, site guides, API
  pages, Go doc comments and runnable examples. The typed-handler tag legend now
  uses the real `required,min=2` rules instead of a placeholder.

## [1.7.1] — 2026-08-03

### Breaking

- **Validation now runs by default.** `validate` tags on typed-handler and
  `Resource` inputs are enforced without configuration; previously they were inert
  unless a `Validator` was set, so an application carrying them may start
  rejecting requests it used to accept, with 422 and a per-field error body. Opt
  out with `kruda.New(kruda.WithoutValidation())`. `kruda.WithValidator` remains,
  but is now only for registering custom rules or messages.

  `(*kruda.Validator).RuleNames()` reports the rules a validator recognises —
  the 20 built in, plus anything registered. The tag syntax resembles
  `go-playground/validator`, which has far more, and tags carried over from it are
  the likely surprise here: `eq`, `ne`, `datetime`, `required_if`, `hexcolor` and
  others do not exist and are skipped with a startup warning.

### Added

- **The `omitempty` and `dive` validation modifiers.** `omitempty` skips a field's
  rules when its value is the zero value; `dive` applies every rule after it to each
  element of a slice, array or map instead of to the container, and names the failing
  element — `tags[2]`, `limits[free]` — rather than just the field.

  These had to land with validation-by-default rather than after it. A *modifier* is
  not a constraint: skipping an unknown constraint only relaxes validation, but
  skipping a modifier applies the rules around it in the wrong place. Measured before
  the fix, `validate:"omitempty,min=10"` rejected an empty optional field, turning it
  into a required one, and `validate:"omitempty,dive,uuid"` on a `[]string` rejected
  **every** input including a slice of valid UUIDs, because `uuid` ran against the
  slice itself. Both are common tags carried over from `go-playground/validator`, so
  enabling validation without them would have broken working applications in a way no
  warning explained.

  Resolved entirely at route registration: `omitempty` becomes a flag and `dive`
  splits the rule list, so nothing is re-parsed per request. Paired A/B on the typed
  handler path shows no change — 56 B/op and 6 allocs/op identical, ns/op within
  noise once run-order effects are controlled for. `dive` on a field that is not a
  collection is inert and warns at startup.

  They are deliberately absent from `RuleNames()`: they carry no `ValidatorFunc` and
  cannot be added with `Register`.

- An unknown validation rule no longer panics at route registration; it is skipped
  and reported once at startup with the rule, type, field and the list of rules
  that do exist. This had to change before validation could default on: while
  validation was opt-in, a tag naming a rule Kruda does not implement never
  reached the compiler for it, so applications carrying `omitempty` run today.
  Panicking would have turned enabling validation into a failure to start rather
  than a stricter response. Applications that already configured a `Validator` are
  unaffected — an unknown rule there panics already, so none that boot today have
  one.

- Removed the startup warning that fired when `validate` tags were found with no
  `Validator` configured. It existed to surface tags that silently did nothing;
  they no longer do.

  **This is a patch release that changes behaviour.** Kruda's version numbers signal
  how much attention a release needs rather than a semver guarantee, so read this
  section before taking it — do not auto-merge it. Reasoning:
  `docs/decisions/0002-breaking-changes-after-adoption.md`.

  What to check before upgrading:

  ```bash
  grep -rn 'validate:"' --include='*.go' .
  ```

  - **Every tag that grep finds is now enforced.** Requests that did not satisfy one
    were served before and get a 422 now. The ones to look at first are fields whose
    tags were written aspirationally and never tested, since nothing has been
    checking them.
  - **Tags naming a rule Kruda does not have are skipped, not enforced** — so a field
    you believe is validated may still not be. Kruda implements 20 rules plus the
    `omitempty` and `dive` modifiers; `eq`, `ne`, `datetime`, `required_if` and
    `hexcolor` are among the `go-playground/validator` tags that do not exist here.
    Each one logs a warning at startup naming the rule, the type and the field: read
    that log once after upgrading. Skipping these only relaxes validation, so none of
    them can cause a rejection that did not happen before.
  - **Tests that assert a 2xx for invalid input will start failing.** That is the
    cheap way to find the affected endpoints — it happens at test time rather than in
    production.
  - **`kruda.WithValidator` no longer switches validation on**, because it is already
    on. If you passed it only for that, it is now redundant; keep it only for custom
    rules or messages.


## [1.7.0] — 2026-07-30

### Upgrade note — `CGO_ENABLED=0` builds: JSON response bytes change

If you build with `CGO_ENABLED=0`, this release changes which JSON engine you get
and therefore what your responses look like on the wire. Nothing else in this
release does that, and it is easy to miss because no build flag of yours changed.

Before this release a `CGO_ENABLED=0` build silently got `encoding/json`, which
escapes `<`, `>` and `&` in strings. It now gets Sonic, which is configured with
`EscapeHTML` off. Measured on the same input:

| string in a response | before | after |
|---|---|---|
| `if x < 10 && y > 3` | `"if x \u003c 10 \u0026\u0026 y \u003e 3"` | `"if x < 10 && y > 3"` |
| `<p>Chapter 1</p>` | `"\u003cp\u003eChapter 1\u003c/p\u003e"` | `"<p>Chapter 1</p>"` |
| `{"title": "A & B"}` | `{"title":"A \u0026 B"}` | `{"title":"A & B"}` |

Enabling CGO does **not** avoid this — CGO no longer takes part in choosing the
engine, which is the point of the fix below. `-tags kruda_stdjson` is the only way
to keep the previous behaviour.

What to check before upgrading:

- **Anything keyed on response bytes** — `contrib/etag`, response caches, snapshot
  tests, anything diffing or signing a raw body — will miss once as bodies change.
  This is the whole of the practical impact.
- **Anything that consumes the body without parsing it as JSON.** A client calling
  `res.json()` is unaffected — see the correction below.

> **Correction (2026-07-31).** This section originally led with a warning about
> `innerHTML`, `dangerouslySetInnerHTML` and `v-html` fed from a response, on the
> grounds that "escaped output was masking `<` and `&` for you". That is wrong, and
> it sent at least one upgrade pre-flight looking in the wrong place. The JSON
> escape \u003c and a literal `<` are two encodings of the same character, so **every
> conformant parser yields an identical value** — verified by marshalling the same
> struct with `EscapeHTML` on and off and parsing both: the wire bytes differ, and
> `JSON.parse` returns the same string. The escaping never survived to the DOM, so
> it was never masking anything for a client that parses JSON, and the XSS posture
> of a raw-HTML sink is exactly what it was before this release. Byte-level
> consumers remain genuinely affected.

If you would rather keep the escaping and the speed, `kruda.WithJSONEncoder` can
supply a Sonic config with `EscapeHTML` on, at roughly 41% on responses containing
strings. Note that a custom encoder also disables the streaming response path.

### Security

- `contrib/observability` now requires `google.golang.org/grpc` v1.82.1, clearing
  GO-2026-6061. The vulnerable v1.81.1 arrived indirectly through the OTLP gRPC
  exporters, and govulncheck reported it as reachable from
  `observability.buildSDK`. The weekly scan on 2026-07-26 was clean, so the
  advisory landed after it; the finding came from the on-PR scan.

### Fixed

- `kruda new` now produces a project that builds. All three templates wrote
  `require github.com/go-kruda/kruda v0.0.0`, a placeholder no proxy can
  resolve, so `go mod tidy` — the second step the CLI itself prints — failed,
  and so did `go build` and `go run`. `go get github.com/go-kruda/kruda@latest`
  failed too, because Go resolves the existing requirement before fetching
  anything, leaving no recovery short of editing `go.mod` by hand. `kruda mcp`
  prints the same steps and the scaffold ships `.mcp.json`, so AI-assisted users
  hit the same wall. The templates no longer pin the core module at all: `go mod
  tidy` resolves the current release, so nothing here goes stale at the next tag.
  Broken since 2026-03-01, across v1.4.0 through v1.6.2.
- The `api` and `fullstack` templates called `c.Status(204).Send(nil)`; `Send` is
  unexported. They now use `c.NoContent()`.
- `kruda --version` reported `dev` for anyone who installed the published
  binary, since the version is only injected by `-ldflags` in a release build.
  It now falls back to the module version recorded in the binary.
- `kruda validate` printed the full usage block when a check failed, pushing the
  message that says what to fix off the top of the output. Every CLI error was
  also printed twice, once by cobra and once by the entry point.
- `kruda dev` announced `Port: N / Listening on :N`, which was wrong for any app
  that hardcodes its `Listen` address — it only passes `PORT` to the child
  process. It now says exactly that.

- JSON responses are now always valid UTF-8. The Sonic engine copied invalid
  UTF-8 in a string straight through, so a string holding a truncated multi-byte
  sequence, text read from a legacy encoding, or arbitrary binary produced a
  response body that was not valid UTF-8 — which RFC 8259 section 8.1 requires
  for JSON exchanged between systems, and which a strict client or proxy may
  reject. The engine now enables `ValidateString`, substituting U+FFFD as
  `encoding/json` already did, making the two engines byte-identical for these
  inputs. It costs about 8% on responses containing a string.

  `EscapeHTML` remains off, and is now the only byte-level difference between the
  two engines: `encoding/json` escapes `<`, `>` and `&` so its output is safe to
  paste directly inside an HTML `<script>` tag, and the Sonic engine emits those
  characters. Enabling it costs about 41% on every response containing a string,
  a poor trade for a default when responses are served as `application/json`,
  which no browser executes, and the `html/template` renderer escapes JSON it
  embeds. Applications that hand-embed a response body into HTML can opt in with
  `kruda.WithJSONEncoder`.

- The Wing blocking advisor no longer warns about routes that do not block. It
  judged a route by an absolute count of long inline requests, but inline time is
  wall time and so includes any delay the OS scheduler adds. On a CPU-saturated
  machine — a load test, a noisy neighbour, a pod at its CPU limit — even a
  handler that only writes a constant string is occasionally descheduled past the
  100µs threshold, and at a few hundred thousand requests a second the count of
  ten was reached within seconds. A `c.Text` handler serving 190k req/s was told
  to add `kruda.DB`. The advisor now warns only when at least 20% of a route's
  requests run long, over at least 200 requests, which separates a genuinely
  blocking handler (blocks on essentially every request) from scheduler noise
  (well under 1%) by orders of magnitude. The warning now also reports
  `share_percent`. Verified end to end: a handler sleeping 2ms warns at
  `share_percent=100`, while a plaintext route at 181k req/s on the same server
  stays silent.

  Measuring a share means counting every inline request rather than only the long
  ones, so the counting itself is kept off the hot path: each Wing worker tallies
  its own routes in memory it alone owns — no atomic, no lock, and no allocation
  once a route has been seen — and folds those tallies into the shared per-route
  totals in batches, when a batch fills, when enough long requests accumulate to
  possibly warn, when the route changes, or when the worker stops. Observing a
  request costs two string comparisons and an increment.

  A batch always carries long requests together with the totals they were drawn
  from, which is what keeps the share honest across workers: publishing a long
  request on its own, against totals still sitting unflushed in every other
  worker, would make a route look far more blocking than it is — worst at process
  start, when each worker is a few requests in and scheduler noise peaks.

  The 1024-route cap that guards against a flood of distinct paths remains
  process-wide, and continues to apply only to routes the process has not seen
  before: a route already being tracked keeps resolving on every worker, however
  full the cap, so a flood cannot silence the advisor for an application's real
  routes.

- ETag generation no longer breaks for handlers that return a multi-key map. The
  Sonic engine left `SortMapKeys` off, so map output followed Go's randomized map
  iteration order and the same logical response serialized to different bytes on
  every request. Anything deriving a value from response bytes saw a new value
  each time: `contrib/etag` hashes the body, so `If-None-Match` never matched and
  304 was never returned — conditional-request caching silently did nothing.
  Measured with a 4-key `map[string]any`, ETag generation produced 4 distinct
  ETags across 200 requests before this change and 1 after. Response caching keyed
  on body bytes and response snapshot tests were affected the same way. Struct
  responses were never affected, and the `kruda_stdjson` engine was never
  affected because `encoding/json` always sorts map keys.
- `contrib/etag`: the `New` doc example generated the ETag from one marshal of the
  payload and then responded with `c.JSON(data)`, encoding the value a second time.
  Besides the wasted encode, the ETag was not guaranteed to describe the bytes
  actually sent. The example now responds with the same bytes it hashed, via
  `c.SendBytesWithType`.
- `json.MarshalToBuffer` on the Sonic engine now uses Sonic's streaming encoder,
  as its documentation already claimed. It previously called `sonic.Marshal` and
  copied the result into the buffer, so it allocated the intermediate `[]byte`
  it was meant to avoid — on the response path used for every JSON response.
  Against the implementation it replaces, encoding a 100-item payload drops from
  ~9800 B/op to 113 B/op and is about 35% faster; a single-item payload costs
  about 26 ns more for 127 B/op → 112 B/op. It encodes through the same
  configuration as `json.Marshal`, so both produce identical bytes.

  Figures are medians of 12 runs on linux/amd64, and two independent samples put
  the large-payload gain at 33.8% and 36.2% and the single-item cost at 25.4 ns
  and 27.9 ns — hence the rounded values rather than a spuriously precise one.
  The baseline is `BenchmarkMarshalToBufferLegacy` in
  `json/engine_bench_legacy_test.go`, which is the old body verbatim —
  `sonic.Marshal` on the package default config, which is what it really called —
  rather than today's configured encoder; the rest live in
  `json/engine_bench_test.go`. On darwin/arm64 Sonic's encoder is slower than
  `encoding/json`, so these are amd64 figures.

### Added

- Startup warning when a typed route's input carries `validate:` tags but no
  `Validator` is configured. Validation is opt-in, so those tags were silently
  inert: the request was parsed, nothing was checked, and the handler received
  whatever the client sent. The warning fires once per process at route
  registration, naming a route and field, and says which option enables
  validation. Nothing is added to the request path.

### Changed

- Docs: every place that described validation as automatic now states that it is
  opt-in. This was wrong in the README, the `C[T]` package doc, `docs/api/handler.md`,
  `docs/guide/handlers.md`, the four `coming-from-*` guides, the typed-handler
  example's comments, `CLAUDE.md`, and — most consequentially — the `kruda mcp`
  documentation topics, which told AI assistants "Kruda validates struct tags
  automatically in typed handlers" and never mentioned `WithValidator` anywhere.
  Since `kruda new` ships `.mcp.json`, that was the default guidance for
  AI-assisted users. Samples that show `validate:` tags now build the app with
  `kruda.WithValidator(kruda.NewValidator())`, and the docs note that the
  generated OpenAPI schema advertises the constraints whether or not they are
  enforced. `TestMCPDocsDoNotTeachAutomaticValidation` keeps the AI-facing
  guidance honest; it caught the file-upload topic, whose `max_size`/`mime` tags
  were presented as if they applied on their own.
- Docs: the `kruda mcp` file-upload sample was broken in two further ways. It
  named `*kruda.Upload`, a type the core does not export (it is
  `kruda.FileUpload`), so the sample could not compile; and it wrote
  `validate:"required" max_size:"5mb" mime:"image/*"`, putting two validation
  rules into struct tags of their own. Only `required` compiles from that form —
  `max_size` and `mime` are never read, so an upload of any size or type was
  accepted even with a validator configured and the limits visible in the
  source. Rules belong inside the `validate` tag. Guarded by
  `TestMCPDocsUseValidationRulesAsRules` and `TestMCPDocsReferenceRealCoreTypes`.
- Docs: every upload sample documented `max_size=5mb` against the 4MB default
  `BodyLimit`, so the rule could never fire. `BodyLimit` is enforced by the
  transport before the handler runs, so anything larger is answered 413 and
  never reaches validation — measured end to end, a 4.5MB upload returns 413,
  not the 422 the docs describe, and the 5MB cap a reader thought they had set
  was really a 4MB one with a different status code. The samples in `upload.go`,
  `docs/guide/security.md` and the `kruda mcp` file-upload topic now raise
  `WithBodyLimit` alongside the rule and state the ordering.
  `TestDocumentedMaxSizeIsReachable` fails on any documented `max_size` above the
  default `BodyLimit` that does not raise it.

- The Sonic JSON engine now sorts map keys, so marshalling the same map twice
  always produces the same bytes. Response bytes change for handlers that return
  a multi-key map: keys are now emitted in sorted order, matching the
  `kruda_stdjson` engine and `encoding/json`. Struct responses — including all
  typed handlers and `Resource` CRUD — are unaffected, since struct field order
  is fixed at compile time, and measure unchanged at ~165 ns/op. Map marshalling
  costs roughly 13% more for a 4-key map and 65% for a 50-key map.
- The `listening` startup log line now reports the active JSON engine as
  `json=sonic`, `json=encoding/json`, or `json=sonic (fallback: encoding/json)`,
  naming what is actually encoding. The third is genuinely distinct: Sonic's API
  is still in front, so its `EscapeHTML` setting is honoured and the HTML-escaping
  divergence between the engines does not appear, while the standard library does
  the work, so the speed is not Sonic's. Output beyond escaping is untested on a
  fallback rather than guaranteed identical. A fallback is reachable today, not
  hypothetical: `linux/ppc64le`, `s390x`, `riscv64`, `mips64` and `loong64` build
  and take it; CI covers amd64 and arm64 only, so none of it is exercised. On
  32-bit the default build does not compile at all, because Sonic refuses to; on
  `linux/arm` the `kruda_stdjson` tag drops the dependency and builds, while
  `linux/386` cannot be built at all for an unrelated reason — Wing's Linux
  engine uses `syscall.SYS_ACCEPT4`, undefined for 386. Sonic applies its own platform and Go-version constraints on top of
  Kruda's tag and can route its API to `encoding/json` — an architecture it has no
  assembly for, or a Go version it has not validated, such as go1.27 and newer for
  sonic v1.15.0. `json.ActiveEngine` resolves that, and Kruda now selects its JSON
  response path from it too, so a fallback build takes the path that suits
  `encoding/json` instead of the one that suits Sonic. `json.EncoderName` still
  names what the tag selected, for callers that want that.
- The Sonic JSON engine no longer requires CGO. `json/sonic.go` was gated on the
  `cgo` build constraint, so any `CGO_ENABLED=0` build — the common setting for
  static binaries and `scratch`/`distroless` container images — silently fell
  back to `encoding/json` while still reporting a default build. Sonic is pure
  Go plus assembly and has no cgo dependency. CGO no longer takes part in the
  choice: the `kruda_stdjson` tag selects `encoding/json`, and without it Kruda
  selects Sonic, which then applies its own constraints — amd64/arm64 on Go
  versions it has validated — and routes to `encoding/json` itself outside them.
  Sonic v1.15.0 excludes Go 1.27 and newer, so a toolchain upgrade can still
  change the engine without any change to build flags.

  This changes behavior for existing `CGO_ENABLED=0` builds, which now get
  Sonic: JSON decoding is about 6× faster (78.1 → 13.0 µs for a 100-item
  payload), at the cost of Sonic's JIT warm-up at process start — cold start
  3.25 ms → 6.25 ms and startup RSS 12.5 MB → 19.4 MB, median of 15 spawns on an
  8-core linux/amd64 host. The warm-up is a fixed cost paid once per process, not
  one that scales with how many typed routes are registered: going from 1 route
  to 25 moves cold start by about 0.25 ms in either engine. Long-lived servers
  recoup it within the first few thousand requests; builds that spawn a process
  per request or scale to zero should set the `kruda_stdjson` tag to keep the
  faster cold start. Reproduce with `bench/reproducible/coldstart/coldstart.sh`
  (results and method in `bench/reproducible/results/2026-07-29-coldstart/`).

## [1.6.2] — 2026-07-19

### Security

- `App.Static` now resolves files through a rooted filesystem, preventing
  symlinked files, directories, directory indexes, and SPA fallback indexes from
  serving content outside the configured root. Regular files and relative
  in-root symlinks continue to work.

### Changed

- `App.Static` now opens its configured root when called, keeps it open until
  `App.Shutdown`, and panics with the root path when the directory cannot be
  opened.
- Docs: updated `contrib/ws` examples and package documentation to register
  WebSocket routes with `ws.HandleFunc`, which applies `kruda.Hijack` for Wing;
  Wing and net/http are supported, while fasthttp remains unsupported.
- Docs: corrected typed-handler validation, build-time JSON engine selection,
  independent nested-module versioning, and unscoped performance claims.

## [1.6.1] — 2026-07-18

### Added

- Startup warning when `Use()` is called after routes are registered (the
  middleware would silently not apply to the already-registered routes).
- Docs: Wing protocol support matrix (`docs/guide/wing-protocol-support.md`) and
  production TLS deployment guidance (terminate in front of Wing).

### Changed

- CI and pre-release validation now exercise both the default Sonic JSON engine
  and the `kruda_stdjson` fallback, preventing engine-specific regressions.
- Benchmark runs now cover changelog-only release preparation commits, ensuring
  the exact tagged `main` commit satisfies the green-release preflight.
- Removed the stale `transport/wing v1.1.3` require from `go.mod` (the shim
  directory was removed in v1.3.0; nothing imports it).
- Docs: corrected the stale "Wing doesn't support SSE" transport limitation —
  SSE works via the `kruda.Stream` preset since v1.5.0.
- Docs: corrected `App.Serve` — it claimed systemd socket activation
  unconditionally, but Wing (default on Linux) closes the passed listener and
  re-binds one `SO_REUSEPORT` socket per worker, so it cannot serve an inherited
  fd. The net/http and fasthttp transports serve the supplied fd directly; the
  doc comment and transport guide now say which transports honor fd-passing.
- MCP server (`kruda mcp`): corrected stale AI-facing guidance that predated the
  streaming/WebSocket presets. `kruda_docs` gains a `websocket` topic and its
  `sse`/`wing` topics now document the `kruda.Stream` preset (v1.5.0+) instead of
  claiming SSE/streaming has no Wing preset; `kruda_suggest_wing` now suggests
  `kruda.Stream` for SSE/streaming routes and `kruda.Hijack` for WebSocket routes
  instead of "none". Keeps AI-generated code aligned with real-time on Wing.

### Fixed

- Health-checker discovery no longer panics when the dependency container holds
  services whose dynamic values are not comparable (for example, structs with
  slice or map fields).
- `contrib/ws` now closes orphan continuation frames with protocol error 1002,
  rejects malformed close payloads before echoing them, and validates complete
  text messages and close reasons as UTF-8 (closing with 1007 when invalid).
- The standalone WebSocket example now resolves against the published v1.6.0
  core module instead of an older pre-Wing-WebSocket version.

## [1.6.0] — 2026-07-04

### Security

- **`contrib/ws` frame-parser hardening (RFC 6455 §5).** `readFrame` now rejects
  undefined/reserved opcodes, fragmented control frames, and control frames whose
  declared payload exceeds 125 bytes (the last closes an unbounded-allocation DoS
  that was reachable before the payload buffer was sized), and rejects non-minimal
  length encodings. `Conn.ReadMessage` now rejects unmasked client frames
  (RFC 6455 §5.1). These gaps were latent while WebSocket ran only on net/http;
  they are fixed here as WebSocket support extends to the Wing transport.

### Fixed

- Wing no longer drops request headers: requests carrying more than 8
  non-fast-path headers now spill into a heap slice instead of being silently
  dropped past the 8th. Real browser requests (e.g. a Chrome WebSocket upgrade
  carries ~10-12 non-fast headers) previously lost every extra header past the
  8th — `c.Header()` returned "" for them. The inline fast path (≤8 extra
  headers) is unchanged, so the zero-extra-header hot path keeps its footprint.
- Wing now retains the `Connection` request header value, so
  `c.Header("Connection")` returns it. Previously Wing parsed `Connection` only
  to derive keep-alive and dropped the raw value (always returning ""), which
  broke the WebSocket upgrade handshake (`Connection: Upgrade`) on Wing. The fix
  uses the same zero-copy path as `Host`/`Accept`, so the hot path stays zero-alloc.

### Added

- **WebSocket on the Wing transport.** `contrib/ws` now works on Wing (the
  default on Linux), previously net/http-only. Register with
  `ws.HandleFunc(app, "/ws", handler)` — identical on every transport. Internally
  Wing hands the taken-over connection to `contrib/ws` via the standard
  `http.Hijacker` contract (a new generic `kruda.Hijack` route preset); the
  RFC 6455 frame code is reused unchanged. Dispatches via Takeover, so the inline
  hot path is untouched. A pipelined first frame is preserved, a rejected upgrade
  returns a clean 4xx, and on shutdown Wing wakes I/O-blocked handlers
  (`SHUT_RDWR`) and signals `conn.Done()` so a handler blocked in application
  logic can exit cooperatively. The fasthttp transport still does not support
  WebSocket.
- `App.Serve(ln net.Listener)` — run the app on a pre-created listener instead of
  binding an address, for graceful restart, systemd socket activation, or tests
  that need the bound address before the server accepts (no signal handler; the
  caller owns the lifecycle via `Shutdown`).
- `WingHeaderSpills()` — process-wide counter of requests whose extra headers
  spilled past the inline capacity (observability for header-heavy traffic).

## [1.5.0] — 2026-06-29

### Added

- **Server-Sent Events and streaming on the Wing transport.** `c.SSE()` and `c.Stream()`
  now work on Wing (the default on Linux) via the new `kruda.Stream` route preset —
  `app.Get("/events", h, kruda.Stream)`. Previously they returned an error unless the route
  ran on net/http. Streaming dispatches via Takeover and does not affect the inline hot
  path; a slow/stuck client is bounded by `WriteTimeout`, and a client disconnect cancels
  the handler context (`SSEStream.Done()` fires). A `TestClient.SSE(path)` helper decodes the
  emitted events for unit tests. The fasthttp transport (macOS dev default) does not support
  streaming — `c.SSE()` there now returns an actionable error pointing to `kruda.NetHTTP()`.
- **`WithHeaderLimit(n)` option.** Configures the maximum total request-header size
  (default 8 KB → HTTP 431). Clients sending large `Authorization`/`Cookie` headers (big
  JWTs) previously hit a spurious 431 with no escape hatch.
- **Environment configuration for the Wing safety bundle.** `WithEnvPrefix` now also reads
  `<PREFIX>_HEADER_LIMIT`, `<PREFIX>_TRUST_PROXY`, `<PREFIX>_MAX_CONNS`,
  `<PREFIX>_MAX_CONNS_PER_IP`, `<PREFIX>_ACCEPT_RATE_PER_SEC`, and
  `<PREFIX>_ACCEPT_RATE_BURST`, so Kubernetes/ConfigMap deployments can tune the v1.4.0
  accept-side DoS limits and proxy trust without code changes.

### Security

- Raised the minimum Go to **1.25.11** (1.25 line) or **1.26.4** (1.26 line). go1.25.10
  and go1.26.0–1.26.3 carry stdlib CVEs GO-2026-5037 (crypto/x509 quadratic verify) and
  GO-2026-5039 (net/textproto error-message injection); the new floor clears both.

### Breaking

- **Removed the no-op `WithHTTP3` option and the `Config.HTTP3` field.** They advertised
  HTTP/3 (QUIC) serving, but it was never implemented — nothing consumed the flag, so a
  caller got the standard net/http fallback (HTTP/1.1 + HTTP/2), not QUIC. HTTP/3 is not on
  the roadmap, so the dead API is removed rather than left as a misleading promise
  (rationale: `docs/decisions/0001-break-api-in-v1-minor.md`). TLS is unaffected — use
  `WithTLS(certFile, keyFile)`.

## [1.4.0] — 2026-06-27

### Breaking

The Wing accept-limit work removed the now-dead per-worker connection field in favor
of server-wide options. With effectively zero external adopters, the removal ships in a
v1 minor release — rationale in `docs/decisions/0001-break-api-in-v1-minor.md`. Migration:

| Removed | Replacement |
|---------|-------------|
| `WingConfig.MaxConnsPerWorker` | `kruda.WithMaxConns(n)` (total cap) — plus `kruda.WithMaxConnsPerIP(n)` and `kruda.WithMaxAcceptRate(perSec, burst)` for per-IP and accept-rate limits |

The semantics also change from a **per-worker** cap to a **server-wide total** cap, so size
the new value as the old per-worker limit times the worker count (workers default to
`runtime.NumCPU()`):

```go
// before — per-worker cap (effective total ≈ MaxConnsPerWorker × worker count)
kruda.New(kruda.Wing(kruda.WingConfig{MaxConnsPerWorker: 1024}))
// after — single server-wide total cap (e.g. 1024 × 8 workers)
kruda.New(kruda.Wing(), kruda.WithMaxConns(8192))
```

### Fixed

- **Wing now honors the request-size contract on both read paths.** The default
  Wing transport previously ignored `BodyLimit`/`HeaderLimit`/`TrustProxy` and
  silently dropped any request body larger than its fixed read buffer (~8 KB).
  Wing now accepts legal bodies of any size up to `BodyLimit` (incrementally
  accumulated, capped by `BodyLimit` plus a per-worker in-flight budget) and
  returns deterministic **413** (body over limit), **431** (headers over limit),
  and **501** (chunked request bodies — Wing does not dechunk) before the handler
  runs, on both the event-loop and Takeover paths. `Expect: 100-continue` is
  answered (or rejected with 413) before the body is read, read deadlines bound
  the whole request read, and `TrustProxy` reads `X-Forwarded-For`/`X-Real-IP`
  with the same boolean semantics as net/http. The no-body hot path is unchanged
  (parser fast path frozen, 0-alloc guard; tiger A/B shows no regression).
- **Wing no longer double-closes a Takeover connection's fd on shutdown.**
  Graceful shutdown discarded the `*os.File` that owns a Takeover connection's
  fd without closing it while also raw-closing the same fd; the leaked File's
  finalizer then closed the fd after the kernel had recycled the number for a
  new socket, surfacing as intermittent `bad file descriptor` errors on a
  subsequent `net.Listen`/`net.Dial` when Takeover-preset servers were restarted
  under load. Shutdown now closes each Takeover fd exactly once.
- **Wing bounds total in-flight body memory across both read paths.** The Takeover
  path now charges and refunds the per-worker in-flight body budget
  (`MaxInflightBodyBytes`), returning **503** when the budget is exceeded, so the
  event-loop and Takeover paths share one bound on concurrent body memory. Pipelined
  bytes that arrive in the same read as a request body are preserved — surplus past
  `Content-Length` is relocated, and already-buffered pipelined bytes are drained once
  the body completes (edge-triggered epoll does not re-notify for bytes already in the
  read buffer).
- **Logger middleware records real request latency.** The built-in Logger reported a
  latency of `0` for every request; it now measures and logs the actual handler
  duration.
- **Prometheus in-flight gauge no longer leaks on panic.** The in-flight request gauge
  `Dec` is now deferred, so a panic inside a handler can no longer leave the gauge
  permanently incremented.

### Added

- **Typed test-client helpers for typed handlers.** `GetTyped`, `PostTyped`,
  `PutTyped`, `PatchTyped`, `DeleteTyped`, and `SendTyped` wrap the existing
  in-memory `TestClient` and decode JSON responses into a typed
  `TypedTestResponse[T]`, while body helpers accept typed request values.
- **Richer OpenAPI metadata for typed routes.** Generated OpenAPI 3.1 specs can
  now include explicit security schemes, per-route security requirements,
  request/response examples, and error response content schemas aligned with
  the default Kruda error shape or `WithProblemJSON()`.
- **Opt-in RFC 9457 problem+json error responses.** `kruda.New(kruda.WithProblemJSON())`
  renders errors as `application/problem+json` (standard members plus a field-level
  `errors` array for validation failures). Off by default — the standard error shape is
  unchanged; `WithErrorHandler` still takes precedence.
- **Fluent `KrudaError` builders** — `WithType`, `WithDetail`, `WithInstance`, and
  `With(key, value)` for problem `type`/`detail`/`instance`/extension members, e.g.
  `kruda.NotFound("…").WithType("https://…").With("userId", id)`.
- **Wing accept-side DoS limits.** New options `WithMaxConns(n)`,
  `WithMaxConnsPerIP(n)`, and `WithMaxAcceptRate(perSec, burst)` cap accepted
  connections at the accept path: a global total cap (CAS-reserved; when unset, derived
  from `RLIMIT_NOFILE` at Wing startup), an opt-in per-IP concurrent-connection limit,
  and an accept-rate token bucket. Enforcement is accept-only — over-limit connections
  are closed with a TCP **RST**, never an HTTP **503**. The peer IP is captured zero-alloc
  via raw `accept4`. These thread the new `WingConfig` fields `MaxConns`,
  `MaxConnsPerIP`, `AcceptRatePerSec`, and `AcceptRateBurst`. Per-IP caps key on the
  socket peer address, not `X-Forwarded-For`. Linux/epoll only enforces the accept path;
  the no-limit hot path is unchanged (tiger A/B shows no regression).
- **Turnkey observability — new `contrib/observability` module.** A single
  `observability.Enable(app, cfg)` call wires OpenTelemetry tracing (otel v1.44.0),
  RED metrics, trace/log correlation, Kubernetes liveness/readiness probes, and a
  `/metrics` endpoint. The core gains a `WithLogEnricher(fn)` option and
  `App.SetLogEnricher(fn)` seam for attaching per-request log attributes (e.g. the
  active trace/span IDs).
- **Auto-CRUD `Resource` input validation and OpenAPI 3.1 schemas.**
  `kruda.Resource` create/update routes now decode and validate the request body
  through the typed-handler contract (gated identically to typed routes — Validator
  configured and `T` carrying validation tags), return **400** on bad pagination, and
  emit explicit OpenAPI 3.1 operations (list/get/create/update/delete) with correct
  `200`/`201`/`204` status codes, page/limit query params, a request body, a `422` only
  when validation is engaged, and the same default error response as typed routes.
  Generic instantiation component names (e.g. `ResourceList[…/models.User]`) are
  sanitized to valid JSON-pointer `$ref` names.

## [1.3.1] — 2026-06-13

### Changed

- **Wing: adaptive spin before the netpoller park on Takeover keep-alive reads.**
  Recovers the `/db` and `/queries` throughput-p99 wake-hop introduced by the
  v1.3.0 netpoll takeover. On the default build versus Fiber, every DB-route cell
  now beats Fiber on p99 (−6.6% to −28.9%) while matching it on RPS at the pgx
  ceiling — the v1.3.0 "trades a few milliseconds of db/queries p99" caveat is
  removed. The spin is bounded (`takeoverSpinReads`) and reached only by Takeover
  dispatch (DB/Render routes); DB-bound routes have idle CPU, so it trades that
  idle for a shorter tail at no throughput cost. Evidence:
  `bench/reproducible/results/2026-06-13-takeover-spin-p99-evidence.md` and
  `2026-06-13-v1-3-1-consolidated-evidence.md`.

### Added

- `bench/reproducible/footprint.sh` — runtime footprint measurement (binary size,
  startup time, RSS).
- `bench.sh` opt-in low-concurrency profiles (`BENCH_LOWC=1` → c8/c16/c32).
- `TestStringLaneZeroAlloc` — guards the Wing string lane's zero-allocation
  property against regression.

### Notes — performance audits (no code change)

- Allocation: the Wing hot path is already allocation-optimal (Ctx pool and the
  string lane are 0 allocs/op). Footprint: Linux startup 5 ms, idle RSS 13.8 MB.
  Low-concurrency: Kruda leads RPS at every concurrency and leads p99 from c16 up.
  Evidence files under `bench/reproducible/results/2026-06-13-*`.

## [1.3.0] — 2026-06-13

### Breaking

The per-route tuning API was renamed to match the Kruda model: a route rides
a Preset composed from Wing's internals. With effectively zero external
adopters, the rename ships as a v1 minor release instead of a v2 — rationale
in `docs/decisions/0001-break-api-in-v1-minor.md`. Migration table:

| v1.2.x | v1.3.0 |
|--------|--------|
| `kruda.WingPlaintext()` | `kruda.Plaintext` |
| `kruda.WingJSON()` | `kruda.JSON` |
| `kruda.WingQuery()` | `kruda.DB` |
| `kruda.WingRender()` | `kruda.Render` |
| `kruda.WingFeather(f)` | pass the `Preset` value directly as a route option |
| `kruda.WingStaticText(...)` | `kruda.StaticText(...)` |
| `kruda.WingStaticJSON(...)` | `kruda.StaticJSON(...)` |
| `kruda.Feather` / `kruda.FeatherOption` | `kruda.Preset` / `kruda.PresetOption` |
| `kruda.FeatherTable` / `kruda.NewFeatherTable` | `kruda.PresetTable` / `kruda.NewPresetTable` |
| `WingConfig.Feathers` / `.DefaultFeather` | `WingConfig.Presets` / `.DefaultPreset` |
| `transport.FeatherConfigurator.SetRouteFeather` | `transport.PresetConfigurator.SetRoutePreset` |
| `transport.StaticTextResponder` | removed — `c.Text`/`c.HTML` ride the string fast lane |
| `RouteOption` (func type) | interface — presets implement it; custom func options wrap internally |
| `KRUDA_ASYNC`, `KRUDA_POOL_ROUTES`, `KRUDA_SPAWN_ROUTES`, `KRUDA_STATIC` | removed — use route presets or `WingConfig.Presets` |
| `github.com/go-kruda/kruda/transport/wing` | removed — import `github.com/go-kruda/kruda` (tags up to `transport/wing/v1.1.3` keep working for pinned users) |

### Added
- Wing string response fast lane: `c.Text` and `c.HTML` now serialize
  status + Date + Content-Type + Content-Length + body in one zero-copy pass
  (twin of the JSON fast lane), with automatic fallback to the standard path
  when headers, cookies, or secure headers are configured.
- `transport.StringResponder` optional transport interface.
- Blocking advisor: a route left on inline dispatch that blocks the event
  loop (>100µs wall time, 10 times) logs one warning per route per process
  suggesting `kruda.DB` or `kruda.Spear`. Observation only — no dispatch mode
  is ever switched automatically.
- Registration-time `slog.Debug` line for preset-annotated routes.

### Changed
- Takeover dispatch parks connections on the runtime netpoller instead of
  pinning one OS thread per connection (~24 threads instead of ~250 at 256
  connections). DB-route benchmarks gain +6% to +20% RPS at identical CPU
  per request; median latency improves while `db`/`queries` p99 grows by a
  few milliseconds from the extra netpoller wake hop. Forensics and paired
  A/B: `bench/reproducible/results/2026-06-12-wing-netpoll-takeover-evidence.md`.

### Fixed
- `c.Text` responses on Wing no longer share a global static cache: the Date
  header is always current, the background Date-patcher data race is gone,
  and dynamic text bodies no longer grow an unbounded cache.
- `c.HTML` now returns `ErrAlreadyResponded` on double-respond, matching
  `c.Text`/`c.JSON`.

## [1.2.5] — 2026-06-06

### Added
- Added reproducible Wing CPU, JSON, DB, resource, read-buffer, and pipelined syscall benchmark evidence after the v1.2.4 baseline.
- Added benchmark controls for default Kruda JSON encoder runs, DB dispatch sweeps, framework-specific DB DSNs, and pipelined syscall diagnostics.

### Changed
- Streamed Wing stdjson responses into pooled buffers and pre-sized JSON response buffers on the JSON response path.
- Preferred the Wing JSON responder for static JSON route hints.
- Clarified public benchmark wording, Wing query-profile guidance, and workload-specific read-only DB evidence without broadening CPU-bound handler-path claims.
- Documented `KRUDA_READ_BUF_SIZE=2048` as an optional short-header memory profile candidate while keeping the framework default unchanged.

### Fixed
- Skipped duplicate Wing accept re-arms on Linux epoll listeners after successful accept events, reducing accept hot-path churn without changing normal handler behavior.
- Stopped suggesting the nonexistent `WingStream` hint in public documentation.
- Normalized benchmark module local replace paths for current Go toolchain validation.

## [1.2.4] — 2026-05-28

### Added
- Added opt-in Wing static response route options for public static hot paths: `WingStaticText` and `WingStaticJSON`.
- Added reproducible CPU-bound benchmark evidence for Kruda, Fiber, and Actix, including latency percentiles, error counts, non-2xx counts, CPU/RAM resource data, syscall traces, and CPU profiles.
- Added Wing flight model documentation defining Transport, Wing, Feather, and Bone terminology.

### Changed
- Improved Wing CPU-bound handler paths with single-handler dispatch, inline JSON response writing, common-header parsing, route Feather caching, clean path caching, lazy peer address lookup, read buffer tuning, and lower fair-handler overhead.
- Updated public performance documentation to use balanced CPU-bound claim gates for throughput, p99 latency, socket errors, and non-2xx responses.
- Hardened the reproducible benchmark harness to run CPU-only routes for Kruda, Fiber, and Actix with warmups, multiple rounds, latency profiles, throughput profiles, raw logs, and summaries.

### Fixed
- Fixed static response cache keys to include status codes and avoid cross-status cache reuse.
- Preserved normal handler, middleware, lifecycle, cookie, CORS, and secure-header behavior outside explicitly documented static bypass routes.

## [1.2.3] — 2026-05-23

### Fixed
- Preserved response headers on fast response paths, including secure-header middleware output and net/http responses.
- Preserved overflow Wing headers so responses with more than the fixed inline header slots still serialize all configured headers.
- Preserved session cookie attributes when destroying sessions so deletion cookies keep the configured security policy.

### Changed
- Updated the documented Go patch baseline for currently supported secure toolchains.
- Tightened CI and benchmark reporting guardrails, including workflow timeouts, docs-only benchmark skips, standalone module coverage, and summarized benchmark output.

## [1.2.2] — 2026-05-20

### Fixed
- Replaced deprecated `reflect.Ptr` aliases with `reflect.Pointer` so the Linux Go 1.25.8 CI lint gate passes with current `golangci-lint`.

## [1.2.1] — 2026-05-19

### Fixed
- `App.Listen` now uses the full compile path, including lifecycle flag preparation and OpenAPI route registration.
- App-level DI containers now run `OnInit` before serving requests through `Listen`.
- `Ctx.Context()` now uses the underlying request context for net/http, test, and FastHTTP paths.
- FastHTTP direct serving now exposes `Ctx.Request()` and `Ctx.ResponseWriter()` for contrib middleware.
- Multipart parsing now enforces the configured body limit as a hard cap and maps oversized requests to HTTP 413.
- JWT HMAC signing and middleware reject empty secrets, and middleware enforces the configured algorithm.
- Session memory store now copies session data on save and get to avoid shared mutable map state.
- Cache default keys now include query parameters and hashed Authorization/Cookie headers to avoid cross-request leakage.

### Changed
- WebSocket defaults now set a 1 MiB max message size, 30 second fragmented message timeout, and 10 ping frames per second.
- `scripts/pre-release.sh` now tests standalone contrib modules, the Wing alias module, and the CLI module with temporary local replaces.

### Documentation
- Corrected API docs for `Use`, `Group`, DI lifecycle, health checks, resource route filters, HTTP/3 configuration, contrib README tables, and example metadata.
- Removed stale internal launch planning docs from public documentation.

## [1.2.0] — 2026-04-19

### Added
- Cross-transport integration smoke test exercising nethttp/fasthttp/wing end-to-end
- Native Go fuzz tests for router patterns + match (`FuzzRouterPattern`, `FuzzRouterMatch`), JSON binding (`FuzzBindJSON`), and validation (`FuzzValidateString`)
- Package-level `doc.go` overview for the core package and every contrib package — appears on pkg.go.dev
- Runnable `Example*` functions in godoc for the core API (`ExampleNew`, `ExamplePost`, `ExampleApp_Use`, `ExampleApp_Group`)
- `app_serve.go` — extracted request-dispatch internals from `kruda.go`
- `ctx_request.go`, `ctx_response.go`, `ctx_state.go`, `ctx_lifecycle.go` — split out from `context.go`
- Per-symbol godoc for previously undocumented exports: `Container`, `GoViewEngine.Render`, `WingConfig`, Wing Transport, semantic Feather presets, Wing stub Transport / DispatchMode constants
- `scripts/pre-release.sh` — gating validator (clean tree, no dev replace directives, all builds + tests + fuzz suites + godoc + examples)

### Changed
- Wing transport flattened into the core `kruda` package; `import "github.com/go-kruda/kruda/transport/wing"` continues to work as a deprecation alias.
- Test files renamed by feature for clarity (the previous `coverage_boost*_test.go` names — which were real tests with misleading names — became files like `error_constructors_test.go`, `context_methods_test.go`, etc.)
- Release process simplified to a single tag covering core + contrib — see [docs/release-process.md](docs/release-process.md). Old `scripts/tag-submodules.sh` removed.

### Deprecated
- `import "github.com/go-kruda/kruda/transport/wing"` — use `github.com/go-kruda/kruda` instead. The alias package continues to work and will be removed in v2.0.0.

### Fixed
- Eliminated the circular dependency between core and `transport/wing` that produced the broken v1.1.0–v1.1.2 releases (those tags are retracted in `go.mod`).
- **Wing fd-recycling race in `worker.cleanup()`** — pool, Spawn, and Takeover dispatch goroutines are now tracked via `sync.WaitGroup` (`pool.wg` for the pool, `worker.dispatchWG` for Spawn/Takeover). Cleanup waits for in-flight `RawSyscall(SYS_WRITE)` calls to finish before closing fds, preventing writes from landing on fds the kernel has already recycled to a new connection.
- **Wing shutdown deadlock with Takeover dispatch** — Takeover goroutines that block on `syscall.Read` are now unblocked by `syscall.Shutdown(fd, SHUT_RD)` before `dispatchWG.Wait()`. SHUT_RD returns EOF without freeing the fd number, so concurrent Spawn writes still target the right connection.
- **Wing shutdown `doneCh` saturation deadlock** — a drain goroutine consumes `doneCh` while `dispatchWG.Wait()` runs, preventing a wave of completing Spawn/Takeover goroutines from blocking their channel sends and never reaching `Done()`.
- **`ServeKruda` lifecycle now mirrors `ServeHTTP`** — `OnRequest` hook errors `goto response` (was `return`) so `OnResponse` hooks always fire for metrics/logging consistency. All hook iterations gated by `if app.hasLifecycle { … }` for zero-cost when no hooks are registered.
- WebSocket `dialWS` test helper preserves bytes the bufio.Reader greedily read past the handshake response, fixing a flaky `TestConn_ConcurrentWrites` (visible on macOS CI runners).

## [1.0.0] - 2026-03-07

### Added
- Wing transport — custom epoll+eventfd engine (default on Linux)
- eventfd wake mechanism replacing pipe on Linux (lower syscall overhead)
- Feather dispatch system — per-route I/O strategy hints (`WingPlaintext`, `WingJSON`, `WingQuery`, `WingRender`)
- `Ctx.SetBody([]byte) *Ctx` — lazy-send response body (zero-copy, chainable)
- `Ctx.SendBytes([]byte) error` — eager-send response body (immediate flush, terminal)
- `Ctx.SendBytesWithTypeBytes([]byte, []byte) error` — zero-alloc typed response
- `Ctx.SendStaticWithTypeBytes([]byte, []byte) error` — zero-copy for immutable data
- `Ctx.SetContentType(string) *Ctx` — set Content-Type header (chainable)
- sendfile(2) zero-copy support for Wing static file serving
- Wing RawRequest interface with Fd, RawHeader, RawBody, KeepAlive
- Wing MultipartForm support
- Wing read/write/idle timeouts + request Context cancellation
- TechEmpower Framework Benchmarks submission (`frameworks/Go/kruda/`)
- HTTP parser fuzz testing with seed corpus
- contrib/jwt — JWT authentication (HS256/384/512, RS256)
- contrib/ws — WebSocket with RFC 6455 compliance, ping rate limiting
- contrib/ratelimit — token bucket + sliding window rate limiting
- Security hardening: path traversal (3-layer), header injection, ReDoS prevention, SSE injection
- `SECURITY.md` with responsible disclosure policy (48h ack, 7d assessment, 90d disclosure)
- Consolidated security guide at `docs/guide/security.md`
- GC tuning documentation with GOGC/GOMEMLIMIT presets

### Changed
- Default transport: Wing on Linux, fasthttp on macOS, net/http on Windows (auto-fallback)
- TLS auto-fallback: Wing/fasthttp → net/http when TLS is configured
- Security headers defaults: X-Frame-Options DENY, X-XSS-Protection 0, Referrer-Policy strict-origin
- HTML escape in fortunes uses `&#34;` for quotes (TFB spec compliance)

### Removed
- Turbo/prefork mode (replaced by Wing transport)
- Legacy TFB code (`cmd/techempower/`, `techempower/`, root `Dockerfile.techempower`)
- Bone configuration axis (simplified to Feather presets)

### Performance
- Plaintext: 846K req/s (vs Fiber 670K, +26%; vs Actix 814K, +4%)
- JSON: 805K req/s (vs Fiber 625K, +29%; vs Actix 790K, +2%)
- DB: 108K req/s (vs Fiber 107K, +1%; vs Actix 37K, +190%)
- Fortunes: 104K req/s (vs Actix 45K, +131%)
- eventfd wake: +18% plaintext throughput vs pipe

## [0.5.0] — Phase 5: Production Ready

### Added
- Dev mode error page with source code context, stack trace, request details
- CLI tool `cmd/kruda/` with `new`, `dev`, `generate`, `validate` commands
- Hot reload dev server with 100ms file polling
- 21 runnable example applications
- GitHub Actions CI/CD: test matrix, benchmark regression, docs deployment
- VitePress documentation site in `docs/`
- Benchmark baseline (`bench/baseline.txt`)
- Cross-runtime benchmark suite (Go frameworks comparison)
- fasthttp transport for maximum throughput
- Integration tests (`integration_test.go`)
- Coverage gap tests reaching 92%+ on core package

### Security
- Default security headers: X-Content-Type-Options, X-Frame-Options, Referrer-Policy
- CRLF header injection prevention in SetHeader/AddHeader
- Request body size limit (4MB default) with 413 response
- CORS credentials + wildcard validation (panic at init)

## [0.4.0] — Phase 4: Ecosystem

### Added
- DI container with `Give`, `Use`, `GiveNamed`, `UseNamed`, `GiveLazy`, `GiveTransient`
- `MustUse`, `MustUseNamed` panic variants for DI resolution
- Module system with `Install(container)` interface
- Auto CRUD via `Resource(app, path, service)` with `ResourceService[T]` interface
- Resource options: `WithResourceOnly`, `WithResourceMiddleware`, `WithResourceIDParam`
- Health check endpoint with auto-discovery of `HealthChecker` services
- Error mapping: `MapError`, `MapErrorType[T]`, `MapErrorFunc`
- Test client `NewTestClient(app)` with fluent request builder
- `Resolve`, `ResolveNamed`, `MustResolve`, `MustResolveNamed` for handler-scoped DI
- Container lifecycle: `Start(ctx)`, `Shutdown(ctx)` for managed services

## [0.3.0] — Phase 3: Performance

### Added
- fasthttp transport for maximum throughput (default on macOS; Wing is default on Linux)
- `FastHTTP()` and `NetHTTP()` transport options
- Transport auto-fallback: TLS or Windows → net/http
- `WithTransport(transport.Transport)` for custom transport implementations
- HTTP/2 support via net/http TLS
- HTTP/3 (QUIC) config with `WithHTTP3(cert, key)` and Alt-Svc header
- Benchmark suite in `bench/` comparing Kruda, Gin, Fiber, Echo

## [0.2.0] — Phase 2: Type System & Validation

### Added
- Generic typed handlers `C[T]` with `Get/Post/Put/Delete/Patch[In, Out]`
- Short handlers `GetX/PostX/PutX/DeleteX/PatchX` (no error return)
- Group typed handlers `GroupGet/GroupPost/GroupPut/GroupDelete/GroupPatch`
- Input binding from param, query, body via struct tags
- Validation engine with `required`, `min`, `max`, `email`, `oneof` rules
- Custom validator registration via `app.Validator().Register()`
- JSON engine abstraction with Sonic + stdlib fallback (`json/`)
- `WithJSONEncoder`, `WithJSONDecoder` config options
- File upload support with `*FileUpload` struct binding
- SSE helper `c.SSE(callback)` with auto headers
- Route options `WithDescription`, `WithTags` for OpenAPI metadata

## [0.1.0] — Phase 1: Foundation

### Added
- `App` struct with `New()`, `Listen()`, graceful shutdown (SIGINT/SIGTERM)
- Radix tree router with static, `:param`, `*wildcard`, `:id<regex>`, `:id?` patterns
- AOT route compilation via `Compile()`
- `Ctx` struct with sync.Pool reuse, request/response API, method chaining
- Route groups with `Group(prefix)`, scoped middleware, `Done()`
- Middleware chain pre-built at registration time (zero-alloc hot path)
- Lifecycle hooks: OnRequest, BeforeHandle, AfterHandle, OnResponse, OnError, OnShutdown
- Config with functional options: `WithReadTimeout`, `WithWriteTimeout`, `WithIdleTimeout`, etc.
- Environment config via `WithEnvPrefix("APP")`
- Built-in middleware: Logger, Recovery, CORS, RequestID, Timeout
- `Map` type alias (`map[string]any`)
- `KrudaError` with convenience constructors (BadRequest, NotFound, InternalError, etc.)
- Transport interface with net/http implementation
- `internal/bytesconv` zero-copy byte/string conversion
- Hello world example (`examples/hello/`)
- MIT License
