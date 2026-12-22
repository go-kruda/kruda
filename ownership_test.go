//go:build linux || darwin

package kruda

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func ownershipCall(t *testing.T, conn net.Conn, br *bufio.Reader, method, path string) string {
	t.Helper()
	if _, err := fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\n\r\n", method, path); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("%s %s: status %d, err %v", method, path, resp.StatusCode, err)
	}
	return string(body)
}

// TestBufferOwnership checks, over one keep-alive connection per transport,
// that strings a handler keeps do not change with the next request, that Send*
// is done with the caller's buffer when it returns, and that a static body is
// never written to.
func TestBufferOwnership(t *testing.T) {
	for name, opts := range map[string][]Option{
		"fasthttp": {FastHTTP()},
		"nethttp":  {NetHTTP()},
		"wing":     {Wing()},
	} {
		t.Run(name, func(t *testing.T) {
			app := New(opts...)
			if name == "wing" {
				app.transport = NewWingTransport(WingConfig{Workers: 1, DefaultPreset: Bolt})
			}
			app.Get("/ready", func(c *Ctx) error { return c.Text("ok") })

			type input struct {
				ID string `param:"id"`
			}
			kept := make(chan [4]string, 2)
			Get[input, input](app, "/users/:id", func(c *C[input]) (*input, error) {
				kept <- [4]string{c.Method(), c.Path(), c.Param("id"), c.In.ID}
				return &c.In, nil
			})

			const ct = "application/json; charset=utf-8"
			sends := map[string]func(c *Ctx, data []byte) error{
				"/bytes":      func(c *Ctx, d []byte) error { return c.SendBytes(d) },
				"/type":       func(c *Ctx, d []byte) error { return c.SendBytesWithType(ct, d) },
				"/type-bytes": func(c *Ctx, d []byte) error { return c.SendBytesWithTypeBytes([]byte(ct), d) },
			}
			for path, send := range sends {
				app.Get(path, func(c *Ctx) error {
					data := []byte(`"first"`)
					err := send(c, data)
					copy(data, `"other"`) // as the next user of a pooled buffer would
					return err
				})
			}
			static := []byte(`"first"`)
			app.Get("/static", func(c *Ctx) error { return c.SendStaticJSON(static) })
			app.Get("/write", func(c *Ctx) error { return c.SendBytes([]byte(`"other"`)) })

			app.Compile()
			addr, stop := startSmokeApp(t, app, "/ready")
			defer stop()
			conn, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
			br := bufio.NewReader(conn)

			ownershipCall(t, conn, br, "GET", "/users/alice")
			ownershipCall(t, conn, br, "GET", "/users/other")
			if got, want := <-kept, [4]string{"GET", "/users/alice", "alice", "alice"}; got != want {
				t.Errorf("strings kept from the first request = %q, want %q", got, want)
			}

			for path := range sends {
				if got := ownershipCall(t, conn, br, "GET", path); got != `"first"` {
					t.Errorf("%s sent %s, want the bytes passed to it", path, got)
				}
			}
			for range 32 { // enough for the pool to hand the same response back
				if got := ownershipCall(t, conn, br, "GET", "/static"); got != `"first"` {
					t.Fatalf("static body = %s, want \"first\"", got)
				}
				ownershipCall(t, conn, br, "GET", "/write")
			}
		})
	}
}

// TestWingWriteAfterSetJSONLeavesSourceAlone passes a slice with spare
// capacity, which an append to the borrowed body would write into.
func TestWingWriteAfterSetJSONLeavesSourceAlone(t *testing.T) {
	array := []byte("1234")
	r := acquireResponse()
	r.SetJSON(200, array[:2])
	_, _ = r.Write([]byte("x"))
	_, _ = r.Write([]byte("y"))
	if string(array) != "1234" {
		t.Errorf("source array = %q, want it unchanged", array)
	}
	if got := string(r.buildZeroCopy()); !strings.HasSuffix(got, "\r\n\r\n12xy") {
		t.Errorf("response = %q, want body 12xy", got)
	}
}
