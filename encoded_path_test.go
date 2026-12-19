//go:build linux || darwin

package kruda

import (
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTransportEncodedPath(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a b.txt"), []byte("file content"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, backend := range staticStreamBackends() {
		t.Run(backend.name, func(t *testing.T) {
			app := New(backend.option)
			app.Get("/ready", func(c *Ctx) error { return c.Text("ready") })
			app.Get("/item/:id", func(c *Ctx) error { return c.Text(c.Param("id") + "|" + c.Query("q")) })
			app.Static("/files", root)
			base := "http://" + startStaticStreamApp(t, app)
			client := &http.Client{Timeout: 2 * time.Second}
			defer client.CloseIdleConnections()
			for _, tc := range []struct{ path, want string }{
				{"/item/a%20b?q=x+y", "a b|x y"},
				{"/item/a+b%3Fc%23d", "a+b?c#d|"},
				{"/item/100%25", "100%|"},
				{"/item/%E0%B9%84%E0%B8%97%E0%B8%A2", "ไทย|"},
				{"/item%2Fa", "a|"},
				{"/item/a%2520b", "a%20b|"},
				{"/files/a%20b.txt", "file content"},
			} {
				resp, err := client.Get(base + tc.path)
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != http.StatusOK || string(body) != tc.want {
					t.Errorf("GET %s = %d %q, want 200 %q", tc.path, resp.StatusCode, body, tc.want)
				}
			}
		})
	}
}

func TestWingEncodedPathWithBody(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"/item/a%20b", "/item/a b"},
		{"/item/a%20b%zz", "/item/a%20b%zz"},
	} {
		data := []byte("POST " + tc.raw + " HTTP/1.1\r\nHost: h\r\nContent-Length: 1\r\n\r\nx")
		req, _, ok := parseHTTPRequestFast(data, noLimits)
		if !ok {
			t.Fatalf("could not parse %q", tc.raw)
		}
		finalizeRequestPath(req, Preset{})
		clear(data)
		if got := req.Path(); got != tc.want {
			t.Errorf("Path() after buffer reuse = %q, want %q", got, tc.want)
		}
		releaseRequest(req)
	}
}

func TestWingEncodedPathWithTraversalChecks(t *testing.T) {
	app := New(Wing(), WithPathTraversal())
	app.Get("/ready", func(c *Ctx) error { return c.Text("ready") })
	app.Get("/item/:id", func(c *Ctx) error { return c.Text(c.Path()) })
	base := "http://" + startStaticStreamApp(t, app)
	requireSmokeGet(t, base+"/item/%2Fa", "/item/a")
}

func FuzzWingEncodedPath(f *testing.F) {
	for _, path := range []string{
		"/%", "/%a", "/%00", "/%2f%3F+", "/item/%FF", "/a%20b%zz", "/%E0%B9%84", "/%2520",
		"/%41" + strings.Repeat("x", 124), "/%41" + strings.Repeat("x", 125),
	} {
		f.Add(path)
	}
	f.Fuzz(func(t *testing.T, path string) {
		first := strings.IndexByte(path, '%')
		if first < 0 {
			return
		}
		want, err := url.PathUnescape(path)
		got, ok := decodeWingPath(path, first)
		if ok != (err == nil) || (ok && got != want) {
			t.Fatalf("decodeWingPath(%q) = %q, %t; PathUnescape = %q, %v", path, got, ok, want, err)
		}
	})
}
