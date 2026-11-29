//go:build !linux

package agent

import (
	"bufio"
	"bytes"
	"context"
	"net"
	"os/exec"
	"strconv"
	"strings"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

// listeningPorts asks lsof for listening TCP sockets (macOS guests).
// Output format with -F pcn: "p<pid>", "c<command>", "n<addr:port>" records.
func listeningPorts(ctx context.Context) ([]*agentv1.ListeningPort, error) {
	out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-iTCP", "-sTCP:LISTEN", "-F", "pcnt").Output()
	if err != nil && len(out) == 0 {
		// lsof exits 1 when nothing listens.
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return nil, nil
		}
		return nil, err
	}
	return parseLsof(out), nil
}

func parseLsof(out []byte) []*agentv1.ListeningPort {
	var ports []*agentv1.ListeningPort
	var pid int
	var cmd, typ string
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		l := sc.Text()
		if l == "" {
			continue
		}
		v := l[1:]
		switch l[0] {
		case 'p':
			pid, _ = strconv.Atoi(v)
		case 'c':
			cmd = v
		case 't':
			typ = v
		case 'n':
			i := strings.LastIndexByte(v, ':')
			if i < 0 {
				continue
			}
			port, err := strconv.Atoi(v[i+1:])
			if err != nil {
				continue
			}
			host := strings.Trim(v[:i], "[]")
			proto := "tcp"
			if typ == "IPv6" || strings.Contains(host, ":") {
				proto = "tcp6"
			}
			if host == "*" {
				host = "0.0.0.0"
				if proto == "tcp6" {
					host = "::"
				}
			} else if ip := net.ParseIP(host); ip != nil {
				host = ip.String()
			}
			ports = append(ports, &agentv1.ListeningPort{Port: uint32(port), Address: host, Protocol: proto, Pid: int32(pid), Process: cmd})
		}
	}
	return ports
}
