//go:build darwin

package agent

import (
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// macOS guests expose virtio-vsock through AF_VSOCK (see <sys/vsock.h>). Neither x/sys/unix
// nor the net package know this family on darwin (net.FileListener/FileConn reject it and
// syscall.Accept closes the fd when it cannot parse the peer address), so this file issues
// bind/listen/accept directly and wraps accepted descriptors in *os.File.
const (
	afVsock      = 40
	vmaddrCIDAny = 0xFFFFFFFF
)

// sockaddrVM mirrors struct sockaddr_vm on darwin.
type sockaddrVM struct {
	Len       uint8
	Family    uint8
	Reserved1 uint16
	Port      uint32
	CID       uint32
}

type vsockAddr struct{ port uint32 }

func (a vsockAddr) Network() string { return "vsock" }
func (a vsockAddr) String() string  { return fmt.Sprintf("vsock:%d", a.port) }

type vsockListener struct {
	fd     int
	port   uint32
	once   sync.Once
	closed chan struct{}
}

func listenVsock(port uint32) (net.Listener, error) {
	fd, err := syscall.Socket(afVsock, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, fmt.Errorf("agent: vsock socket: %w", err)
	}
	syscall.CloseOnExec(fd)
	sa := sockaddrVM{Len: uint8(unsafe.Sizeof(sockaddrVM{})), Family: afVsock, Port: port, CID: vmaddrCIDAny}
	if _, _, e := syscall.Syscall(syscall.SYS_BIND, uintptr(fd), uintptr(unsafe.Pointer(&sa)), unsafe.Sizeof(sa)); e != 0 {
		syscall.Close(fd)
		return nil, fmt.Errorf("agent: vsock bind port %d: %w", port, e)
	}
	if err := syscall.Listen(fd, 128); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("agent: vsock listen: %w", err)
	}
	return &vsockListener{fd: fd, port: port, closed: make(chan struct{})}, nil
}

func (l *vsockListener) Accept() (net.Conn, error) {
	for {
		// Blocking accept(2) without a sockaddr buffer.
		nfd, _, e := syscall.Syscall(syscall.SYS_ACCEPT, uintptr(l.fd), 0, 0)
		select {
		case <-l.closed:
			if e == 0 {
				syscall.Close(int(nfd))
			}
			return nil, net.ErrClosed
		default:
		}
		if e == syscall.EINTR || e == syscall.ECONNABORTED {
			continue
		}
		if e != 0 {
			return nil, fmt.Errorf("agent: vsock accept: %w", e)
		}
		syscall.CloseOnExec(int(nfd))
		if err := syscall.SetNonblock(int(nfd), true); err != nil {
			syscall.Close(int(nfd))
			return nil, err
		}
		// A non-blocking fd passed to os.NewFile is registered with the runtime poller, so
		// reads, writes and deadlines integrate with goroutine scheduling.
		f := os.NewFile(nfd, "vsock-conn")
		return &vsockConn{File: f, local: vsockAddr{l.port}}, nil
	}
}

func (l *vsockListener) Close() error {
	var err error
	l.once.Do(func() {
		close(l.closed)
		_ = syscall.Shutdown(l.fd, syscall.SHUT_RDWR)
		err = syscall.Close(l.fd)
	})
	return err
}

func (l *vsockListener) Addr() net.Addr { return vsockAddr{l.port} }

type vsockConn struct {
	*os.File
	local vsockAddr
}

func (c *vsockConn) LocalAddr() net.Addr  { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr { return vsockAddr{} }
func (c *vsockConn) SetDeadline(t time.Time) error {
	return c.File.SetDeadline(t)
}
