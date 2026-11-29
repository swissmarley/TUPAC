// Package scheduler implements admission control, the macOS slot pool (Apple's limit of
// two concurrent macOS guests per host) and the FIFO/priority capacity queue.
package scheduler

import (
	"context"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/sandbox"
)

// ErrNoSlot is returned by a LeaseStore when every slot index is taken.
var ErrNoSlot = errors.New("scheduler: no free macOS slot")

// Lease grants one macOS slot on one node to one sandbox.
type Lease struct {
	ID         string    `json:"id"`
	NodeID     string    `json:"nodeId"`
	Slot       int       `json:"slot"`
	SandboxID  string    `json:"sandboxId"`
	Epoch      int64     `json:"epoch"`
	AcquiredAt time.Time `json:"acquiredAt"`
}

// LeaseStore persists leases. Implementations must make Acquire atomic: the invariant
// "at most `total` leases per node, unique slot index" must hold under concurrency.
// (Phase 3 adds a SQLite implementation backed by UNIQUE(node_id, slot_index).)
type LeaseStore interface {
	Acquire(ctx context.Context, nodeID, sandboxID string, total int, now time.Time) (Lease, error)
	Release(ctx context.Context, leaseID string) error
	List(ctx context.Context, nodeID string) ([]Lease, error)
	ForSandbox(ctx context.Context, sandboxID string) (Lease, bool, error)
}

// MemLeaseStore is an in-memory LeaseStore (single process).
type MemLeaseStore struct {
	mu     sync.Mutex
	leases map[string]Lease
	epoch  int64
}

// NewMemLeaseStore returns an empty in-memory store.
func NewMemLeaseStore() *MemLeaseStore { return &MemLeaseStore{leases: map[string]Lease{}} }

// Acquire implements LeaseStore. It is idempotent per sandbox.
func (s *MemLeaseStore) Acquire(_ context.Context, nodeID, sandboxID string, total int, now time.Time) (Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := map[int]bool{}
	for _, l := range s.leases {
		if l.SandboxID == sandboxID {
			return l, nil
		}
		if l.NodeID == nodeID {
			taken[l.Slot] = true
		}
	}
	for slot := 0; slot < total; slot++ {
		if !taken[slot] {
			s.epoch++
			l := Lease{ID: ids.New(ids.Lease), NodeID: nodeID, Slot: slot, SandboxID: sandboxID, Epoch: s.epoch, AcquiredAt: now}
			s.leases[l.ID] = l
			return l, nil
		}
	}
	return Lease{}, ErrNoSlot
}

// Release implements LeaseStore (idempotent).
func (s *MemLeaseStore) Release(_ context.Context, leaseID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.leases, leaseID)
	return nil
}

// List implements LeaseStore.
func (s *MemLeaseStore) List(_ context.Context, nodeID string) ([]Lease, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Lease
	for _, l := range s.leases {
		if l.NodeID == nodeID {
			out = append(out, l)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slot < out[j].Slot })
	return out, nil
}

// ForSandbox implements LeaseStore.
func (s *MemLeaseStore) ForSandbox(_ context.Context, sandboxID string) (Lease, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, l := range s.leases {
		if l.SandboxID == sandboxID {
			return l, true, nil
		}
	}
	return Lease{}, false, nil
}

// SlotPool is the controller-side accounting of macOS slots on one node (layer 1 of 3).
type SlotPool struct {
	Store  LeaseStore
	NodeID string
	Total  int // min(2, compute.macos.max_slots)
	// Foreign returns how many macOS VMs not managed by TUPAC are currently running
	// (Tart, UTM, ...). They count against Apple's limit too.
	Foreign func() int
	// QueueLen returns how many macOS requests are queued (for error payloads).
	QueueLen func() int
	// RetryAfter estimates when a slot may free up.
	RetryAfter time.Duration
	Now        func() time.Time
}

func (p *SlotPool) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func (p *SlotPool) foreign() int {
	if p.Foreign == nil {
		return 0
	}
	return p.Foreign()
}

// Acquire reserves a slot for sandboxID, or returns a capacity Problem (HTTP 429).
func (p *SlotPool) Acquire(ctx context.Context, sandboxID string) (Lease, error) {
	if l, ok, err := p.Store.ForSandbox(ctx, sandboxID); err != nil || ok {
		return l, err
	}
	effective := p.Total - p.foreign()
	if effective < 0 {
		effective = 0
	}
	l, err := p.Store.Acquire(ctx, p.NodeID, sandboxID, effective, p.now())
	if errors.Is(err, ErrNoSlot) {
		info, ierr := p.Info(ctx)
		if ierr != nil {
			return Lease{}, ierr
		}
		ra := p.RetryAfter
		if ra == 0 {
			ra = 60 * time.Second
		}
		return Lease{}, sandbox.ErrMacOSSlotsExhausted(info, ra)
	}
	return l, err
}

// Release frees the lease held by sandboxID (idempotent).
func (p *SlotPool) Release(ctx context.Context, sandboxID string) error {
	l, ok, err := p.Store.ForSandbox(ctx, sandboxID)
	if err != nil || !ok {
		return err
	}
	return p.Store.Release(ctx, l.ID)
}

// Info returns current slot usage.
func (p *SlotPool) Info(ctx context.Context) (sandbox.SlotsInfo, error) {
	leases, err := p.Store.List(ctx, p.NodeID)
	if err != nil {
		return sandbox.SlotsInfo{}, err
	}
	q := 0
	if p.QueueLen != nil {
		q = p.QueueLen()
	}
	return sandbox.SlotsInfo{Total: p.Total, Used: len(leases), Foreign: p.foreign(), Queued: q}, nil
}

// Free reports how many slots are currently available.
func (p *SlotPool) Free(ctx context.Context) (int, error) {
	info, err := p.Info(ctx)
	if err != nil {
		return 0, err
	}
	free := info.Total - info.Used - info.Foreign
	if free < 0 {
		free = 0
	}
	return free, nil
}

// HardGate is the worker-side gate (layer 2 of 3): a local semaphore checked right before
// a macOS VMM process is spawned, independent of controller accounting.
type HardGate struct {
	mu    sync.Mutex
	limit int
	held  map[string]bool
}

// NewHardGate returns a gate admitting at most limit (clamped to 2) holders.
func NewHardGate(limit int) *HardGate {
	if limit > 2 {
		limit = 2
	}
	return &HardGate{limit: limit, held: map[string]bool{}}
}

// TryEnter admits sandboxID if a slot is free (idempotent for an existing holder).
func (g *HardGate) TryEnter(sandboxID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held[sandboxID] {
		return true
	}
	if len(g.held) >= g.limit {
		return false
	}
	g.held[sandboxID] = true
	return true
}

// Leave releases sandboxID's slot (idempotent).
func (g *HardGate) Leave(sandboxID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.held, sandboxID)
}

// Held returns the number of holders.
func (g *HardGate) Held() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.held)
}
