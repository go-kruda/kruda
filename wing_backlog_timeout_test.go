//go:build linux || darwin

package kruda

import (
	"bufio"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWingStallBacklogTimeouts holds the only worker past the read timeout and
// past the sweep interval while clients finish their requests in time. All of
// them are served. Clients that never finish, only trickle, or finish once the
// backlog is gone are cut, and promptly.
func TestWingStallBacklogTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt int
		wake   bool // a wake is queued ahead of the input
		procs  int  // 1 makes the Linux engine block without polling first
	}{
		{"nothing queued", 0, false, 1},
		{"exactly one batch", maxEventsPerWait, false, 1},
		{"several batches", 300, false, 0},
		{"behind a wake", 160, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.procs > 0 {
				defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(tc.procs))
			}
			stallBacklog(t, tc.prompt, tc.wake)
		})
	}
}

func stallBacklog(t *testing.T, prompt int, wake bool) {
	const timeout = time.Second
	started, resume := make(chan struct{}), make(chan struct{})
	tr := NewWingTransport(WingConfig{Workers: 1, DefaultPreset: Bolt, ReadTimeout: timeout})
	app := New(Wing())
	app.transport = tr
	app.Get("/", func(c *Ctx) error { return c.Text("ok") })
	app.Get("/slow", func(c *Ctx) error {
		if wake {
			tr.workers[0].wake()
		}
		close(started)
		<-resume
		return c.Text("ok")
	})
	app.Compile()
	addr, stop := startSmokeApp(t, app, "/")
	defer stop()
	release := sync.OnceFunc(func() { close(resume) })
	defer release() // before stop, so a failure cannot hang it

	type client struct {
		conn net.Conn
		br   *bufio.Reader
	}
	begin := time.Now()
	clients := make([]client, prompt+3)
	for i := range clients {
		conn, br := framingDial(t, addr)
		_ = conn.SetDeadline(begin.Add(20 * time.Second))
		clients[i] = client{conn, br}
		if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: x"); err != nil {
			t.Fatal(err)
		}
	}
	quiet, trickle, late := clients[prompt], clients[prompt+1], clients[prompt+2]
	time.Sleep(50 * time.Millisecond) // the worker reads the first parts
	slow, _ := framingDial(t, addr)   // only now: its read timeout runs from the accept
	if _, err := io.WriteString(slow, "GET /slow HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow handler did not start")
	}
	for _, c := range clients[:prompt] {
		if _, err := io.WriteString(c.conn, "\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
	}
	if sent := time.Since(begin); sent >= timeout {
		t.Skipf("host took %v to send within a %v timeout", sent, timeout)
	}
	if prompt > maxEventsPerWait { // else its events would end the excuse by themselves
		go func() {
			for {
				if _, err := io.WriteString(trickle.conn, "x"); err != nil {
					return
				}
				time.Sleep(50 * time.Millisecond)
			}
		}()
	}
	time.Sleep(timeout + 200*time.Millisecond) // every deadline and a sweep are due
	release()
	resumed := time.Now()

	served := 0
	for _, c := range clients[:prompt] {
		if line, _ := c.br.ReadString('\n'); strings.HasPrefix(line, "HTTP/1.1 200") {
			served++
		}
	}
	if served != prompt {
		t.Errorf("served %d of %d requests sent in time", served, prompt)
	}
	time.Sleep(100 * time.Millisecond) // the backlog is gone and the worker waits
	_, _ = io.WriteString(late.conn, "\r\n\r\n")
	for i, c := range []client{late, quiet, trickle} {
		name := []string{"late", "quiet", "trickling"}[i]
		_ = c.conn.SetReadDeadline(resumed.Add(800 * time.Millisecond)) // short of the next regular sweep
		if b, err := c.br.ReadByte(); err == nil {
			t.Errorf("%s client got %q, want its connection closed", name, b)
		} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
			t.Errorf("%s client still connected %v after the stall", name, time.Since(resumed))
		}
	}
}

// TestWingStallExcuseEndsBeforeBlocking checks the waits themselves: one that
// can block must not carry the excuse of an earlier backlog or handler, however
// short, and a poll cut off by a signal must not end that excuse.
func TestWingStallExcuseEndsBeforeBlocking(t *testing.T) {
	w, eng := newTestWorker(0)
	w.listenFd, w.evfd = -1, -1
	w.readTimeout = int64(time.Hour)
	const base = 1 << 20 // fds nothing in the process has
	for fd := int32(base); fd < base+200; fd++ {
		w.conns[fd] = newTestConn(fd)
	}
	c := newTestConn(base + 200) // not swept
	var stop atomic.Bool
	e := &batchEngine{mockEngine: *eng}
	e.wait = func(call int, events []event) int {
		if want := call == 3 || call == 4 || call == 6 || call == 7; call < 10 && e.polling != want {
			t.Errorf("wait %d polls = %v, want %v", call, e.polling, want)
		}
		time.Sleep(time.Millisecond) // the clock moves between batches
		switch call {
		case 1, 5, 8:
			return 1
		case 2: // a stall, then a full batch and nothing behind it
			for _, c := range w.conns {
				c.readN, c.readDeadline = 1, w.now+1
			}
			w.busyUntil = w.now + 2
			w.sweepAt = 0
			return len(events)
		case 3, 6:
			return -1
		case 9:
			if len(w.conns) != 0 {
				t.Errorf("%d silent clients kept once the backlog was gone", len(w.conns))
			}
			stop.Store(true)
		}
		return 0
	}
	e.clocked = func(call int) {
		switch call {
		case 4:
			if len(w.conns) != 200 {
				t.Errorf("%d of 200 connections left, want input that may still be queued excused", len(w.conns))
			}
		case 5: // a handler in this batch, over within a nanosecond
			c.readDeadline, w.busyUntil = w.now, w.now+1
		case 7:
			if w.readExpired(c) {
				t.Error("an interrupted poll ended the excuse for input that was ready")
			}
		case 8:
			if !w.readExpired(c) {
				t.Error("still excused after a wait that could block")
			}
		}
	}
	w.eng = e
	w.run(&stop)
	if e.call < 9 {
		t.Errorf("%d waits, want 9", e.call)
	}
}

// TestWingEngineReportsFullKernelBatch fills the kernel's batch with events of
// which some are not for the worker. The count it gets does not show that more
// are waiting.
func TestWingEngineReportsFullKernelBatch(t *testing.T) {
	const inputs = 2*maxEventsPerWait - 1 // with the wake, exactly two batches
	e, watch := filteredEngine(t)
	for range inputs {
		watch()
	}
	var events [maxEventsPerWait]event
	for i, want := range []int{maxEventsPerWait, maxEventsPerWait, 0} {
		n, err := e.WaitFor(events[:], 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := e.filled(); got != want {
			t.Errorf("wait %d: filled = %d with %d events for the worker, want %d", i, got, n, want)
		}
		if i == 0 && n == maxEventsPerWait {
			t.Error("nothing was filtered, so this checks nothing")
		}
	}
}

// TestWingSweepUnderBacklog sweeps after every batch, each of them full, once a
// handler has held the worker past the deadlines.
func TestWingSweepUnderBacklog(t *testing.T) {
	const conns, base = 300, 1 << 20 // fds nothing in the process has
	w, eng := newTestWorker(0)
	w.listenFd, w.evfd = -1, -1
	w.readTimeout = int64(time.Hour)
	w.writeTimeout, w.idleTimeout = int64(time.Hour), int64(time.Hour)
	add := func(fd int32) *conn {
		c := newTestConn(fd)
		w.conns[fd] = c
		return c
	}
	for i := range int32(conns - 4) {
		add(base + i)
	}
	queued := w.conns[base]
	early, late, fresh, stuck := add(base+conns-4), add(base+conns-3), add(base+conns-2), add(base+conns-1)
	closed := func(c *conn) bool { return w.conns[c.fd] != c }

	var stop atomic.Bool
	batches := &batchEngine{mockEngine: *eng}
	batches.wait = func(call int, events []event) int {
		time.Sleep(time.Millisecond) // the clock moves between batches
		if call == 1 {
			return 1
		}
		w.sweepAt = 0 // every batch from here sweeps
		switch call {
		case 2:
			// The previous batch began at w.now and its handler ends here.
			w.busyUntil = time.Now().UnixNano()
			for _, c := range w.conns {
				c.readN = 1
				c.readDeadline = w.now + 1
				c.lastActive = w.busyUntil
			}
			early.readDeadline = w.now - 1
			late.readDeadline = w.busyUntil + 1
			fresh.readN, fresh.lastActive = 0, 1 // nothing read yet, idle time over as well
			stuck.bodyNeed, stuck.lastActive = 10, 1
			stuck.sendBuf = []byte("unread reply")
			time.Sleep(time.Millisecond)
		case 3:
			if !closed(early) || !closed(late) {
				t.Errorf("closed early = %v, late = %v, want deadlines outside the stall enforced", closed(early), closed(late))
			}
			if !closed(stuck) {
				t.Error("the read backlog excused a reply the client does not read")
			}
		case 4:
			// conns events are on their way: this is the last batch any can be in.
			if closed(queued) || closed(fresh) {
				t.Errorf("closed queued = %v, fresh = %v, want input that may still be queued excused", closed(queued), closed(fresh))
			}
			if w.readExpired(queued) {
				t.Error("the request would be refused when its event arrives")
			}
		case 20:
			if len(w.conns) != 0 {
				t.Errorf("%d silent clients outlast %d full batches", len(w.conns), call-1)
			}
			clear(w.conns)
			stop.Store(true)
		}
		return len(events)
	}
	w.eng = batches
	w.run(&stop)
}
