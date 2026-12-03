package storage

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLayoutEnsure(t *testing.T) {
	root := t.TempDir()
	l := NewLayout(root)
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	for _, d := range l.Dirs() {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("missing dir %s", d)
		}
	}
	if got := l.Sandbox("sbx-1"); got != filepath.Join(root, "tupac", "sandboxes", "sbx-1") {
		t.Errorf("Sandbox path = %s", got)
	}
}

func TestCloneWithFallback(t *testing.T) {
	m := NewManager(t.TempDir())
	m.AllowCopyFallback = true
	src := filepath.Join(t.TempDir(), "base.img")
	if err := CreateSparse(src, 8<<20); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(src, os.O_WRONLY, 0)
	f.WriteAt([]byte("BOOT"), 0)
	f.WriteAt([]byte("TAIL"), 8<<20-4)
	f.Close()

	dst := filepath.Join(m.Layout.Sandbox("sbx-a"), "disk.img")
	if _, err := m.Clone(src, dst); err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(src)
	b, _ := os.ReadFile(dst)
	if !bytes.Equal(a, b) {
		t.Fatal("clone differs from source")
	}
	// A CoW clone (APFS) or a hole-aware copy must not allocate more than its source.
	srcAlloc, _ := Allocated(src)
	alloc, _ := Allocated(dst)
	t.Logf("allocated: source %d bytes, clone %d bytes (apparent 8 MiB)", srcAlloc, alloc)
	if alloc > srcAlloc+1<<20 {
		t.Errorf("clone allocates %d bytes, source only %d", alloc, srcAlloc)
	}
}

func TestCloneWithoutFallbackFailsOnUnsupportedFS(t *testing.T) {
	dir := t.TempDir()
	if ProbeClone(dir) == nil {
		t.Skip("filesystem supports clones")
	}
	m := NewManager(dir)
	src := filepath.Join(dir, "x")
	os.WriteFile(src, []byte("x"), 0o600)
	if _, err := m.Clone(src, filepath.Join(dir, "y")); err == nil {
		t.Fatal("expected error without fallback")
	}
}

func TestGrow(t *testing.T) {
	p := filepath.Join(t.TempDir(), "d.img")
	if err := CreateSparse(p, 1<<20); err != nil {
		t.Fatal(err)
	}
	if err := Grow(p, 4<<20); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(p); fi.Size() != 4<<20 {
		t.Fatalf("size %d", fi.Size())
	}
	if err := Grow(p, 4<<20); err != nil {
		t.Fatal("equal size should be no-op")
	}
	if err := Grow(p, 1<<20); !errors.Is(err, ErrShrink) {
		t.Fatalf("expected ErrShrink, got %v", err)
	}
	if err := CreateSparse(p, 1); err == nil {
		t.Fatal("CreateSparse must not overwrite")
	}
}

func TestTrashLifecycle(t *testing.T) {
	m := NewManager(t.TempDir())
	clock := time.Unix(1_700_000_000, 0)
	m.now = func() time.Time { return clock }
	if err := m.Layout.Ensure(); err != nil {
		t.Fatal(err)
	}
	sb := m.Layout.Sandbox("sbx-x")
	os.MkdirAll(sb, 0o750)
	os.WriteFile(filepath.Join(sb, "disk.img"), []byte("data"), 0o600)

	if _, err := m.MoveToTrash(sb); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(sb); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("sandbox dir should be gone")
	}
	if p, err := m.MoveToTrash(sb); err != nil || p != "" {
		t.Fatalf("trashing a missing path should be a no-op: %q %v", p, err)
	}
	removed, err := m.EmptyTrash(time.Hour)
	if err != nil || len(removed) != 0 {
		t.Fatalf("fresh entries must survive grace: %v %v", removed, err)
	}
	clock = clock.Add(2 * time.Hour)
	removed, err = m.EmptyTrash(time.Hour)
	if err != nil || len(removed) != 1 {
		t.Fatalf("expected 1 removal, got %v %v", removed, err)
	}
}

func TestOrphanDirs(t *testing.T) {
	m := NewManager(t.TempDir())
	m.Layout.Ensure()
	for _, id := range []string{"sbx-a", "sbx-b", "sbx-c"} {
		os.MkdirAll(m.Layout.Sandbox(id), 0o750)
	}
	got, err := m.OrphanDirs(map[string]bool{"sbx-b": true})
	if err != nil || len(got) != 2 || got[0] != "sbx-a" || got[1] != "sbx-c" {
		t.Fatalf("orphans = %v, %v", got, err)
	}
}
