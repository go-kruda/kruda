# Performance

Kruda is designed for high-performance, low-latency, high-throughput CPU-bound routes with zero-allocation hot paths, pooled contexts, and pluggable transports.

Use the [Wing Performance Advisor](./wing-advisor) to inspect inline delays and compare two running test servers with `kruda tune`.

## Transport Selection

Kruda defaults to **Wing** transport on Linux for maximum performance — raw `epoll` + `eventfd`.

| Transport | Option | Best For |
|-----------|--------|----------|
| Wing | `kruda.New()` (default on Linux) | Maximum throughput for CPU-bound plaintext and JSON routes |
| fasthttp | `kruda.New(kruda.FastHTTP())` (default on macOS) | Broad compatibility |
| net/http | `kruda.New(kruda.NetHTTP())` (default on Windows) | HTTP/2, TLS |

Auto-fallback: TLS config automatically selects net/http. Wing runs on Linux (epoll) and macOS (kqueue).

## Context Pool Tuning

Kruda pools `Ctx` objects using `sync.Pool` to avoid allocation on every request:

- Contexts are acquired from the pool at request start
- Internal maps are cleared with `clear()` (no reallocation)
- Contexts are returned to the pool after the response is sent

This is automatic — no configuration needed. The pool self-tunes based on GC pressure.

## Middleware Ordering

Middleware order affects performance. Place frequently-short-circuiting middleware first:

```go
// Good — rate limiter rejects early, before expensive work
app.Use(RateLimiter)
app.Use(middleware.Logger())
app.Use(middleware.Recovery())
app.Use(AuthMiddleware)

// Less optimal — logger runs on every request including rate-limited ones
app.Use(middleware.Logger())
app.Use(RateLimiter)
app.Use(middleware.Recovery())
app.Use(AuthMiddleware)
```

Handler chains are pre-built at registration time — there's no per-request chain construction overhead.

## Router Performance

The radix tree router provides:

- O(1) child lookup via indices string
- Static routes matched in constant time
- Parameter routes with minimal allocation
- Pre-compiled handler chains

Route registration order doesn't affect lookup performance.

## JSON Performance

| Engine | Selected by | Performance |
|--------|-------------|-------------|
| Sonic | default | Assembly-accelerated; clearly ahead on amd64, mixed on arm64 (see below) |
| encoding/json | `kruda_stdjson` build tag | Portable standard-library baseline |

Selection happens at build time, in this order:

1. The `kruda_stdjson` tag always selects `encoding/json`.
2. Otherwise Kruda selects Sonic — but Sonic then applies **its own** constraints,
   which cover amd64 and arm64 on the Go versions it has validated. Outside those,
   Sonic routes its API to `encoding/json` itself. For Sonic v1.15.0 that means
   **Go 1.27 and newer fall back**, regardless of the tag or the platform.

**Neither engine needs CGO.** Sonic is pure Go plus assembly, so `CGO_ENABLED=0`
builds are not excluded (since v1.7.0; earlier versions silently fell back to
`encoding/json`).

`listening … json=` names what is actually encoding. A fallback build reads
`json=sonic (fallback: encoding/json)` rather than either plain answer, because it
is genuinely both: Sonic's API is still in front, so the **bytes** are Sonic's,
while the standard library does the work, so the **speed** is not. Kruda picks its
JSON response path from the same signal, so a fallback build takes the path that
suits the standard library.

The escaping difference above does **not** appear on a fallback build: Sonic's
compat layer honours the `EscapeHTML` setting it was frozen with, so it emits the
same unescaped output an accelerated build does. `kruda_stdjson` remains the only
configuration whose bytes are known to differ.

Beyond escaping, treat fallback output as untested rather than guaranteed
identical. Sonic's compat layer does not implement `SortMapKeys` or
`ValidateString`; those agree only because `encoding/json` sorts map keys and
substitutes U+FFFD on its own. Error text and types come from `encoding/json`
there.

The fallback is reachable today rather than hypothetical: `linux/ppc64le`,
`s390x`, `riscv64`, `mips64` and `loong64` all build and take it. Kruda's CI runs
on amd64 and arm64 only, so nothing exercises it. If you deploy to one of those
architectures, benchmark and test there rather than relying on figures from this
page.

::: warning 32-bit: `arm` needs `kruda_stdjson`, `386` does not build at all
Sonic refuses to compile on 32-bit, from a deliberate guard in its own internals,
so the default build fails there. On `linux/arm`, `-tags kruda_stdjson` works
around it by dropping the Sonic dependency.

`linux/386` cannot be built at all, and not because of JSON: Wing's Linux engine
calls `syscall.SYS_ACCEPT4`, which Go does not define for 386. No build tag helps.
Both are build failures rather than fallbacks — the engine choice never gets a
chance to matter.
:::

On the encoder and decoder themselves, a 100-item payload, medians of 12 runs on
**Go 1.25.11, linux/amd64** (`json/engine_bench_test.go`; raw output in
`bench/reproducible/results/2026-07-29-coldstart/`). Both collapse to 1× on any
build where Sonic falls back, per the rule above:

| | encoding/json | Sonic | |
|---|---|---|---|
| encode | 10,625 ns | 2,475 ns | **4.3× faster** |
| decode | 78,133 ns | 13,015 ns | **6.0× faster** |

How much of that reaches request throughput is a separate question, and the
answer ranges from nothing to 2.6×. Measured on an 8-core linux/amd64 host with
`wrk -t4 -c256`, five rounds with the arm order reversed on even rounds:

| route | payload | delta |
|---|---|---|
| encode ~30 B — the TFB `/json` shape | small | no measurable change |
| encode ~8 KB | array of 100 structs | **+23% req/s** |
| decode ~8 KB request body | POST | **+160% req/s** |

Small responses do not move because the kernel's per-request cost dominates: at
~700k req/s a worker spends roughly 11 µs per request, and encoding 30 bytes is a
rounding error against that. Request bodies are where the engine shows up — note
the absolute figures, 34k req/s against 700k on the small route, because decoding
8 KB dominates that route's cost completely.

So a service serving small JSON reads sees no throughput change from the engine,
while one accepting JSON bodies can see request handling get several times
cheaper. Reproduce with `bench/reproducible/jsonthroughput/jsonthroughput.sh`;
raw output and method in `bench/reproducible/results/2026-07-29-json-throughput/`.

Those ratios are **amd64**. On darwin/arm64 the same encode benchmark inverts —
Sonic 17,970 ns against `encoding/json` 10,940 ns — while decode stays about 4.3×
in Sonic's favour. If you develop on an arm64 Mac and deploy to amd64 Linux, the
two are not interchangeable for encode-heavy profiling.

Cold start is the trade: Sonic's JIT warm-up costs about +3 ms and +7 MB RSS per
process, a fixed cost that does not scale with route count. Set `kruda_stdjson`
for workloads that spawn a process per request or scale to zero. See
`bench/reproducible/coldstart/`.

## Zero-Allocation Hot Path

Kruda minimizes allocations on the request hot path:

- Context reuse via `sync.Pool`
- Pre-built middleware chains (no slice allocation per request)
- `unsafe.String` / `unsafe.Slice` for zero-copy byte↔string conversion
- Router lookup without allocation for static routes

## Benchmark Results

The current v1.8.0 generated-binding evidence measures a field-heavy typed route: 30 query values, compiled validation, and an exact 30-field JSON response. At the four-worker profile, Kruda delivered 533,210 req/s versus Fiber v3.5.0 at 259,170 req/s (2.06x), while Kruda and Actix Web v4.15.0 remained in the same throughput range. At a matched 129,000 req/s, Kruda's corrected p99 was 1.970 ms versus Fiber's 3.090 ms. See the [full conditions and limits](/benchmarks/2026-09-21-v1.8.0-typed-binding).

For cross-runtime claims, use the reproducible harness in `bench/reproducible/`. Versus **Actix**, the committed v1.3.0 evidence clears the claim gate (median RPS at least +3%, p99 no worse than +10%, zero socket errors and non-2xx) on every benchmark route (`bench/reproducible/results/2026-06-12-v1-3-0-string-lane-preset-evidence.md`: CPU routes +13.7% to +19.1%, `/db` +173% to +183%, `/queries` +157% to +170%, `/fortunes` +99.5%). Versus **Fiber** (`bench/reproducible/results/2026-06-13-v1-3-1-consolidated-evidence.md`, default Sonic build, 5 rounds, zero errors): the CPU routes (+27% to +35%) and `/fortunes` (+6.7% to +7.5%) clear the gate on both RPS and p99; `/db` and `/queries` are pool-bound at the pgx ceiling (`2026-06-13-db-route-ceiling-evidence.md`), so Kruda matches Fiber on their RPS (+1.9% to +4.4%) and beats it on p99 (−6.6% to −28.9%).

That evidence is same-host loopback with a local PostgreSQL container. It is not a TLS, HTTP/2, or production network claim. The older resource run also shows that Actix still uses less RSS, while Kruda has higher RPS/core on the measured routes. The v1.3.1 adaptive-spin removed the v1.3.0 `db`/`queries` p99 trade — those routes now beat Fiber on p99 while matching it on RPS at the pgx ceiling; the evidence doc carries the full tables.

Earlier accepted baselines remain in their own evidence files: the v1.2.6 read-only DB revalidation (`bench/reproducible/results/2026-06-06-v126-db-evidence.md`, `/db` +166.13% and `/fortunes` +92.47% versus Actix) and the `984f0d6` CPU-route evidence (`bench/reproducible/results/2026-05-25-main-984f0d6-tiger-evidence.md`).

For post-v1.2.5 candidate work, keep CPU-bound, read-only DB, pipelined HTTP/1.1, and read-buffer memory profiles separate; each profile needs its own evidence and wording.

Run benchmarks locally:

```bash
go test -bench=. -benchmem ./...
```

Key benchmarks:

| Benchmark | Description |
|-----------|-------------|
| `BenchmarkPlaintext` | Raw handler dispatch |
| `BenchmarkJSON` | JSON serialization response |
| `BenchmarkRouterStatic` | Static route lookup |
| `BenchmarkRouterParam` | Parameterized route lookup |
| `BenchmarkMiddleware1` | Single middleware chain |
| `BenchmarkMiddleware5` | Five middleware chain |
| `BenchmarkTypedHandler` | C[T] typed handler |

Compare against baseline:

```bash
go test -bench=. -benchmem -count=5 ./... > new.txt
benchstat bench/baseline.txt new.txt
```

### Reading Benchmark Changes

Go microbenchmarks are noisy. Treat `allocs/op` and `B/op` changes on hot paths as stronger signals than a single `ns/op` movement, and compare repeated runs on the same runner whenever possible.

Kruda's CI uses a 10% regression threshold for benchmark warnings. Borderline `ns/op` changes should be reviewed with `benchstat`, recent main-branch results, and the PR's code path impact before they are treated as real regressions.

Maintainer checklist for performance-sensitive PRs:

- Confirm the changed code runs on the measured hot path.
- Compare against same-runner `main` results, not only an older local baseline.
- Block releases on new allocations or bytes in hot-path benchmarks unless the change is explicitly opt-in.
- Treat security or correctness work that adds cost only when enabled as acceptable when the default path is unchanged.

## Profile-Guided Optimization (PGO)

Go 1.21+ supports PGO — the compiler uses a CPU profile of your app to make better inlining, devirtualization, and layout decisions. This gives **2-7% free performance** with zero code changes.

### Quick Start

```bash
# Install the CLI (if not already)
go install github.com/go-kruda/kruda/cmd/kruda@latest

# Generate a PGO profile (auto-load mode)
kruda pgo --auto --duration 30

# Or interactive mode: you provide the load
kruda pgo --duration 60
```

This creates `default.pgo` in your main package directory. Go auto-detects it on the next `go build`.

### How It Works

1. **Profile** — Run your app under realistic load while collecting a CPU profile
2. **Build** — Go reads `default.pgo` and optimizes hot code paths
3. **Deploy** — Your binary is 2-7% faster with no code changes

### Setup

Add pprof to your main.go:

```go
import (
    "net/http"
    _ "net/http/pprof"
)

func main() {
    // Start pprof server on a separate port
    go http.ListenAndServe(":6060", nil)

    app := kruda.New()
    // ... your routes
    app.Listen(":3000")
}
```

### CLI Commands

```bash
kruda pgo                          # Interactive: you generate load manually
kruda pgo --auto                   # Auto: uses bombardier to generate load
kruda pgo --auto -d 60             # Auto with 60s profiling duration
kruda pgo --auto --endpoints /,/users/1,/api/health  # Specific endpoints
kruda pgo --auto -c 200            # 200 bombardier connections
kruda pgo -o ./profiles/v2.pgo     # Custom output path

kruda pgo info                     # Check if PGO is active
kruda pgo strip                    # Disable PGO (backs up the profile)
```

### Best Practices

1. **Representative load** — Profile under realistic traffic patterns, not just `/`
2. **Re-profile after major changes** — Update `default.pgo` when your hot paths change significantly
3. **Commit to repo** — `default.pgo` should be in version control so CI/CD builds are optimized
4. **Use a supported Go patch release**. Kruda requires Go 1.26.12+ or Go 1.27.5+ on their respective release lines.
5. **Combine with Sonic** — PGO + Sonic JSON gives maximum throughput

### Verify PGO is Active

```bash
go build -v ./... 2>&1 | grep -i pgo
```

You should see your package listed as using PGO.

## Wing Transport Tuning

Wing is Kruda's high-performance transport using epoll+eventfd on Linux and kqueue on macOS. It is built into core since v1.2.0. Enable explicitly with `kruda.Wing()` or use `kruda.New()` on Linux (auto-selected).

### Route Presets

Pass a Preset per route to select the optimal dispatch strategy. Presets are
RouteOptions — pass the value directly:

```go
app := kruda.New(kruda.Wing())

app.Get("/",          handler, kruda.Plaintext) // Inline in ioLoop
app.Get("/json",      handler, kruda.JSON)      // Inline in ioLoop
app.Get("/users/:id", handler, kruda.JSON)      // Inline in ioLoop
app.Post("/json",     handler, kruda.JSON)      // Inline in ioLoop
app.Get("/db",        handler, kruda.DB)        // Blocking goroutine per connection
app.Get("/fortunes",  handler, kruda.Render)    // Blocking goroutine per connection
```

CPU-bound routes (plaintext, JSON) use **Inline** dispatch — handler runs directly on the epoll worker with zero overhead.

Read-style I/O routes (DB, Redis) use **Spear** dispatch — handler runs in a blocking goroutine that owns the connection, and the Go runtime auto-creates OS threads as needed.

Phase 6 tiger evidence supports `kruda.DB`/Spear for DB read-style workloads in the reproducible harness: `/db`, `/queries`, and `/fortunes` had much higher median throughput than Inline with zero socket errors and zero non-2xx responses. Write-heavy routes are different. The `/updates` route had zero errors with `kruda.DB` but much higher p99 latency, while Inline produced socket errors in the throughput profile. Treat write-heavy DB routes as workload-specific tuning: benchmark with your real DB pool, p99 target, and error gate before choosing a preset.

For cross-runtime DB comparisons, keep the claim scoped to read-style routes. The accepted v1.2.6 tiger revalidation with framework-specific DB DSN defaults measured throughput-profile `/db` at +166.13% median throughput versus Actix and `/fortunes` at +92.47%, with lower p99 latency in both throughput and latency profiles. This supports a workload-specific DB claim only; the default CPU-bound fair-handler benchmark remains a separate claim with lower but still positive Actix deltas.

### Handler-Level Static JSON

Use `SendStaticJSON` for immutable package-level JSON bytes that should still
run through the normal handler, middleware, lifecycle hooks, cookies, CORS, and
security headers:

```go
var versionJSON = []byte(`{"version":"1.2.3"}`)

app.Get("/version", func(c *kruda.Ctx) error {
    return c.SendStaticJSON(versionJSON)
}, kruda.JSON)
```

This is appropriate for fair handler-path benchmarks and public static JSON
responses that still need application behavior. The byte slice must be
immutable for the lifetime of the program.

### Opt-in Static Wing Responses

For public static hot paths, Wing can bypass the handler pipeline entirely with prebuilt responses:

```go
app.Get("/healthz", func(c *kruda.Ctx) error { return c.Text("ok") },
    kruda.StaticText(200, "text/plain; charset=utf-8", "ok"))
app.Get("/version", func(c *kruda.Ctx) error { return c.JSON(kruda.Map{"version": "1.2.3"}) },
    kruda.StaticJSON(200, `{"version":"1.2.3"}`))
```

These options bypass the handler, middleware, lifecycle hooks, cookies, CORS, and secure-header injection on Wing transports. Use normal handlers when a response needs application behavior. Do not use static bypass routes for fair normal-handler benchmark comparisons.

See [Tuning Wing for PostgreSQL and Redis](./wing-database-tuning) for a comparison of worker counts, `GOMAXPROCS` and backend connection limits.

### Handler Pool Size

Pool dispatch routes share a goroutine pool per worker. Default size = number of workers.

```bash
# Env var (per worker)
KRUDA_POOL_SIZE=16

# Or in code
kruda.New(kruda.WithTransport(kruda.NewWingTransport(kruda.WingConfig{HandlerPoolSize: 16})))
```

Rule of thumb: keep total pool goroutines (workers × pool_size) close to your DB `pool_max_conns`. Too many goroutines cause Go runtime scheduler contention — in benchmarks, 2048 goroutines fighting for 64 DB connections lost 37% throughput vs a right-sized pool.

### Env Vars

`KRUDA_READ_BUF_SIZE` is advanced tuning for Wing's per-connection read buffer.
Lower values can reduce RSS in short-header CPU-only profiles, but requests
whose request line and headers do not fit the buffer are rejected. Keep the
default for general APIs unless a workload-specific benchmark proves the smaller
buffer is safe. The reproducible CPU-bound benchmark uses `4096` for the current
balanced throughput/p99 evidence profile; `2048` is only an optional
short-header memory profile candidate.

| Env Var | Default | Description |
|---------|---------|-------------|
| `KRUDA_WORKERS` | `GOMAXPROCS` | Number of Wing event-loop workers |
| `KRUDA_POOL_SIZE` | workers | Goroutine pool size per worker |
| `KRUDA_READ_BUF_SIZE` | 8192 | Wing read buffer bytes per connection |

Go sets `GOMAXPROCS` from the CPU count and, on Linux, the container's CPU limit.
A limit is rounded up, and Go does not go below 2 unless the machine has one CPU.
Kruda reads it once, when the app is created, so a limit changed later needs a
restart. `KRUDA_WORKERS` and `WingConfig.Workers` override it.

Per-route dispatch env vars (`KRUDA_ASYNC`, `KRUDA_POOL_ROUTES`,
`KRUDA_SPAWN_ROUTES`, `KRUDA_STATIC`) were removed in v1.3.0 — use route
presets or `WingConfig.Presets` instead.

## Production Tips

1. Use Wing transport on Linux for maximum throughput (`kruda.Wing()`)
2. Set appropriate timeouts to prevent resource exhaustion:
   ```go
   kruda.New(
       kruda.WithReadTimeout(30 * time.Second),
       kruda.WithWriteTimeout(30 * time.Second),
       kruda.WithBodyLimit(4 * 1024 * 1024),
   )
   ```
3. Place rate limiting and auth middleware early in the chain
4. Use `kruda_stdjson` build tag if CGO is problematic in your environment
5. Disable dev mode in production (`WithDevMode(false)` — the default)
6. Enable PGO for 2-7% free performance (see above)
7. Tune GC for your workload (see below)

## GC Tuning

Go's garbage collector can be tuned via two environment variables. No code changes needed.

### GOGC — GC Frequency

`GOGC` controls how often the garbage collector runs. The default is `100`, meaning GC triggers when the heap grows to **2x** the live data size.

```
Live heap after GC = 50MB

GOGC=100 (default) → next GC at 100MB  (50 + 50×100%)
GOGC=200           → next GC at 150MB  (50 + 50×200%)
GOGC=400           → next GC at 250MB  (50 + 50×400%)
```

Higher values = fewer GC pauses = more throughput, but more memory usage.

### GOMEMLIMIT — Memory Safety Net

`GOMEMLIMIT` sets a soft memory limit (Go 1.19+). When the heap approaches this limit, the GC runs more aggressively — regardless of `GOGC`. This prevents OOM when using high `GOGC` values.

```bash
# High throughput + OOM protection
GOGC=400 GOMEMLIMIT=512MiB ./myapp
```

Without `GOMEMLIMIT`, high `GOGC` values can cause the heap to grow unbounded under load.

### Recommended Presets

| Workload | GOGC | GOMEMLIMIT | Use case |
|----------|------|------------|----------|
| Balanced | `100` (default) | not set | General purpose |
| High throughput | `200`-`500` | set to available RAM | High-traffic API, benchmarks |
| Low memory | `50` | not set | Containers with limited RAM |
| Maximum perf | `off` | set to available RAM | Short benchmarks only |

### How to Set

```bash
# Environment variables (recommended)
GOGC=200 GOMEMLIMIT=512MiB ./myapp

# Docker
ENV GOGC=200 GOMEMLIMIT=512MiB
CMD ["/app"]

# Kubernetes
env:
  - name: GOGC
    value: "200"
  - name: GOMEMLIMIT
    value: "512MiB"
```

> **Tip:** Start with defaults. Profile under load, then tune if GC appears in pprof. `GOGC=200` with `GOMEMLIMIT` set to 80% of your container's memory limit is a safe starting point for high-traffic services.

## Benchmark Results

Use [`bench/reproducible/`](https://github.com/go-kruda/kruda/tree/main/bench/reproducible) for current Kruda vs Fiber vs Actix evidence. The default benchmark is CPU-bound and records RPS, p50, p90, p99, max latency, socket errors, and non-2xx responses for:

| Route | Workload |
|------|----------|
| `/plaintext-handler` | Normal handler path returning plaintext |
| `/json-static` | Normal handler path returning constant JSON bytes, no serialization |
| `/json-serialize` | Normal handler path performing real JSON serialization |

The harness runs both `wrk --latency -t4 -c128 -d15s` and `wrk --latency -t4 -c256 -d15s` with one warmup and five measured rounds per framework/route/profile.

**Claim rule:** say Kruda is faster than a rival only when Kruda median RPS is at least 3% higher and p99 is no worse than 10% above that rival with zero socket errors and zero non-2xx responses. Otherwise, say "same ballpark."

The current claims under that rule live in the v1.3.0 evidence files named above (versus Actix and versus Fiber on every benchmark route). The historical `984f0d6` baseline that first satisfied the rule for the CPU-bound Wing handler routes:

| Route | Profile | Kruda median RPS | Actix median RPS | Kruda vs Actix RPS | Kruda vs Actix p99 | Evidence |
|------|---------|-----------------:|-----------------:|-------------------:|-------------------:|----------|
| `/plaintext-handler` | throughput | 809773.82 | 722328.75 | +12.11% | -77.06% | `main-984f0d6-20260524T171346Z` |
| `/json-static` | throughput | 808953.90 | 712763.16 | +13.50% | -74.24% | `main-984f0d6-20260524T171346Z` |
| `/json-serialize` | throughput | 798032.15 | 706941.96 | +12.89% | -72.87% | `main-984f0d6-20260524T171346Z` |

These are fair handler-path benchmark claims. Wing static bypass route options are documented separately and should not be mixed into handler-path comparison claims.

DB and fortunes workloads are opt-in with `BENCH_ENABLE_DB=1` because database driver, pool, and schema configuration can dominate framework overhead.
