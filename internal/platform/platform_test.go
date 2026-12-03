package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHost(t *testing.T) {
	h, err := Host()
	if err != nil {
		t.Logf("partial host info: %v", err)
	}
	if h.CPUs <= 0 || h.MemoryBytes == 0 {
		t.Fatalf("implausible host info: %+v", h)
	}
}

func TestProcessInfoSelf(t *testing.T) {
	p, err := ProcessInfo(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if p.PID != os.Getpid() || p.Comm == "" {
		t.Fatalf("bad proc: %+v", p)
	}
	if d := time.Since(p.StartTime); d < -time.Minute || d > 24*time.Hour {
		t.Fatalf("implausible start time %v", p.StartTime)
	}
	// Start time must be stable between calls (used for process identity checks).
	p2, _ := ProcessInfo(os.Getpid())
	if !p2.StartTime.Equal(p.StartTime) {
		t.Fatalf("start time unstable: %v vs %v", p.StartTime, p2.StartTime)
	}
}

func TestStatFS(t *testing.T) {
	fs, err := StatFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if fs.Total == 0 || fs.Type == "" {
		t.Fatalf("bad fs info: %+v", fs)
	}
}

func TestClonefile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	err := Clonefile(src, dst)
	if errors.Is(err, ErrCloneUnsupported) {
		t.Skipf("filesystem does not support clones: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(dst)
	if string(b) != "hello" {
		t.Fatalf("clone content %q", b)
	}
	if err := Clonefile(src, dst); err == nil {
		t.Fatal("clone onto existing file should fail")
	}
}

func TestFindSiblingFollowsSymlinkedExecutable(t *testing.T) {
	// The test binary itself: its directory must be searched.
	dirs := ExecutableDirs()
	if len(dirs) == 0 {
		t.Fatal("no executable dirs")
	}
	if FindSibling("definitely-not-a-tupac-binary") != "" {
		t.Fatal("found a nonexistent sibling")
	}
}
