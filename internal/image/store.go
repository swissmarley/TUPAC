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
	Dir       string     `json:"dir"`
	Config    Config     `json:"config"`
	MacOS     *MacOSMeta `json:"macos,omitempty"`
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

// NormalizeRef expands Docker Hub shorthands ("ubuntu" -> "docker.io/library/ubuntu:latest").
func NormalizeRef(ref string) string {
	r := ref
	if !strings.Contains(r, "@") {
		last := r[strings.LastIndex(r, "/")+1:]
		if !strings.Contains(last, ":") {
			r += ":latest"
		}
	}
	first, _, hasSlash := strings.Cut(r, "/")
	if !hasSlash {
		return "docker.io/library/" + r
	}
	if !strings.ContainsAny(first, ".:") && first != "localhost" {
		return "docker.io/" + r
	}
	return r
}

func (s *Store) buildLock(path string) *sync.Mutex {
	m, _ := s.builds.LoadOrStore(path, &sync.Mutex{})
	return m.(*sync.Mutex)
}
