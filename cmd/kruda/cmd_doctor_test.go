package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestDoctorPerformance(t *testing.T) {
	const header = `{"version":1,"enabled":true,"since":"2026-01-01T00:00:00Z","as_of":"2026-01-01T00:01:00Z","routes":`
	report := header + `[
 {"method":"GET","pattern":"/users/:id","under_100us":160,"100us_to_1ms":38,"1ms_to_10ms":1,"at_least_10ms":1,"total_ns":30000000},
 {"method":"GET","pattern":"/rare","at_least_10ms":199},
 {"method":"POST","pattern":"/fast","under_100us":200}]}`
	cmd := newDoctorCmd()
	cmd.SetArgs([]string{"--performance"})
	cmd.SetIn(strings.NewReader(report))
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"GET /users/:id", "n=200", ">=100µs 20.0%", ">=1ms 2", ">=10ms 1", "30ms", "investigate", "insufficient samples", "below investigation threshold", "No settings were changed"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %q in %s", want, buf.String())
		}
	}
	for _, bad := range []string{"{", report + report, `{"version":2}`, `{"version":1,"enabled":false}`, header + `[{}]}`} {
		if err := explainWing(strings.NewReader(bad), &bytes.Buffer{}); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	buf.Reset()
	if err := explainWing(strings.NewReader(header+"[]}"), &buf); err != nil || !strings.Contains(buf.String(), "No recommendation") {
		t.Fatal(err, buf.String())
	}
}
