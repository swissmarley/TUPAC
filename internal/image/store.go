// Package image manages base images: pulling Linux OCI images and flattening them into
// ext4 root filesystems, importing Tart-compatible macOS images, and installing the Linux
// guest assets (kernel + TUPAC initramfs).
package image

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/internal/vmm"
)

// OS kinds.
const (
	Linux = "linux"
	MacOS = "macos"
)

// Config is the subset of the OCI image config that sandboxes use as exec defaults.
type Config struct {
	Env        []string `json:"env,omitempty"`
	Entrypoint []string `json:"entrypoint,omitempty"`
	Cmd        []string `json:"cmd,omitempty"`
	WorkingDir string   `json:"workingDir,omitempty"`
	User       string   `json:"user,omitempty"`
}

// MacOSMeta describes an imported macOS image.
type MacOSMeta struct {
	DiskBytes int64  `json:"diskBytes"`
	CPUMin    int    `json:"cpuMin"`
	MemoryMin uint64 `json:"memoryMin"`
	DisplayW  int    `json:"displayWidth"`
	DisplayH  int    `json:"displayHeight"`
	Source    string `json:"source"` // "tart-oci" | "ipsw"
}

// Image is a locally available base image.
type Image struct {
	Ref       string     `json:"ref"`
	Digest    string     `json:"digest"`
	OS        string     `json:"os"`
	Arch      string     `json:"arch"`
	SizeBytes int64      `json:"sizeBytes"` // uncompressed content size
	PulledAt  time.Time  `json:"pulledAt"`
	LastUsed  time.Time  `json:"lastUsed,omitempty"` // last sandbox created from it
	Dir       string     `json:"dir"`
	Config    Config     `json:"config"`
	MacOS     *MacOSMeta `json:"macos,omitempty"`
}

// Refetchable reports whether the image can be pulled again from a registry. Images made
// on this Mac (sealed macOS images) cannot: the cache policy never removes them.
func (i Image) Refetchable() bool {
	return i.OS == Linux || (i.MacOS != nil && i.MacOS.Source == "tart-oci")
}

// LastActive is when the image was last pulled or used.
func (i Image) LastActive() time.Time {
	if i.LastUsed.After(i.PulledAt) {
		return i.LastUsed
	}
	return i.PulledAt
}

// ShortDigest returns the first 12 hex characters of the digest.
func (i Image) ShortDigest() string {
	d := strings.TrimPrefix(i.Digest, "sha256:")
	if len(d) > 12 {
		return d[:12]
	}
	return d
}

// ErrNotFound means the image is not available locally.
var ErrNotFound = errors.New("image: not found locally")

type index struct {
	Refs   map[string]string `json:"refs"`   // ref -> digest
	Images map[string]Image  `json:"images"` // digest -> image
}

// Store is the local image cache.
type Store struct {
	Layout storage.Layout
	Log    *slog.Logger
	// DropArchives removes a Linux image's root file system archive once a disk has been
	// built from it (images.keep_blobs = false). A disk of another size then fetches the
	// archive again, by digest.
	DropArchives bool
	// Refetch configures those fetches (tests).
	Refetch PullOptions

	mu     sync.Mutex
	builds sync.Map // path -> *sync.Mutex (serializes rootfs builds)
}

// NewStore returns a store rooted at the storage layout.
func NewStore(l storage.Layout, log *slog.Logger) *Store {
	if log == nil {
		log = slog.Default()
	}
	return &Store{Layout: l, Log: log}
}

func (s *Store) indexPath() string { return filepath.Join(s.Layout.Images(), "index.json") }

func (s *Store) load() (index, error) {
	idx := index{Refs: map[string]string{}, Images: map[string]Image{}}
	err := vmm.ReadJSON(s.indexPath(), &idx)
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if idx.Refs == nil {
		idx.Refs = map[string]string{}
	}
	if idx.Images == nil {
		idx.Images = map[string]Image{}
	}
	return idx, err
}

func (s *Store) save(idx index) error {
	if err := os.MkdirAll(s.Layout.Images(), 0o750); err != nil {
		return err
	}
	return vmm.WriteJSON(s.indexPath(), idx)
}

// put records an image under ref.
func (s *Store) put(ref string, img Image) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.load()
	if err != nil {
		return err
	}
	idx.Images[img.Digest] = img
	idx.Refs[ref] = img.Digest
	return s.save(idx)
}

// Register records an image that was produced locally (sealed macOS images, tests).
func (s *Store) Register(ref string, img Image) error {
	img.Ref = ref
	return s.put(ref, img)
}

// List returns all local images sorted by ref.
func (s *Store) List() ([]Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.load()
	if err != nil {
		return nil, err
	}
	var out []Image
	for ref, d := range idx.Refs {
		if img, ok := idx.Images[d]; ok {
			img.Ref = ref
			out = append(out, img)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}

// Get resolves a ref, a full digest or a digest prefix.
func (s *Store) Get(refOrDigest string) (Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.load()
	if err != nil {
		return Image{}, err
	}
	if d, ok := idx.Refs[refOrDigest]; ok {
		img := idx.Images[d]
		img.Ref = refOrDigest
		return img, nil
	}
	if d, ok := idx.Refs[NormalizeRef(refOrDigest)]; ok {
		img := idx.Images[d]
		img.Ref = NormalizeRef(refOrDigest)
		return img, nil
	}
	want := strings.TrimPrefix(refOrDigest, "sha256:")
	var match []Image
	for d, img := range idx.Images {
		if len(want) >= 6 && strings.HasPrefix(strings.TrimPrefix(d, "sha256:"), want) {
			match = append(match, img)
		}
	}
	if len(match) == 1 {
		return match[0], nil
	}
	if len(match) > 1 {
		return Image{}, fmt.Errorf("image: digest prefix %q is ambiguous", refOrDigest)
	}
	return Image{}, fmt.Errorf("%w: %s", ErrNotFound, refOrDigest)
}

// Touch records that a sandbox was made from the image with this digest.
func (s *Store) Touch(digest string, t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.load()
	if err != nil {
		return err
	}
	img, ok := idx.Images[digest]
	if !ok || !t.After(img.LastUsed) {
		return nil
	}
	img.LastUsed = t.UTC()
	idx.Images[digest] = img
	return s.save(idx)
}

// Entry is one stored image with every reference to it.
type Entry struct {
	Image
	Refs []string // sorted; empty when the image was pulled again under its tag with new content
}

// Entries lists the stored images, one per digest.
func (s *Store) Entries() ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.load()
	if err != nil {
		return nil, err
	}
	refs := map[string][]string{}
	for ref, d := range idx.Refs {
		refs[d] = append(refs[d], ref)
	}
	var out []Entry
	for d, img := range idx.Images {
		e := Entry{Image: img, Refs: refs[d]}
		sort.Strings(e.Refs)
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Digest < out[j].Digest })
	return out, nil
}

// RemoveDigest deletes an image and every reference to it.
func (s *Store) RemoveDigest(digest string, sm *storage.Manager) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.load()
	if err != nil {
		return err
	}
	img, ok := idx.Images[digest]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, digest)
	}
	for ref, d := range idx.Refs {
		if d == digest {
			delete(idx.Refs, ref)
		}
	}
	delete(idx.Images, digest)
	if err := s.save(idx); err != nil {
		return err
	}
	if img.Dir != "" && sm != nil {
		if _, err := sm.MoveToTrash(img.Dir); err != nil {
			return err
		}
	}
	return nil
}

// Remove deletes a ref; the image content is removed when no ref points to it.
func (s *Store) Remove(ref string, sm *storage.Manager) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx, err := s.load()
	if err != nil {
		return err
	}
	d, ok := idx.Refs[ref]
	if !ok {
		if d, ok = idx.Refs[NormalizeRef(ref)]; ok {
			ref = NormalizeRef(ref)
		} else {
			return fmt.Errorf("%w: %s", ErrNotFound, ref)
		}
	}
	delete(idx.Refs, ref)
	still := false
	for _, od := range idx.Refs {
		if od == d {
			still = true
		}
	}
	if !still {
		img := idx.Images[d]
		delete(idx.Images, d)
		if img.Dir != "" && sm != nil {
			if _, err := sm.MoveToTrash(img.Dir); err != nil {
				return err
			}
		}
	}
	return s.save(idx)
}

// NormalizeRef canonicalizes a reference exactly like the puller does
// ("ubuntu" -> "index.docker.io/library/ubuntu:latest"), so lookups match pulled images.
func NormalizeRef(ref string) string {
	r, err := name.ParseReference(ref)
	if err != nil {
		return ref
	}
	return r.Name()
}

func (s *Store) buildLock(path string) *sync.Mutex {
	m, _ := s.builds.LoadOrStore(path, &sync.Mutex{})
	return m.(*sync.Mutex)
}
