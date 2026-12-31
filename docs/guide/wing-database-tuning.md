# Tuning Wing for PostgreSQL and Redis

For a route that spends most of its time waiting for one database read,
start by marking it with `kruda.DB`. Then vary the number of Wing workers,
Go execution slots and database connections independently. A useful first
comparison for a small read service is **1 worker, 4 Go execution slots
and 8 database connections** against your current configuration.

## Set the three limits

```go
app := kruda.New(kruda.Wing())
app.Get("/items/:id", lookupItem, kruda.DB)
```

```sh
KRUDA_WORKERS=1 GOMAXPROCS=4 ./server
```

| Setting | What it controls | Where to set it |
| --- | --- | --- |
| Wing workers | Event loops that accept connections and dispatch requests | `KRUDA_WORKERS` for `kruda.Wing()`, or `WingConfig.Workers` when constructing a transport directly |
| Go execution slots | How many threads can execute Go code simultaneously across the process | `GOMAXPROCS` in the server environment |
| Backend connections | Concurrent connections available to the application for a particular store | The database or Redis client used by the handler |

The worker count defaults to `GOMAXPROCS`, so set `KRUDA_WORKERS` when you
change `GOMAXPROCS` alone. Otherwise both change.

Set the pool limit when creating the shared client. For example, with
pgxpool v5, set `cfg.MaxConns = 8` before calling `pgxpool.NewWithConfig`.
With go-redis v9, set both `PoolSize: 8` and `MaxActiveConns: 8` in
`redis.Options` to cap the number of active connections.

`kruda.DB` uses Takeover. A goroutine owns the HTTP connection and can
wait for the backend while the event loop serves other connections.
`KRUDA_POOL_SIZE` sizes the per-worker goroutine pool for
[Pool dispatch](./performance#handler-pool-size). It does not limit
Takeover or database connections. A shared backend pool of eight stays
at eight when you add Wing workers. Count every replica and every
separate pool against the backend's connection budget.

## Measure your service

1. Start with the current production configuration. Keep the Go version,
   CPU quota, dataset, query, response size and client concurrency fixed.
   Run the load generator in a separate process so it has its own Go
   scheduler. Warm the connections before recording samples.
2. Change one limit at a time, then retest the promising combinations
   together. Try normal load and a burst above the pool limit. Keep an
   eye on pool acquisition time, backend CPU, timeouts and failed responses.
3. Alternate the candidate and baseline in fresh runs. Compare successful
   requests per second and end-to-end HTTP p99. Divide the server's user
   plus system CPU time by completed requests to get CPU cost per request.
   Track the client and database separately.
4. Measure timer lateness inside the server. For each 1 ms sleep, record
   elapsed time minus 1 ms. Report its p99 separately from HTTP p99.
   Collect profiles in separate runs to avoid distorting the comparison.
5. Keep the smallest configuration that meets your throughput and latency
   targets under a sustained mix of routes. Recheck writes, cache misses
   and CPU-heavy handlers before changing a process-wide limit.

## What the read benchmark showed

We tested Kruda [at `c792ee3e`](https://github.com/go-kruda/kruda/commit/c792ee3e3caa7975e5fd126be64bf384f20b2cc8)
on a shared 16-CPU Linux host with Go 1.26.12 and `kruda_stdjson`.
Each request performed one indexed PostgreSQL 17.10 lookup or Redis 7.4.9
`GET` against 4,096 hot keys. The client, server and database ran on the
same host in separate processes. Each client kept one request outstanding
on an HTTP/1.1 connection. The client used 16 Go execution slots throughout.

### Screening the settings

We crossed 1, 2 and 4 workers with 4, 8 and 16 Go execution slots and pool
limits of 4, 8 and 16. Each of the 27 combinations ran three times per
workload, with 4,096 warmup requests and 16,384 measured requests per run.
The table reports median throughput over three runs with one worker
and four Go execution slots.

| Store | Clients | Pool 4, req/s | Pool 8, req/s | Pool 16, req/s |
| --- | ---: | ---: | ---: | ---: |
| PostgreSQL | 8 | 47,739 | 55,130 | 57,032 |
| PostgreSQL | 64 | 50,879 | 73,343 | 81,412 |
| Redis | 8 | 80,373 | 84,703 | 74,651 |
| Redis | 64 | 81,856 | 103,735 | 122,236 |

At eight clients, this handler has at most eight simultaneous lookups.
Extra connections cannot increase that concurrency. Yet raising the pool
limit from 8 to 16 changed median throughput by +3.5% for PostgreSQL and
−11.9% for Redis. Avoid ranking small gains from these short runs.

At 64 clients, a larger pool can reduce queueing but also puts more load
on the database.
Check HTTP p99 before choosing the largest pool.

Adding workers had no consistent benefit here. At 64 clients with four
Go execution slots and eight pooled connections, moving from one worker
to four changed PostgreSQL throughput from 73,343 to 69,589 req/s and
Redis throughput from 103,735 to 98,440 req/s. Most requests reused a
connection already owned by a Takeover goroutine. Measure connection
churn and mixed Inline traffic separately before sizing the event loops.

### Confirming a change

We compared each candidate with a reference of one worker, four Go
execution slots and eight backend connections. Each comparison used
six new pairs of 65,536 requests per run, alternating which setting ran
first. We measured CPU time inside the Kruda process, including the
database client library. The database server and load generator were
measured separately.

The table shows medians for the matched comparison that changed only
`GOMAXPROCS` from 16 to 4. Workers stayed at one and the pool stayed at
eight. Times are in µs. Timer p99 measures server wake-up lateness.

| Store | Clients | Req/s | CPU/req | HTTP p99 | Timer p99 |
| --- | ---: | ---: | ---: | ---: | ---: |
| PostgreSQL | 8 | 46,818 → 52,130 | 60.5 → 44.0 | 497 → 407 | 422 → 282 |
| PostgreSQL | 64 | 56,164 → 71,292 | 65.6 → 38.2 | 2,889 → 2,339 | 610 → 658 |
| Redis | 8 | 62,864 → 80,931 | 48.8 → 32.1 | 348 → 236 | 783 → 303 |
| Redis | 64 | 79,628 → 110,471 | 51.9 → 28.3 | 1,665 → 1,205 | 439 → 443 |

Four Go execution slots reduced server CPU per request in all 24 pairs.
At 64 clients, HTTP p99 improved at the median while timer lateness
rose slightly for Redis and from 610 to 658 µs for PostgreSQL. If your
service depends on short timers, give them a separate latency budget.

We also retested the three combinations that passed the initial screen.
To replace the reference, we required six throughput wins in six pairs,
a median paired throughput gain of at least 3%, and median paired
increases of at most 5% in HTTP p99 and 10% in CPU per request.

| Store | Clients | Workers | Go slots | Pool | Throughput wins | Median paired change |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| PostgreSQL | 8 | 4 | 4 | 16 | 2/6 | −2.1% |
| Redis | 64 | 1 | 4 | 16 | 4/6 | +3.8% |
| Redis | 64 | 2 | 4 | 16 | 5/6 | +6.2% |

None met all three requirements. Both Redis candidates also raised
median paired timer lateness by more than 35%. Keep the reference as
a starting point for similar read workloads. The measurements cover
short runs on a shared machine. Remote databases, TLS, write traffic
and CPU quotas can change the trade-offs.
