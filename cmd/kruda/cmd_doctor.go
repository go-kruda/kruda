package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
)

func newDoctorCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "doctor --performance",
		Short:   "Explain a Wing advisor snapshot from standard input",
		Example: "  kruda doctor --performance < wing.json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			enabled, _ := cmd.Flags().GetBool("performance")
			if !enabled {
				return errors.New("use --performance to read a Wing advisor snapshot")
			}
			cmd.SilenceUsage = true
			return explainWing(cmd.InOrStdin(), cmd.OutOrStdout())
		},
	}
	cmd.Flags().Bool("performance", false, "read JSON from app.WingAdvisor() on stdin")
	return cmd
}

// The CLI ships independently of core. Only consume the versioned JSON fields.
func explainWing(in io.Reader, out io.Writer) error {
	var report struct {
		Version int
		Enabled bool
		Since   time.Time
		AsOf    time.Time `json:"as_of"`
		Routes  []struct {
			Method, Pattern string
			Fast            uint64 `json:"under_100us"`
			Medium          uint64 `json:"100us_to_1ms"`
			Slow            uint64 `json:"1ms_to_10ms"`
			Long            uint64 `json:"at_least_10ms"`
			Total           uint64 `json:"total_ns"`
		}
	}
	dec := json.NewDecoder(in)
	if err := dec.Decode(&report); err != nil {
		return fmt.Errorf("read Wing snapshot: %w", err)
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("expected one Wing snapshot")
	}
	if report.Version != 1 {
		return fmt.Errorf("unsupported Wing snapshot version %d", report.Version)
	}
	if !report.Enabled {
		return errors.New("collection disabled, enable kruda.WithWingAdvisor() on a Wing test app")
	}
	if report.Since.IsZero() || report.AsOf.Before(report.Since) {
		return errors.New("invalid collection window")
	}
	fmt.Fprintf(out, "Wing inline wall time over %s (approximate, includes scheduling delays)\n", report.AsOf.Sub(report.Since).Round(time.Millisecond))
	if len(report.Routes) == 0 {
		_, err := fmt.Fprintln(out, "No measured inline routes. No recommendation.")
		return err
	}
	for _, r := range report.Routes {
		delayed := r.Medium + r.Slow + r.Long
		n := r.Fast + delayed
		if n == 0 || r.Method == "" || r.Pattern == "" {
			return errors.New("invalid Wing route timing")
		}
		advice := "below investigation threshold"
		if n < 200 {
			advice = "insufficient samples"
		} else if delayed*100 >= 20*n {
			advice = "investigate CPU and I/O before comparing presets with kruda tune"
		}
		fmt.Fprintf(out, "%q  n=%d  >=100µs %.1f%%  >=1ms %d  >=10ms %d  total %s  %s\n", r.Method+" "+r.Pattern, n, 100*float64(delayed)/float64(n), r.Slow+r.Long, r.Long, time.Duration(r.Total), advice)
	}
	_, err := fmt.Fprintln(out, "Wall time alone cannot identify blocking I/O. No settings were changed.")
	return err
}
