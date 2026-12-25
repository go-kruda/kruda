//go:build darwin

package kruda

import (
	"syscall"
	"testing"
)

// TestKqueueCloseDropsQueuedRegistration queues a read registration and closes
// the fd before the next kevent call. Submitted after the close, it would
// watch whatever socket reuses the number. A live socket's change is kept.
func TestKqueueCloseDropsQueuedRegistration(t *testing.T) {
	socks, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(socks[1])
	live, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(live[0])
	defer syscall.Close(live[1])
	e := newEngine().(*kqueueEngine)
	e.SubmitRecv(int32(socks[0]), make([]byte, 16), 0)
	e.SubmitRecv(int32(live[0]), make([]byte, 16), 0)
	e.SubmitClose(int32(socks[0]))
	e.liveChanges() // what Wait does before kevent
	if len(e.changes) != 1 || e.changes[0].Ident != uint64(live[0]) {
		t.Fatalf("queued changes %+v, want only fd %d", e.changes, live[0])
	}
}

// watchTestConn registers c's socket for input, as a linger does.
func watchTestConn(e engine, c *conn) { e.SubmitRecv(c.fd, nil, 0) }

// filteredEngine returns an engine with a wake queued, which it handles
// itself, and a func that queues one input behind it.
func filteredEngine(t *testing.T) (engine, func()) {
	t.Helper()
	e := newEngine()
	if err := e.Init(engineConfig{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	e.PostWake()
	r, w, err := createPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(r) })
	syscall.Close(w) // every copy of r reads EOF
	return e, func() {
		fd, err := syscall.Dup(r)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { syscall.Close(fd) })
		e.SubmitRecv(int32(fd), make([]byte, 1), 0)
	}
}
