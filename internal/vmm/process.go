package vmm

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/swissmarley/tupac/internal/platform"
)

// ProcessName is the executable name used to recognise VMM processes.
const ProcessName = "tupac-vmm"

// Record is persisted at Paths.Record after a successful spawn. It is the source of truth
// for re-adopting a VM after the worker restarts.
type Record struct {
	SandboxID string    `json:"sandboxId"`
	PID       int       `json:"pid"`
	StartTime time.Time `json:"startTime"`
	VMMPath   string    `json:"vmmPath"`
	SpecPath  string    `json:"specPath"`
	OS        string    `json:"os"`
	SpawnedAt time.Time `json:"spawnedAt"`
}

// ErrNotOurs means a PID exists but does not belong to the recorded VMM (PID reuse).
var ErrNotOurs = errors.New("vmm: process identity mismatch")

// ErrGone means the recorded process no longer exists.
var ErrGone = errors.New("vmm: process not running")

// Spawn starts `vmmPath run --spec specPath` detached in its own session so that it
// survives the worker exiting. Output goes to logPath. The returned Record is written to
// recordPath.
func Spawn(vmmPath string, p Paths, osKind, sandboxID string) (Record, error) {
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return Record{}, err
	}
	_ = os.Remove(p.Exit)
	logf, err := os.OpenFile(p.Log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return Record{}, err
	}
	defer logf.Close()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return Record{}, err
	}
	defer devnull.Close()

	cmd := exec.Command(vmmPath, "run", "--spec", p.Spec)
	cmd.Stdin = devnull
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Dir = p.Dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return Record{}, fmt.Errorf("vmm: spawn %s: %w", vmmPath, err)
	}
	pid := cmd.Process.Pid
	// Reap the child if we are still its parent when it exits; tupac-vmm reports its own
	// exit status through the exit file, so the wait status is informational only.
	go func() { _ = cmd.Wait() }()

	var start time.Time
	if pi, err := platform.ProcessInfo(pid); err == nil {
		start = pi.StartTime
	}
	rec := Record{
		SandboxID: sandboxID, PID: pid, StartTime: start, VMMPath: vmmPath,
		SpecPath: p.Spec, OS: osKind, SpawnedAt: time.Now().UTC(),
	}
	if err := WriteJSON(p.Record, rec); err != nil {
		_ = cmd.Process.Kill()
		return Record{}, err
	}
	return rec, nil
}

// Identify verifies that rec still describes a live tupac-vmm process. It guards against
// PID reuse by comparing the process start time and command name.
func Identify(rec Record) error {
	pi, err := platform.ProcessInfo(rec.PID)
	if err != nil {
		return fmt.Errorf("%w: pid %d: %v", ErrGone, rec.PID, err)
	}
	if !rec.StartTime.IsZero() {
		if d := pi.StartTime.Sub(rec.StartTime); d > time.Second || d < -time.Second {
			return fmt.Errorf("%w: pid %d start time %v != recorded %v", ErrNotOurs, rec.PID, pi.StartTime, rec.StartTime)
		}
	}
	want := filepath.Base(rec.VMMPath)
	if len(want) > 15 { // kernel truncates p_comm
		want = want[:15]
	}
	if want != "" && !strings.HasPrefix(pi.Comm, want) && !strings.HasPrefix(want, pi.Comm) {
		return fmt.Errorf("%w: pid %d is %q, expected %q", ErrNotOurs, rec.PID, pi.Comm, want)
	}
	return nil
}

// Signal sends sig to the recorded process after verifying its identity.
func Signal(rec Record, sig syscall.Signal) error {
	if err := Identify(rec); err != nil {
		return err
	}
	return syscall.Kill(rec.PID, sig)
}

// Terminate sends SIGTERM, waits up to grace, then SIGKILL. It returns nil if the process
// is gone (including when it was already gone).
func Terminate(rec Record, grace time.Duration) error {
	if err := Signal(rec, syscall.SIGTERM); err != nil {
		if errors.Is(err, ErrGone) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if Identify(rec) != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := Signal(rec, syscall.SIGKILL); err != nil && !errors.Is(err, ErrGone) {
		return err
	}
	for i := 0; i < 50; i++ {
		if Identify(rec) != nil {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("vmm: pid %d did not exit after SIGKILL", rec.PID)
}

// FindStray returns live tupac-vmm processes whose PIDs are not in known and whose spec
// lives under runtimeDir. The runtimeDir filter makes sure one TUPAC installation (e.g. a
// development instance) never touches another installation's VMs.
func FindStray(known map[int]bool, runtimeDir string) ([]platform.Proc, error) {
	procs, err := platform.ListProcesses()
	if err != nil {
		return nil, err
	}
	prefix := filepath.Clean(runtimeDir) + string(filepath.Separator)
	var out []platform.Proc
	for _, p := range procs {
		if p.Comm != ProcessName || known[p.PID] {
			continue
		}
		args, err := platform.ProcessArgs(p.PID)
		if err != nil {
			continue
		}
		for i, a := range args {
			if a == "--spec" && i+1 < len(args) && strings.HasPrefix(args[i+1], prefix) {
				out = append(out, p)
				break
			}
		}
	}
	return out, nil
}

// CountVZProcesses counts Virtualization.framework VM service processes on the host. Every
// running VZ guest (ours or another tool's) has one. Callers subtract TUPAC's own macOS VMs
// and Linux VMs to estimate foreign usage; the result is a heuristic because the process
// does not reveal the guest OS.
func CountVZProcesses() (int, error) {
	procs, err := platform.ListProcesses()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range procs {
		// p_comm is truncated to 16 chars: "com.apple.Virtu"
		if strings.HasPrefix(p.Comm, "com.apple.Virtu") {
			n++
		}
	}
	return n, nil
}
