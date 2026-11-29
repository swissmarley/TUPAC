//go:build darwin

package platform

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Host returns information about the running Mac.
func Host() (HostInfo, error) {
	h := HostInfo{OS: "darwin", Arch: runtime.GOARCH}
	var errs []error
	if v, err := unix.Sysctl("kern.osproductversion"); err == nil {
		h.OSVersion = v
	} else {
		errs = append(errs, fmt.Errorf("kern.osproductversion: %w", err))
	}
	if v, err := unix.SysctlUint32("hw.optional.arm64"); err == nil && v == 1 {
		h.AppleSilicon = true
		h.Arch = "arm64" // also true when running an amd64 binary under Rosetta
	}
	h.Model, _ = unix.Sysctl("hw.model")
	h.CPUBrand, _ = unix.Sysctl("machdep.cpu.brand_string")
	if v, err := unix.SysctlUint32("hw.ncpu"); err == nil {
		h.CPUs = int(v)
	}
	if v, err := unix.SysctlUint32("hw.perflevel0.physicalcpu"); err == nil {
		h.PerfCores = int(v)
	}
	if v, err := unix.SysctlUint32("hw.perflevel1.physicalcpu"); err == nil {
		h.EffCores = int(v)
	}
	if v, err := unix.SysctlUint64("hw.memsize"); err == nil {
		h.MemoryBytes = v
	} else {
		errs = append(errs, fmt.Errorf("hw.memsize: %w", err))
	}
	if v, err := unix.SysctlUint32("kern.hv_vmm_present"); err == nil && v == 1 {
		h.InVM = true
	}
	return h, errors.Join(errs...)
}

// MemoryPressure returns the kernel's current memory pressure level.
func MemoryPressure() (PressureLevel, error) {
	v, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return PressureUnknown, err
	}
	return PressureLevel(v), nil
}

// StatFS returns filesystem information for path.
func StatFS(path string) (FSInfo, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return FSInfo{}, err
	}
	bs := uint64(st.Bsize)
	return FSInfo{
		Type:       unix.ByteSliceToString(st.Fstypename[:]),
		MountPoint: unix.ByteSliceToString(st.Mntonname[:]),
		Total:      st.Blocks * bs,
		Free:       st.Bfree * bs,
		Avail:      st.Bavail * bs,
	}, nil
}

// Clonefile makes an APFS copy-on-write clone of src at dst (dst must not exist).
func Clonefile(src, dst string) error {
	err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EXDEV) {
		return fmt.Errorf("%w: %v", ErrCloneUnsupported, err)
	}
	return err
}

// ProcessInfo returns the process table entry for pid.
func ProcessInfo(pid int) (Proc, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return Proc{}, err
	}
	if kp.Proc.P_pid != int32(pid) {
		return Proc{}, fmt.Errorf("process %d: %w", pid, unix.ESRCH)
	}
	return procFromKinfo(kp), nil
}

// ListProcesses returns all processes visible to the caller.
func ListProcesses() ([]Proc, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, err
	}
	out := make([]Proc, 0, len(kps))
	for i := range kps {
		out = append(out, procFromKinfo(&kps[i]))
	}
	return out, nil
}

func procFromKinfo(kp *unix.KinfoProc) Proc {
	tv := kp.Proc.P_starttime
	return Proc{
		PID:       int(kp.Proc.P_pid),
		Comm:      strings.TrimRight(unix.ByteSliceToString(kp.Proc.P_comm[:]), "\x00"),
		StartTime: time.Unix(int64(tv.Sec), int64(tv.Usec)*1000),
	}
}

// ProcessArgs returns the argument vector of pid (kern.procargs2).
func ProcessArgs(pid int) ([]string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, err
	}
	if len(raw) < 4 {
		return nil, errors.New("procargs2: short buffer")
	}
	argc := int(int32(uint32(raw[0]) | uint32(raw[1])<<8 | uint32(raw[2])<<16 | uint32(raw[3])<<24))
	rest := raw[4:]
	// Skip the executable path and the NUL padding that follows it.
	i := 0
	for i < len(rest) && rest[i] != 0 {
		i++
	}
	for i < len(rest) && rest[i] == 0 {
		i++
	}
	var args []string
	for len(args) < argc && i < len(rest) {
		j := i
		for j < len(rest) && rest[j] != 0 {
			j++
		}
		args = append(args, string(rest[i:j]))
		i = j + 1
	}
	return args, nil
}
