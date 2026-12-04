//go:build darwin

package agent

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// macOS guests expose virtio-vsock through AF_VSOCK (see <sys/vsock.h>). Neither x/sys/unix
// nor the net package know this family on darwin (net.FileListener/FileConn reject it and
// syscall.Accept closes the fd when it cannot parse the peer address), so this file issues
// bind/listen/accept directly (accepting through pollListener) and wraps accepted
// descriptors in *os.File.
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

// rebindAfter is how long the listener waits for its first connection before re-creating
// the socket (see pollListener). The host retries every few hundred milliseconds while it
// waits for the agent, so a working listener is reached long before this.
const rebindAfter = 15 * time.Second

func listenVsock(port uint32) (net.Listener, error) {
	listen := func() (int, error) {
		fd, err := syscall.Socket(afVsock, syscall.SOCK_STREAM, 0)
		if err != nil {
			return -1, fmt.Errorf("agent: vsock socket: %w", err)
		}
		syscall.CloseOnExec(fd)
		sa := sockaddrVM{Len: uint8(unsafe.Sizeof(sockaddrVM{})), Family: afVsock, Port: port, CID: vmaddrCIDAny}
		if _, _, e := syscall.Syscall(syscall.SYS_BIND, uintptr(fd), uintptr(unsafe.Pointer(&sa)), unsafe.Sizeof(sa)); e != 0 {
			syscall.Close(fd)
			return -1, fmt.Errorf("agent: vsock bind port %d: %w", port, e)
		}
		if err := syscall.Listen(fd, 128); err != nil {
			syscall.Close(fd)
			return -1, fmt.Errorf("agent: vsock listen: %w", err)
		}
		if err := syscall.SetNonblock(fd, true); err != nil {
			syscall.Close(fd)
			return -1, err
		}
		return fd, nil
	}
	wrap := func(fd int) (net.Conn, error) {
		// A non-blocking fd passed to os.NewFile is registered with the runtime poller, so
		// reads, writes and deadlines integrate with goroutine scheduling.
		return &vsockConn{File: os.NewFile(uintptr(fd), "vsock-conn"), local: vsockAddr{port}}, nil
	}
	return newPollListener(vsockAddr{port}, listen, wrap, rebindAfter, nil)
}

type vsockConn struct {
	*os.File
	local vsockAddr
}

func (c *vsockConn) LocalAddr() net.Addr  { return c.local }
func (c *vsockConn) RemoteAddr() net.Addr { return vsockAddr{} }
func (c *vsockConn) SetDeadline(t time.Time) error {
	return c.File.SetDeadline(t)
}
