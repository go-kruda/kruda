//go:build linux || darwin

package kruda

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBodyLimitAcrossTransports(t *testing.T) {
	const limit = 1024
	const prefix = "--kruda\r\nContent-Disposition: form-data; name=\"file\"; filename=\"x.txt\"\r\n\r\n"
	const suffix = "\r\n--kruda--\r\n"
	const multipart = "multipart/form-data; boundary=kruda"
	form := func(n int) string { return prefix + strings.Repeat("x", n-len(prefix)-len(suffix)) + suffix }
	jsonBody := func(n int) string { return `{"x":"` + strings.Repeat("x", n-len(`{"x":""}`)) + `"}` }
	type upload struct {
		File *FileUpload `form:"file"`
	}
	type input struct {
		X string `json:"x"`
	}
	run := func(t *testing.T, option Option) {
		app := New(option, WithBodyLimit(limit))
		app.Get("/ready", func(c *Ctx) error { return c.Text("ready") })
		Post[upload, int](app, "/upload", func(c *C[upload]) (*int, error) {
			if c.In.File == nil {
				return nil, BadRequest("missing file")
			}
			size := int(c.In.File.Size)
			return &size, nil
		})
		Post[input, int](app, "/json", func(c *C[input]) (*int, error) {
			size := len(c.In.X)
			return &size, nil
		})
		base := "http://" + startStaticStreamApp(t, app)
		client := &http.Client{Timeout: 3 * time.Second}
		defer client.CloseIdleConnections()
		for _, tc := range []struct {
			name, path, contentType, body string
			want                          int
		}{
			{"multipart at limit", "/upload", multipart, form(limit), 200},
			{"multipart over limit", "/upload", multipart, form(limit + 1), 413},
			{"malformed multipart", "/upload", multipart, "broken", 400},
			{"JSON at limit", "/json", "application/json", jsonBody(limit), 200},
			{"JSON over limit", "/json", "application/json", jsonBody(limit + 1), 413},
			{"malformed JSON", "/json", "application/json", "{", 400},
		} {
			check := func(t *testing.T, reader io.Reader, want int) {
				t.Helper()
				resp, err := client.Post(base+tc.path, tc.contentType, reader)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				if resp.StatusCode != want {
					t.Fatalf("%d bytes: got %d %q, want %d", len(tc.body), resp.StatusCode, body, want)
				}
				if want == http.StatusOK {
					size := limit - len(`{"x":""}`)
					if tc.path == "/upload" {
						size = limit - len(prefix) - len(suffix)
					}
					if string(body) != strconv.Itoa(size) {
						t.Errorf("handler read %s bytes, want %d", body, size)
					}
				}
			}
			t.Run(tc.name, func(t *testing.T) { check(t, strings.NewReader(tc.body), tc.want) })
			t.Run("chunked "+tc.name, func(t *testing.T) {
				want := tc.want
				if _, wing := app.transport.(*Transport); wing {
					want = http.StatusNotImplemented
				}
				check(t, io.NopCloser(strings.NewReader(tc.body)), want)
			})
		}
	}
	t.Run("wing", func(t *testing.T) { run(t, Wing()) })
	for _, backend := range staticStreamBackends() {
		t.Run(backend.name, func(t *testing.T) { run(t, backend.option) })
	}
}
