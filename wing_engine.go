//go:build linux || darwin

package kruda

import (
	"net/netip"
	"unsafe"
)

// engine abstracts the OS-specific async I/O backend.
// On Linux: epoll (event-driven).
// On macOS: kqueue (readiness-based, engine does syscall internally).
type engine interface {
	Init(cfg engineConfig) error
	SubmitAccept(listenFd int)
	SubmitRecv(fd int32, buf []byte, offset int)
	SubmitSend(fd int32, data []byte)
	SubmitClose(fd int32)
	Detach(fd int32) // remove fd from poll without closing it
	SubmitPipeRecv(pipeFd int, buf []byte)
	RegisterConn(fd int32, ptr unsafe.Pointer) // store *conn for pointer-in-epoll
	PostWake()
	// Wait returns syscall.EINTR, as WaitFor does, when a signal ended it.
	Wait(events []event) (int, error)
	// WaitFor waits at most ms milliseconds for events: 0 returns at once,
	// and a negative ms waits until one arrives.
	WaitFor(events []event, ms int) (int, error)
	// filled returns the size of the last completed wait's kernel batch if full,
	// so more may be ready, and 0 if it had room. The event count does not
	// show it: an engine drops some kernel events and splits others.
	filled() int
	// StopAccept forgets the listener before it closes, so no later wait
	// accepts on a number the kernel has since given to another socket.
	StopAccept()
	Flush() error
	Close()
}

// engineConfig holds engine initialization parameters.
type engineConfig struct {
	WaitTimeoutMillis int
	RingSize          uint32
	PipeW             int  // legacy (darwin)
	EventFd           int  // eventfd for wake (linux)
	InlineOnly        bool // no handler runs on another goroutine, so waiting need not yield to one
}

// event is a completed I/O event from the kernel.
type event struct {
	Op      uint8          // operation type
	Fd      int32          // file descriptor
	Res     int32          // bytes transferred (>0) or negative errno
	Flags   uint32         // CQE flags (e.g. IORING_CQE_F_MORE for multishot)
	ConnPtr unsafe.Pointer // *conn pointer (epoll data, avoids map lookup)
	PeerIP  netip.Addr     // peer IP captured at accept (valid when HasPeer)
	HasPeer bool           // true when PeerIP was extracted from the accept sockaddr
}

// Operation types for events.
const (
	opAccept uint8 = iota + 1
	opRecv
	opSend
	opClose
	opWake
)

// cqeFMore is set in event.Flags when the backend will keep producing accept
// events without a worker-level re-arm. On kqueue this is always 0, so re-arm
// happens every time.
const cqeFMore uint32 = 1 << 1

// evPeerShut marks a read event that also reports the peer shut its write
// side. Under edge triggering no later event reports that EOF.
const evPeerShut uint32 = 1 << 2
