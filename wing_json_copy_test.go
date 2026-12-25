//go:build linux || darwin

package kruda

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/go-kruda/kruda/transport"
)

const wingJSONType = "application/json; charset=utf-8"

// TestWingLargeJSONOwnership pipelines responses built in one buffer that every
// handler overwrites as soon as its Send call returns, around the size past
// which pooled response buffers are dropped.
func TestWingLargeJSONOwnership(t *testing.T) {
	sends := map[string]func(c *Ctx, data []byte) error{
		"type":       func(c *Ctx, d []byte) error { return c.SendBytesWithType(wingJSONType, d) },
		"type-bytes": func(c *Ctx, d []byte) error { return c.SendBytesWithTypeBytes([]byte(wingJSONType), d) },
	}
	for name, preset := range map[string]Preset{
		"inline": Bolt, "pool": Arrow, "spawn": {Dispatch: Spawn}, "takeover": Spear,
	} {
		t.Run(name, func(t *testing.T) {
			app := New(Wing())
			app.transport = NewWingTransport(WingConfig{Workers: 1, DefaultPreset: preset, HandlerPoolSize: 1})
			app.Get("/ready", func(c *Ctx) error { return c.Text("ok") })
			for path, send := range sends {
				buf := make([]byte, 256<<10) // requests on one connection run one at a time
				h := func(c *Ctx) error {
					n, _ := strconv.Atoi(c.Param("n"))
					data := buf[:n]
					for i := range data {
						data[i] = c.Param("fill")[0]
					}
					err := send(c.Status(201), data)
					for i := range buf {
						buf[i] = '!'
					}
					if c.Param("fill") == "w" {
						_, _ = c.ResponseWriter().Write([]byte("tail"))
					}
					return err
				}
				app.Get("/"+path+"/:n/:fill", h)
				app.Head("/"+path+"/:n/:fill", h)
			}
			app.Compile()
			addr, stop := startSmokeApp(t, app, "/ready")
			defer stop()

			for path := range sends {
				conn, err := net.DialTimeout("tcp", addr, time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
				type call struct {
					method, fill string
					size         int
				}
				var calls []call
				var wire bytes.Buffer
				for _, size := range []int{65536, 65537, 17, 256 << 10, 65537, 0} {
					for _, c := range []call{{"GET", "a", size}, {"HEAD", "b", size}, {"GET", "w", size}, {"GET", "c", size}} {
						calls = append(calls, c)
						wire.WriteString(c.method + " /" + path + "/" + strconv.Itoa(size) + "/" + c.fill + " HTTP/1.1\r\nHost: x\r\n\r\n")
					}
				}
				go func() { _, _ = conn.Write(wire.Bytes()) }()
				br := bufio.NewReader(conn)
				for i, c := range calls {
					resp, err := http.ReadResponse(br, &http.Request{Method: c.method})
					if err != nil {
						t.Fatalf("%s response %d %+v: %v", path, i, c, err)
					}
					body, err := io.ReadAll(resp.Body)
					resp.Body.Close()
					want := bytes.Repeat([]byte(c.fill), c.size)
					if c.fill == "w" {
						want = append(want, "tail"...)
					}
					if resp.ContentLength != int64(len(want)) || resp.StatusCode != 201 || resp.Header.Get("Content-Type") != wingJSONType {
						t.Fatalf("%s response %d %+v: status %d, headers %v", path, i, c, resp.StatusCode, resp.Header)
					}
					if c.method == "HEAD" {
						want = nil
					}
					if err != nil || !bytes.Equal(body, want) {
						t.Fatalf("%s response %d %+v: %d body bytes (err %v) are not the ones sent", path, i, c, len(body), err)
					}
				}
			}
		})
	}
}

// TestWingLargeJSONCopyAllocation bounds what one copied response allocates:
// nothing the size of the body on a kept-alive inline connection, and only the
// buffer handed to the event loop otherwise.
func TestWingLargeJSONCopyAllocation(t *testing.T) {
	null, err := os.OpenFile("/dev/null", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	perOp := func(f func()) uint64 {
		const runs = 50
		f()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for range runs {
			f()
		}
		runtime.ReadMemStats(&after)
		return (after.TotalAlloc - before.TotalAlloc) / runs
	}
	for _, size := range []int{65536, 65537, 256 << 10} {
		data := bytes.Repeat([]byte("1"), size)
		w, _ := newTestWorker(0)
		w.presets = NewPresetTable(nil, Bolt)
		w.handler = transport.HandlerFunc(func(rw transport.ResponseWriter, _ transport.Request) {
			(&Ctx{writer: rw, status: 200}).tryJSONResponderCopy(data)
		})
		c := newTestConn(int32(null.Fd()))
		w.conns[c.fd] = c
		if got := perOp(func() {
			c.readN = copy(c.readBuf, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			w.tryParse(c)
		}); got > 16<<10 {
			t.Errorf("inline %d: %d bytes allocated per response", size, got)
		}
		if got := perOp(func() {
			r := acquireResponse()
			(&Ctx{writer: r, status: 200}).tryJSONResponderCopy(data)
			_ = r.buildZeroCopy()
			releaseResponse(r)
		}); got > uint64(size)*3/2 {
			t.Errorf("async %d: %d bytes allocated per response, want one buffer", size, got)
		}
	}
}

// TestWingJSONCopyLayout compares a copied body with the same response built
// from a borrowed one, behind queued output, after what can still follow it.
func TestWingJSONCopyLayout(t *testing.T) {
	// Longest status line first, so the header can both grow and shrink.
	for _, status := range []int{431, 200} {
		for name, after := range map[string]func(r *wingResponse){
			"nothing":        func(*wingResponse) {},
			"longer status":  func(r *wingResponse) { r.WriteHeader(431) },
			"shorter status": func(r *wingResponse) { r.WriteHeader(200) },
			"no body status": func(r *wingResponse) { r.WriteHeader(204) },
			"custom status":  func(r *wingResponse) { r.WriteHeader(799) },
			"writes": func(r *wingResponse) {
				_, _ = r.Write([]byte("tail"))
				_, _ = r.Write([]byte("more"))
			},
			"panic reply": func(r *wingResponse) {
				r.WriteHeader(500)
				_, _ = r.Write([]byte("Internal Server Error\n"))
			},
			"second body": func(r *wingResponse) { r.setJSONCopy(201, []byte(`"second"`)) },
			"static body": func(r *wingResponse) { r.SetJSON(201, []byte(`"static"`)) },
		} {
			for _, size := range []int{0, 1, 99, 2049, 65536, 65537} {
				for _, head := range []bool{false, true} {
					for _, queued := range []string{"", "queued reply"} {
						data := bytes.Repeat([]byte("1"), size)
						want := acquireResponse()
						want.headRequest = head
						want.SetJSON(status, bytes.Clone(data))
						after(want)
						wantWire := string(want.appendJSONTo([]byte(queued)))

						got := acquireResponse()
						got.headRequest = head
						got.out = append(make([]byte, 0, 128<<10), queued...) // spare room, as a kept connection has
						got.setJSONCopy(status, data)
						clear(data) // the caller's again
						after(got)
						gotWire := string(got.appendJSONTo(got.out))
						if queued == "" { // the async path detaches a buffer of its own
							releaseResponse(got)
							got = acquireResponse()
							got.headRequest = head
							data = bytes.Repeat([]byte("1"), size)
							got.setJSONCopy(status, data)
							clear(data)
							after(got)
							if async := string(got.buildZeroCopy()); dateless(async) != dateless(wantWire) {
								t.Errorf("%d, %s, size %d, head %v: async response differs", status, name, size, head)
							}
						}
						if dateless(gotWire) != dateless(wantWire) {
							t.Errorf("%d, %s, size %d, head %v, queued %q: response differs", status, name, size, head, queued)
						}
						releaseResponse(want)
						releaseResponse(got)
					}
				}
			}
		}
	}
}

// dateless drops the Date value, which can tick between two builds.
func dateless(wire string) string {
	head, rest, ok := strings.Cut(wire, "Date: ")
	if !ok || len(rest) < 29 {
		return wire
	}
	return head + rest[29:]
}

// TestWingFirstJSONReplyStaysPending holds the first reply of many new
// connections unsent. A reply sharing its buffer with a pooled response would
// be overwritten by the next connection's.
func TestWingFirstJSONReplyStaysPending(t *testing.T) {
	const conns = 32
	w, _ := newTestWorker(0)
	w.presets = NewPresetTable(nil, Bolt)
	w.handler = transport.HandlerFunc(func(rw transport.ResponseWriter, r transport.Request) {
		(&Ctx{writer: rw, status: 200}).tryJSONResponderCopy([]byte(r.Path()))
	})
	respPool.Put(&wingResponse{buf: make([]byte, 0, 2048)}) // whatever earlier tests left in the pool

	peers := make([]net.Conn, conns)
	fds := make([]int32, conns)
	filled := make([]int64, conns)
	for i := range conns {
		server, client := newSocketpairFiles(t)
		defer server.Close()
		peer, err := net.FileConn(client)
		client.Close()
		if err != nil {
			t.Fatal(err)
		}
		defer peer.Close()
		_ = peer.SetDeadline(time.Now().Add(10 * time.Second))
		c := newTestConn(int32(server.Fd()))
		peers[i], fds[i] = peer, c.fd
		if err := syscall.SetNonblock(int(c.fd), true); err != nil {
			t.Fatal(err)
		}
		for chunk := 4096; chunk > 0; { // until not even one byte fits
			n, e := rawWrite(c.fd, make([]byte, chunk))
			if e != 0 {
				chunk /= 2
				continue
			}
			filled[i] += int64(n)
		}
		w.conns[c.fd] = c
		c.readN = copy(c.readBuf, "GET /"+strconv.Itoa(i)+" HTTP/1.1\r\nHost: x\r\n\r\n")
		w.tryParse(c)
		if !c.sending() {
			t.Fatal("the reply was sent, so this checks nothing")
		}
	}
	for i, peer := range peers {
		if _, err := io.CopyN(io.Discard, peer, filled[i]); err != nil {
			t.Fatal(err)
		}
		w.handleSend(event{Op: opSend, Fd: fds[i]})
		resp, err := http.ReadResponse(bufio.NewReader(peer), nil)
		if err != nil {
			t.Fatal(err)
		}
		if body, _ := io.ReadAll(resp.Body); string(body) != "/"+strconv.Itoa(i) {
			t.Errorf("connection %d got %q", i, body)
		}
	}
}

// TestWingFirstJSONReplies serves the first small replies of many concurrent
// connections in every dispatch mode, for the race detector to watch as well.
func TestWingFirstJSONReplies(t *testing.T) {
	for name, preset := range map[string]Preset{
		"inline": Bolt, "pool": Arrow, "spawn": {Dispatch: Spawn}, "takeover": Spear,
	} {
		t.Run(name, func(t *testing.T) {
			addr, stop := startWingServerWithConfig(t, WingConfig{Workers: 2, DefaultPreset: preset, HandlerPoolSize: 32},
				transport.HandlerFunc(func(rw transport.ResponseWriter, r transport.Request) {
					data := []byte(r.Path())
					(&Ctx{writer: rw, status: 200}).tryJSONResponderCopy(data)
					clear(data)
				}))
			defer stop()
			var wg sync.WaitGroup
			for g := range 8 {
				wg.Go(func() {
					for i := range 20 {
						conn, err := net.Dial("tcp", addr)
						if err != nil {
							t.Error(err)
							return
						}
						_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
						br := bufio.NewReader(conn)
						for n := range 2 {
							path := "/" + strconv.Itoa(g) + "/" + strconv.Itoa(i) + "/" + strconv.Itoa(n)
							_, _ = io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n")
							resp, err := http.ReadResponse(br, nil)
							if err != nil {
								t.Error(err)
								break
							}
							if body, _ := io.ReadAll(resp.Body); string(body) != path {
								t.Errorf("got %q, want %q", body, path)
							}
						}
						conn.Close()
					}
				})
			}
			wg.Wait()
		})
	}
}
