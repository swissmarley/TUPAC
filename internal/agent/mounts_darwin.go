//go:build darwin

package agent

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// mountShare mounts the virtio-fs share tag at target, unless it is mounted there already.
func mountShare(tag, target string, readOnly bool) error {
	if err := os.MkdirAll(target, 0o755); err != nil {
		return err
	}
	// /tmp, /var and /etc are symlinks into /private; the mount table has the real path.
	real, err := filepath.EvalSymlinks(target)
	if err != nil {
		return err
	}
	var st unix.Statfs_t
	if unix.Statfs(real, &st) == nil &&
		unix.ByteSliceToString(st.Mntonname[:]) == real && unix.ByteSliceToString(st.Mntfromname[:]) == tag {
		return nil
	}
	if readOnly {
		if mountVirtioFS("-o", "rdonly", tag, real) == nil {
			return nil
		}
		// The share is read-only on the host side too, so a plain mount of it cannot write
		// either: fall back to one.
	}
	return mountVirtioFS(tag, real)
}

func mountVirtioFS(args ...string) error {
	out, err := exec.Command("/sbin/mount_virtiofs", args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func setupRosetta(string) error { return errNoRosetta }
