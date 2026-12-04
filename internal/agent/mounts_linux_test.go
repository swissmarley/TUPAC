//go:build linux

package agent

import "testing"

func TestMountedAt(t *testing.T) {
	const info = `22 1 254:0 / / rw,relatime - ext4 /dev/vda rw
24 22 0:5 / /proc rw,nosuid,nodev,noexec,relatime shared:12 - proc proc rw
41 22 0:40 / /data rw,relatime - virtiofs tupac0 rw
42 22 0:41 / /my\040src ro,relatime master:3 - virtiofs tupac1 ro
43 22 0:42 / /run/rosetta ro,relatime - virtiofs rosetta ro
`
	for _, c := range []struct {
		target, tag string
		want        bool
	}{
		{"/data", "tupac0", true},
		{"/data", "tupac1", false},
		{"/my src", "tupac1", true},
		{"/run/rosetta", "rosetta", true},
		{"/proc", "proc", false}, // not virtiofs
		{"/other", "tupac0", false},
	} {
		if got := mountedAt(info, c.target, "virtiofs", c.tag); got != c.want {
			t.Errorf("mountedAt(%q, %q) = %v, want %v", c.target, c.tag, got, c.want)
		}
	}
	if got := unescapeOctal(`a\040b\134c\x`); got != `a b\c\x` {
		t.Errorf("unescapeOctal: %q", got)
	}
}
