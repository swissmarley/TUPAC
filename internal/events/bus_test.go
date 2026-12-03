package events

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/state"
)

func TestPublishSubscribeReplay(t *testing.T) {
	st, err := state.OpenSQLite(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := New(st, nil)
	ch, cancel := b.Subscribe(8)
	defer cancel()
	b.Emit("sandbox.running", "sbx-1", map[string]any{"id": "sbx-1"})
	b.Emit("sandbox.stopped", "sbx-1", nil)
	e1, e2 := <-ch, <-ch
	if e1.Type != "sandbox.running" || e2.Seq != e1.Seq+1 {
		t.Fatalf("events %+v %+v", e1, e2)
	}
	replay, _ := b.Since(e1.Seq, 10)
	if len(replay) != 1 || replay[0].Type != "sandbox.stopped" {
		t.Fatalf("replay %+v", replay)
	}
}

func TestSlowSubscriberIsDroppedNotBlocking(t *testing.T) {
	b := New(nil, nil)
	ch, cancel := b.Subscribe(2)
	defer cancel()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			b.Emit("x", "", nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publisher blocked by a slow subscriber")
	}
	n := 0
	for range ch {
		n++
	}
	if n != 2 {
		t.Fatalf("expected the 2 buffered events before the drop, got %d", n)
	}
}

func TestWaitFor(t *testing.T) {
	b := New(nil, nil)
	var ready atomic.Bool
	go func() {
		time.Sleep(50 * time.Millisecond)
		ready.Store(true)
		b.Emit("sandbox.running", "x", nil)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	t0 := time.Now()
	if err := b.WaitFor(ctx, time.Minute, func() (bool, error) { return ready.Load(), nil }); err != nil {
		t.Fatal(err)
	}
	if time.Since(t0) > time.Second {
		t.Fatal("WaitFor should wake on the event, not the poll interval")
	}
}
