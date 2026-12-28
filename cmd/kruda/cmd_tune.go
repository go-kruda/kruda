package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// The workload and thresholds are fixed so a run cannot be adjusted until it
// produces the wanted answer.
const (
	tuneRounds         = 10 // even, so each side goes first equally often
	tuneMinWins        = 9
	tuneConcurrency    = 8
	tuneWarmup         = 64  // untimed requests per trial
	tuneRequests       = 512 // timed requests per trial
	tuneMaxBody        = 1 << 20
	tuneMaxHeader      = 64 << 10
	tuneRequestTimeout = 5 * time.Second
	tuneRunTimeout     = 5 * time.Minute

	tuneMinGain      = 0.05
	tuneMaxVariation = 0.10
	tuneMaxP99Rise   = 0.05
)

func newTuneCmd() *cobra.Command {
	var baseline, candidate string
	cmd := &cobra.Command{
		Use:   "tune",
		Short: "Compare two running configurations of the same route",
		Long: `Compare two servers you have already started on loopback, one with the current
configuration and one with the change you are considering.

Both URLs must name the same side-effect-free GET route and return identical
bytes. Run the same build with the same data on both servers, and change only
the setting under test. The command sends GET requests and prints evidence. It
never edits files, restarts servers or applies settings.

Use disposable test servers. Each receives 5,760 requests plus one initial
baseline probe. This measures one route, not mixed traffic or server CPU.`,
		Example: "  kruda tune --baseline http://127.0.0.1:8080/users --candidate http://127.0.0.1:8081/users",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			targets, err := parseTuneURLs(baseline, candidate)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), tuneRunTimeout)
			defer cancel()
			base, cand, err := measureTune(ctx, targets)
			if err != nil {
				return fmt.Errorf("inconclusive: %w", err)
			}
			return printTuneReport(cmd.OutOrStdout(), targets, decideTune(base, cand))
		},
	}
	cmd.Flags().StringVar(&baseline, "baseline", "", "loopback URL of the current configuration")
	cmd.Flags().StringVar(&candidate, "candidate", "", "loopback URL of the proposed configuration")
	_ = cmd.MarkFlagRequired("baseline")
	_ = cmd.MarkFlagRequired("candidate")
	return cmd
}

func parseTuneURLs(baseline, candidate string) ([2]*url.URL, error) {
	var targets [2]*url.URL
	var addrs [2]netip.AddrPort
	for i, raw := range [2]string{baseline, candidate} {
		var err error
		if targets[i], addrs[i], err = parseTuneURL(raw); err != nil {
			return targets, fmt.Errorf("%s: %w", tuneSideName(i), err)
		}
	}
	if addrs[0].Addr() != addrs[1].Addr() || addrs[0].Port() == addrs[1].Port() {
		return targets, errors.New("baseline and candidate must use the same loopback address and different ports")
	}
	if targets[0].RequestURI() != targets[1].RequestURI() {
		return targets, errors.New("baseline and candidate must have the same path and query")
	}
	return targets, nil
}

func parseTuneURL(raw string) (*url.URL, netip.AddrPort, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, netip.AddrPort{}, errors.New("invalid URL")
	}
	if u.Scheme != "http" || u.User != nil || strings.Contains(raw, "#") {
		return nil, netip.AddrPort{}, errors.New("URL must use http, without user info or a fragment")
	}
	addr, err := netip.ParseAddrPort(u.Host)
	if err != nil || !addr.Addr().IsLoopback() || addr.Addr().Zone() != "" || addr.Port() == 0 {
		return nil, netip.AddrPort{}, errors.New("URL needs a numeric loopback address and port, such as http://127.0.0.1:8080/")
	}
	return u, addr, nil
}

func tuneSideName(side int) string {
	if side == 0 {
		return "baseline"
	}
	return "candidate"
}

// tuneTrials holds one side's results, indexed by round.
type tuneTrials struct {
	rps []float64
	p99 []float64 // nanoseconds
}

func measureTune(ctx context.Context, targets [2]*url.URL) (base, cand tuneTrials, err error) {
	client := &http.Client{
		// A Transport literal has no proxy, unlike http.DefaultTransport.
		Transport: &http.Transport{
			DisableCompression:     true,
			MaxConnsPerHost:        tuneConcurrency,
			MaxIdleConnsPerHost:    tuneConcurrency,
			MaxResponseHeaderBytes: tuneMaxHeader,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       tuneRequestTimeout,
	}
	defer client.CloseIdleConnections()

	want, _, err := tuneGet(ctx, client, targets[0].String())
	if err != nil {
		return base, cand, fmt.Errorf("baseline: %w", err)
	}
	var sides [2]tuneTrials
	for round := range tuneRounds {
		for step := range 2 {
			side := (round + step) % 2 // AB, BA, AB, ...
			rps, p99, err := runTuneTrial(ctx, client, targets[side].String(), want)
			if err != nil {
				return base, cand, fmt.Errorf("round %d, %s: %w", round+1, tuneSideName(side), err)
			}
			sides[side].rps = append(sides[side].rps, rps)
			sides[side].p99 = append(sides[side].p99, p99)
		}
	}
	return sides[0], sides[1], nil
}

func runTuneTrial(ctx context.Context, client *http.Client, target string, want tuneResponse) (rps, p99 float64, err error) {
	// Fresh connections keep one lucky worker placement from lasting all rounds.
	client.CloseIdleConnections()
	if _, _, err := sendTuneRequests(ctx, client, target, want, tuneWarmup); err != nil {
		return 0, 0, err
	}
	latencies, elapsed, err := sendTuneRequests(ctx, client, target, want, tuneRequests)
	if err != nil {
		return 0, 0, err
	}
	return tuneRequests / elapsed.Seconds(), tuneP99(latencies), nil
}

// sendTuneRequests sends n verified GETs and stops at the first failure, so a
// result never leaves out failed or slow requests.
func sendTuneRequests(ctx context.Context, client *http.Client, target string, want tuneResponse, n int) ([]float64, time.Duration, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	latencies := make([]float64, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	start := time.Now()
	for range tuneConcurrency {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < int64(n); i = next.Add(1) - 1 {
				got, latency, err := tuneGet(ctx, client, target)
				if err == nil && !bytes.Equal(got.body, want.body) {
					err = errors.New("response body differs from the first baseline response")
				}
				if err == nil {
					for _, key := range tuneHeaders {
						if !slices.Equal(got.header.Values(key), want.header.Values(key)) {
							err = fmt.Errorf("response header %s differs from baseline", key)
							break
						}
					}
				}
				if err != nil {
					cancel(err)
					return
				}
				latencies[i] = float64(latency)
			}
		})
	}
	wg.Wait()
	return latencies, time.Since(start), context.Cause(ctx)
}

type tuneResponse struct {
	body   []byte
	header http.Header
}

var tuneHeaders = []string{
	"Content-Type", "Content-Encoding", "Cache-Control", "Vary", "Set-Cookie",
	"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials", "Access-Control-Expose-Headers",
	"Content-Security-Policy", "X-Content-Type-Options", "X-Frame-Options", "Strict-Transport-Security",
}

// tuneGet times a request through the last body byte.
func tuneGet(ctx context.Context, client *http.Client, target string) (tuneResponse, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return tuneResponse{}, 0, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return tuneResponse{}, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return tuneResponse{}, 0, fmt.Errorf("got status %d, want 200", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, tuneMaxBody+1))
	latency := time.Since(start)
	if err != nil {
		return tuneResponse{}, 0, err
	}
	if len(body) > tuneMaxBody {
		return tuneResponse{}, 0, fmt.Errorf("response body exceeds %d bytes", tuneMaxBody)
	}
	return tuneResponse{body: body, header: resp.Header}, latency, nil
}

type tuneReport struct {
	baseRPS, candRPS             float64
	baseP99, candP99             float64
	baseVariation, candVariation float64
	gain, p99Change              float64 // medians of the paired changes
	wins, tailLosses             int
	inconclusive                 string // empty when the candidate is recommended
}

func decideTune(base, cand tuneTrials) tuneReport {
	gains := pairedTuneChanges(base.rps, cand.rps)
	r := tuneReport{
		baseRPS: tuneMedian(base.rps), candRPS: tuneMedian(cand.rps),
		baseP99: tuneMedian(base.p99), candP99: tuneMedian(cand.p99),
		baseVariation: tuneVariation(base.rps), candVariation: tuneVariation(cand.rps),
		gain:      tuneMedian(gains),
		p99Change: tuneMedian(pairedTuneChanges(base.p99, cand.p99)),
	}
	for i, gain := range gains {
		if cand.p99[i] > base.p99[i]*(1+tuneMaxP99Rise) {
			r.tailLosses++
		}
		if gain > 0 {
			r.wins++
		}
	}
	variation := max(r.baseVariation, r.candVariation)
	needed := max(tuneMinGain, 2*variation)
	switch {
	case variation > tuneMaxVariation:
		r.inconclusive = fmt.Sprintf("trial variation of %.1f%% exceeds %.0f%%", variation*100, tuneMaxVariation*100)
	case r.gain <= 0:
		r.inconclusive = "the candidate was not faster"
	case r.wins < tuneMinWins:
		r.inconclusive = fmt.Sprintf("the candidate won only %d/%d rounds", r.wins, len(gains))
	case r.gain < needed:
		r.inconclusive = fmt.Sprintf("the %.1f%% gain is below the %.1f%% needed", r.gain*100, needed*100)
	case r.tailLosses >= 2:
		r.inconclusive = fmt.Sprintf("p99 rose over 5%% in %d/%d rounds", r.tailLosses, len(gains))
	case max(tuneVariation(base.p99), tuneVariation(cand.p99)) > tuneMaxVariation:
		r.inconclusive = "p99 variation exceeds 10%"
	case r.candP99 > r.baseP99*(1+tuneMaxP99Rise) || r.p99Change > tuneMaxP99Rise:
		r.inconclusive = "p99 latency rose by more than 5%"
	}
	return r
}

func pairedTuneChanges(base, cand []float64) []float64 {
	changes := make([]float64, len(base))
	for i := range base {
		changes[i] = cand[i]/base[i] - 1
	}
	return changes
}

func tuneMedian(values []float64) float64 {
	sorted := slices.Sorted(slices.Values(values))
	mid := len(sorted) / 2
	if len(sorted)%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2
}

// tuneVariation is the median absolute deviation as a share of the median.
func tuneVariation(values []float64) float64 {
	median := tuneMedian(values)
	deviations := make([]float64, len(values))
	for i, v := range values {
		deviations[i] = math.Abs(v-median) / median
	}
	return tuneMedian(deviations)
}

func tuneP99(latencies []float64) float64 {
	sorted := slices.Sorted(slices.Values(latencies))
	return sorted[(len(sorted)*99+99)/100-1]
}

func printTuneReport(out io.Writer, targets [2]*url.URL, r tuneReport) error {
	fmt.Fprintf(out, "Loopback GET, one route only. Checked HTTP 200, body and selected headers. CPU and other routes are not measured.\n%d paired rounds, %d timed requests per trial, up to %d connections\n\n",
		tuneRounds, tuneRequests, tuneConcurrency)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "\tbaseline %s\tcandidate %s\tpaired change\n", targets[0].Host, targets[1].Host)
	fmt.Fprintf(w, "median req/s\t%.0f\t%.0f\t%+.1f%%\n", r.baseRPS, r.candRPS, r.gain*100)
	fmt.Fprintf(w, "median p99\t%s\t%s\t%+.1f%%\n",
		time.Duration(r.baseP99).Round(time.Microsecond), time.Duration(r.candP99).Round(time.Microsecond), r.p99Change*100)
	fmt.Fprintf(w, "req/s variation\t%.1f%%\t%.1f%%\t\n", r.baseVariation*100, r.candVariation*100)
	fmt.Fprint(w, "errors\t0\t0\t\n") // any error ends the run before a report
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nCandidate faster in %d/%d rounds. p99 rose over 5%% in %d/%d rounds.\n", r.wins, tuneRounds, r.tailLosses, tuneRounds)
	verdict := "RECOMMENDED for this workload: candidate. Verify CPU and mixed traffic before rollout."
	if r.inconclusive != "" {
		verdict = "INCONCLUSIVE: " + r.inconclusive + ". Keep the baseline."
	}
	_, err := fmt.Fprintf(out, "%s\nNo settings were changed.\n", verdict)
	return err
}
