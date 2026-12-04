//go:build darwin || linux

package agent

import (
	"errors"
	"log/slog"
	"net"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// pollListener accepts on a raw, non-blocking listening socket, waiting with poll(2). The
// goroutine calling Accept owns the socket, so it can close and re-create it ("rebind")
// without racing a blocked accept(2) on a closed or reused descriptor.
//
// Rebinding exists for macOS guests: a LaunchDaemon can start before the guest's
// virtio-vsock transport is ready, and a listener bound then may never see a connection.
// Until the first connection arrives, the socket is re-created every rebindAfter.
type pollListener struct {
	listen      func() (int, error) // returns a bound, listening, non-blocking socket
	wrap        func(fd int) (net.Conn, error)
	addr        net.Addr
	rebindAfter time.Duration // 0 disables rebinding
	log         *slog.Logger

	mu       sync.Mutex
	fd       int
	since    time.Time
	accepted bool
	closed   bool
	rebinds  int
}

const pollInterval = 500 * time.Millisecond

func newPollListener(addr net.Addr, listen func() (int, error), wrap func(int) (net.Conn, error), rebindAfter time.Duration, log *slog.Logger) (*pollListener, error) {
	fd, err := listen()
	if err != nil {
		return nil, err
	}
	if log == nil {
		log = slog.Default()
	}
	return &pollListener{listen: listen, wrap: wrap, addr: addr, rebindAfter: rebindAfter, log: log, fd: fd, since: time.Now()}, nil
}

// Rebinds reports how many times the socket was re-created.
func (l *pollListener) Rebinds() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.rebinds
}

// maybeRebind re-creates the socket when nothing has connected for rebindAfter. It returns
// the descriptor to wait on (-1 while re-creating keeps failing). Called with l.mu held.
func (l *pollListener) maybeRebind() int {
	if l.accepted || l.rebindAfter <= 0 || time.Since(l.since) < l.rebindAfter {
		return l.fd
	}
	if l.fd >= 0 {
		_ = syscall.Close(l.fd)
		l.fd = -1
	}
	l.since = time.Now()
	l.rebinds++
	fd, err := l.listen()
	if err != nil {
		l.log.Warn("listener: re-creating the socket failed", "addr", l.addr.String(), "attempt", l.rebinds, "err", err)
		return -1
	}
	l.fd = fd
	if l.rebinds <= 5 || l.rebinds%20 == 0 {
		l.log.Info("listener: no connection yet; re-created the socket", "addr", l.addr.String(),
			"attempt", l.rebinds, "waited", l.rebindAfter.String())
	}
	return fd
}

func (l *pollListener) Accept() (net.Conn, error) {
	for {
		l.mu.Lock()
		if l.closed {
			l.mu.Unlock()
			return nil, net.ErrClosed
		}
		fd := l.maybeRebind()
		l.mu.Unlock()
		if fd < 0 {
			time.Sleep(pollInterval)
			continue
		}

		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		n, err := unix.Poll(fds, int(pollInterval/time.Millisecond))
		if err != nil && !errors.Is(err, unix.EINTR) {
			l.mu.Lock()
			stale := l.closed || l.fd != fd
			l.mu.Unlock()
			if stale {
				continue
			}
			return nil, err
		}
		if n <= 0 || fds[0].Revents&unix.POLLNVAL != 0 {
			continue
		}

		l.mu.Lock()
		if l.closed || l.fd != fd {
			l.mu.Unlock()
			continue
		}
		nfd, _, e := syscall.Syscall(syscall.SYS_ACCEPT, uintptr(fd), 0, 0)
		if e == 0 {
			l.accepted = true
		}
		l.mu.Unlock()
		switch e {
		case 0:
		case syscall.EAGAIN, syscall.EINTR, syscall.ECONNABORTED:
			continue
		default:
			return nil, e
		}
		syscall.CloseOnExec(int(nfd))
		if err := syscall.SetNonblock(int(nfd), true); err != nil {
			_ = syscall.Close(int(nfd))
			return nil, err
		}
		c, err := l.wrap(int(nfd))
		if err != nil {
			_ = syscall.Close(int(nfd))
			continue
		}
		return c, nil
	}
}

func (l *pollListener) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil
	}
	l.closed = true
	if l.fd >= 0 {
		err := syscall.Close(l.fd)
		l.fd = -1
		return err
	}
	return nil
}

func (l *pollListener) Addr() net.Addr { return l.addr }
