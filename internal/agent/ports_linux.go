//go:build linux

package agent

import (
	"bufio"
	"context"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

// listeningPorts parses /proc/net/tcp{,6} (state 0A = LISTEN) and maps socket inodes to
// processes through /proc/<pid>/fd.
func listeningPorts(context.Context) ([]*agentv1.ListeningPort, error) {
	var out []*agentv1.ListeningPort
	inodes := map[string]*agentv1.ListeningPort{}
	for _, proto := range []string{"tcp", "tcp6"} {
		f, err := os.Open("/proc/net/" + proto)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Scan() // header
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) < 10 || fs[3] != "0A" {
				continue
			}
			addr, port, ok := parseProcAddr(fs[1])
			if !ok {
				continue
			}
			p := &agentv1.ListeningPort{Port: uint32(port), Address: addr, Protocol: proto}
			out = append(out, p)
			inodes[fs[9]] = p
		}
		f.Close()
	}
	if len(inodes) > 0 {
		procs, _ := filepath.Glob("/proc/[0-9]*/fd/*")
		for _, fd := range procs {
			l, err := os.Readlink(fd)
			if err != nil || !strings.HasPrefix(l, "socket:[") {
				continue
			}
			if p := inodes[strings.TrimSuffix(strings.TrimPrefix(l, "socket:["), "]")]; p != nil && p.Pid == 0 {
				pidDir := filepath.Dir(filepath.Dir(fd))
				pid, _ := strconv.Atoi(filepath.Base(pidDir))
				p.Pid = int32(pid)
				if b, err := os.ReadFile(filepath.Join(pidDir, "comm")); err == nil {
					p.Process = strings.TrimSpace(string(b))
				}
			}
		}
	}
	return out, nil
}

// parseProcAddr decodes "0100007F:1F90" (little-endian 32-bit words) into ("127.0.0.1", 8080).
func parseProcAddr(s string) (string, int, bool) {
	host, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return "", 0, false
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return "", 0, false
	}
	b, err := hex.DecodeString(host)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return "", 0, false
	}
	for i := 0; i+4 <= len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	return net.IP(b).String(), int(port), true
}
