package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/swissmarley/tupac/internal/driver"
	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/storage"
)

var errNoSnapshots = &sandbox.Problem{Type: "feature/unsupported", Title: "Snapshots unsupported", Status: 501,
	Detail: "the configured state store does not persist snapshots"}

func (e *Engine) snapshotter(sb *sandbox.Sandbox) (driver.Snapshotter, error) {
	d, err := e.driverFor(sb)
	if err != nil {
		return nil, err
	}
	s, ok := d.(driver.Snapshotter)
	if !ok {
		return nil, &sandbox.Problem{Type: "feature/unsupported", Title: "Snapshots unsupported", Status: 501, Detail: "driver cannot snapshot"}
	}
	return s, nil
}

const stateFile = "state.vzsave"

// SnapshotOptions configures Snapshot.
type SnapshotOptions struct {
	Name string
	// IncludeMemory also saves the VM's memory so Restore resumes exactly where it was
	// (restore in place only; new sandboxes cloned from a snapshot always cold boot).
	IncludeMemory bool
}

// Snapshot captures a sandbox's disks (CoW clones, O(1) on APFS) and optionally its memory.
// A running VM is paused for the duration of the clone so disks and memory are consistent.
func (e *Engine) Snapshot(ctx context.Context, idOrName string, opt SnapshotOptions) (*sandbox.Snapshot, error) {
	if e.Snapshots == nil {
		return nil, errNoSnapshots
	}
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	sn, err := e.snapshotter(sb)
	if err != nil {
		return nil, err
	}
	running := false
	err = e.locked(func() error {
		cur, err := e.Store.GetSandbox(sb.ID)
		if err != nil {
			return err
		}
		*sb = *cur
		switch sb.State {
		case sandbox.Running:
			running = true
			if err := sb.Transition(sandbox.Snapshotting, "", e.Now().UTC()); err != nil {
				return sandbox.ErrState(err)
			}
			return e.save(sb)
		case sandbox.Stopped, sandbox.Sleeping, sandbox.Error:
			return nil
		default:
			return sandbox.ErrState(fmt.Errorf("cannot snapshot a sandbox in state %s", sb.State))
		}
	})
	if err != nil {
		return nil, err
	}
	snap := &sandbox.Snapshot{
		ID: ids.New(ids.Snapshot), SandboxID: sb.ID, Name: opt.Name, OS: sb.Spec.OS, Image: sb.Spec.Image,
		Resources: sb.Spec.Resources, CreatedAt: e.Now().UTC(),
	}
	snapDir := e.Storage.Layout.Snapshot(snap.ID)
	finish := func(cause error) error {
		if running {
			resumeErr := sn.Resume(ctx, sb)
			_ = e.locked(func() error {
				cur, err := e.Store.GetSandbox(sb.ID)
				if err == nil {
					*sb = *cur
				}
				if resumeErr != nil {
					_ = sb.Transition(sandbox.Error, "resume after snapshot failed: "+resumeErr.Error(), e.Now().UTC())
				} else {
					_ = sb.Transition(sandbox.Running, "", e.Now().UTC())
				}
				return e.save(sb)
			})
			if cause == nil {
				cause = resumeErr
			}
		}
		if cause != nil {
			_ = os.RemoveAll(snapDir)
		}
		return cause
	}
	if running {
		if err := sn.Pause(ctx, sb); err != nil {
			return nil, finish(fmt.Errorf("pause: %w", err))
		}
	}
	for _, f := range sn.Disks(sb) {
		if _, err := e.Storage.Clone(f, filepath.Join(snapDir, filepath.Base(f))); err != nil {
			return nil, finish(err)
		}
	}
	// Memory state is bound to the machine identifier (macOS and Linux guests): keep it for
	// restore-in-place.
	mid := filepath.Join(e.Storage.Layout.Sandbox(sb.ID), image.MachineIDFile)
	if _, err := os.Stat(mid); err == nil {
		if _, err := e.Storage.Clone(mid, filepath.Join(snapDir, image.MachineIDFile)); err != nil {
			return nil, finish(err)
		}
	}
	if opt.IncludeMemory {
		statePath := filepath.Join(snapDir, stateFile)
		switch {
		case running:
			if err := sn.SaveState(ctx, sb, statePath); err != nil {
				return nil, finish(fmt.Errorf("save memory: %w", err))
			}
		case sb.State == sandbox.Sleeping:
			if _, err := e.Storage.Clone(sn.StatePath(sb), statePath); err != nil {
				return nil, finish(err)
			}
		default:
			return nil, finish(sandbox.ErrState(fmt.Errorf("includeMemory needs a running or sleeping sandbox (state %s)", sb.State)))
		}
		snap.HasMemory = true
	}
	if n, err := storage.Allocated(snapDir); err == nil {
		snap.SizeBytes = n
	}
	if err := e.Snapshots.SaveSnapshot(snap); err != nil {
		return nil, finish(err)
	}
	if err := finish(nil); err != nil {
		return snap, err
	}
	e.emit("snapshot.created", snap.ID, map[string]any{"id": snap.ID, "sandboxId": sb.ID, "hasMemory": snap.HasMemory})
	return snap, nil
}

// RestoreOptions configures Restore.
type RestoreOptions struct {
	Start bool
}

// Restore replaces a sandbox's disks (and memory, if captured) with a snapshot of the same
// sandbox. A running sandbox is stopped first. The previous disks go to the trash.
func (e *Engine) Restore(ctx context.Context, idOrName, snapshotID string, opt RestoreOptions) (*sandbox.Sandbox, error) {
	if e.Snapshots == nil {
		return nil, errNoSnapshots
	}
	sb, err := e.Get(idOrName)
	if err != nil {
		return nil, err
	}
	snap, err := e.Snapshots.GetSnapshot(snapshotID)
	if err != nil {
		return nil, sandbox.ErrNotFound("snapshot", snapshotID)
	}
	if snap.SandboxID != sb.ID {
		return nil, sandbox.ErrInvalid(fmt.Errorf("snapshot %s belongs to %s; create a new sandbox from it instead (source.snapshot)", snap.ID, snap.SandboxID))
	}
	sn, err := e.snapshotter(sb)
	if err != nil {
		return nil, err
	}
	if sb.State == sandbox.Running {
		if sb, err = e.Stop(ctx, sb.ID, false); err != nil {
			return sb, err
		}
	}
	err = e.locked(func() error {
		cur, err := e.Store.GetSandbox(sb.ID)
		if err != nil {
			return err
		}
		*sb = *cur
		if err := sb.Transition(sandbox.Restoring, "snapshot "+snap.ID, e.Now().UTC()); err != nil {
			return sandbox.ErrState(err)
		}
		return e.save(sb)
	})
	if err != nil {
		return nil, err
	}
	fail := func(cause error) (*sandbox.Sandbox, error) {
		_ = e.locked(func() error {
			_ = sb.Transition(sandbox.Error, "restore failed: "+cause.Error(), e.Now().UTC())
			return e.save(sb)
		})
		return sb, cause
	}
	dir := e.Storage.Layout.Sandbox(sb.ID)
	for _, f := range sn.Disks(sb) {
		src := filepath.Join(e.Storage.Layout.Snapshot(snap.ID), filepath.Base(f))
		if _, err := os.Stat(src); err != nil {
			return fail(fmt.Errorf("snapshot file missing: %w", err))
		}
		if _, err := e.Storage.MoveToTrash(f); err != nil {
			return fail(err)
		}
		if _, err := e.Storage.Clone(src, f); err != nil {
			return fail(err)
		}
	}
	statePath := sn.StatePath(sb)
	_ = os.Remove(statePath)
	target := sandbox.Stopped
	if snap.HasMemory {
		if _, err := e.Storage.Clone(filepath.Join(e.Storage.Layout.Snapshot(snap.ID), stateFile), statePath); err != nil {
			return fail(err)
		}
		if mid := filepath.Join(e.Storage.Layout.Snapshot(snap.ID), "machine-id.bin"); fileExists(mid) {
			_ = os.Remove(filepath.Join(dir, "machine-id.bin"))
			if _, err := e.Storage.Clone(mid, filepath.Join(dir, "machine-id.bin")); err != nil {
				return fail(err)
			}
		}
		target = sandbox.Sleeping
	}
	if err := e.locked(func() error {
		if err := sb.Transition(target, "restored from "+snap.ID, e.Now().UTC()); err != nil {
			return err
		}
		return e.save(sb)
	}); err != nil {
		return sb, err
	}
	e.emit("snapshot.restored", snap.ID, map[string]any{"id": snap.ID, "sandboxId": sb.ID})
	if opt.Start {
		return e.Start(ctx, sb.ID)
	}
	return sb, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// cloneFromSnapshot seeds a new sandbox's directory with a snapshot's disks (disk-only:
// memory is never forked, and macOS sandboxes get a fresh machine identifier).
func (e *Engine) cloneFromSnapshot(sb *sandbox.Sandbox, snap *sandbox.Snapshot) error {
	dir := e.Storage.Layout.Sandbox(sb.ID)
	src := e.Storage.Layout.Snapshot(snap.ID)
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, ent := range entries {
		name := ent.Name()
		if name == stateFile || name == "machine-id.bin" {
			continue
		}
		dst := filepath.Join(dir, name)
		if _, err := e.Storage.Clone(filepath.Join(src, name), dst); err != nil {
			return err
		}
		if name == "disk.img" {
			if want := int64(sb.Spec.Resources.DiskBytes()); want > 0 {
				if err := storage.Grow(dst, want); err != nil && !errors.Is(err, storage.ErrShrink) {
					return err
				}
			}
		}
	}
	return nil
}

// ListSnapshots returns snapshots (optionally of one sandbox).
func (e *Engine) ListSnapshots(sandboxID string) ([]*sandbox.Snapshot, error) {
	if e.Snapshots == nil {
		return nil, errNoSnapshots
	}
	return e.Snapshots.ListSnapshots(sandboxID)
}

// GetSnapshot returns one snapshot.
func (e *Engine) GetSnapshot(id string) (*sandbox.Snapshot, error) {
	if e.Snapshots == nil {
		return nil, errNoSnapshots
	}
	s, err := e.Snapshots.GetSnapshot(id)
	if err != nil {
		return nil, sandbox.ErrNotFound("snapshot", id)
	}
	return s, nil
}

// DeleteSnapshot removes a snapshot and trashes its files.
func (e *Engine) DeleteSnapshot(id string) error {
	snap, err := e.GetSnapshot(id)
	if err != nil {
		return err
	}
	if _, err := e.Storage.MoveToTrash(e.Storage.Layout.Snapshot(snap.ID)); err != nil {
		return err
	}
	if err := e.Snapshots.DeleteSnapshot(id); err != nil {
		return err
	}
	e.emit("snapshot.deleted", id, map[string]any{"id": id})
	return nil
}
