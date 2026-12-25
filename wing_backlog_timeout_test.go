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
	"syscall"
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
	c := newTestConn(base + 200)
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
			if len(w.conns) != 1 {
				t.Errorf("%d silent clients kept once the backlog was gone", len(w.conns)-1)
			}
			clear(w.conns)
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
			c.readDeadline = w.now + int64(time.Millisecond)
			w.conns[c.fd] = c // the sweep in this batch sees it
		case 5: // the deadline passes during a handler run of a nanosecond
			w.now = c.readDeadline
			w.busyUntil = w.now + 1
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

// TestWingPollsOnlyForReadDeadlines checks which handler runs cost an extra
// poll: those that ended past a read deadline that may still be live.
func TestWingPollsOnlyForReadDeadlines(t *testing.T) {
	const min = int64(time.Minute) // far above any scheduling delay; nothing waits it out
	for _, tc := range []struct {
		name    string
		timeout int64
		before  int64 // a client's deadline, set before the sweep
		since   bool  // it is set between the sweep and the handler instead
		want    bool
	}{
		{"no partial request", 60 * min, 0, false, false},
		{"deadline after the handler", 60 * min, 55 * min, false, false},
		{"deadline during the handler", 60 * min, 40 * min, false, true},
		{"deadline set since the sweep", 30 * min, 0, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, eng := newTestWorker(0)
			w.listenFd, w.evfd = -1, -1
			w.readTimeout = tc.timeout
			c := newTestConn(1 << 20)
			w.conns[c.fd] = c
			var stop atomic.Bool
			e := &batchEngine{mockEngine: *eng}
			e.wait = func(call int, _ []event) int {
				if call == 3 {
					if e.polling != tc.want {
						t.Errorf("wait after the handler polls = %v, want %v", e.polling, tc.want)
					}
					clear(w.conns)
					stop.Store(true)
				}
				return 1
			}
			e.clocked = func(call int) {
				switch call {
				case 1:
					w.sweepAt, w.readFloor = 0, 0 // the sweep must raise an old bound
					if tc.before > 0 {
						c.readDeadline = w.now + tc.before
					}
				case 2:
					if tc.since {
						w.setReadDeadline(c, w.now)
					}
					w.busyUntil = w.now + 50*min
				}
			}
			w.eng = e
			w.run(&stop)
		})
	}
}

// TestWingEarlierReadDeadlinePolls sets a deadline an hour before what the last
// sweep could expect, as after a wall-clock step back, on each path that sets
// one. A handler that runs past it still costs a poll.
func TestWingEarlierReadDeadlinePolls(t *testing.T) {
	const half = "GET / HTTP/1.1\r\nHost"
	for name, set := range map[string]func(w *worker, c *conn){
		"accept": func(w *worker, c *conn) {
			delete(w.conns, c.fd)
			w.handleAccept(event{Op: opAccept, Res: c.fd, Flags: cqeFMore})
		},
		"partial request": func(w *worker, c *conn) {
			c.readDrained = true
			c.readN = copy(c.readBuf, half)
			w.tryParse(c)
		},
		"after a send": func(w *worker, c *conn) {
			c.readDeadline = w.now + int64(2*time.Hour)
			c.sendBuf, c.keepAlive = []byte("reply"), true
			w.directSend(c)
		},
		"sweep during a send": func(w *worker, c *conn) {
			c.readDeadline = w.now + int64(2*time.Hour)
			c.sendBuf = []byte("reply")
			w.sweepTimeouts(w.now)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer syscall.Close(fds[0])
			defer syscall.Close(fds[1])
			if err := syscall.SetNonblock(fds[0], true); err != nil {
				t.Fatal(err)
			}
			w, eng := newTestWorker(0)
			w.listenFd, w.evfd = -1, -1
			w.config.ReadBufSize = 4096
			w.readTimeout = int64(30 * time.Minute)
			c := newTestConn(int32(fds[0]))
			c.readBuf = make([]byte, 4096)
			w.conns[c.fd] = c
			var stop atomic.Bool
			e := &batchEngine{mockEngine: *eng}
			e.wait = func(call int, _ []event) int {
				if call == 3 {
					if !e.polling {
						t.Error("no poll after a handler that ran past a read deadline")
					}
					clear(w.conns)
					stop.Store(true)
				}
				return 1
			}
			e.clocked = func(call int) {
				switch call {
				case 1: // this batch sweeps, with the clock an hour ahead
					w.now += int64(time.Hour)
					w.sweepAt = 0
				case 2:
					set(w, c)
					got := w.conns[c.fd]
					if got == nil || got.readDeadline < w.now || got.readDeadline > w.now+int64(40*time.Minute) {
						t.Fatalf("connection %+v, want a read deadline about 30 minutes ahead", got)
					}
					w.busyUntil = w.now + int64(50*time.Minute)
				}
			}
			w.eng = e
			w.run(&stop)
		})
	}
}

// deadlineEngine checks before every wait that can block that no live read
// deadline passed during a handler of the last batch. That client's next input
// would be excused however late it came.
type deadlineEngine struct {
	engine
	t            *testing.T
	w            *worker
	polls, waits atomic.Int64
}

func (e *deadlineEngine) setWaitTimeout(ms int) {
	e.engine.(interface{ setWaitTimeout(ms int) }).setWaitTimeout(ms)
}

func (e *deadlineEngine) WaitFor(events []event, ms int) (int, error) {
	if ms == 0 {
		e.polls.Add(1)
	}
	return e.engine.WaitFor(events, ms)
}

func (e *deadlineEngine) Wait(events []event) (int, error) {
	e.waits.Add(1)
	for _, c := range e.w.conns {
		if d := c.readDeadline; d > 0 && c.lingerUntil == 0 && d >= e.w.now && d < e.w.busyUntil {
			e.t.Errorf("fd %d: may block although its read deadline passed %v into a handler run", c.fd, time.Duration(d-e.w.now))
		}
	}
	return e.engine.Wait(events)
}

// TestWingPollsForEveryLiveReadDeadline runs handlers longer than the read
// timeout among partial requests of every kind, across several sweeps.
func TestWingPollsForEveryLiveReadDeadline(t *testing.T) {
	const timeout = 40 * time.Millisecond
	tr := NewWingTransport(WingConfig{Workers: 1, DefaultPreset: Bolt, ReadTimeout: timeout})
	app := New(Wing())
	app.transport = tr
	e := &deadlineEngine{t: t}
	installed := make(chan struct{})
	app.Get("/install", func(c *Ctx) error { // on the worker's goroutine
		e.w = tr.workers[0]
		e.engine, e.w.eng = e.w.eng, e
		close(installed)
		return c.Text("ok")
	})
	app.Get("/ready", func(c *Ctx) error { return c.Text("ok") })
	app.Get("/", func(c *Ctx) error { return c.Text("ok") })
	app.Get("/pool", func(c *Ctx) error { return c.Text("ok") }, Arrow)
	app.Post("/", func(c *Ctx) error { return c.Text("ok") })
	app.Get("/slow", func(c *Ctx) error {
		time.Sleep(timeout + 10*time.Millisecond)
		return c.Text("ok")
	})
	app.Compile()
	addr, stop := startSmokeApp(t, app, "/ready")
	defer stop()

	const get, half = "GET / HTTP/1.1\r\nHost: x\r\n\r\n", "GET / HTTP/1.1\r\nHost"
	end := time.Now().Add(2500 * time.Millisecond)
	client := func(parts ...string) { // sends the parts 15 ms apart, then closes
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return
		}
		defer conn.Close()
		for _, p := range parts {
			if _, err := io.WriteString(conn, p); err != nil {
				return // cut by the read timeout
			}
			time.Sleep(15 * time.Millisecond)
		}
	}
	client("GET /install HTTP/1.1\r\nHost: x\r\n\r\n")
	select {
	case <-installed:
	case <-time.After(5 * time.Second):
		t.Fatal("the engine check was not installed")
	}
	var wg sync.WaitGroup
	for _, parts := range [][]string{
		{"GET /slow HTTP/1.1\r\nHost: x\r\n\r\n", "", "", "", "", ""}, // a gap follows each run
		{get, get, get},                    // reused, then idle
		{half, ": x\r\n\r\n", get},         // finished late
		{half, ""},                         // closed unfinished
		{get + half, ": x\r\n\r\n" + half}, // pipelined, then partial again
		{"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 9\r\n\r\nab", "cde", "fghi" + half, ": x\r\n\r\n"},
		{"POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 9\r\n\r\n", "a", "", "", ""}, // body never ends
		{"GET /pool HTTP/1.1\r\nHost: x\r\n\r\n" + half, ": x\r\n\r\n"},
		{"", "", "", "", ""}, // silent
	} {
		wg.Go(func() {
			for time.Now().Before(end) {
				client(parts...)
			}
		})
	}
	wg.Wait()
	if e.polls.Load() == 0 || e.waits.Load() == 0 {
		t.Errorf("%d polls and %d other waits, want both", e.polls.Load(), e.waits.Load())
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
