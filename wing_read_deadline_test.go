//go:build linux || darwin

package kruda

import (
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/go-kruda/kruda/transport"
)

// TestWingReadDeadlineWaitsForSend leaves part of the next request behind a
// reply still being sent. Wing does not read then, so the clock must not run.
func TestWingReadDeadlineWaitsForSend(t *testing.T) {
	w, eng := newTestWorker(0)
	w.readTimeout = int64(time.Second)
	c := newTestConn(42)
	c.keepAlive = true
	c.sendBuf = []byte("reply")
	c.readN = copy(c.readBuf, "GET /par")
	c.readDeadline = 100
	w.conns[c.fd] = c

	now := int64(5 * time.Second)
	w.sweepTimeouts(now)
	if len(eng.closedFds) != 0 {
		t.Fatal("read timeout cut a reply that was being sent")
	}
	c.sendN = len(c.sendBuf)
	w.sweepTimeouts(now + int64(time.Second)/2)
	if len(eng.closedFds) != 0 {
		t.Fatal("client got no time to finish the request after the send")
	}
	w.sweepTimeouts(now + 2*int64(time.Second))
	if len(eng.closedFds) != 1 {
		t.Fatal("partial request kept after the send and its timeout")
	}
}

// TestWingTimeoutsBoundPipelinedInput covers what a client can leave behind a
// complete request to hold a connection.
func TestWingTimeoutsBoundPipelinedInput(t *testing.T) {
	big := strings.Repeat("b", 16<<20)
	get := "GET /small HTTP/1.1\r\nHost: x\r\n\r\n"
	for _, tc := range []struct {
		name, payload string
		read, write   time.Duration
	}{
		{"partial header", get + "GET /par", time.Second, 0},
		{"partial body", get + "POST /p HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nabc", time.Second, 0},
		{"unread response", "GET /big HTTP/1.1\r\nHost: x\r\n\r\n" + strings.Repeat(get, 50), 0, time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr, stop := startWingServerWithConfig(t, WingConfig{
				Workers: 1, DefaultPreset: Bolt, ReadTimeout: tc.read, WriteTimeout: tc.write,
			}, transport.HandlerFunc(func(rw transport.ResponseWriter, r transport.Request) {
				if r.Path() == "/big" {
					_, _ = rw.Write([]byte(big))
					return
				}
				_, _ = rw.Write([]byte("ok"))
			}))
			defer stop()
			conn, br := framingDial(t, addr)
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
			if _, err := io.WriteString(conn, tc.payload); err != nil {
				t.Fatal(err)
			}
			var ne net.Error
			if tc.write > 0 {
				// Keep sending and reading nothing until the server's close resets us.
				for range 150 {
					time.Sleep(100 * time.Millisecond)
					if _, err := io.WriteString(conn, get); err != nil {
						if errors.As(err, &ne) && ne.Timeout() {
							break
						}
						return
					}
				}
				t.Fatal("write timeout did not cut a client that read nothing")
			}
			if _, err := io.Copy(io.Discard, br); errors.As(err, &ne) && ne.Timeout() {
				t.Fatal("connection held past its timeout")
			}
		})
	}
}

// TestWingLateRequestIsNotServed finishes a request after its read timeout but
// before the once-a-second sweep that would close it.
func TestWingLateRequestIsNotServed(t *testing.T) {
	for _, tc := range []struct {
		name, first, rest string
		timeout, pause    time.Duration
		served            bool
	}{
		{"late header", "GET / HTTP/1.1\r\nHost: x", "\r\n\r\n", 150 * time.Millisecond, 300 * time.Millisecond, false},
		{"late body", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\na", "b", 150 * time.Millisecond, 300 * time.Millisecond, false},
		{"header in time", "GET / HTTP/1.1\r\nHost: x", "\r\n\r\n", 5 * time.Second, 5 * time.Millisecond, true},
		{"body in time", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\na", "b", 5 * time.Second, 5 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			addr, stop := startWingServerWithConfig(t, WingConfig{
				Workers: 1, DefaultPreset: Bolt, ReadTimeout: tc.timeout,
			}, transport.HandlerFunc(func(rw transport.ResponseWriter, r transport.Request) {
				calls.Add(1)
				_, _ = rw.Write([]byte("ok"))
			}))
			defer stop()
			conn, br := framingDial(t, addr)
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.WriteString(conn, tc.first); err != nil {
				t.Fatal(err)
			}
			time.Sleep(tc.pause)
			_, _ = io.WriteString(conn, tc.rest) // the server may have closed already
			line, err := br.ReadString('\n')
			if served := strings.HasPrefix(line, "HTTP/1.1 200"); served != tc.served {
				t.Errorf("reply = %q (err %v), want served = %v", line, err, tc.served)
			}
			if got := calls.Load() == 1; got != tc.served {
				t.Errorf("handler ran = %v, want %v", got, tc.served)
			}
		})
	}
}

// TestWingReadTimeoutIgnoresServerDelay holds the only worker past the read
// timeout while another client sends its request, or the rest of it. That
// client was not slow.
func TestWingReadTimeoutIgnoresServerDelay(t *testing.T) {
	for _, tc := range []struct{ name, first, rest string }{
		{"whole request", "", "GET / HTTP/1.1\r\nHost: x\r\n\r\n"},
		{"split header", "GET / HTTP/1.1\r\nHost: x", "\r\n\r\n"},
		{"split body", "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\na", "b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 1)
			addr, stop := startWingServerWithConfig(t, WingConfig{
				Workers: 1, DefaultPreset: Bolt, ReadTimeout: 500 * time.Millisecond,
			}, transport.HandlerFunc(func(rw transport.ResponseWriter, r transport.Request) {
				if r.Path() == "/slow" {
					started <- struct{}{}
					time.Sleep(800 * time.Millisecond)
				}
				_, _ = rw.Write([]byte("ok"))
			}))
			defer stop()
			slow, _ := framingDial(t, addr)
			defer slow.Close()
			conn, br := framingDial(t, addr)
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.WriteString(conn, tc.first); err != nil {
				t.Fatal(err)
			}
			time.Sleep(20 * time.Millisecond) // the worker reads the first part
			if _, err := io.WriteString(slow, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			<-started
			if _, err := io.WriteString(conn, tc.rest); err != nil {
				t.Fatal(err)
			}
			if line, err := br.ReadString('\n'); !strings.HasPrefix(line, "HTTP/1.1 200") {
				t.Fatalf("reply = %q, err %v", line, err)
			}
		})
	}
}

type batchEngine struct {
	mockEngine
	wait    func(call int, events []event) int // -1 is a wait a signal ended
	clocked func(call int)                     // if set, runs once the batch clock is set
	call    int
	polling bool // this wait must not block
	full    int
}

func (e *batchEngine) Wait(events []event) (int, error) { return e.WaitFor(events, -1) }

func (e *batchEngine) WaitFor(events []event, ms int) (int, error) {
	e.call++
	e.polling = ms == 0
	n := e.wait(e.call, events)
	if n < 0 {
		return 0, syscall.EINTR
	}
	e.full = 0
	if n == len(events) {
		e.full = n
	}
	return n, nil
}

func (e *batchEngine) filled() int {
	if e.clocked != nil {
		e.clocked(e.call)
	}
	return e.full
}

// TestWingServerDelayOutlastsOneBatch checks that input which did not fit in
// the full batch after a stall still counts as sent during it.
func TestWingServerDelayOutlastsOneBatch(t *testing.T) {
	w, _ := newTestWorker(0)
	w.listenFd, w.evfd = -1, -1
	w.readTimeout = int64(time.Hour)
	const base = 1 << 20 // fds nothing in the process has
	for fd := int32(base); fd < base+200; fd++ {
		w.conns[fd] = newTestConn(fd)
	}
	c := w.conns[base]
	var stop atomic.Bool
	w.eng = &batchEngine{wait: func(call int, events []event) int {
		switch call {
		case 2: // a handler held the worker past the deadline
			c.readDeadline = w.now + 1
			w.busyUntil = w.now + 2
			time.Sleep(time.Millisecond)
			return len(events)
		case 3, 4:
			if w.readExpired(c) {
				t.Errorf("expired in batch %d, want the stall excused", call-1)
			}
		case 5:
			if !w.readExpired(c) {
				t.Error("still excused after a batch with room to spare")
			}
			clear(w.conns)
			stop.Store(true)
			return 0
		}
		time.Sleep(time.Millisecond)
		return 1
	}}
	w.run(&stop)
}

type oneEventEngine struct {
	mockEngine
	ev   event
	stop *atomic.Bool
}

func (e *oneEventEngine) Wait(events []event) (int, error) {
	if e.ev.Op == 0 && e.ev.ConnPtr == nil {
		e.stop.Store(true)
		return 0, nil
	}
	events[0], e.ev = e.ev, event{}
	return 1, nil
}

// TestWingEventSlotReleasesConn checks a handled event does not keep its
// connection, and the connection's buffers, reachable once it has closed.
func TestWingEventSlotReleasesConn(t *testing.T) {
	w, _ := newTestWorker(0)
	w.listenFd, w.evfd = -1, -1
	c := newTestConn(7)
	w.conns[7] = c
	var stop atomic.Bool
	w.eng = &oneEventEngine{ev: event{Op: opClose, Fd: 7, ConnPtr: unsafe.Pointer(c)}, stop: &stop}
	w.run(&stop)
	for i := range w.events {
		if w.events[i].ConnPtr != nil {
			t.Fatalf("event slot %d still points at a closed connection", i)
		}
	}
}
