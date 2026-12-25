package kruda

import (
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
	if err := e.Init(engineConfig{EventFd: fd, InlineOnly: true}); err != nil {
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
		if err := e.Init(engineConfig{EventFd: fd, InlineOnly: true}); err != nil {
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

// TestWingBusyWorkerYields keeps an engine from ever blocking on the only P.
// Other goroutines must still run, without waiting for the runtime to preempt it.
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
	if err := e.Init(engineConfig{EventFd: fd, InlineOnly: true}); err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	e.epollAdd(int32(fd), epollin|epollet)
	runtime.GOMAXPROCS(1) // after Init, which would park the worker in Go's poller
	var ran atomic.Bool
	go ran.Store(true)
	var events [8]event
	for i := range 2 * yieldEvery {
		if i%32 == 0 { // an event resets the count of empty polls in a row
			e.PostWake()
		}
		if _, err := e.Wait(events[:]); err != nil && err != syscall.EINTR {
			t.Fatal(err)
		}
	}
	if !ran.Load() {
		t.Errorf("another goroutine did not run in %d polls", 2*yieldEvery)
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
		var reads atomic.Int64
		app.Get("/reads", func(c *Ctx) error { // on the worker's goroutine
			reads.Store(int64(tr.workers[0].eng.(*epollEngine).reads))
			return c.Text("ok")
		})
		app.Compile()
		addr, stop := startSmokeApp(t, app, "/reads")
		func() {
			defer stop()
			defer release()
			probe, pr := framingDial(t, addr)
			_ = probe.SetDeadline(time.Now().Add(10 * time.Second))
			inFlight := func() int64 {
				t.Helper()
				if _, err := io.WriteString(probe, "GET /reads HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(pr, nil)
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				return reads.Load()
			}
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
