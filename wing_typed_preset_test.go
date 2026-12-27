//go:build linux || darwin

package kruda

import (
	"reflect"
	"slices"
	"testing"
)

func TestTypedRoutesApplyWingPreset(t *testing.T) {
	type in struct{}
	type out struct{}
	h := func(*C[in]) (*out, error) { return &out{}, nil }
	hx := func(*C[in]) *out { return &out{} }

	tr := NewWingTransport(WingConfig{Workers: 1, DefaultPreset: Bolt})
	app := New(WithTransport(tr))
	g := app.Group("/api")

	entries := []struct {
		name, method, prefix string
		register             func(path string, opts ...RouteOption)
	}{
		{"get", "GET", "", func(p string, o ...RouteOption) { Get(app, p, h, o...) }},
		{"post", "POST", "", func(p string, o ...RouteOption) { Post(app, p, h, o...) }},
		{"put", "PUT", "", func(p string, o ...RouteOption) { Put(app, p, h, o...) }},
		{"delete", "DELETE", "", func(p string, o ...RouteOption) { Delete(app, p, h, o...) }},
		{"patch", "PATCH", "", func(p string, o ...RouteOption) { Patch(app, p, h, o...) }},
		{"getx", "GET", "", func(p string, o ...RouteOption) { GetX(app, p, hx, o...) }},
		{"postx", "POST", "", func(p string, o ...RouteOption) { PostX(app, p, hx, o...) }},
		{"putx", "PUT", "", func(p string, o ...RouteOption) { PutX(app, p, hx, o...) }},
		{"deletex", "DELETE", "", func(p string, o ...RouteOption) { DeleteX(app, p, hx, o...) }},
		{"patchx", "PATCH", "", func(p string, o ...RouteOption) { PatchX(app, p, hx, o...) }},
		{"groupget", "GET", "/api", func(p string, o ...RouteOption) { GroupGet(g, p, h, o...) }},
		{"grouppost", "POST", "/api", func(p string, o ...RouteOption) { GroupPost(g, p, h, o...) }},
		{"groupput", "PUT", "/api", func(p string, o ...RouteOption) { GroupPut(g, p, h, o...) }},
		{"groupdelete", "DELETE", "/api", func(p string, o ...RouteOption) { GroupDelete(g, p, h, o...) }},
		{"grouppatch", "PATCH", "/api", func(p string, o ...RouteOption) { GroupPatch(g, p, h, o...) }},
	}

	desc := WithDescription("typed route")
	tags := WithTags("users")
	security := WithOpenAPISecurity("bearer")
	cases := []struct {
		name     string
		opts     []RouteOption
		want     Preset
		metadata bool
	}{
		{name: "default", want: Bolt},
		{name: "metadata", opts: []RouteOption{desc, tags, security}, want: Bolt, metadata: true},
		{name: "preset", opts: []RouteOption{DB}, want: DB},
		{name: "mixed", opts: []RouteOption{desc, Arrow, tags, security}, want: Arrow, metadata: true},
		{name: "last", opts: []RouteOption{Arrow, DB}, want: DB},
	}

	for _, e := range entries {
		for _, c := range cases {
			e.register("/"+e.name+"/"+c.name, c.opts...)
		}
	}
	app.Compile()

	table := NewPresetTable(tr.config.Presets, tr.config.DefaultPreset)
	configs := make(map[string]routeConfig)
	for _, info := range app.routeInfos {
		configs[info.method+" "+info.path] = info.config
	}

	for _, e := range entries {
		for _, c := range cases {
			t.Run(e.name+"/"+c.name, func(t *testing.T) {
				path := e.prefix + "/" + e.name + "/" + c.name
				if got := table.Lookup(e.method, path).Dispatch; got != c.want.Dispatch {
					t.Errorf("%s %s dispatch = %v, want %v", e.method, path, got, c.want.Dispatch)
				}
				if !c.metadata {
					return
				}
				rc := configs[e.method+" "+path]
				if rc.description != "typed route" || !slices.Equal(rc.tags, []string{"users"}) ||
					len(rc.security) != 1 || rc.inType != reflect.TypeFor[in]() {
					t.Errorf("%s %s metadata = %+v", e.method, path, rc)
				}
			})
		}
	}
}
