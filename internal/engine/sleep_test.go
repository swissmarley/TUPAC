package engine

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// linuxDriverLog sends the Linux driver's log to a buffer the test can read.
func linuxDriverLog(t *testing.T, h *harness) (*vz.Driver, *syncBuffer) {
	t.Helper()
	d, ok := h.e.Drivers[sandbox.Linux].(*vz.Driver)
	if !ok {
		t.Fatalf("linux driver is %T", h.e.Drivers[sandbox.Linux])
	}
	buf := &syncBuffer{}
	d.Log = slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return d, buf
}

const restoreFallbackMsg = "restoring the saved state failed"

// A saved state restores only into a VM with the platform identifier it was saved with (the
// fake VMM enforces this as Virtualization.framework does): a Linux sandbox keeps its
// generic machine identifier across boots, so waking restores the saved memory.
func TestLinuxSleepWakeRestoresSavedState(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	d, logs := linuxDriverLog(t, h)
	sb, err := h.e.Create(ctx, linuxSpec(h))
	if err != nil {
		t.Fatal(err)
	}
	mid := filepath.Join(h.e.Storage.Layout.Sandbox(sb.ID), image.MachineIDFile)
	before, err := os.ReadFile(mid)
	if err != nil || len(before) == 0 {
		t.Fatalf("the first boot must persist the machine identifier: %v", err)
	}
	if sb, err = h.e.Sleep(ctx, sb.ID); err != nil || sb.State != sandbox.Sleeping {
		t.Fatalf("sleep: %+v %v", sb, err)
	}
	if sb, err = h.e.Start(ctx, sb.ID); err != nil || sb.State != sandbox.Running {
		t.Fatalf("wake: %+v %v", sb, err)
	}
	if strings.Contains(logs.String(), restoreFallbackMsg) {
		t.Fatalf("wake fell back to a cold boot:\n%s", logs.String())
	}
	if _, err := os.Stat(d.StatePath(sb)); !os.IsNotExist(err) {
		t.Fatalf("the saved state must be consumed by the wake: %v", err)
	}
	if after, _ := os.ReadFile(mid); !bytes.Equal(after, before) {
		t.Fatalf("machine identifier changed across sleep/wake: %q -> %q", before, after)
	}
}

// A saved state that cannot be restored (saved by an older TUPAC, or after a host update)
// must not leave the sandbox stuck: the start notices tupac-vmm's exit at once, and boots
// from the disk instead.
func TestWakeColdBootsWhenSavedStateIsUnusable(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	d, logs := linuxDriverLog(t, h)
	sb, err := h.e.Create(ctx, linuxSpec(h))
	if err != nil {
		t.Fatal(err)
	}
	if sb, err = h.e.Sleep(ctx, sb.ID); err != nil || sb.State != sandbox.Sleeping {
		t.Fatalf("sleep: %+v %v", sb, err)
	}
	if err := os.WriteFile(d.StatePath(sb), []byte("state saved with another machine identifier"), 0o600); err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if sb, err = h.e.Start(ctx, sb.ID); err != nil || sb.State != sandbox.Running {
		t.Fatalf("wake: %+v %v", sb, err)
	}
	// Without noticing the exit, the start would wait for the whole boot timeout.
	if took := time.Since(t0); took > d.BootTimeout/2 {
		t.Fatalf("wake took %s (boot timeout %s): the VMM's exit was not noticed", took, d.BootTimeout)
	}
	if !strings.Contains(logs.String(), restoreFallbackMsg) {
		t.Fatalf("expected the cold-boot fallback to be logged:\n%s", logs.String())
	}
	if _, err := os.Stat(d.StatePath(sb)); !os.IsNotExist(err) {
		t.Fatalf("the unusable state must be removed: %v", err)
	}
	if _, err := h.e.Exec(ctx, sb.ID, agentclient.ExecRequest{Argv: []string{"true"}}, 0); err != nil {
		t.Fatalf("exec after the cold boot: %v", err)
	}
}
