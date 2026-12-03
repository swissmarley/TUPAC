//go:build linux

package agent

import (
	"context"
	"net"
	"os"
	"testing"
)

func TestParseProcAddr(t *testing.T) {
	for in, want := range map[string]string{
		"0100007F:1F90":                         "127.0.0.1:8080",
		"00000000:0016":                         "0.0.0.0:22",
		"00000000000000000000000000000000:0BB8": ":::3000",
		"0000000000000000FFFF00000100007F:0050": "127.0.0.1:80",
	} {
		a, p, ok := parseProcAddr(in)
		if !ok || net.JoinHostPort(a, itoa(p)) != net.JoinHostPort(splitHost(want)) {
			t.Errorf("%s -> %s:%d", in, a, p)
		}
	}
}

func splitHost(s string) (string, string) {
	i := len(s) - 1
	for s[i] != ':' {
		i--
	}
	return s[:i], s[i+1:]
}

func TestListPortsFindsOwnListener(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := uint32(l.Addr().(*net.TCPAddr).Port)
	s := &Server{}
	resp, err := s.ListPorts(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range resp.Ports {
		if p.Port == port {
			if p.Pid != int32(os.Getpid()) {
				t.Errorf("pid = %d, want %d", p.Pid, os.Getpid())
			}
			return
		}
	}
	t.Fatalf("port %d not listed in %v", port, resp.Ports)
}
