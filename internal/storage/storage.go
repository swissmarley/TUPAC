// Package storage manages TUPAC's on-disk layout under the storage root and provides
// copy-on-write cloning (APFS clonefile), sparse disk files, trash and GC.
//
// All images, sandboxes, snapshots and volumes live on ONE volume, because clonefile only
// works within a single APFS volume.
package storage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/swissmarley/tupac/internal/platform"
)

// Layout resolves paths below <storage_root>/tupac.
type Layout struct {
	Root string // <storage_root>/tupac
}

// NewLayout returns the layout for a storage root.
func NewLayout(storageRoot string) Layout {
	return Layout{Root: filepath.Join(storageRoot, "tupac")}
}

func (l Layout) State() string             { return filepath.Join(l.Root, "state") }
func (l Layout) Logs() string              { return filepath.Join(l.Root, "logs") }
func (l Layout) Images() string            { return filepath.Join(l.Root, "images") }
func (l Layout) Blobs() string             { return filepath.Join(l.Root, "images", "blobs") }
func (l Layout) LinuxImages() string       { return filepath.Join(l.Root, "images", "linux") }
func (l Layout) MacOSImages() string       { return filepath.Join(l.Root, "images", "macos") }
func (l Layout) Toolchains() string        { return filepath.Join(l.Root, "images", "toolchains") }
func (l Layout) GuestAssets() string       { return filepath.Join(l.Root, "images", "guest") }
func (l Layout) Sandboxes() string         { return filepath.Join(l.Root, "sandboxes") }
func (l Layout) Sandbox(id string) string  { return filepath.Join(l.Root, "sandboxes", id) }
func (l Layout) Snapshots() string         { return filepath.Join(l.Root, "snapshots") }
func (l Layout) Snapshot(id string) string { return filepath.Join(l.Root, "snapshots", id) }
func (l Layout) Volumes() string           { return filepath.Join(l.Root, "volumes") }
func (l Layout) Volume(name string) string { return filepath.Join(l.Root, "volumes", name) }
func (l Layout) Pools() string             { return filepath.Join(l.Root, "pools") }
func (l Layout) Trash() string             { return filepath.Join(l.Root, "trash") }

// Dirs returns every directory that Ensure creates.
func (l Layout) Dirs() []string {
	return []string{
		l.Root, l.State(), l.Logs(), l.Images(), l.Blobs(), l.LinuxImages(), l.MacOSImages(),
		l.Toolchains(), l.GuestAssets(), l.Sandboxes(), l.Snapshots(), l.Volumes(), l.Pools(), l.Trash(),
	}
}

// Ensure creates the layout (idempotent).
func (l Layout) Ensure() error {
	for _, d := range l.Dirs() {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("storage: create %s: %w", d, err)
		}
	}
	return nil
}

// Manager performs storage operations.
type Manager struct {
	Layout Layout
	// AllowCopyFallback permits a sparse byte copy when CoW clones are unsupported.
	// Only meant for development on non-APFS filesystems; production requires APFS.
	AllowCopyFallback bool
	now               func() time.Time
}

// NewManager returns a Manager for the given storage root.
func NewManager(storageRoot string) *Manager {
	return &Manager{Layout: NewLayout(storageRoot), now: time.Now}
}

// Clone makes a copy-on-write clone of src at dst. The parent of dst is created.
// It reports whether a real CoW clone was made (false means the copy fallback was used).
func (m *Manager) Clone(src, dst string) (cow bool, err error) {
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return false, err
	}
	err = platform.Clonefile(src, dst)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, platform.ErrCloneUnsupported) && m.AllowCopyFallback {
		return false, SparseCopy(src, dst)
	}
	return false, fmt.Errorf("storage: clone %s -> %s: %w", src, dst, err)
}

// ProbeClone verifies that dir supports CoW clones by cloning a small temp file.
func ProbeClone(dir string) error {
	f, err := os.CreateTemp(dir, ".tupac-clone-probe-*")
	if err != nil {
		return err
	}
	src := f.Name()
	defer os.Remove(src)
	if _, err := f.WriteString("tupac clone probe"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	dst := src + ".clone"
	defer os.Remove(dst)
	if err := platform.Clonefile(src, dst); err != nil {
		return err
	}
	b, err := os.ReadFile(dst)
	if err != nil {
		return err
	}
	if string(b) != "tupac clone probe" {
		return errors.New("storage: clone probe content mismatch")
	}
	return nil
}

// CreateSparse creates a new sparse file of the given size (fails if path exists).
func CreateSparse(path string, size int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		f.Close()
		os.Remove(path)
		return err
	}
	return f.Close()
}

// ErrShrink is returned when asked to shrink a disk image.
var ErrShrink = errors.New("storage: refusing to shrink disk image")

// Grow extends path to size bytes (sparse). Shrinking is refused; equal size is a no-op.
func Grow(path string, size int64) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	switch {
	case size < fi.Size():
		return fmt.Errorf("%w: %s is %d bytes, requested %d", ErrShrink, path, fi.Size(), size)
	case size == fi.Size():
		return nil
	}
	return os.Truncate(path, size)
}

// SparseCopy copies src to dst, skipping all-zero 64 KiB blocks so the copy stays sparse.
func SparseCopy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			out.Close()
			os.Remove(dst)
		}
	}()
	size := fi.Size()
	buf := make([]byte, 64*1024)
	copyRange := func(start, end int64) error {
		for off := start; off < end; {
			n, rerr := in.ReadAt(buf[:min(int64(len(buf)), end-off)], off)
			if n > 0 && !allZero(buf[:n]) {
				if _, err := out.WriteAt(buf[:n], off); err != nil {
					return err
				}
			}
			off += int64(n)
			if rerr == io.EOF {
				return nil
			}
			if rerr != nil {
				return rerr
			}
		}
		return nil
	}
	// Walk only the allocated extents (SEEK_DATA/SEEK_HOLE); fall back to a full scan.
	if segs, ok := dataSegments(in, size); ok {
		for _, sg := range segs {
			if err := copyRange(sg[0], sg[1]); err != nil {
				return err
			}
		}
	} else if err := copyRange(0, size); err != nil {
		return err
	}
	off := size
	if err := out.Truncate(off); err != nil {
		return err
	}
	ok = true
	return out.Close()
}

// dataSegments lists [start,end) ranges holding data, using SEEK_DATA/SEEK_HOLE.
func dataSegments(f *os.File, size int64) ([][2]int64, bool) {
	var segs [][2]int64
	fd := int(f.Fd())
	for off := int64(0); off < size; {
		start, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if err != nil {
			if errors.Is(err, unix.ENXIO) { // no more data
				return segs, true
			}
			return nil, false
		}
		end, err := unix.Seek(fd, start, unix.SEEK_HOLE)
		if err != nil {
			return nil, false
		}
		segs = append(segs, [2]int64{start, end})
		off = end
	}
	return segs, true
}

func allZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// Allocated returns the bytes actually allocated for path (recursively for directories).
// Note: blocks shared between APFS clones are counted for each clone.
func Allocated(path string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			total += uint64(st.Blocks) * 512
		}
		return nil
	})
	return total, err
}

// MoveToTrash renames path into the trash directory. Deletion happens later via EmptyTrash,
// so teardown is fast and a crash mid-delete never leaves half-deleted sandboxes in place.
func (m *Manager) MoveToTrash(path string) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err := os.MkdirAll(m.Layout.Trash(), 0o750); err != nil {
		return "", err
	}
	dst := filepath.Join(m.Layout.Trash(), fmt.Sprintf("%d-%s", m.now().UnixNano(), filepath.Base(path)))
	if err := os.Rename(path, dst); err != nil {
		return "", fmt.Errorf("storage: trash %s: %w", path, err)
	}
	return dst, nil
}

// EmptyTrash permanently deletes trash entries older than grace. It returns the names removed.
func (m *Manager) EmptyTrash(grace time.Duration) ([]string, error) {
	entries, err := os.ReadDir(m.Layout.Trash())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cutoff := m.now().Add(-grace)
	var removed []string
	var errs []error
	for _, e := range entries {
		trashedAt, ok := trashTime(e.Name())
		if !ok {
			info, err := e.Info()
			if err != nil {
				continue
			}
			trashedAt = info.ModTime()
		}
		if trashedAt.After(cutoff) {
			continue
		}
		p := filepath.Join(m.Layout.Trash(), e.Name())
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
			continue
		}
		removed = append(removed, e.Name())
	}
	sort.Strings(removed)
	return removed, errors.Join(errs...)
}

// trashTime parses the nanosecond prefix written by MoveToTrash. The directory mtime is
// not used when the prefix is present because rename(2) preserves the original mtime.
func trashTime(name string) (time.Time, bool) {
	prefix, _, ok := strings.Cut(name, "-")
	if !ok {
		return time.Time{}, false
	}
	var ns int64
	if _, err := fmt.Sscanf(prefix, "%d", &ns); err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, ns), true
}

// OrphanDirs returns sandbox directory names that are not in known.
func (m *Manager) OrphanDirs(known map[string]bool) ([]string, error) {
	entries, err := os.ReadDir(m.Layout.Sandboxes())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && !known[e.Name()] {
			out = append(out, e.Name())
		}
	}
	return out, nil
}
