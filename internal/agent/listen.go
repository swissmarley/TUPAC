package agent

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// Listen parses an address of the form "vsock:1024", "unix:/path/agent.sock" or
// "tcp:127.0.0.1:0" and returns a listener.
func Listen(addr string) (net.Listener, error) {
	scheme, rest, ok := strings.Cut(addr, ":")
	if !ok {
		return nil, fmt.Errorf("agent: listen address %q must be scheme:target", addr)
	}
	switch scheme {
	case "vsock":
		port, err := strconv.ParseUint(rest, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("agent: bad vsock port %q", rest)
		}
		return listenVsock(uint32(port))
	case "unix":
		_ = os.Remove(rest)
		l, err := net.Listen("unix", rest)
		if err != nil {
			return nil, err
		}
		_ = os.Chmod(rest, 0o600)
		return l, nil
	case "tcp":
		return net.Listen("tcp", rest)
	default:
		return nil, fmt.Errorf("agent: unknown listen scheme %q", scheme)
	}
}
