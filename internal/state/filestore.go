// Package state persists engine state. Phase 2 uses JSON files guarded by flock(2), which
// keeps concurrent `tupac` CLI invocations consistent on one host. Phase 3 replaces this
// with the SQLite store behind the same methods.
package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/scheduler"
	"github.com/swissmarley/tupac/internal/vmm"
)

// FileStore stores one JSON document per sandbox plus a lease table.
type FileStore struct {
	Dir string
}

// Open creates the state directories.
func Open(dir string) (*FileStore, error) {
	for _, d := range []string{dir, filepath.Join(dir, "sandboxes")} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return nil, err
		}
	}
	return &FileStore{Dir: dir}, nil
}

// Lock takes the store-wide exclusive lock. Mutating engine operations hold it while they
// read-modify-write records, so two processes never admit into the same capacity.
func (s *FileStore) Lock() (func(), error) { return flock(filepath.Join(s.Dir, "engine.lock")) }

func flock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("state: lock %s: %w", path, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func (s *FileStore) sandboxPath(id string) string {
	return filepath.Join(s.Dir, "sandboxes", id+".json")
}

// ErrNotFound is returned for unknown records.
var ErrNotFound = errors.New("state: not found")

// SaveSandbox writes a sandbox record atomically.
func (s *FileStore) SaveSandbox(sb *sandbox.Sandbox) error {
	if !ids.Valid(ids.Sandbox, sb.ID) {
		return fmt.Errorf("state: invalid sandbox id %q", sb.ID)
	}
	return vmm.WriteJSON(s.sandboxPath(sb.ID), sb)
}

// GetSandbox reads a sandbox record by ID or unique name.
func (s *FileStore) GetSandbox(idOrName string) (*sandbox.Sandbox, error) {
	if ids.Valid(ids.Sandbox, idOrName) {
		var sb sandbox.Sandbox
		err := vmm.ReadJSON(s.sandboxPath(idOrName), &sb)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: sandbox %s", ErrNotFound, idOrName)
		}
		return &sb, err
	}
	all, err := s.ListSandboxes(false)
	if err != nil {
		return nil, err
	}
	var match []*sandbox.Sandbox
	for _, sb := range all {
		if sb.Spec.Name == idOrName || strings.HasPrefix(sb.ID, idOrName) && len(idOrName) >= 6 {
			match = append(match, sb)
		}
	}
	switch len(match) {
	case 0:
		return nil, fmt.Errorf("%w: sandbox %s", ErrNotFound, idOrName)
	case 1:
		return match[0], nil
	default:
		return nil, fmt.Errorf("state: %q matches %d sandboxes", idOrName, len(match))
	}
}

// ListSandboxes returns all records (destroyed ones only if includeDestroyed).
func (s *FileStore) ListSandboxes(includeDestroyed bool) ([]*sandbox.Sandbox, error) {
	entries, err := os.ReadDir(filepath.Join(s.Dir, "sandboxes"))
	if err != nil {
		return nil, err
	}
	var out []*sandbox.Sandbox
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var sb sandbox.Sandbox
		if err := vmm.ReadJSON(filepath.Join(s.Dir, "sandboxes", e.Name()), &sb); err != nil {
			continue
		}
		if sb.State == sandbox.Destroyed && !includeDestroyed {
			continue
		}
		out = append(out, &sb)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// PruneTombstones deletes destroyed records older than age.
func (s *FileStore) PruneTombstones(age time.Duration, now time.Time) (int, error) {
	all, err := s.ListSandboxes(true)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, sb := range all {
		if sb.State == sandbox.Destroyed && now.Sub(sb.UpdatedAt) > age {
			if err := os.Remove(s.sandboxPath(sb.ID)); err == nil {
				n++
			}
		}
	}
	return n, nil
}

// FileLeaseStore is a scheduler.LeaseStore persisted in leases.json under its own flock.
type FileLeaseStore struct {
	Path string
}

// Leases returns a lease store in the state directory.
func (s *FileStore) Leases() *FileLeaseStore {
	return &FileLeaseStore{Path: filepath.Join(s.Dir, "leases.json")}
}

type leaseFile struct {
	Epoch  int64             `json:"epoch"`
	Leases []scheduler.Lease `json:"leases"`
}

func (l *FileLeaseStore) update(fn func(*leaseFile) error) error {
	unlock, err := flock(l.Path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	var lf leaseFile
	if err := vmm.ReadJSON(l.Path, &lf); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := fn(&lf); err != nil {
		return err
	}
	return vmm.WriteJSON(l.Path, lf)
}

// Acquire implements scheduler.LeaseStore.
func (l *FileLeaseStore) Acquire(_ context.Context, nodeID, sandboxID string, total int, now time.Time) (scheduler.Lease, error) {
	var out scheduler.Lease
	err := l.update(func(lf *leaseFile) error {
		taken := map[int]bool{}
		for _, x := range lf.Leases {
			if x.SandboxID == sandboxID {
				out = x
				return nil
			}
			if x.NodeID == nodeID {
				taken[x.Slot] = true
			}
		}
		for slot := 0; slot < total; slot++ {
			if !taken[slot] {
				lf.Epoch++
				out = scheduler.Lease{ID: ids.New(ids.Lease), NodeID: nodeID, Slot: slot, SandboxID: sandboxID, Epoch: lf.Epoch, AcquiredAt: now}
				lf.Leases = append(lf.Leases, out)
				return nil
			}
		}
		return scheduler.ErrNoSlot
	})
	return out, err
}

// Release implements scheduler.LeaseStore.
func (l *FileLeaseStore) Release(_ context.Context, leaseID string) error {
	return l.update(func(lf *leaseFile) error {
		kept := lf.Leases[:0]
		for _, x := range lf.Leases {
			if x.ID != leaseID {
				kept = append(kept, x)
			}
		}
		lf.Leases = kept
		return nil
	})
}

// List implements scheduler.LeaseStore.
func (l *FileLeaseStore) List(_ context.Context, nodeID string) ([]scheduler.Lease, error) {
	var lf leaseFile
	if err := vmm.ReadJSON(l.Path, &lf); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var out []scheduler.Lease
	for _, x := range lf.Leases {
		if x.NodeID == nodeID {
			out = append(out, x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slot < out[j].Slot })
	return out, nil
}

// ForSandbox implements scheduler.LeaseStore.
func (l *FileLeaseStore) ForSandbox(_ context.Context, sandboxID string) (scheduler.Lease, bool, error) {
	var lf leaseFile
	if err := vmm.ReadJSON(l.Path, &lf); err != nil && !errors.Is(err, os.ErrNotExist) {
		return scheduler.Lease{}, false, err
	}
	for _, x := range lf.Leases {
		if x.SandboxID == sandboxID {
			return x, true, nil
		}
	}
	return scheduler.Lease{}, false, nil
}

// ForeignVMs records macOS VMs started by other tools, inferred when Virtualization.framework
// refuses a start although TUPAC holds fewer than two macOS VMs (RFC 0001 §6.2, layer 3).
type ForeignVMs struct {
	Count      int       `json:"count"`
	ObservedAt time.Time `json:"observedAt"`
}

// ForeignTTL bounds how long an inferred foreign VM count is trusted.
const ForeignTTL = 5 * time.Minute

func (s *FileStore) foreignPath() string { return filepath.Join(s.Dir, "foreign-vms.json") }

// Foreign returns the current (non-expired) foreign macOS VM estimate.
func (s *FileStore) Foreign(now time.Time) int {
	var f ForeignVMs
	if vmm.ReadJSON(s.foreignPath(), &f) != nil || now.Sub(f.ObservedAt) > ForeignTTL {
		return 0
	}
	return f.Count
}

// SetForeign records a foreign VM estimate (0 clears it).
func (s *FileStore) SetForeign(n int, now time.Time) error {
	if n <= 0 {
		err := os.Remove(s.foreignPath())
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return vmm.WriteJSON(s.foreignPath(), ForeignVMs{Count: n, ObservedAt: now})
}
