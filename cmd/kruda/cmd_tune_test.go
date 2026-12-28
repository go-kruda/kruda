package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func execTune(baseline, candidate string) (string, error) {
	var out bytes.Buffer
	cmd := newTuneCmd()
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--baseline", baseline, "--candidate", candidate})
	err := cmd.Execute()
	return out.String(), err
}

func TestParseTuneURLs(t *testing.T) {
	const good = "http://127.0.0.1:8080/a?x=1"
	tests := []struct {
		name, baseline, candidate string
		ok                        bool
	}{
		{"ipv4", good, "http://127.0.0.1:8081/a?x=1", true},
		{"ipv6", "http://[::1]:8080/a", "http://[::1]:8081/a", true},
		{"empty path is root", "http://127.0.0.1:8080", "http://127.0.0.1:8081/", true},
		{"hostname", good, "http://localhost:8081/a?x=1", false},
		{"not loopback", good, "http://192.0.2.1:8081/a?x=1", false},
		{"unspecified address", good, "http://0.0.0.0:8081/a?x=1", false},
		{"https", good, "https://127.0.0.1:8081/a?x=1", false},
		{"no port", good, "http://127.0.0.1/a?x=1", false},
		{"port zero", good, "http://127.0.0.1:0/a?x=1", false},
		{"user info", good, "http://u:p@127.0.0.1:8081/a?x=1", false},
		{"fragment", good, "http://127.0.0.1:8081/a?x=1#top", false},
		{"empty fragment", good, "http://127.0.0.1:8081/a?x=1#", false},
		{"same port", good, good, false},
		{"same port, leading zero", good, "http://127.0.0.1:08080/a?x=1", false},
		{"different address", good, "http://127.0.0.2:8081/a?x=1", false},
		{"different path", good, "http://127.0.0.1:8081/b?x=1", false},
		{"different query", good, "http://127.0.0.1:8081/a?x=2", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseTuneURLs(tt.baseline, tt.candidate); (err == nil) != tt.ok {
				t.Fatalf("err = %v, want ok = %v", err, tt.ok)
			}
		})
	}
}

func TestTuneSendsBalancedIdenticalLoad(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	var switches []string
	serve := func(side string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if r.Method != http.MethodGet || r.URL.RequestURI() != "/items?id=1" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			}
			counts[side]++
			if len(switches) == 0 || switches[len(switches)-1] != side {
				switches = append(switches, side)
			}
			_, _ = io.WriteString(w, "ok")
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	base, cand := serve("baseline"), serve("candidate")

	out, err := execTune(base.URL+"/items?id=1", cand.URL+"/items?id=1")
	if err != nil {
		t.Fatal(err)
	}
	// The verdict depends on the machine, so only the evidence is checked here.
	for _, want := range []string{"median req/s", "median p99", "errors", "No settings were changed."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	perSide := tuneRounds * (tuneWarmup + tuneRequests)
	if counts["baseline"] != perSide+1 || counts["candidate"] != perSide {
		t.Errorf("counts = %v, want %d each plus one baseline probe", counts, perSide)
	}
	// AB, BA, AB order joins adjacent rounds, leaving one run per round plus one.
	if len(switches) != tuneRounds+1 {
		t.Errorf("got %d runs of one side, want %d: %v", len(switches), tuneRounds+1, switches)
	}
}

func TestTuneRejectsBadResponses(t *testing.T) {
	ok := func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }
	huge := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(make([]byte, tuneMaxBody+1)) }
	var served atomic.Int64
	tests := []struct {
		name                string
		baseline, candidate http.HandlerFunc
		want                string
	}{
		{"status", ok, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, "status 500"},
		{"redirect", ok, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ok" {
				ok(w, r)
				return
			}
			http.Redirect(w, r, "/ok", http.StatusFound)
		}, "status 302"},
		{"different security header", ok, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			ok(w, r)
		}, "header"},
		{"different body", ok, func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "no") }, "differs"},
		{"body changes while timed", ok, func(w http.ResponseWriter, r *http.Request) {
			if served.Add(1) > tuneWarmup+100 {
				_, _ = io.WriteString(w, "changed")
				return
			}
			ok(w, r)
		}, "round 1, candidate: response body differs"},
		{"oversized body", huge, huge, "exceeds"},
		{"dropped connection", ok, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := httptest.NewServer(tt.baseline)
			defer base.Close()
			cand := httptest.NewServer(tt.candidate)
			defer cand.Close()

			out, err := execTune(base.URL+"/x", cand.URL+"/x")
			if err == nil || !strings.Contains(err.Error(), "inconclusive") || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want inconclusive with %q", err, tt.want)
			}
			if out != "" {
				t.Errorf("printed a report after a failure:\n%s", out)
			}
		})
	}
}

func TestDecideTune(t *testing.T) {
	flat := func(v float64) []float64 { return slices.Repeat([]float64{v}, tuneRounds) }
	alternating := func(a, b float64) []float64 { return slices.Repeat([]float64{a, b}, tuneRounds/2) }
	withLosses := func(n int) []float64 {
		rps := flat(1200)
		for i := range n {
			rps[i] = 900
		}
		return rps
	}
	tests := []struct {
		name       string
		base, cand []float64
		candP99    float64 // baseline p99 is 100
		want       string  // empty means recommended
	}{
		{"clear win", flat(1000), flat(1200), 100, ""},
		{"one lost round", flat(1000), withLosses(1), 100, ""},
		{"two lost rounds", flat(1000), withLosses(2), 100, "8/10 rounds"},
		{"small gain", flat(1000), flat(1030), 100, "below the 5.0% needed"},
		{"no change", flat(1000), flat(1000), 100, "not faster"},
		{"regression", flat(1000), flat(800), 100, "not faster"},
		{"noisy trials", flat(1000), alternating(1100, 1900), 100, "variation"},
		{"gain within noise", alternating(930, 1070), alternating(1030, 1180), 100, "below the 14.0% needed"},
		{"worse p99", flat(1000), flat(1200), 110, "p99"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decideTune(
				tuneTrials{rps: tt.base, p99: flat(100)},
				tuneTrials{rps: tt.cand, p99: flat(tt.candP99)},
			).inconclusive
			if (got == "") != (tt.want == "") || !strings.Contains(got, tt.want) {
				t.Fatalf("inconclusive = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTuneP99UsesNearestRank(t *testing.T) {
	latencies := make([]float64, 100)
	for i := range latencies {
		latencies[i] = float64(100 - i)
	}
	if got := tuneP99(latencies); got != 99 {
		t.Fatalf("p99 = %v, want 99", got)
	}
}

func TestTuneNoisyLatency(t *testing.T) {
	base := tuneTrials{rps: slices.Repeat([]float64{1000}, tuneRounds), p99: slices.Repeat([]float64{100}, tuneRounds)}
	cand := tuneTrials{rps: slices.Repeat([]float64{1300}, tuneRounds), p99: slices.Repeat([]float64{60, 100}, tuneRounds/2)}
	if got := decideTune(base, cand).inconclusive; !strings.Contains(got, "p99 variation") {
		t.Fatal(got)
	}
}

func TestTuneTailRegressions(t *testing.T) {
	base := tuneTrials{rps: slices.Repeat([]float64{1000}, tuneRounds), p99: slices.Repeat([]float64{100}, tuneRounds)}
	cand := tuneTrials{rps: slices.Repeat([]float64{1200}, tuneRounds), p99: []float64{100, 100, 100, 100, 100, 100, 1000, 1000, 1000, 1000}}
	if got := decideTune(base, cand).inconclusive; !strings.Contains(got, "4/10") {
		t.Fatal("missed four p99 regressions", got)
	}
}
