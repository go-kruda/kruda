package kruda

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// WithWingAdvisor enables per-app timing histograms for Wing inline handlers.
// It does not change dispatch, publish an endpoint or alter Wing warnings.
func WithWingAdvisor() Option {
	return func(app *App) { app.router.advice = &wingAdvice{since: time.Now()} }
}

type wingAdvice struct {
	since  time.Time
	routes sync.Map // first handler slot of a registered chain -> *wingBuckets
}

type wingBuckets struct {
	method, pattern string
	bins            [4]atomic.Uint64
	elapsed         atomic.Uint64
}

// WingAdvisorReport contains cumulative inline wall times since app creation.
// Concurrent workers can advance individual buckets while a report is read.
type WingAdvisorReport struct {
	Version int               `json:"version"`
	Enabled bool              `json:"enabled"`
	Since   time.Time         `json:"since"`
	AsOf    time.Time         `json:"as_of"`
	Routes  []WingRouteTiming `json:"routes"`
}

// WingRouteTiming counts inline calls in disjoint wall-time buckets.
// Investigate flags frequent delays, not proof of blocking I/O.
type WingRouteTiming struct {
	Method      string `json:"method"`
	Pattern     string `json:"pattern"`
	Under100us  uint64 `json:"under_100us"`
	From100us   uint64 `json:"100us_to_1ms"`
	From1ms     uint64 `json:"1ms_to_10ms"`
	From10ms    uint64 `json:"at_least_10ms"`
	TotalNanos  uint64 `json:"total_ns"`
	Investigate bool   `json:"investigate"`
}

// WingAdvisor returns a detached snapshot. Only matched, measured inline
// requests are included. An empty report is not evidence of a fast route.
func (app *App) WingAdvisor() WingAdvisorReport {
	report := WingAdvisorReport{Version: 1}
	a := app.router.advice
	if a == nil {
		return report
	}
	report.Enabled = true
	report.Since = a.since
	a.routes.Range(func(_, v any) bool {
		b := v.(*wingBuckets)
		row := WingRouteTiming{
			Method: b.method, Pattern: b.pattern,
			Under100us: b.bins[0].Load(), From100us: b.bins[1].Load(),
			From1ms: b.bins[2].Load(), From10ms: b.bins[3].Load(),
			TotalNanos: b.elapsed.Load(),
		}
		slow := row.From100us + row.From1ms + row.From10ms
		n := row.Under100us + slow
		if n > 0 {
			row.Investigate = n >= advisorMinSamples && slow >= advisorWarnAfter && slow*100 >= n*advisorBlockPercent
			report.Routes = append(report.Routes, row)
		}
		return true
	})
	report.AsOf = time.Now()
	sort.Slice(report.Routes, func(i, j int) bool {
		x, y := report.Routes[i], report.Routes[j]
		if x.Method != y.Method {
			return x.Method < y.Method
		}
		return x.Pattern < y.Pattern
	})
	return report
}

// wingTiming resolves an observed path only on a worker cache miss. The map
// contains registration keys, never strings borrowed from the request.
func (app *App) wingTiming(method, path string) *wingBuckets {
	if app.config.PathTraversal && pathNeedsCleaning(path) {
		var err error
		path, err = cleanPath(path)
		if err != nil {
			return nil
		}
	}
	var params routeParams
	handlers := app.router.find(method, path, &params)
	if len(handlers) == 0 {
		return nil
	}
	v, ok := app.router.advice.routes.Load(&handlers[0])
	if !ok {
		return nil
	}
	return v.(*wingBuckets)
}

func (b *wingBuckets) observe(ns int64) {
	if ns > 0 {
		b.elapsed.Add(uint64(ns))
	}
	switch {
	case ns >= 10_000_000:
		b.bins[3].Add(1)
	case ns >= 1_000_000:
		b.bins[2].Add(1)
	case ns >= advisorBlockNanos:
		b.bins[1].Add(1)
	default:
		b.bins[0].Add(1)
	}
}
