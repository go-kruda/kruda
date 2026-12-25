package kruda

import (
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
