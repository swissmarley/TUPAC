package engine

import (
	"context"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/scheduler"
	"github.com/swissmarley/tupac/internal/vmm"
)

// killVM ends a sandbox's VM process the hard way: no exit file, as in a crash.
func killVM(t *testing.T, h *harness, id string) {
	t.Helper()
	var rec vmm.Record
	if err := vmm.ReadJSON(vmm.RuntimePaths(h.cfg.Server.RuntimeDir, id).Record, &rec); err != nil {
		t.Fatal(err)
	}
	syscall.Kill(rec.PID, syscall.SIGKILL)
	waitGone(t, rec)
}

func waitGone(t *testing.T, rec vmm.Record) {
	t.Helper()
	for i := 0; i < 100 && vmm.Identify(rec) == nil; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	if vmm.Identify(rec) == nil {
		t.Fatal("the VM process did not end")
	}
}

// powerOffGuest shuts the guest down from inside: the VM ends cleanly, without TUPAC asking.
func powerOffGuest(t *testing.T, h *harness, id string) {
	t.Helper()
	var rec vmm.Record
	if err := vmm.ReadJSON(vmm.RuntimePaths(h.cfg.Server.RuntimeDir, id).Record, &rec); err != nil {
		t.Fatal(err)
	}
	_, ac, err := h.e.Agent(id)
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	if _, err := ac.API.Shutdown(ctxT(t), &agentv1.ShutdownRequest{}); err != nil {
		t.Fatal(err)
	}
	waitGone(t, rec)
}

// waitFor polls the sandbox until cond holds.
func waitFor(t *testing.T, h *harness, id string, what string, cond func(*sandbox.Sandbox) bool) *sandbox.Sandbox {
	t.Helper()
	var sb *sandbox.Sandbox
	for i := 0; i < 200; i++ {
		sb, _ = h.e.Get(id)
		if sb != nil && cond(sb) && !h.e.isBooting(id) {
			return sb
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s: %+v", what, sb)
	return nil
}

func running(sb *sandbox.Sandbox) bool { return sb.State == sandbox.Running }

func restartSpec(h *harness, policy string) sandbox.Spec {
	s := linuxSpec(h)
	s.Lifecycle.RestartPolicy = policy
	return s
}

// The clock the engine sees, moved by the test.
func fakeClock(h *harness) *atomic.Int64 {
	var off atomic.Int64
	h.e.Now = func() time.Time { return time.Now().Add(time.Duration(off.Load())) }
	return &off
}

func TestRestartOnFailureRestartsCrashesWithBackoff(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	clock := fakeClock(h)
	sb, err := h.e.Create(ctx, restartSpec(h, sandbox.RestartOnFailure))
	if err != nil {
		t.Fatal(err)
	}
	firstStart := sb.StartedAt

	killVM(t, h, sb.ID)
	h.e.CheckExits(ctx)
	got, _ := h.e.Get(sb.ID)
	if got.State != sandbox.Error || got.StateReason != "vmm_lost" || got.Restarts.NextAt.IsZero() {
		t.Fatalf("after the crash: %s %q next=%v", got.State, got.StateReason, got.Restarts.NextAt)
	}
	h.e.RestartDue(ctx) // the first restart is immediate
	got = waitFor(t, h, sb.ID, "the first restart", running)
	if got.Restarts.Count != 1 || got.Restarts.Streak != 1 || !got.Restarts.NextAt.IsZero() || !got.StartedAt.After(firstStart) {
		t.Fatalf("after the first restart: %+v started %v", got.Restarts, got.StartedAt)
	}
	if res, err := h.e.Exec(ctx, sb.ID, agentclient.ExecRequest{Argv: []string{"echo", "back"}}, 0); err != nil || strings.TrimSpace(string(res.Stdout)) != "back" {
		t.Fatalf("exec after the restart: %v %v", res, err)
	}

	// A second crash soon after waits for the backoff.
	killVM(t, h, sb.ID)
	h.e.CheckExits(ctx)
	got, _ = h.e.Get(sb.ID)
	if wait := got.Restarts.NextAt.Sub(h.e.Now()); wait < 8*time.Second || wait > 10*time.Second {
		t.Fatalf("second restart due in %s, want about 10s", wait)
	}
	h.e.RestartDue(ctx)
	if got, _ = h.e.Get(sb.ID); got.State != sandbox.Error || got.Restarts.Count != 1 {
		t.Fatalf("restarted before the backoff: %s %+v", got.State, got.Restarts)
	}
	clock.Add(int64(11 * time.Second))
	h.e.RestartDue(ctx)
	if got = waitFor(t, h, sb.ID, "the second restart", running); got.Restarts.Count != 2 || got.Restarts.Streak != 2 {
		t.Fatalf("after the second restart: %+v", got.Restarts)
	}

	// Running for RestartResetAfter ends the streak: the next crash restarts at once.
	clock.Add(int64(sandbox.RestartResetAfter + time.Minute))
	killVM(t, h, sb.ID)
	h.e.CheckExits(ctx)
	if got, _ = h.e.Get(sb.ID); got.Restarts.Streak != 0 || got.Restarts.NextAt.After(h.e.Now()) {
		t.Fatalf("a long run must reset the backoff: %+v", got.Restarts)
	}
}

func TestRestartPolicies(t *testing.T) {
	for _, c := range []struct {
		policy   string
		crash    bool // kill the VM, or shut the guest down
		state    sandbox.State
		restarts bool
	}{
		{"", true, sandbox.Error, false},
		{sandbox.RestartNever, true, sandbox.Error, false},
		{sandbox.RestartOnFailure, false, sandbox.Stopped, false},
		{sandbox.RestartAlways, false, sandbox.Stopped, true},
		{sandbox.RestartAlways, true, sandbox.Error, true},
	} {
		t.Run(c.policy+map[bool]string{true: "/crash", false: "/poweroff"}[c.crash], func(t *testing.T) {
			h := newHarness(t)
			ctx := ctxT(t)
			sb, err := h.e.Create(ctx, restartSpec(h, c.policy))
			if err != nil {
				t.Fatal(err)
			}
			if c.crash {
				killVM(t, h, sb.ID)
			} else {
				powerOffGuest(t, h, sb.ID)
			}
			h.e.CheckExits(ctx)
			got, _ := h.e.Get(sb.ID)
			if got.State != c.state || got.Restarts.NextAt.IsZero() == c.restarts {
				t.Fatalf("after the VM ended: %s %q, restart pending %v", got.State, got.StateReason, !got.Restarts.NextAt.IsZero())
			}
			if !c.crash && got.StateReason != "vmm_exited: guest-poweroff" {
				t.Fatalf("a guest shutdown is recorded as %q", got.StateReason)
			}
			h.e.RestartDue(ctx)
			if c.restarts {
				waitFor(t, h, sb.ID, "the restart", running)
			} else if got, _ = h.e.Get(sb.ID); got.State != c.state || got.Restarts.Count != 0 {
				t.Fatalf("restarted against the policy: %s %+v", got.State, got.Restarts)
			}
		})
	}
}

// Stopping a sandbox whose restart is pending cancels the restart; a stop or sleep never
// triggers one.
func TestStopCancelsPendingRestart(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	sb, err := h.e.Create(ctx, restartSpec(h, sandbox.RestartAlways))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Sleep(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	h.e.CheckExits(ctx)
	if got, _ := h.e.Get(sb.ID); got.State != sandbox.Sleeping || !got.Restarts.NextAt.IsZero() {
		t.Fatalf("a sleep must not restart: %s %+v", got.State, got.Restarts)
	}
	if _, err := h.e.Start(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}

	clock := fakeClock(h)
	killVM(t, h, sb.ID)
	h.e.CheckExits(ctx)
	got, err := h.e.Stop(ctx, sb.ID, false)
	if err != nil || got.State != sandbox.Stopped || got.DesiredState != sandbox.Stopped || !got.Restarts.NextAt.IsZero() {
		t.Fatalf("stop of a sandbox waiting to restart: %+v %v", got, err)
	}
	clock.Add(int64(time.Hour))
	h.e.RestartDue(ctx)
	if got, _ = h.e.Get(sb.ID); got.State != sandbox.Stopped || got.Restarts.Count != 0 {
		t.Fatalf("restarted after a stop: %s %+v", got.State, got.Restarts)
	}
}

// A restart that cannot start (here: no memory left) is tried again after the backoff, and
// says why it failed.
func TestFailedRestartIsRetried(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	clock := fakeClock(h)
	sb, err := h.e.Create(ctx, restartSpec(h, sandbox.RestartOnFailure))
	if err != nil {
		t.Fatal(err)
	}
	full := func() (scheduler.HostCapacity, error) {
		return scheduler.HostCapacity{CPUs: 8, MemoryBytes: 1 << 30, DiskAvail: 200 << 30, Pressure: platform.PressureNormal}, nil
	}
	roomy := h.e.Host
	h.e.Host = full
	killVM(t, h, sb.ID)
	h.e.CheckExits(ctx)
	h.e.RestartDue(ctx)
	got := waitFor(t, h, sb.ID, "the failed restart", func(sb *sandbox.Sandbox) bool { return sb.Restarts.LastError != "" })
	if got.State != sandbox.Error || got.Restarts.Count != 1 || got.Restarts.NextAt.IsZero() {
		t.Fatalf("after a failed restart: %s %+v", got.State, got.Restarts)
	}

	h.e.Host = roomy
	clock.Add(int64(11 * time.Second))
	h.e.RestartDue(ctx)
	if got = waitFor(t, h, sb.ID, "the retried restart", running); got.Restarts.Count != 2 || got.Restarts.LastError != "" {
		t.Fatalf("after the retry: %+v", got.Restarts)
	}
}

// After the Mac reboots, recovery on daemon start brings back the sandboxes whose policy
// asks for it.
func TestRecoverRestartsAfterHostReboot(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	keep, err := h.e.Create(ctx, restartSpec(h, sandbox.RestartAlways))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := h.e.Create(ctx, restartSpec(h, ""))
	if err != nil {
		t.Fatal(err)
	}
	killVM(t, h, keep.ID)
	killVM(t, h, plain.ID)

	h.e = h.open() // the daemon starts again
	if _, err := h.e.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, h, keep.ID, "the restart on recovery", running)
	if got, _ := h.e.Get(plain.ID); got.State != sandbox.Error || got.StateReason != "vmm_lost" {
		t.Fatalf("a sandbox without a restart policy: %s %q", got.State, got.StateReason)
	}
}
