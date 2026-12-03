package scheduler

import (
	"fmt"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/sandbox"
)

// HostCapacity is a point-in-time view of host resources.
type HostCapacity struct {
	CPUs        int
	MemoryBytes uint64
	DiskAvail   uint64
	Pressure    platform.PressureLevel
}

// Usage is what admitted (VM-holding) sandboxes currently reserve.
type Usage struct {
	VCPUs       int
	MemoryBytes uint64
}

// Add accounts one sandbox's resources.
func (u *Usage) Add(r sandbox.Resources) {
	u.VCPUs += r.CPU
	u.MemoryBytes += r.MemoryBytes()
}

// Admission implements RFC 0001 §6.4.
type Admission struct {
	MemoryReserve    uint64 // configured floor; effective is max(this, 20% RAM)
	OvercommitCPU    float64
	OvercommitMemory float64
	MinFree          uint64
}

// NewAdmission builds an Admission from configuration.
func NewAdmission(c config.Config) Admission {
	return Admission{
		MemoryReserve:    uint64(c.Resources.MemoryReserve),
		OvercommitCPU:    c.Resources.OvercommitCPU,
		OvercommitMemory: c.Resources.OvercommitMemory,
		MinFree:          uint64(c.Storage.MinFree),
	}
}

// Reserve returns the effective host memory reserve.
func (a Admission) Reserve(hostMem uint64) uint64 {
	r := a.MemoryReserve
	if fifth := hostMem / 5; fifth > r {
		r = fifth
	}
	return r
}

// MemoryBudget returns the bytes schedulable for guests.
func (a Admission) MemoryBudget(hostMem uint64) uint64 {
	res := a.Reserve(hostMem)
	if res >= hostMem {
		return 0
	}
	oc := a.OvercommitMemory
	if oc < 1 {
		oc = 1
	}
	return uint64(float64(hostMem-res) * oc)
}

// Check decides whether a sandbox with resources req (and an initial disk need of
// diskNeed bytes actually written) can be admitted. It returns a *sandbox.Problem.
func (a Admission) Check(host HostCapacity, used Usage, req sandbox.Resources, diskNeed uint64) error {
	if req.CPU > host.CPUs {
		return sandbox.ErrCapacity(sandbox.ProblemCPU, fmt.Sprintf("requested %d vCPUs but the host has %d cores", req.CPU, host.CPUs))
	}
	oc := a.OvercommitCPU
	if oc < 1 {
		oc = 1
	}
	if cpuBudget := int(float64(host.CPUs) * oc); used.VCPUs+req.CPU > cpuBudget {
		return sandbox.ErrCapacity(sandbox.ProblemCPU, fmt.Sprintf("vCPU budget %d exhausted (%d in use, %d requested)", cpuBudget, used.VCPUs, req.CPU))
	}
	if host.Pressure == platform.PressureCritical {
		return sandbox.ErrCapacity(sandbox.ProblemMemory, "host memory pressure is critical; admissions are paused")
	}
	budget := a.MemoryBudget(host.MemoryBytes)
	if used.MemoryBytes+req.MemoryBytes() > budget {
		return sandbox.ErrCapacity(sandbox.ProblemMemory, fmt.Sprintf("memory budget %s exhausted (%s in use, %s requested)",
			config.ByteSize(budget).Human(), config.ByteSize(used.MemoryBytes).Human(), config.ByteSize(req.MemoryBytes()).Human()))
	}
	if host.DiskAvail < a.MinFree+diskNeed {
		return sandbox.ErrStorage(fmt.Sprintf("%s free, need %s plus the %s safety floor",
			config.ByteSize(host.DiskAvail).Human(), config.ByteSize(diskNeed).Human(), config.ByteSize(a.MinFree).Human()))
	}
	return nil
}
