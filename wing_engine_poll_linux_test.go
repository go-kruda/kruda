package kruda

import (
	"runtime"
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
	if err := e.Init(engineConfig{EventFd: fd, RawMode: true}); err != nil {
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
