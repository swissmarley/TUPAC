// Package events is TUPAC's event bus: every event is persisted (audit log, SSE replay via
// Last-Event-ID) and fanned out to in-process subscribers (SSE streams, ?wait= requests).
package events

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/swissmarley/tupac/internal/state"
)

// Persister stores events (implemented by state.SQLiteStore).
type Persister interface {
	AppendEvent(state.Event) (int64, error)
	EventsSince(after int64, limit int) ([]state.Event, error)
}

// Bus publishes events.
type Bus struct {
	Store Persister
	Log   *slog.Logger

	mu     sync.Mutex
	subs   map[int]*sub
	nextID int
	memSeq int64
	ring   []state.Event // used when Store is nil
}

type sub struct {
	ch      chan state.Event
	dropped bool
}

// New returns a bus persisting to store (which may be nil for memory-only use).
func New(store Persister, log *slog.Logger) *Bus {
	if log == nil {
		log = slog.Default()
	}
	return &Bus{Store: store, Log: log, subs: map[int]*sub{}}
}

// Emit implements engine.Emitter.
func (b *Bus) Emit(typ, subject string, payload any) {
	b.Publish(typ, subject, "", payload)
}

// Publish persists and fans out an event.
func (b *Bus) Publish(typ, subject, actor string, payload any) state.Event {
	raw, err := json.Marshal(payload)
	if err != nil || payload == nil {
		raw = json.RawMessage("{}")
	}
	e := state.Event{Time: time.Now().UTC(), Type: typ, Subject: subject, Actor: actor, Payload: raw}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.Store != nil {
		seq, err := b.Store.AppendEvent(e)
		if err != nil {
			b.Log.Error("persist event", "type", typ, "err", err)
		}
		e.Seq = seq
	} else {
		b.memSeq++
		e.Seq = b.memSeq
		b.ring = append(b.ring, e)
		if len(b.ring) > 10000 {
			b.ring = b.ring[len(b.ring)-10000:]
		}
	}
	for id, s := range b.subs {
		select {
		case s.ch <- e:
		default:
			// Slow consumer: never block publishers. The subscriber learns it missed events
			// (channel closed) and can resume from its last seq via Since.
			s.dropped = true
			close(s.ch)
			delete(b.subs, id)
		}
	}
	return e
}

// Subscribe returns a channel of future events and a cancel function. The channel is closed
// if the subscriber falls more than buf events behind.
func (b *Bus) Subscribe(buf int) (<-chan state.Event, func()) {
	if buf <= 0 {
		buf = 256
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID
	b.nextID++
	s := &sub{ch: make(chan state.Event, buf)}
	b.subs[id] = s
	return s.ch, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if cur, ok := b.subs[id]; ok { // absent if already dropped (and closed)
			delete(b.subs, id)
			close(cur.ch)
		}
	}
}

// Since returns persisted events after seq.
func (b *Bus) Since(seq int64, limit int) ([]state.Event, error) {
	if b.Store != nil {
		return b.Store.EventsSince(seq, limit)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []state.Event
	for _, e := range b.ring {
		if e.Seq > seq {
			out = append(out, e)
			if limit > 0 && len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

// WaitFor blocks until check() returns true, re-evaluating it on every event and at least
// every poll interval (so it never misses a transition between check and subscribe).
func (b *Bus) WaitFor(ctx context.Context, poll time.Duration, check func() (bool, error)) error {
	ch, cancel := b.Subscribe(64)
	defer cancel()
	if poll <= 0 {
		poll = time.Second
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		ok, err := check()
		if err != nil || ok {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, open := <-ch:
			if !open {
				ch, cancel = b.Subscribe(64)
				defer cancel()
			}
		case <-t.C:
		}
	}
}

// LastSeq returns the newest event sequence number.
func (b *Bus) LastSeq() int64 {
	if ls, ok := b.Store.(interface{ LastEventSeq() (int64, error) }); ok && b.Store != nil {
		n, _ := ls.LastEventSeq()
		return n
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.memSeq
}
