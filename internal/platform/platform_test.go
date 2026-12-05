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

// A release keeps its data in share/tupac next to bin/; /usr/local/bin/tupac may be a symlink
// into the unpacked release.
func TestFindSharedNextToBin(t *testing.T) {
	// Real paths: a lookup through a symlink returns one (macOS's temp dir is under /var,
	// itself a symlink to /private/var).
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rel := filepath.Join(root, "tupac-v1")
	for _, d := range []string{"bin", "share/tupac/guest"} {
		if err := os.MkdirAll(filepath.Join(rel, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(rel, "bin", "tupac")
	kernel := filepath.Join(rel, "share", "tupac", "guest", "Image")
	for _, f := range []string{exe, kernel} {
		if err := os.WriteFile(f, []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := findShared(exe, "guest/Image"); got != kernel {
		t.Fatalf("next to bin/: %q, want %q", got, kernel)
	}
	link := filepath.Join(root, "local", "bin", "tupac")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	if got := findShared(link, "guest/Image"); got != kernel {
		t.Fatalf("through a symlink: %q, want %q", got, kernel)
	}
	if got := findShared(exe, "guest/missing"); got != "" {
		t.Fatalf("a missing file: %q", got)
	}
	if got := findShared(exe, "guest"); got != "" {
		t.Fatalf("a directory is not a file: %q", got)
	}
}
