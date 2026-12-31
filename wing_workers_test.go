//go:build linux || darwin

package kruda

import (
	"runtime"
	"testing"
)

func TestWingDefaultWorkersFollowGOMAXPROCS(t *testing.T) {
	// Never equal to NumCPU, so a NumCPU default cannot pass by coincidence.
	procs := runtime.NumCPU() + 1
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))

	workersFor := func(t *testing.T, env string) int {
		t.Helper()
		t.Setenv("KRUDA_WORKERS", env)
		cfg := defaultConfig()
		cfg.Logger = discardLogger()
		tr, ok := newWingTransport(cfg, cfg.Logger).(*Transport)
		if !ok {
			t.Fatal("newWingTransport did not return Wing transport")
		}
		return tr.config.Workers
	}

	for _, tc := range []struct {
		name, env string
		want      int
	}{
		{"unset", "", procs},
		{"zero", "0", procs},
		{"invalid", "abc", procs},
		{"env wins", "7", 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := workersFor(t, tc.env); got != tc.want {
				t.Fatalf("Workers = %d, want %d", got, tc.want)
			}
		})
	}

	t.Run("config wins", func(t *testing.T) {
		if got := NewWingTransport(WingConfig{Workers: 3}).config.Workers; got != 3 {
			t.Fatalf("Workers = %d, want 3", got)
		}
	})
	t.Run("config zero", func(t *testing.T) {
		cfg := NewWingTransport(WingConfig{}).config
		if cfg.Workers != procs || cfg.HandlerPoolSize != procs {
			t.Fatalf("Workers, HandlerPoolSize = %d, %d, want %d for both", cfg.Workers, cfg.HandlerPoolSize, procs)
		}
	})
}
