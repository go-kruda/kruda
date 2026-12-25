//go:build linux

package kruda

import (
	"errors"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	epollin      = 0x1
	epollout     = 0x4
	epollhup     = 0x10
	epollrdhup   = 0x2000
	epollet      = 0x80000000
	epolloneshot = 0x40000000

	epollCtlAdd = 1
	epollCtlMod = 3
	epollCtlDel = 2
)

type epollEvent = syscall.EpollEvent

type epollEngine struct {
	waitTimeoutMillis int
	epfd              int
	pollFile          *os.File
	pollConn          syscall.RawConn
	evfd              int // eventfd for wake (replaces pipe pair)
	inlineOnly        bool
	reads             int // see fileRead
	wakeup            int32
	idle              int32 // empty polls in a row
	unyielded         int32 // empty polls since the last yield
	connPtrs          map[int32]unsafe.Pointer
	listenFd          int
	epevs             []epollEvent // elastic event list
	full              int          // see filled
}

func newEngine() engine {
	return &epollEngine{
		connPtrs: make(map[int32]unsafe.Pointer, 1024),
		epevs:    make([]epollEvent, maxEventsPerWait),
	}
}

func (e *epollEngine) Init(cfg engineConfig) error {
	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return err
	}
	e.epfd = epfd
	e.evfd = cfg.EventFd
	e.inlineOnly = cfg.InlineOnly
	if runtime.GOMAXPROCS(0) == 1 {
		// A blocking syscall can hold the only P needed by timers and the
		// goroutine that wakes this worker until Go reclaims it. Let Go park
		// the worker on the epoll fd instead, if nested epoll is available.
		e.inlineOnly = false
		if syscall.SetNonblock(epfd, true) == nil {
			e.pollFile = os.NewFile(uintptr(epfd), "wing-epoll")
			if e.pollFile.SetReadDeadline(time.Time{}) == nil {
				e.pollConn, _ = e.pollFile.SyscallConn()
			}
		}
	}
	e.waitTimeoutMillis = cfg.WaitTimeoutMillis
	return nil
}

func (e *epollEngine) PostWake() {
	if atomic.CompareAndSwapInt32(&e.wakeup, 0, 1) {
		eventfdWrite(e.evfd)
	}
}

func (e *epollEngine) SubmitAccept(listenFd int) {
	e.listenFd = listenFd
	// Keep the listener level-triggered so a full worker batch leaves it ready
	// for the next wait until accept4 drains the queue to EAGAIN.
	e.epollAdd(int32(listenFd), epollin)
	// Register eventfd for wake signaling
	e.epollAdd(int32(e.evfd), epollin|epollet)
}

func (e *epollEngine) SubmitPipeRecv(_ int, _ []byte) {
	// eventfd registered in SubmitAccept — no-op for compat
}

func (e *epollEngine) RegisterConn(fd int32, ptr unsafe.Pointer) {
	e.connPtrs[fd] = ptr
	// Edge-triggered read — fires when new data arrives. No re-arm needed.
	e.epollMod(fd, epollin|epollrdhup|epollet)
}

func (e *epollEngine) SubmitRecv(fd int32, _ []byte, _ int) {
	// Edge-triggered EPOLLIN persists — only need epollMod to remove EPOLLOUT
	// after a partial write fallback. Track with hasOut flag on conn.
	e.epollModPtr(fd, epollin|epollrdhup|epollet)
}

func (e *epollEngine) SubmitSend(fd int32, _ []byte) {
	// Add EPOLLOUT for partial write fallback.
	e.epollModPtr(fd, epollin|epollout|epollrdhup|epollet)
}

func (e *epollEngine) SubmitClose(fd int32) {
	delete(e.connPtrs, fd)
	syscall.EpollCtl(e.epfd, epollCtlDel, int(fd), nil)
	syscall.Close(int(fd))
}

func (e *epollEngine) Detach(fd int32) {
	delete(e.connPtrs, fd)
	syscall.EpollCtl(e.epfd, epollCtlDel, int(fd), nil)
}

func (e *epollEngine) setWaitTimeout(ms int) { e.waitTimeoutMillis = ms }

// yieldEvery bounds the empty polls between yields. A yield hands this locked
// thread's P over and back, which costs more than a small request, but a worker
// that never blocks must still let timers and other goroutines run.
const yieldEvery = 1024

func (e *epollEngine) Wait(events []event) (int, error) {
	// Adaptive: non-blocking first when busy, block when idle.
	msec := 0
	if e.pollConn != nil || e.idle > 64 {
		msec = -1
		if e.waitTimeoutMillis > 0 {
			msec = e.waitTimeoutMillis
		}
	}
	n, err := e.WaitFor(events, msec)
	if n > 0 {
		e.idle = 0
	} else {
		e.idle++
		if msec == 0 && e.idle <= 64 {
			e.unyielded++
			// Also yield once when about to go idle.
			if !e.inlineOnly || e.reads > 0 || e.idle == 64 || e.unyielded >= yieldEvery {
				e.unyielded = 0
				runtime.Gosched()
			}
		}
	}
	return n, err
}

func (e *epollEngine) filled() int { return e.full }

func (e *epollEngine) StopAccept() {
	syscall.EpollCtl(e.epfd, epollCtlDel, e.listenFd, nil)
	e.listenFd = -1
}

// WaitFor blocks only in ways that let Go give this thread's P to others: the
// timers of the app may need it, and so may the goroutine that would wake the
// worker.
func (e *epollEngine) WaitFor(events []event, msec int) (int, error) {
	kernelEvents := e.epevs
	if len(kernelEvents) > len(events) {
		kernelEvents = kernelEvents[:len(events)]
	}
	var n int
	var err error
	if msec != 0 && e.pollConn != nil {
		n, err = e.pollWait(kernelEvents, msec)
	} else {
		n, err = epollWait(e.epfd, kernelEvents, msec)
	}
	if err != nil {
		return 0, err
	}
	e.full = 0
	if n == len(kernelEvents) {
		e.full = n
	}

	count := 0
	for i := 0; i < n && count < len(events); i++ {
		ev := &e.epevs[i]
		fd := ev.Fd

		if int(fd) == e.listenFd {
			// One listener event can fan out into many accepts. Reserve one output
			// slot for every kernel event still in this batch so their ET readiness
			// is never consumed without reaching the worker.
			acceptSlots := len(events) - count - (n - i - 1)
			if acceptSlots > 0 {
				count += e.drainAccept(events[count : count+acceptSlots])
			}
			continue
		}

		if int(fd) == e.evfd {
			eventfdRead(e.evfd)
			atomic.StoreInt32(&e.wakeup, 0)
			events[count] = event{Op: opWake, Fd: int32(e.evfd)}
			count++
			continue
		}

		// Conn fd — look up pointer from connPtrs map.
		ptr := e.connPtrs[fd]

		if ev.Events&epollout != 0 {
			events[count] = event{Op: opSend, ConnPtr: ptr}
			count++
			continue
		}

		if ev.Events&epollin != 0 {
			events[count] = event{Op: opRecv, ConnPtr: ptr}
			if ev.Events&(epollrdhup|epollhup) != 0 {
				events[count].Flags = evPeerShut
			}
			count++
		}
	}
	return count, nil
}

func (e *epollEngine) drainAccept(events []event) int {
	count := 0
	for count < len(events) {
		// Raw accept4 with a stack-allocated RawSockaddrAny so the peer address
		// can be captured without syscall.Accept4's per-call boxed Sockaddr,
		// which would heap-allocate on the accept path.
		var rsa syscall.RawSockaddrAny
		salen := socklen(unsafe.Sizeof(rsa))
		r1, _, errno := syscall.RawSyscall6(syscall.SYS_ACCEPT4,
			uintptr(e.listenFd),
			uintptr(unsafe.Pointer(&rsa)),
			uintptr(unsafe.Pointer(&salen)),
			uintptr(syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC), 0, 0)
		if errno != 0 {
			if errno == syscall.EAGAIN || errno == syscall.EWOULDBLOCK {
				break
			}
			events[count] = event{Op: opAccept, Res: -1}
			count++
			break
		}
		nfd := int(r1)
		ip, ok := parseRawSockaddr(&rsa)
		e.epollAdd(int32(nfd), 0)
		events[count] = event{Op: opAccept, Res: int32(nfd), Flags: cqeFMore, PeerIP: ip, HasPeer: ok}
		count++
	}
	return count
}

// socklen mirrors the kernel socklen_t passed to accept4. syscall's own
// _Socklen is unexported, so we declare a local alias.
type socklen = uint32

// parseRawSockaddr extracts the peer IP from a kernel sockaddr without heap
// allocation (no interface boxing, unlike syscall.Accept4's Sockaddr return).
// The IPv4 path is zero-alloc; the rare IPv6+scope path may allocate in WithZone.
func parseRawSockaddr(rsa *syscall.RawSockaddrAny) (netip.Addr, bool) {
	switch rsa.Addr.Family {
	case syscall.AF_INET:
		p := (*syscall.RawSockaddrInet4)(unsafe.Pointer(rsa))
		return netip.AddrFrom4(p.Addr), true
	case syscall.AF_INET6:
		p := (*syscall.RawSockaddrInet6)(unsafe.Pointer(rsa))
		a := netip.AddrFrom16(p.Addr)
		if p.Scope_id != 0 {
			a = a.WithZone(strconv.FormatUint(uint64(p.Scope_id), 10))
		}
		return a, true
	}
	return netip.Addr{}, false
}

func (e *epollEngine) Flush() error { return nil }

func (e *epollEngine) Close() {
	if e.pollFile != nil {
		e.pollFile.Close()
		return
	}
	if e.epfd > 0 {
		syscall.Close(e.epfd)
	}
}

// epoll helpers

func (e *epollEngine) epollAdd(fd int32, events uint32) {
	ev := epollEvent{Events: events, Fd: fd}
	syscall.EpollCtl(e.epfd, epollCtlAdd, int(fd), &ev)
}

func (e *epollEngine) epollMod(fd int32, events uint32) {
	ev := epollEvent{Events: events, Fd: fd}
	syscall.EpollCtl(e.epfd, epollCtlMod, int(fd), &ev)
}

func (e *epollEngine) epollModPtr(fd int32, events uint32) {
	// All epoll_data now stores fd — pointer lookup via connPtrs map.
	e.epollMod(fd, events)
}

func epollWait(epfd int, events []epollEvent, msec int) (int, error) {
	var n uintptr
	var errno syscall.Errno
	if msec == 0 { // a call that cannot block need not hand over the P
		n, _, errno = syscall.RawSyscall6(
			syscall.SYS_EPOLL_PWAIT,
			uintptr(epfd),
			uintptr(unsafe.Pointer(&events[0])),
			uintptr(len(events)),
			uintptr(msec),
			0, 0,
		)
	} else {
		n, _, errno = syscall.Syscall6(
			syscall.SYS_EPOLL_PWAIT,
			uintptr(epfd),
			uintptr(unsafe.Pointer(&events[0])),
			uintptr(len(events)),
			uintptr(msec),
			0, 0,
		)
	}
	if errno != 0 {
		return 0, errno
	}
	return int(n), nil
}

// fileRead counts the file reads in flight. Their goroutines need the P soon.
func (e *epollEngine) fileRead(delta int) { e.reads += delta }

func (e *epollEngine) pollWait(events []epollEvent, ms int) (int, error) {
	var deadline time.Time
	if ms > 0 {
		deadline = time.Now().Add(time.Duration(ms) * time.Millisecond)
	}
	if err := e.pollFile.SetReadDeadline(deadline); err != nil {
		return 0, err
	}
	var n int
	var pollErr error
	err := e.pollConn.Read(func(fd uintptr) bool {
		n, pollErr = epollWait(int(fd), events, 0)
		return n != 0 || pollErr != nil
	})
	if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
		return 0, err
	}
	return n, pollErr
}
