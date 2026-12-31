# Investigate slow Wing routes

Use an advisor snapshot to find routes worth measuring. Then compare two
configurations on **disposable local test servers**. Neither step changes a
preset, edits a file or restarts a server.

## Collect a snapshot

Enable collection on the Wing app you want to measure. The option is off
by default and adds no HTTP endpoint.

```go
app := kruda.New(kruda.Wing(), kruda.WithWingAdvisor())
```

After sending representative traffic, encode the snapshot in your test
harness. For example, write it to standard output with logs kept on stderr.

```go
if err := json.NewEncoder(os.Stdout).Encode(app.WingAdvisor()); err != nil {
    return err
}
```

Pass the single JSON object to the CLI.

```sh
kruda doctor --performance < wing.json
```

The report groups measurements by method and registered route pattern,
such as `GET /orders/:id`. It excludes unknown paths. It does not export
request IDs, parameter values, headers or bodies. Existing Wing warning logs
are separate and may contain actual paths. Keep logs private.

Version 1 counts observations since app creation at the same timing points
as Wing's inline warning. The interval includes middleware and hooks. A
request rejected by an early hook can count against a matching route even
if its handler never ran. Prebuilt static responses that bypass dispatch
do not contribute. The four
buckets are below 100 µs, 100 µs to below 1 ms, 1 ms to below 10 ms, and
10 ms or more. Total wall time includes time spent waiting for the scheduler.
Totals can overlap across workers. A live snapshot is approximate because
workers update the counters concurrently. The report excludes work dispatched
off the event loop and cannot measure network latency or tell CPU work from
blocking I/O. An empty report can also mean the app used a different transport.

With at least 200 samples, a share of 20% or more at or above 100 µs flags
a route for investigation. Inspect the long tail even below that threshold.
Check a CPU profile or trace before trying another preset. For short database
reads, compare the current preset with `kruda.DB`. For longer blocking calls,
try `kruda.Spear`. Keep CPU-bound work in the comparison too.

## Compare one change

Start two copies of the same app with identical test data. Change one
setting on the second copy. First run the comparison with identical settings
to estimate host noise. Use only a repeatable, side-effect-free GET with a
stable response. Each server receives 5,760 requests plus one extra probe
on the baseline. Avoid production, secrets, shared rate limits and writes.

```sh
kruda tune \
  --baseline http://127.0.0.1:8080/orders/123 \
  --candidate http://127.0.0.1:8081/orders/123
```

Use the same numeric loopback address, path and query, with different ports.
The command bypasses proxies and refuses redirects. Every response must
return HTTP 200 and the same body bytes as the initial baseline, up to 1 MiB.
The comparison also checks Content-Type, Content-Encoding, Cache-Control,
Vary, Set-Cookie, CORS allow-origin, allow-credentials and expose-headers,
Content-Security-Policy, X-Content-Type-Options, X-Frame-Options and
Strict-Transport-Security. Other headers are outside this check. A mismatch, timeout or failed request
stops the run with a nonzero exit status.

Ten paired rounds alternate which server goes first. Each trial starts with
fresh connections, 64 warmup requests and 512 timed requests at up to eight
concurrent requests. Per-request latency includes reading the response.
Throughput includes client work. The report shows median trial throughput,
median trial p99 and the median of paired percentage changes.

A recommendation requires at least nine throughput wins and a median
paired gain of at least 5% and twice the larger throughput variation.
Variation is median absolute deviation divided by the median. Each side
must stay within 10% variation for both throughput and p99. The command
keeps the baseline if p99 rises more than 5% in two or more pairs, in the
median paired change, or when comparing the two median p99 values. A completed comparison
exits successfully even when inconclusive.

Validate CPU per request, timer latency and other routes under mixed load
before adopting a result. See [Wing database tuning](./wing-database-tuning)
for a separate client and server measurement procedure.
