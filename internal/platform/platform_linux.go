//go:build linux

package platform

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Host returns best-effort host information on Linux (used for development and CI).
func Host() (HostInfo, error) {
	h := HostInfo{OS: "linux", Arch: runtime.GOARCH, CPUs: runtime.NumCPU()}
	var u unix.Utsname
	if err := unix.Uname(&u); err == nil {
		h.OSVersion = unix.ByteSliceToString(u.Release[:])
	}
	var si unix.Sysinfo_t
	if err := unix.Sysinfo(&si); err == nil {
		h.MemoryBytes = uint64(si.Totalram) * uint64(si.Unit)
	}
	if b, err := os.ReadFile("/proc/cpuinfo"); err == nil && strings.Contains(string(b), "hypervisor") {
		h.InVM = true
	}
	return h, nil
}

// MemoryPressure approximates the pressure level from /proc/meminfo on Linux.
func MemoryPressure() (PressureLevel, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return PressureUnknown, err
	}
	defer f.Close()
	var total, avail uint64
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		v, _ := strconv.ParseUint(fields[1], 10, 64)
		switch fields[0] {
		case "MemTotal:":
			total = v
		case "MemAvailable:":
			avail = v
		}
	}
	if total == 0 {
		return PressureUnknown, errors.New("meminfo: no MemTotal")
	}
	switch ratio := float64(avail) / float64(total); {
	case ratio < 0.05:
		return PressureCritical, nil
	case ratio < 0.15:
		return PressureWarning, nil
	default:
		return PressureNormal, nil
	}
}

var linuxFSNames = map[int64]string{
	0xEF53: "ext4", 0x9123683E: "btrfs", 0x58465342: "xfs", 0x01021994: "tmpfs", 0x794C7630: "overlay",
}

// StatFS returns filesystem information for path.
func StatFS(path string) (FSInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return FSInfo{}, err
	}
	bs := uint64(st.Bsize)
	name, ok := linuxFSNames[int64(st.Type)]
	if !ok {
		name = fmt.Sprintf("0x%x", st.Type)
	}
	return FSInfo{Type: name, MountPoint: "", Total: st.Blocks * bs, Free: st.Bfree * bs, Avail: st.Bavail * bs}, nil
}

// Clonefile makes a reflink clone (FICLONE) on filesystems that support it (btrfs, xfs).
func Clonefile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if _, err := os.Lstat(dst); err == nil {
		return fmt.Errorf("clonefile %s: %w", dst, os.ErrExist)
	}
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		out.Close()
		os.Remove(dst)
		if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EXDEV) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOTTY) {
			return fmt.Errorf("%w: %v", ErrCloneUnsupported, err)
		}
		return err
	}
	return out.Close()
}

var bootTime = func() time.Time {
	b, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			return time.Unix(n, 0)
		}
	}
	return time.Time{}
}()

// ProcessInfo returns the process table entry for pid.
func ProcessInfo(pid int) (Proc, error) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Proc{}, fmt.Errorf("process %d: %w", pid, unix.ESRCH)
		}
		return Proc{}, err
	}
	s := string(b)
	l, r := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if l < 0 || r < l {
		return Proc{}, fmt.Errorf("process %d: malformed stat", pid)
	}
	comm := s[l+1 : r]
	fields := strings.Fields(s[r+1:])
	// fields[0] is state (field 3); starttime is field 22 => index 19.
	if len(fields) < 20 {
		return Proc{}, fmt.Errorf("process %d: short stat", pid)
	}
	ticks, _ := strconv.ParseInt(fields[19], 10, 64)
	const clkTck = 100 // USER_HZ is 100 on all mainstream Linux configurations
	start := bootTime.Add(time.Duration(ticks) * time.Second / clkTck)
	return Proc{PID: pid, Comm: comm, StartTime: start}, nil
}

// ListProcesses returns all processes visible to the caller.
func ListProcesses() ([]Proc, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var out []Proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if p, err := ProcessInfo(pid); err == nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// ProcessArgs returns the argument vector of pid (/proc/<pid>/cmdline).
func ProcessArgs(pid int) ([]string, error) {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil, err
	}
	s := strings.TrimRight(string(b), "\x00")
	if s == "" {
		return nil, nil
	}
	return strings.Split(s, "\x00"), nil
}
