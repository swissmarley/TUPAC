// Package platform wraps host OS facilities (sysctl, clonefile, statfs, process
// inspection). The darwin implementation is the real target; the Linux one exists so
// the rest of the code base can be built and unit-tested on Linux CI.
package platform

import (
	"errors"
	"time"
)

// ErrCloneUnsupported is returned when the filesystem cannot make copy-on-write clones.
var ErrCloneUnsupported = errors.New("platform: copy-on-write clone not supported on this filesystem")

// HostInfo describes the host machine.
type HostInfo struct {
	OS           string `json:"os"`
	OSVersion    string `json:"osVersion"` // e.g. "15.5"
	Arch         string `json:"arch"`      // e.g. "arm64"
	AppleSilicon bool   `json:"appleSilicon"`
	Model        string `json:"model"`    // e.g. "Macmini9,1"
	CPUBrand     string `json:"cpuBrand"` // e.g. "Apple M1"
	CPUs         int    `json:"cpus"`
	PerfCores    int    `json:"perfCores"`
	EffCores     int    `json:"effCores"`
	MemoryBytes  uint64 `json:"memoryBytes"`
	// InVM is true when running as a guest of a hypervisor (kern.hv_vmm_present).
	InVM bool `json:"inVM"`
}

// PressureLevel is the kernel memory pressure state.
type PressureLevel int

const (
	PressureUnknown  PressureLevel = 0
	PressureNormal   PressureLevel = 1
	PressureWarning  PressureLevel = 2
	PressureCritical PressureLevel = 4
)

func (p PressureLevel) String() string {
	switch p {
	case PressureNormal:
		return "normal"
	case PressureWarning:
		return "warning"
	case PressureCritical:
		return "critical"
	default:
		return "unknown"
	}
}

// FSInfo describes the filesystem containing a path.
type FSInfo struct {
	Type       string `json:"type"` // "apfs", "ext4", ...
	MountPoint string `json:"mountPoint"`
	Total      uint64 `json:"total"`
	Free       uint64 `json:"free"`
	Avail      uint64 `json:"avail"`
}

// Proc is a minimal process table entry.
type Proc struct {
	PID       int       `json:"pid"`
	Comm      string    `json:"comm"` // short command name (truncated by the kernel)
	StartTime time.Time `json:"startTime"`
}
