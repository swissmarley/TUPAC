//go:build darwin

package agent

import (
	"encoding/binary"
	"os/exec"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
)

func bootTime() time.Time {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return time.Now()
	}
	return time.Unix(tv.Sec, int64(tv.Usec)*1000)
}

func osRelease() string {
	v, err := unix.Sysctl("kern.osproductversion")
	if err != nil {
		return "macOS"
	}
	return "macOS " + v
}

func kernelRelease() string {
	v, _ := unix.Sysctl("kern.osrelease")
	return v
}

func memTotal() uint64 {
	v, _ := unix.SysctlUint64("hw.memsize")
	return v
}

func setHostname(h string) error {
	for _, key := range []string{"HostName", "LocalHostName", "ComputerName"} {
		if err := exec.Command("/usr/sbin/scutil", "--set", key, h).Run(); err != nil {
			return err
		}
	}
	return nil
}

func systemStats() *agentv1.StatsResponse {
	st := &agentv1.StatsResponse{MemTotal: memTotal()}
	// struct loadavg { fixpt_t ldavg[3]; long fscale; }
	if raw, err := unix.SysctlRaw("vm.loadavg"); err == nil && len(raw) >= 24 {
		scale := float64(binary.LittleEndian.Uint64(raw[16:24]))
		if scale > 0 {
			st.Load1 = float64(binary.LittleEndian.Uint32(raw[0:4])) / scale
			st.Load5 = float64(binary.LittleEndian.Uint32(raw[4:8])) / scale
			st.Load15 = float64(binary.LittleEndian.Uint32(raw[8:12])) / scale
		}
	}
	page, _ := unix.SysctlUint32("hw.pagesize")
	free, _ := unix.SysctlUint32("vm.page_free_count")
	st.MemAvailable = uint64(free) * uint64(page)
	var sfs unix.Statfs_t
	if err := unix.Statfs("/", &sfs); err == nil {
		st.DiskTotal = sfs.Blocks * uint64(sfs.Bsize)
		st.DiskFree = sfs.Bavail * uint64(sfs.Bsize)
	}
	if kps, err := unix.SysctlKinfoProcSlice("kern.proc.all"); err == nil {
		st.Processes = uint32(len(kps))
	}
	return st
}

// resizeRootFS grows the boot APFS container to fill an enlarged disk.
func resizeRootFS() (bool, string, error) {
	out, err := exec.Command("/usr/sbin/diskutil", "apfs", "resizeContainer", "disk0s2", "0").CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		return false, msg, nil // not fatal: the disk may already be at full size
	}
	return true, msg, nil
}

func powerOff(reboot, _ bool) error {
	unix.Sync()
	flag := "-h"
	if reboot {
		flag = "-r"
	}
	return exec.Command("/sbin/shutdown", flag, "now").Run()
}

// setClock sets the system clock.
func setClock(t time.Time) error {
	tv := unix.NsecToTimeval(t.UnixNano())
	return unix.Settimeofday(&tv)
}
