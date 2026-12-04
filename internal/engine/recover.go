package engine

import (
	"context"
	"time"

	"github.com/swissmarley/tupac/internal/driver"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/vmm"
)

// RecoveryReport describes what Recover found and fixed.
type RecoveryReport struct {
	Adopted        []string `json:"adopted"`        // running VMs re-attached
	Crashed        []string `json:"crashed"`        // VMs that died while we were away
	Interrupted    []string `json:"interrupted"`    // provisioning/starting that never finished
	Saved          []string `json:"saved"`          // VMs that exited after saving state
	LeasesFreed    []string `json:"leasesFreed"`    // slot leases without a VM-holding sandbox
	StrayKilled    []int    `json:"strayKilled"`    // tupac-vmm processes without a record
	OrphanDirs     []string `json:"orphanDirs"`     // sandbox dirs without a record (trashed)
	TrashedEntries []string `json:"trashedEntries"` // trash entries permanently deleted
}

// Recover reconciles persisted state with reality (RFC 0001 §9.5). It is idempotent and
// cheap enough to run before every CLI command and on daemon start.
func (e *Engine) Recover(ctx context.Context) (RecoveryReport, error) {
	var rep RecoveryReport
	err := e.locked(func() error {
		live, err := vz.LiveRecords(e.Cfg.Server.RuntimeDir)
		if err != nil {
			return err
		}
		all, err := e.Store.ListSandboxes(true)
		if err != nil {
			return err
		}
		now := e.Now().UTC()
		known := map[string]bool{}
		for _, sb := range all {
			if sb.State != sandbox.Destroyed {
				known[sb.ID] = true
			}
			_, alive := live[sb.ID]
			switch {
			case sb.State != sandbox.Destroyed && e.isBooting(sb.ID):
				// A boot in progress here owns the outcome, including the VM stopped while
				// a failed boot is being explained.
			case sb.State == sandbox.Destroyed:
				if alive { // destroyed record but VM still running: kill it
					_ = vmm.Terminate(live[sb.ID], 5*time.Second)
				}
			case sb.State.HasVM() && alive:
				// Re-attach the network: the VM keeps its address; tupac-vmm's relay resumes
				// sending frames to the (re-created) netstack socket.
				if err := e.attachNet(sb); err != nil {
					e.Log.Error("re-attach network", "sandbox", sb.ID, "err", err)
				}
				rep.Adopted = append(rep.Adopted, sb.ID)
			case sb.State.HasVM() && !alive:
				code, xreason, ok := 0, "", false
				if ins, isIns := e.Drivers[sb.Spec.OS].(driver.ExitInspector); isIns {
					code, xreason, ok = ins.LastExit(sb)
				}
				switch {
				case ok && code == vmm.ExitSaved && sb.State != sandbox.Starting:
					sb.State, sb.StateReason = sandbox.Sleeping, "saved"
					rep.Saved = append(rep.Saved, sb.ID)
				case ok && code == vmm.ExitClean && sb.State == sandbox.Stopping:
					sb.State, sb.StateReason = sandbox.Stopped, ""
				default:
					reason := "vmm_lost" // host reboot or hard crash: no exit file written
					if ok {
						reason = "vmm_exited: " + xreason
					}
					sb.State, sb.StateReason = sandbox.Error, reason
					rep.Crashed = append(rep.Crashed, sb.ID)
				}
				sb.UpdatedAt = now
				e.releaseSlot(ctx, sb)
				e.detachNet(sb.ID)
				if err := e.save(sb); err != nil {
					return err
				}
			case sb.State == sandbox.Provisioning && now.Sub(sb.UpdatedAt) > 30*time.Minute,
				sb.State == sandbox.Destroying && !alive && now.Sub(sb.UpdatedAt) > time.Minute:
				// Interrupted mid-operation. Destroying resumes via Destroy; provisioning is failed.
				if sb.State == sandbox.Destroying {
					continue
				}
				sb.State, sb.StateReason, sb.UpdatedAt = sandbox.Error, "interrupted", now
				e.releaseSlot(ctx, sb)
				rep.Interrupted = append(rep.Interrupted, sb.ID)
				if err := e.save(sb); err != nil {
					return err
				}
			}
		}
		// Heal leases: a lease must belong to a macOS sandbox in a slot-holding state.
		leases, err := e.Slots.Store.List(ctx, NodeID)
		if err != nil {
			return err
		}
		holders := map[string]bool{}
		for _, sb := range all {
			if sb.Spec.OS == sandbox.MacOS && sb.State.HoldsMacOSSlot() {
				holders[sb.ID] = true
			}
		}
		for _, l := range leases {
			if !holders[l.SandboxID] {
				if err := e.Slots.Store.Release(ctx, l.ID); err != nil {
					return err
				}
				rep.LeasesFreed = append(rep.LeasesFreed, l.SandboxID)
			}
		}
		if rep.StrayKilled, err = vz.KillStray(e.Cfg.Server.RuntimeDir, e.Log); err != nil {
			e.Log.Warn("stray scan failed", "err", err)
		}
		orphans, err := e.Storage.OrphanDirs(known)
		if err != nil {
			return err
		}
		for _, o := range orphans {
			if _, err := e.Storage.MoveToTrash(e.Storage.Layout.Sandbox(o)); err == nil {
				rep.OrphanDirs = append(rep.OrphanDirs, o)
			}
		}
		return nil
	})
	if err != nil {
		return rep, err
	}
	// Resume interrupted teardowns outside the lock.
	if all, err := e.Store.ListSandboxes(false); err == nil {
		for _, sb := range all {
			if sb.State == sandbox.Destroying {
				_, _ = e.Destroy(ctx, sb.ID)
			}
		}
	}
	rep.TrashedEntries, _ = e.Storage.EmptyTrash(e.Cfg.Storage.TrashGrace.D())
	e.DispatchQueue(ctx)
	return rep, nil
}

// ReapExpired destroys sandboxes past their TTL and sleeps idle ones (auto-sleep).
func (e *Engine) ReapExpired(ctx context.Context) (destroyed, slept []string) {
	all, err := e.Store.ListSandboxes(false)
	if err != nil {
		return nil, nil
	}
	now := e.Now().UTC()
	for _, sb := range all {
		if !sb.ExpiresAt.IsZero() && now.After(sb.ExpiresAt) {
			if _, err := e.Destroy(ctx, sb.ID); err == nil {
				destroyed = append(destroyed, sb.ID)
			}
			continue
		}
		if sb.State == sandbox.Running && sb.Spec.Lifecycle.AutoSleepAfter > 0 && now.Sub(sb.LastActivity) > sb.Spec.Lifecycle.AutoSleepAfter {
			if _, err := e.Sleep(ctx, sb.ID); err == nil {
				slept = append(slept, sb.ID)
			}
		}
	}
	return destroyed, slept
}
