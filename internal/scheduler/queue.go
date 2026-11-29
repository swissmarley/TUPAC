package scheduler

import (
	"sort"
	"sync"
	"time"
)

// QueueItem is a sandbox waiting for capacity.
type QueueItem struct {
	SandboxID  string    `json:"sandboxId"`
	Class      string    `json:"class"` // "macos" or "linux"
	Priority   int       `json:"priority"`
	EnqueuedAt time.Time `json:"enqueuedAt"`
	Deadline   time.Time `json:"deadline"`
	seq        uint64
}

// Queue orders waiting sandboxes by priority (higher first), then FIFO.
type Queue struct {
	mu    sync.Mutex
	items []*QueueItem
	seq   uint64
}

// NewQueue returns an empty queue.
func NewQueue() *Queue { return &Queue{} }

func (q *Queue) sortLocked() {
	sort.SliceStable(q.items, func(i, j int) bool {
		if q.items[i].Priority != q.items[j].Priority {
			return q.items[i].Priority > q.items[j].Priority
		}
		return q.items[i].seq < q.items[j].seq
	})
}

// Push enqueues an item (re-pushing an existing sandbox updates it in place) and returns
// its 1-based position within its class.
func (q *Queue) Push(it QueueItem) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.items {
		if e.SandboxID == it.SandboxID {
			e.Priority, e.Deadline, e.Class = it.Priority, it.Deadline, it.Class
			q.sortLocked()
			return q.positionLocked(it.SandboxID)
		}
	}
	q.seq++
	c := it
	c.seq = q.seq
	q.items = append(q.items, &c)
	q.sortLocked()
	return q.positionLocked(it.SandboxID)
}

func (q *Queue) positionLocked(id string) int {
	var class string
	for _, e := range q.items {
		if e.SandboxID == id {
			class = e.Class
		}
	}
	pos := 0
	for _, e := range q.items {
		if e.Class == class {
			pos++
			if e.SandboxID == id {
				return pos
			}
		}
	}
	return 0
}

// Position returns the 1-based position of id within its class, or 0 if absent.
func (q *Queue) Position(id string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.positionLocked(id)
}

// Remove deletes id from the queue and reports whether it was present.
func (q *Queue) Remove(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for i, e := range q.items {
		if e.SandboxID == id {
			q.items = append(q.items[:i], q.items[i+1:]...)
			return true
		}
	}
	return false
}

// Peek returns the head of a class without removing it.
func (q *Queue) Peek(class string) (QueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.items {
		if e.Class == class {
			return *e, true
		}
	}
	return QueueItem{}, false
}

// Expire removes and returns items whose deadline passed.
func (q *Queue) Expire(now time.Time) []QueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	var expired []QueueItem
	kept := q.items[:0]
	for _, e := range q.items {
		if !e.Deadline.IsZero() && !now.Before(e.Deadline) {
			expired = append(expired, *e)
			continue
		}
		kept = append(kept, e)
	}
	q.items = kept
	return expired
}

// Len returns the number of items in a class ("" = all).
func (q *Queue) Len(class string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, e := range q.items {
		if class == "" || e.Class == class {
			n++
		}
	}
	return n
}

// Items returns a snapshot of the queue in dispatch order.
func (q *Queue) Items() []QueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]QueueItem, len(q.items))
	for i, e := range q.items {
		out[i] = *e
	}
	return out
}
