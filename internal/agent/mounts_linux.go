//go:build linux

package agent

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	// rosettaDir is where the Rosetta share is mounted: on the /run tmpfs, so nothing is
	// written to the sandbox's disk.
	rosettaDir = "/run/rosetta"
	binfmtDir  = "/proc/sys/fs/binfmt_misc"
	// rosettaBinfmt registers Rosetta as the interpreter of x86_64 ELF executables (the magic
	// and mask from Apple's guide to running Intel binaries in Linux VMs). Flags: C runs
	// setuid binaries with their own credentials, F opens the interpreter now, so it works in
	// every mount namespace and chroot.
	rosettaBinfmt = `:rosetta:M::\x7fELF\x02\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x00\x3e\x00:\xff\xff\xff\xff\xff\xfe\xfe\x00\xff\xff\xff\xff\xff\xff\xff\xff\xfe\xff\xff\xff:` + rosettaDir + `/rosetta:CF`
)

// mountShare mounts the virtio-fs share tag at target, unless it is mounted there already.
func mountShare(tag, target string, readOnly bool) error {
	info, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	if mountedAt(string(info), target, "virtiofs", tag) {
		return nil
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	var flags uintptr
	if readOnly {
		flags |= unix.MS_RDONLY
	}
	return unix.Mount(tag, target, "virtiofs", flags, "")
}

// setupRosetta mounts the Rosetta share and registers it with binfmt_misc.
func setupRosetta(tag string) error {
	if _, err := os.Stat(binfmtDir + "/rosetta"); err == nil {
		return nil // registered on an earlier start; F keeps the interpreter open
	}
	if err := mountShare(tag, rosettaDir, true); err != nil {
		return err
	}
	if _, err := os.Stat(binfmtDir + "/register"); err != nil {
		if err := unix.Mount("binfmt_misc", binfmtDir, "binfmt_misc", 0, ""); err != nil && !errors.Is(err, unix.EBUSY) {
			return fmt.Errorf("mount binfmt_misc: %w", err)
		}
	}
	f, err := os.OpenFile(binfmtDir+"/register", os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte(rosettaBinfmt))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("register with binfmt_misc: %w", err)
	}
	return nil
}

// mountedAt reports whether mountinfo (the contents of /proc/self/mountinfo) lists a
// filesystem of type fstype from source mounted at target.
func mountedAt(mountinfo, target, fstype, source string) bool {
	for _, line := range strings.Split(mountinfo, "\n") {
		// "36 35 98:0 /root /mnt rw,noatime master:1 - ext3 /dev/root rw": the optional
		// fields end at " - "; paths escape blanks and backslashes as octal (\040).
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			continue
		}
		f, g := strings.Fields(pre), strings.Fields(post)
		if len(f) < 5 || len(g) < 2 {
			continue
		}
		if unescapeOctal(f[4]) == target && g[0] == fstype && unescapeOctal(g[1]) == source {
			return true
		}
	}
	return false
}

func unescapeOctal(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
