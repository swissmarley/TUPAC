//go:build !linux

package agent

import "testing"

func TestParseLsof(t *testing.T) {
	out := "p123\ncnode\ntIPv4\nn*:3000\ntIPv6\nn[::1]:5432\np9\ncsshd\ntIPv4\nn127.0.0.1:22\n"
	ps := parseLsof([]byte(out))
	if len(ps) != 3 || ps[0].Port != 3000 || ps[0].Address != "0.0.0.0" || ps[0].Pid != 123 || ps[0].Process != "node" ||
		ps[1].Protocol != "tcp6" || ps[1].Address != "::1" || ps[2].Process != "sshd" {
		t.Fatalf("%+v", ps)
	}
}
