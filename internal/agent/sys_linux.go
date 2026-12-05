//go:build linux

package agent

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/ext4"
)

func bootTime() time.Time {
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err != nil {
		return time.Now()
	}
	return time.Now().Add(-time.Duration(si.Uptime) * time.Second)
}

func osRelease() string {
	f, err := os.Open("/etc/os-release")
	if err != nil {
		return "Linux"
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "PRETTY_NAME="); ok {
			return strings.Trim(v, `"`)
		}
	}
	return "Linux"
}

func kernelRelease() string {
	var u unix.Utsname
	if err := unix.Uname(&u); err != nil {
		return ""
	}
	return unix.ByteSliceToString(u.Release[:])
}

func memTotal() uint64 {
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err != nil {
		return 0
	}
	return uint64(si.Totalram) * uint64(si.Unit)
}

func setHostname(h string) error {
	if err := unix.Sethostname([]byte(h)); err != nil {
		return err
	}
	_ = os.WriteFile("/etc/hostname", []byte(h+"\n"), 0o644)
	return nil
}

func systemStats() *agentv1.StatsResponse {
	st := &agentv1.StatsResponse{}
	if b, err := os.ReadFile("/proc/loadavg"); err == nil {
		f := strings.Fields(string(b))
		if len(f) >= 3 {
			st.Load1, _ = strconv.ParseFloat(f[0], 64)
			st.Load5, _ = strconv.ParseFloat(f[1], 64)
			st.Load15, _ = strconv.ParseFloat(f[2], 64)
		}
	}
	if f, err := os.Open("/proc/meminfo"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) < 2 {
				continue
			}
			v, _ := strconv.ParseUint(fs[1], 10, 64)
			switch fs[0] {
			case "MemTotal:":
				st.MemTotal = v * 1024
			case "MemAvailable:":
				st.MemAvailable = v * 1024
			}
		}
		f.Close()
	}
	var sfs unix.Statfs_t
	if err := unix.Statfs("/", &sfs); err == nil {
		st.DiskTotal = sfs.Blocks * uint64(sfs.Bsize)
		st.DiskFree = sfs.Bavail * uint64(sfs.Bsize)
	}
	if entries, err := os.ReadDir("/proc"); err == nil {
		for _, e := range entries {
			if _, err := strconv.Atoi(e.Name()); err == nil {
				st.Processes++
			}
		}
	}
	return st
}

// rootDevice returns the block device mounted at mountpoint (from /proc/self/mounts).
func rootDevice(mountpoint string) (dev, fstype string, err error) {
	f, err := os.Open("/proc/self/mounts")
	if err != nil {
		return "", "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) >= 3 && fs[1] == mountpoint && strings.HasPrefix(fs[0], "/dev/") {
			dev, fstype = fs[0], fs[2]
		}
	}
	if dev == "" {
		return "", "", fmt.Errorf("no block device mounted at %s", mountpoint)
	}
	return dev, fstype, nil
}

func resizeRootFS() (bool, string, error) {
	dev, fstype, err := rootDevice("/")
	if err != nil {
		return false, "", err
	}
	if fstype != "ext4" {
		return false, "root filesystem is " + fstype + ", not resizing", nil
	}
	return ext4.GrowMounted("/", dev)
}

func powerOff(reboot, supervised bool) error {
	unix.Sync()
	if supervised || os.Getpid() == 1 {
		// Ask the TUPAC init supervisor (PID 1) to tear down and power off.
		sig := syscall.SIGUSR2
		if reboot {
			sig = syscall.SIGUSR1
		}
		return syscall.Kill(1, sig)
	}
	// Outside the TUPAC init we may be running on a real host (tests, misconfiguration):
	// never power off a machine we do not own.
	return errors.New("agent: refusing to power off: not running under the TUPAC init supervisor")
}

// setClock sets the system clock.
func setClock(t time.Time) error {
	tv := unix.NsecToTimeval(t.UnixNano())
	return unix.Settimeofday(&tv)
}
