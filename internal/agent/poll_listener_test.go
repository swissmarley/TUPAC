//go:build darwin || linux

package agent

import (
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// unixPollListener builds a pollListener over an AF_UNIX socket, standing in for vsock.
func unixPollListener(t *testing.T, rebind time.Duration) (*pollListener, string) {
	t.Helper()
	dir, err := os.MkdirTemp("", "pl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	listen := func() (int, error) {
		_ = os.Remove(path)
		fd, err := syscall.Socket(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			return -1, err
		}
		if err := syscall.Bind(fd, &syscall.SockaddrUnix{Name: path}); err != nil {
			syscall.Close(fd)
			return -1, err
		}
		if err := syscall.Listen(fd, 16); err != nil {
			syscall.Close(fd)
			return -1, err
		}
		if err := syscall.SetNonblock(fd, true); err != nil {
			syscall.Close(fd)
			return -1, err
		}
		return fd, nil
	}
	wrap := func(fd int) (net.Conn, error) {
		f := os.NewFile(uintptr(fd), "conn")
		defer f.Close()
		return net.FileConn(f)
	}
	l, err := newPollListener(&net.UnixAddr{Name: path, Net: "unix"}, listen, wrap, rebind, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, path
}

func TestPollListenerRebindsUntilFirstConnection(t *testing.T) {
	l, path := unixPollListener(t, 100*time.Millisecond)
	got := make(chan net.Conn, 1)
	go func() {
		c, err := l.Accept()
		if err == nil {
			got <- c
		}
	}()
	// Nobody connects for a while: the socket is re-created several times.
	deadline := time.Now().Add(5 * time.Second)
	for l.Rebinds() < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if l.Rebinds() < 2 {
		t.Fatalf("rebinds = %d, want >= 2", l.Rebinds())
	}
	var c net.Conn
	var err error
	for time.Now().Before(deadline) {
		if c, err = net.Dial("unix", path); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.Close()
	var sc net.Conn
	select {
	case sc = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("Accept did not return a connection")
	}
	defer sc.Close()
	if _, err := c.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4)
	sc.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := sc.Read(buf); err != nil || string(buf) != "ping" {
		t.Fatalf("read %q, %v", buf, err)
	}
	// After the first connection the socket is kept.
	n := l.Rebinds()
	time.Sleep(300 * time.Millisecond)
	if l.Rebinds() != n {
		t.Fatalf("rebinds grew after the first connection: %d -> %d", n, l.Rebinds())
	}
}

func TestPollListenerCloseUnblocksAccept(t *testing.T) {
	l, _ := unixPollListener(t, 0)
	done := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		done <- err
	}()
	time.Sleep(50 * time.Millisecond)
	l.Close()
	select {
	case err := <-done:
		if err != net.ErrClosed {
			t.Fatalf("Accept after Close: %v, want net.ErrClosed", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Accept did not return after Close")
	}
	if l.Rebinds() != 0 {
		t.Fatalf("rebinding is disabled but rebinds = %d", l.Rebinds())
	}
}
