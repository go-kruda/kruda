package kruda

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestWingSinglePWaitDeadlineAndWake(t *testing.T) {
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fd, err := createEventfd()
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	e := newEngine().(*epollEngine)
	if err := e.Init(engineConfig{EventFd: fd}); err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if e.pollConn == nil {
		t.Fatal("epoll fd not registered with the runtime poller")
	}
	e.epollAdd(int32(fd), epollin|epollet)
	var events [8]event
	for _, wait := range []int{500, 0, 500} {
		e.setWaitTimeout(10)
		start := time.Now()
		n, err := e.Wait(events[:])
		if err != nil || n != 0 || time.Since(start) < 10*time.Millisecond {
			t.Fatalf("deadline: n=%d err=%v elapsed=%v", n, err, time.Since(start))
		}
		e.setWaitTimeout(wait)
		done := make(chan struct{})
		go func() {
			time.Sleep(time.Millisecond)
			e.PostWake()
			close(done)
		}()
		n, err = e.Wait(events[:])
		<-done
		if err != nil || n != 1 || events[0].Op != opWake {
			t.Fatalf("wake: n=%d err=%v event=%v", n, err, events[0])
		}
	}
}

// TestWingIdleWorkersFreeTheirPs blocks an engine on every P. Other goroutines
// must not wait for the runtime to preempt one of them each time they wake,
// which takes 10 ms or more.
func TestWingIdleWorkersFreeTheirPs(t *testing.T) {
	const procs, sleeps = 2, 60
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(procs))
	var stop atomic.Bool
	var wg sync.WaitGroup
	var engines []*epollEngine
	defer func() {
		stop.Store(true)
		for _, e := range engines {
			e.PostWake()
		}
		wg.Wait()
		for _, e := range engines {
			e.Close()
			syscall.Close(e.evfd)
		}
	}()
	for range procs {
		fd, err := createEventfd()
		if err != nil {
			t.Fatal(err)
		}
		e := newEngine().(*epollEngine)
		if err := e.Init(engineConfig{EventFd: fd}); err != nil {
			t.Fatal(err)
		}
		e.epollAdd(int32(fd), epollin|epollet)
		wg.Go(func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			var events [8]event
			for !stop.Load() {
				_, _ = e.Wait(events[:])
			}
		})
		engines = append(engines, e)
	}
	time.Sleep(50 * time.Millisecond) // both block
	var late []time.Duration
	for range sleeps {
		start := time.Now()
		time.Sleep(time.Millisecond)
		late = append(late, time.Since(start)-time.Millisecond)
	}
	slices.Sort(late)
	if median := late[sleeps/2]; median > 5*time.Millisecond {
		t.Errorf("a 1 ms sleep woke %v late at the median (worst %v)", median, late[sleeps-1])
	}
}

// Wake events keep the worker busy. Check the counter reset at the yield
// boundary: Gosched doesn't guarantee that a particular goroutine runs next.
func TestWingBusyWorkerYields(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	fd, err := createEventfd()
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	e := newEngine().(*epollEngine)
	if err := e.Init(engineConfig{EventFd: fd, WaitTimeoutMillis: 1}); err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.epollAdd(int32(fd), epollin|epollet)
	runtime.GOMAXPROCS(1) // after Init, which would park the worker in Go's poller
	var events [8]event
	empty, wakes := 0, 0
	for i := range 3 * yieldEvery {
		if i%32 == 0 { // an event resets the count of empty polls in a row
			e.PostWake()
		}
		n, err := e.Wait(events[:])
		if err != nil && err != syscall.EINTR {
			t.Fatal(err)
		}
		if n == 0 {
			empty++
		} else {
			wakes++
		}
		if want := int32(empty % yieldEvery); e.unyielded != want {
			t.Fatalf("poll %d: unyielded = %d, want %d after %d empty polls", i, e.unyielded, want, empty)
		}
	}
	if wakes == 0 || empty < 2*yieldEvery {
		t.Fatalf("expected wake events and at least two yield intervals, got %d wakes and %d empty polls", wakes, empty)
	}
	e.asyncWork(1)
	for range 2 {
		if n, err := e.Wait(events[:]); n != 0 || (err != nil && err != syscall.EINTR) || e.unyielded != 0 {
			t.Fatalf("async poll: n=%d err=%v unyielded=%d", n, err, e.unyielded)
		}
	}
	e.asyncWork(-1)
	if n, err := e.Wait(events[:]); n != 0 || (err != nil && err != syscall.EINTR) || e.unyielded != 1 {
		t.Fatalf("after completion: n=%d err=%v unyielded=%d", n, err, e.unyielded)
	}
}

// Removing Gosched alone leaves the counter in TestWingBusyWorkerYields unchanged.
func TestWingWaitYieldsAfterReset(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "wing_engine_linux.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}

	resets := 0
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Wait" || fn.Recv == nil {
			continue
		}
		recv := fn.Recv.List[0]
		if types.ExprString(recv.Type) != "*epollEngine" || len(recv.Names) == 0 {
			continue
		}
		counter := recv.Names[0].Name + ".unyielded"
		for node := range ast.Preorder(fn.Body) {
			block, ok := node.(*ast.BlockStmt)
			if !ok {
				continue
			}
			for i, stmt := range block.List {
				reset, ok := stmt.(*ast.AssignStmt)
				if !ok || reset.Tok != token.ASSIGN || len(reset.Lhs) != 1 ||
					types.ExprString(reset.Lhs[0]) != counter || types.ExprString(reset.Rhs[0]) != "0" {
					continue
				}
				resets++
				if i+1 < len(block.List) {
					next, ok := block.List[i+1].(*ast.ExprStmt)
					if ok && types.ExprString(next.X) == "runtime.Gosched()" {
						continue
					}
				}
				t.Errorf("%s: %s = 0 must be followed by runtime.Gosched()", fset.Position(reset.Pos()), counter)
			}
		}
	}
	if resets == 0 {
		t.Error("no unyielded reset found in (*epollEngine).Wait")
	}
}

// TestWingYieldsOnlyDuringFileReads streams a file whose read blocks. The
// worker must yield for it, and stop once the read ends, client or not.
func TestWingYieldsOnlyDuringFileReads(t *testing.T) {
	for _, hangup := range []bool{false, true} {
		files := &blockingFS{entered: make(chan struct{}), gate: make(chan struct{})}
		release := sync.OnceFunc(func() { close(files.gate) })
		tr := NewWingTransport(WingConfig{Workers: 1, DefaultPreset: Bolt})
		app := New(Wing())
		app.transport = tr
		app.StaticFS("/assets", files)
		addr, inFlight, stop := startAsyncProbe(t, app, tr)
		func() {
			defer stop()
			defer release()
			conn, br := framingDial(t, addr)
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := io.WriteString(conn, "GET /assets/asset.bin HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			<-files.entered
			if n := inFlight(); n != 1 {
				t.Errorf("hangup %v: %d reads in flight while one blocks, want 1", hangup, n)
			}
			if hangup {
				conn.Close()
			}
			release()
			if !hangup {
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatal(err)
				}
				if body, err := io.ReadAll(resp.Body); err != nil || string(body) != "x" {
					t.Fatalf("body %q, err %v", body, err)
				}
			}
			for end := time.Now().Add(5 * time.Second); inFlight() != 0; time.Sleep(time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("hangup %v: still counted as reading after the read ended", hangup)
				}
			}
		}()
	}
}

func TestWingAsyncDispatchAccounting(t *testing.T) {
	tr := NewWingTransport(WingConfig{Workers: 1, DefaultPreset: Bolt})
	app := New(WithTransport(tr))
	entered := make(chan struct{}, 3)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	block := func(c *Ctx) error {
		entered <- struct{}{}
		<-gate
		return c.Text("ok")
	}
	app.Get("/pool", block, Arrow)
	app.Get("/spawn", block, Preset{Dispatch: Spawn})
	app.Get("/takeover", block, Spear)
	addr, count, stop := startAsyncProbe(t, app, tr)
	defer stop()
	defer release()
	if n := count(); n != 0 {
		t.Fatalf("registered routes without requests: %d active", n)
	}
	for i, path := range []string{"/pool", "/spawn", "/takeover"} {
		conn, _ := framingDial(t, addr)
		if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not start", path)
		}
		if n := count(); n != int64(i+1) {
			t.Fatalf("after %s: %d active, want %d", path, n, i+1)
		}
	}
	release()
	deadline := time.Now().Add(3 * time.Second)
	for n := count(); n != 0; n = count() {
		if time.Now().After(deadline) {
			t.Fatalf("after completion: %d still active", n)
		}
		time.Sleep(time.Millisecond)
	}
}

// Read the count on the worker goroutine while other requests are in flight.
func startAsyncProbe(t *testing.T, app *App, tr *Transport) (string, func() int64, func()) {
	t.Helper()
	var active atomic.Int64
	app.Get("/probe", func(c *Ctx) error {
		active.Store(int64(tr.workers[0].eng.(*epollEngine).async))
		return c.Text("ok")
	})
	app.Compile()
	addr, stop := startSmokeApp(t, app, "/probe")
	probe, br := framingDial(t, addr)
	_ = probe.SetDeadline(time.Now().Add(10 * time.Second))
	count := func() int64 {
		t.Helper()
		if _, err := io.WriteString(probe, "GET /probe HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return active.Load()
	}
	return addr, count, stop
}
