package engine

import (
	"context"
	"time"

	"github.com/swissmarley/tupac/internal/driver"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/vmm"
)

// vmEnd is how a VM that was expected to run ended.
type vmEnd int

const (
	vmSaved        vmEnd = iota // it saved its memory and exited: a sleep
	vmStopped                   // it stopped cleanly while TUPAC was stopping it
	vmGuestStopped              // the guest shut down without TUPAC asking
	vmFailed                    // it exited with an error, or vanished without an exit file
)

// reapVM records how the VM of sb, which was expected to run, ended, frees its macOS slot
// and network, and schedules an automatic restart if the restart policy asks for one.
// Callers hold the store lock and save sb.
func (e *Engine) reapVM(ctx context.Context, sb *sandbox.Sandbox, now time.Time) vmEnd {
	code, xreason, ok := 0, "", false
	if ins, isIns := e.Drivers[sb.Spec.OS].(driver.ExitInspector); isIns {
		code, xreason, ok = ins.LastExit(sb)
	}
	end := vmFailed
	switch {
	case ok && code == vmm.ExitSaved && sb.State != sandbox.Starting:
		sb.State, sb.StateReason, end = sandbox.Sleeping, "saved", vmSaved
	case ok && code == vmm.ExitClean && sb.State == sandbox.Stopping:
		sb.State, sb.StateReason, end = sandbox.Stopped, "", vmStopped
	case ok && code == vmm.ExitClean && (sb.State == sandbox.Running || sb.State == sandbox.Snapshotting):
		// Nobody asked it to stop: the guest shut down from inside, or because the Mac did.
		sb.State, sb.StateReason, end = sandbox.Stopped, "vmm_exited: "+xreason, vmGuestStopped
	default:
		reason := "vmm_lost" // host reboot or hard crash: no exit file written
		if ok {
			reason = "vmm_exited: " + xreason
		}
		sb.State, sb.StateReason = sandbox.Error, reason
	}
	sb.UpdatedAt = now
	e.releaseSlot(ctx, sb)
	e.detachNet(sb.ID)
	if (end == vmGuestStopped || end == vmFailed) && sb.DesiredState == sandbox.Running &&
		sb.Spec.WantsRestart(end == vmFailed) {
		if !sb.StartedAt.IsZero() && now.Sub(sb.StartedAt) >= sandbox.RestartResetAfter {
			sb.Restarts.Streak = 0 // it ran long enough: back to an immediate restart
		}
		sb.Restarts.NextAt = now.Add(sandbox.RestartBackoff(sb.Restarts.Streak))
	}
	return end
}

// CheckExits notices VMs that ended since the last look and records how, freeing what they
// held. It is the cheap part of Recover, run every few seconds so restart policies act
// promptly. Sandboxes that are starting are left to their boot (and to Recover).
func (e *Engine) CheckExits(ctx context.Context) {
	live, err := vz.LiveRecords(e.Cfg.Server.RuntimeDir)
	if err != nil {
		return
	}
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return
	}
	reaped := false
	for _, sb := range all {
		if _, alive := live[sb.ID]; alive || !watchedForExit(sb.State) || e.isBooting(sb.ID) {
			continue
		}
		_ = e.locked(func() error {
			cur, err := e.Store.GetSandbox(sb.ID)
			if err != nil || !watchedForExit(cur.State) || e.isBooting(cur.ID) {
				return err
			}
			if d, derr := e.driverFor(cur); derr == nil {
				if alive, _ := d.Alive(ctx, cur); alive {
					return nil // started again since the listing
				}
			}
			end := e.reapVM(ctx, cur, e.Now().UTC())
			e.Log.Info("sandbox VM ended", "sandbox", cur.ID, "state", cur.State, "reason", cur.StateReason,
				"restartAt", cur.Restarts.NextAt, "failed", end == vmFailed)
			reaped = true
			return e.save(cur)
		})
	}
	if reaped {
		e.DispatchQueue(ctx) // the freed capacity may admit queued sandboxes
	}
}

// watchedForExit reports whether CheckExits looks for a VM that ended in state s.
func watchedForExit(s sandbox.State) bool {
	return s == sandbox.Running || s == sandbox.Snapshotting || s == sandbox.Stopping
}

// RestartDue starts the sandboxes whose automatic restart is due. A restart that fails is
// tried again after the next backoff.
func (e *Engine) RestartDue(ctx context.Context) {
	if e.Frozen() {
		return // the kill switch is engaged: nothing starts
	}
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return
	}
	now := e.Now().UTC()
	for _, sb := range all {
		if sb.Restarts.NextAt.IsZero() || now.Before(sb.Restarts.NextAt) || e.isBooting(sb.ID) {
			continue
		}
		var due *sandbox.Sandbox
		_ = e.locked(func() error {
			cur, err := e.Store.GetSandbox(sb.ID)
			if err != nil || cur.Restarts.NextAt.IsZero() || now.Before(cur.Restarts.NextAt) {
				return err
			}
			cur.Restarts.NextAt = time.Time{}
			if cur.DesiredState == sandbox.Running && (cur.State == sandbox.Error || cur.State == sandbox.Stopped) {
				cur.Restarts.Count++
				cur.Restarts.Streak++
				due = cur
			}
			return e.save(cur) // otherwise stopped, started or removed since: nothing to do
		})
		if due == nil {
			continue
		}
		id := due.ID
		e.Log.Info("restarting sandbox", "sandbox", id, "policy", due.Spec.Lifecycle.RestartPolicy,
			"restart", due.Restarts.Count, "after", due.StateReason)
		e.emit("sandbox.restart", id, map[string]any{"id": id, "name": due.Spec.Name,
			"policy": due.Spec.Lifecycle.RestartPolicy, "count": due.Restarts.Count, "after": due.StateReason})
		e.Go(func(bg context.Context) {
			if _, err := e.Start(bg, id); err != nil {
				e.restartFailed(id, err)
			}
		})
	}
}

// restartFailed schedules the next attempt after an automatic restart failed.
func (e *Engine) restartFailed(id string, cause error) {
	var next time.Time
	_ = e.locked(func() error {
		sb, err := e.Store.GetSandbox(id)
		if err != nil || sb.DesiredState != sandbox.Running || !sb.Restarts.NextAt.IsZero() ||
			(sb.State != sandbox.Error && sb.State != sandbox.Stopped) {
			return err
		}
		sb.Restarts.LastError = cause.Error()
		sb.Restarts.NextAt = e.Now().UTC().Add(sandbox.RestartBackoff(sb.Restarts.Streak))
		next = sb.Restarts.NextAt
		return e.save(sb)
	})
	e.Log.Warn("automatic restart failed", "sandbox", id, "err", cause, "nextAttempt", next)
}
