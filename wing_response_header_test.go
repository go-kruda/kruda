//go:build linux || darwin

package kruda

import (
	"io"
	"net/http"
	"slices"
	"testing"
	"time"
)

func getRawHeaderResponse(t *testing.T, client *http.Client, url string) (*http.Response, string) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func TestRawResponseHeadersAreSent(t *testing.T) {
	static := []byte(`{"ok":false}`)
	responses := []struct {
		name, contentType, body string
		send                    func(*Ctx) error
	}{
		{"json", "application/json; charset=utf-8", `{"ok":false}`, func(c *Ctx) error { return c.JSON(Map{"ok": false}) }},
		{"text", "text/plain; charset=utf-8", "limit", func(c *Ctx) error { return c.Text("limit") }},
		{"static", "application/json; charset=utf-8", string(static), func(c *Ctx) error { return c.SendStaticJSON(static) }},
		{"bytes", "application/json; charset=utf-8", string(static), func(c *Ctx) error {
			return c.SendBytesWithTypeBytes(jsonContentType, static)
		}},
		{"html", "text/html; charset=utf-8", "<p>limit</p>", func(c *Ctx) error { return c.HTML("<p>limit</p>") }},
	}
	headers := []struct {
		name string
		set  func(*Ctx)
		want []string
	}{
		{"none", func(*Ctx) {}, nil},
		{"ctx", func(c *Ctx) { c.SetHeader("Retry-After", "5") }, []string{"5"}},
		{"set", func(c *Ctx) { c.ResponseWriter().Header().Set("Retry-After", "5") }, []string{"5"}},
		{"add", func(c *Ctx) {
			h := c.ResponseWriter().Header()
			h.Add("Retry-After", "5")
			h.Add("Retry-After", "6")
		}, []string{"5", "6"}},
		{"overflow", func(c *Ctx) {
			h := c.ResponseWriter().Header()
			for range 8 {
				h.Add("X-Padding", "x")
			}
			h.Set("Retry-After", "5")
			h.Del("X-Padding")
		}, []string{"5"}},
		{"deleted", func(c *Ctx) {
			h := c.ResponseWriter().Header()
			h.Set("Retry-After", "5")
			h.Del("Retry-After")
		}, nil},
	}

	for _, backend := range staticStreamBackends() {
		t.Run(backend.name, func(t *testing.T) {
			app := New(backend.option)
			app.Get("/ready", func(c *Ctx) error { return c.Text("ready") })
			for _, h := range headers {
				for _, r := range responses {
					app.Get("/"+h.name+"/"+r.name, func(c *Ctx) error {
						h.set(c)
						return r.send(c.Status(http.StatusTooManyRequests))
					})
				}
			}
			base := "http://" + startStaticStreamApp(t, app)
			client := &http.Client{Timeout: 4 * time.Second}
			defer client.CloseIdleConnections()

			for _, h := range headers {
				for _, r := range responses {
					t.Run(h.name+"/"+r.name, func(t *testing.T) {
						resp, body := getRawHeaderResponse(t, client, base+"/"+h.name+"/"+r.name)
						if resp.StatusCode != http.StatusTooManyRequests || body != r.body {
							t.Errorf("status=%d body=%q, want 429 %q", resp.StatusCode, body, r.body)
						}
						if got := resp.Header.Values("Content-Type"); !slices.Equal(got, []string{r.contentType}) {
							t.Errorf("Content-Type=%q, want %q", got, r.contentType)
						}
						if got := resp.Header.Values("Retry-After"); !slices.Equal(got, h.want) {
							t.Errorf("Retry-After=%q, want %q", got, h.want)
						}
					})
				}
			}
		})
	}
}

func TestRawResponseHeadersFromMiddleware(t *testing.T) {
	for _, backend := range staticStreamBackends() {
		t.Run(backend.name, func(t *testing.T) {
			app := New(backend.option)
			app.Use(func(c *Ctx) error {
				c.ResponseWriter().Header().Set("X-Before", "1")
				return c.Next()
			})
			app.Get("/ready", func(c *Ctx) error { return c.Text("ready") })
			app.Get("/unsafe", func(c *Ctx) error {
				h := c.ResponseWriter().Header()
				h.Set("Content-Length", "999")
				h.Set("X-Raw", "a\r\nInjected: yes")
				return c.JSON(Map{"ok": true})
			})
			base := "http://" + startStaticStreamApp(t, app)
			client := &http.Client{Timeout: 4 * time.Second}
			defer client.CloseIdleConnections()

			for path, want := range map[string]string{"/ready": "ready", "/unsafe": `{"ok":true}`} {
				resp, body := getRawHeaderResponse(t, client, base+path)
				if resp.StatusCode != http.StatusOK || body != want {
					t.Errorf("%s: status=%d body=%q, want 200 %q", path, resp.StatusCode, body, want)
				}
				if got := resp.Header.Get("X-Before"); got != "1" {
					t.Errorf("%s: X-Before=%q, want 1", path, got)
				}
				if resp.ContentLength != int64(len(want)) {
					t.Errorf("%s: Content-Length=%d, want %d", path, resp.ContentLength, len(want))
				}
				if got := resp.Header.Get("Injected"); got != "" {
					t.Errorf("%s: injected header %q", path, got)
				}
			}
		})
	}
}
