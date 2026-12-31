package kruda

import (
	"sync"
	"testing"
)

func observeReport(app *App, method, path string, ns int64) {
	if b := app.wingTiming(method, path); b != nil {
		b.observe(ns)
	}
}

func TestWingAdvisorReport(t *testing.T) {
	off := New()
	if r := off.WingAdvisor(); r.Enabled || len(r.Routes) != 0 {
		t.Fatal(r)
	}
	app := New(WithWingAdvisor())
	app.Group("/v1").Get("/users/:id", func(*Ctx) error { return nil })
	app.Compile()
	for range 160 {
		observeReport(app, "GET", "/v1/users/123", 99999)
	}
	for range 37 {
		observeReport(app, "GET", "/v1/users/private", 100000)
	}
	observeReport(app, "GET", "/v1/users/x", 1000000)
	observeReport(app, "GET", "/v1/users/y", 10000000)
	observeReport(app, "GET", "/missing/secret", 10000000)
	observeReport(app, "POST", "/v1/users/1", 10000000)
	before := app.WingAdvisor()
	if len(before.Routes) != 1 || before.Routes[0].Investigate {
		t.Fatal(before)
	}
	observeReport(app, "GET", "/v1/users/2", 10000000)
	got := app.WingAdvisor()
	want := WingRouteTiming{Method: "GET", Pattern: "/v1/users/:id", Under100us: 160, From100us: 37, From1ms: 1, From10ms: 2, TotalNanos: 160*99999 + 37*100000 + 1000000 + 20000000, Investigate: true}
	if !got.Enabled || got.Version != 1 || got.Since.IsZero() || got.AsOf.Before(got.Since) || len(got.Routes) != 1 || got.Routes[0] != want {
		t.Fatal(got)
	}
	if before.Routes[0].From10ms != 1 {
		t.Fatal("snapshot changed")
	}
	if allocs := testing.AllocsPerRun(100, func() { observeReport(app, "GET", "/v1/users/123", 50) }); allocs != 0 {
		t.Fatalf("allocations per observation = %g", allocs)
	}
}

func TestWingAdvisorConcurrentApps(t *testing.T) {
	newApp := func() *App {
		app := New(WithWingAdvisor())
		app.Get("/items", func(*Ctx) error { return nil })
		app.Compile()
		return app
	}
	a, b := newApp(), newApp()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 1000 {
				observeReport(a, "GET", "/items", 15)
			}
		})
	}
	for range 100 {
		_ = a.WingAdvisor()
	}
	wg.Wait()
	if got := a.WingAdvisor(); len(got.Routes) != 1 || got.Routes[0].Under100us != 4000 {
		t.Fatal(got)
	}
	if got := b.WingAdvisor(); len(got.Routes) != 0 {
		t.Fatal(got)
	}
}

func TestWingAdvisorCacheSwitchAndCap(t *testing.T) {
	advisorResetForTest()
	defer advisorResetForTest()
	app := New(WithWingAdvisor())
	app.Get("/a", func(*Ctx) error { return nil })
	app.Get("/b/:id", func(*Ctx) error { return nil })
	app.Compile()
	cache := advisorCache{profile: app}
	cache.observe("GET", "/a", 1, false)
	cache.observe("GET", "/missing", 1, false)
	advisorSize.Store(advisorMaxRoutes)
	for _, path := range []string{"/b/1", "/b/2", "/unknown", "/b/3", "/a"} {
		cache.observe("GET", path, 1, false)
	}
	r := app.WingAdvisor()
	if len(r.Routes) != 2 || r.Routes[0].Under100us != 2 || r.Routes[1].Under100us != 3 {
		t.Fatal(r)
	}
}

func TestWingAdvisorStaticAliases(t *testing.T) {
	app := New(WithWingAdvisor())
	handler := func(*Ctx) error { return nil }
	app.Get("/items/:id?", handler)
	app.Get("/docs/", handler)
	app.Compile()
	for _, path := range []string{"/items", "/items/123", "/docs"} {
		observeReport(app, "GET", path, 1)
	}
	got := app.WingAdvisor()
	if len(got.Routes) != 2 || got.Routes[0].Pattern != "/docs/" || got.Routes[0].Under100us != 1 || got.Routes[1].Pattern != "/items/:id?" || got.Routes[1].Under100us != 2 {
		t.Fatal(got)
	}
}
