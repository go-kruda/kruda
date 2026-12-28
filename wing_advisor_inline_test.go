//go:build linux || darwin

package kruda

import (
	"io"
	"net/http"
	"testing"
	"time"
)

func TestWingAdvisorReportsOnlyInline(t *testing.T) {
	app := New(WithTransport(NewWingTransport(WingConfig{Workers: 1, DefaultPreset: Bolt})), WithWingAdvisor())
	serve := func(c *Ctx) error { return c.Text("ok") }
	app.Get("/ready", serve)
	app.Get("/items/:id", serve)
	app.Get("/async", serve, DB)
	app.Compile()
	addr, stop := startSmokeApp(t, app, "/ready")
	defer stop()
	client := http.Client{Timeout: 3 * time.Second}
	defer client.CloseIdleConnections()
	for _, path := range []string{"/items/secret?token=123", "/async"} {
		r, err := client.Get("http://" + addr + path)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil || r.StatusCode != 200 || string(body) != "ok" {
			t.Fatalf("%s: %d %q %v", path, r.StatusCode, body, err)
		}
	}
	got := app.WingAdvisor()
	if len(got.Routes) != 2 || got.Routes[0].Pattern != "/items/:id" || got.Routes[1].Pattern != "/ready" {
		t.Fatal(got)
	}
}
