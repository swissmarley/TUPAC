package state

import (
	"time"

	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/scheduler"
)

// Store is what the engine needs from persistence. FileStore (JSON + flock) serves tests
// and single-process tools; SQLiteStore is the daemon's store.
type Store interface {
	// Lock serializes read-modify-write cycles on sandbox records and admissions.
	Lock() (func(), error)
	SaveSandbox(sb *sandbox.Sandbox) error
	GetSandbox(idOrName string) (*sandbox.Sandbox, error)
	ListSandboxes(includeDestroyed bool) ([]*sandbox.Sandbox, error)
	PruneTombstones(age time.Duration, now time.Time) (int, error)
	LeaseStore() scheduler.LeaseStore
	Foreign(now time.Time) int
	SetForeign(n int, now time.Time) error
}

// LeaseStore implements Store.
func (s *FileStore) LeaseStore() scheduler.LeaseStore { return s.Leases() }

var _ Store = (*FileStore)(nil)
