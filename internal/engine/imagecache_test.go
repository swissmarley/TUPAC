package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/storage"
)

// cachedImage registers a Linux image of about size bytes on disk, pulled age ago.
func cachedImage(t *testing.T, h *harness, ref string, age time.Duration, size int) image.Image {
	t.Helper()
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", ref, size)))
	d := hex.EncodeToString(sum[:])
	dir := filepath.Join(h.e.Storage.Layout.LinuxImages(), d)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rootfs-1g.ext4"), bytes.Repeat([]byte{7}, size), 0o640); err != nil {
		t.Fatal(err)
	}
	img := image.Image{Digest: "sha256:" + d, OS: image.Linux, Arch: "arm64", Dir: dir, PulledAt: time.Now().Add(-age).UTC()}
	if err := h.e.Images.Register(ref, img); err != nil {
		t.Fatal(err)
	}
	img.Ref = ref
	return img
}

func cacheBytes(t *testing.T, h *harness) uint64 {
	t.Helper()
	entries, err := h.e.Images.Entries()
	if err != nil {
		t.Fatal(err)
	}
	var total uint64
	for _, e := range entries {
		b, _ := storage.Allocated(e.Dir)
		total += b
	}
	return total
}

func prunedRefs(p []PrunedImage) []string {
	var out []string
	for _, i := range p {
		out = append(out, i.Refs...)
	}
	sort.Strings(out)
	return out
}

func TestImageCacheEvictsLeastRecentlyUsed(t *testing.T) {
	h := newHarness(t)
	// The harness's macOS image (Tart, never used) would go first: make it in use.
	if err := h.e.Store.SaveSandbox(&sandbox.Sandbox{ID: ids.New(ids.Sandbox), Spec: sandbox.Spec{Image: h.macos, OS: sandbox.MacOS},
		State: sandbox.Stopped}); err != nil {
		t.Fatal(err)
	}
	cachedImage(t, h, "reg.example/old:1", 5*time.Hour, 1<<20)
	mid := cachedImage(t, h, "reg.example/mid:1", 3*time.Hour, 1<<20)
	cachedImage(t, h, "reg.example/recent:1", 10*time.Minute, 1<<20)
	// Used three hours ago, pulled five: younger than mid.
	cachedImage(t, h, "reg.example/used:1", 5*time.Hour, 1<<20)
	if err := h.e.Images.Touch(mustDigest(t, h, "reg.example/used:1"), time.Now().Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}

	h.e.Cfg.Images.MaxCacheSize = config.ByteSize(cacheBytes(t, h) + 1<<20)
	if p, err := h.e.EnforceImageCache(); err != nil || len(p) != 0 {
		t.Fatalf("under the limit nothing goes: %v %v", p, err)
	}
	h.e.Cfg.Images.MaxCacheSize = config.ByteSize(cacheBytes(t, h) - 1)
	p, err := h.e.EnforceImageCache()
	if err != nil {
		t.Fatal(err)
	}
	if got := prunedRefs(p); len(got) != 1 || got[0] != "reg.example/old:1" {
		t.Fatalf("the least recently used image goes first: %v", got)
	}
	h.e.Cfg.Images.MaxCacheSize = 1
	if p, err = h.e.EnforceImageCache(); err != nil {
		t.Fatal(err)
	}
	if got := prunedRefs(p); strings.Join(got, " ") != "reg.example/mid:1 reg.example/used:1" {
		t.Fatalf("then the next ones, oldest first: %v", got)
	}
	if _, err := h.e.Images.Get(mid.Ref); err == nil {
		t.Fatal("an evicted image must be gone")
	}
	// Recently pulled images, and the image in use, stay whatever the limit.
	for _, ref := range []string{"reg.example/recent:1", h.linux, h.macos} {
		if _, err := h.e.Images.Get(ref); err != nil {
			t.Fatalf("%s: %v", ref, err)
		}
	}
	h.e.Cfg.Images.MaxCacheSize = 0
	if p, err = h.e.EnforceImageCache(); err != nil || len(p) != 0 {
		t.Fatalf("max_cache_size 0 means no limit: %v %v", p, err)
	}
}

func mustDigest(t *testing.T, h *harness, ref string) string {
	t.Helper()
	img, err := h.e.Images.Get(ref)
	if err != nil {
		t.Fatal(err)
	}
	return img.Digest
}

// memSnapshots is a SnapshotStore in memory (the harness's file store has none).
type memSnapshots struct {
	mu sync.Mutex
	m  map[string]*sandbox.Snapshot
}

func (s *memSnapshots) SaveSnapshot(sn *sandbox.Snapshot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string]*sandbox.Snapshot{}
	}
	s.m[sn.ID] = sn
	return nil
}

func (s *memSnapshots) GetSnapshot(id string) (*sandbox.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sn, ok := s.m[id]; ok {
		return sn, nil
	}
	return nil, os.ErrNotExist
}

func (s *memSnapshots) ListSnapshots(string) ([]*sandbox.Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*sandbox.Snapshot
	for _, sn := range s.m {
		out = append(out, sn)
	}
	return out, nil
}

func (s *memSnapshots) DeleteSnapshot(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, id)
	return nil
}

// Prune removes every image nothing uses and that can be pulled again: images of sandboxes,
// snapshots and warm pools stay, and so do sealed images.
func TestPruneImagesKeepsWhatIsUsed(t *testing.T) {
	h := newHarness(t)
	h.e.Snapshots = &memSnapshots{}
	old := 5 * time.Hour
	cachedImage(t, h, "reg.example/free:1", old, 4096)
	bySandbox := cachedImage(t, h, "reg.example/sandbox:1", old, 4096)
	bySnapshot := cachedImage(t, h, "reg.example/snapshot:1", old, 4096)
	byPool := cachedImage(t, h, "reg.example/pool:1", old, 4096)
	// A sandbox made from an image that its tag no longer points to keeps it, by digest.
	stale := cachedImage(t, h, "reg.example/stale:1", old, 4096)
	cachedImage(t, h, "reg.example/stale:1", old, 8192) // the tag moved on: stale has no ref now

	sbA, snA := ids.New(ids.Sandbox), ids.New(ids.Snapshot)
	if err := h.e.Store.SaveSandbox(&sandbox.Sandbox{ID: sbA, Spec: sandbox.Spec{Image: bySandbox.Ref, OS: sandbox.Linux}, State: sandbox.Stopped}); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Store.SaveSandbox(&sandbox.Sandbox{ID: ids.New(ids.Sandbox), Spec: sandbox.Spec{Image: "reg.example/stale:1", OS: sandbox.Linux},
		ImageDigest: stale.Digest, State: sandbox.Sleeping}); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Snapshots.SaveSnapshot(&sandbox.Snapshot{ID: snA, Image: bySnapshot.Ref, OS: sandbox.Linux}); err != nil {
		t.Fatal(err)
	}
	h.e.Cfg.Compute.Linux.WarmPool = []config.PoolSpec{{Image: byPool.Ref, CPU: 1, Memory: config.GiB, Size: 1}}
	sealed := image.Image{Digest: "sha256:5ea1ed", OS: image.MacOS, Arch: "arm64", Dir: filepath.Join(h.e.Storage.Layout.MacOSImages(), "5ea1ed"),
		PulledAt: time.Now().Add(-old), MacOS: &image.MacOSMeta{Source: "tart-oci+sealed"}}
	if err := h.e.Images.Register("macos-15-tupac", sealed); err != nil {
		t.Fatal(err)
	}
	if err := h.e.Store.SaveSandbox(&sandbox.Sandbox{ID: ids.New(ids.Sandbox), Spec: sandbox.Spec{Image: h.macos, OS: sandbox.MacOS}, State: sandbox.Stopped}); err != nil {
		t.Fatal(err)
	}

	p, err := h.e.PruneImages()
	if err != nil {
		t.Fatal(err)
	}
	if got := prunedRefs(p); strings.Join(got, " ") != "reg.example/free:1" {
		t.Fatalf("only the free image may go: %v (%+v)", got, p)
	}
	for _, ref := range []string{bySandbox.Ref, bySnapshot.Ref, byPool.Ref, "macos-15-tupac", h.macos, stale.Digest} {
		if _, err := h.e.Images.Get(ref); err != nil {
			t.Fatalf("%s must stay: %v", ref, err)
		}
	}
	// Each user blocks removing the reference it needs.
	for ref, who := range map[string]string{bySandbox.Ref: "sandbox " + sbA, bySnapshot.Ref: "snapshot " + snA, byPool.Ref: "warm_pool"} {
		if got := h.e.ImageUser(ref); !strings.Contains(got, who) {
			t.Fatalf("user of %s: %q, want %q", ref, got, who)
		}
	}
	if got := h.e.ImageUser("reg.example/free:1"); got != "" {
		t.Fatalf("a free image has no user: %q", got)
	}
}

// A create records that it used its image, so the policy does not take it away.
func TestCreateTouchesImage(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	if _, err := h.e.Create(ctx, linuxSpec(h)); err != nil {
		t.Fatal(err)
	}
	img, err := h.e.Images.Get(h.linux)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(img.LastUsed) > time.Minute {
		t.Fatalf("last used %v", img.LastUsed)
	}
}
