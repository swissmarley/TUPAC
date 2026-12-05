package image

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/swissmarley/tupac/internal/ext4"
)

// Progress reports transfer progress in bytes (total may be 0 when unknown).
type Progress func(done, total int64)

// PullOptions configures Pull.
type PullOptions struct {
	Progress Progress
	// Keychain resolves registry credentials (default: ~/.docker/config.json).
	Keychain authn.Keychain
	// Remote overrides remote options (tests).
	Remote []remote.Option
}

func (o PullOptions) remoteOpts(ctx context.Context) []remote.Option {
	kc := o.Keychain
	if kc == nil {
		kc = authn.DefaultKeychain
	}
	opts := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(kc)}
	return append(opts, o.Remote...)
}

// Pull fetches ref and stores it locally. The image kind is detected from the manifest:
// Tart-format manifests are imported as macOS images, everything else as Linux OCI images.
func (s *Store) Pull(ctx context.Context, ref string, opt PullOptions) (Image, error) {
	r, err := name.ParseReference(ref)
	if err != nil {
		return Image{}, fmt.Errorf("image: parse %q: %w", ref, err)
	}
	desc, err := remote.Get(r, opt.remoteOpts(ctx)...)
	if err != nil {
		return Image{}, fmt.Errorf("image: fetch manifest %s: %w", ref, err)
	}
	if isTartManifest(desc) {
		return s.importTart(ctx, r, desc, opt)
	}
	return s.pullLinux(ctx, r, desc, opt)
}

func (s *Store) pullLinux(ctx context.Context, r name.Reference, desc *remote.Descriptor, opt PullOptions) (Image, error) {
	var img v1.Image
	var err error
	if desc.MediaType.IsIndex() {
		img, err = remote.Image(r, append(opt.remoteOpts(ctx), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "arm64"}))...)
	} else {
		img, err = desc.Image()
	}
	if err != nil {
		return Image{}, fmt.Errorf("image: resolve linux/arm64 image for %s: %w", r, err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		return Image{}, err
	}
	if cf.Architecture != "arm64" || cf.OS != "linux" {
		return Image{}, fmt.Errorf("image: %s is %s/%s; TUPAC Linux sandboxes need linux/arm64 images", r, cf.OS, cf.Architecture)
	}
	digest, err := img.Digest()
	if err != nil {
		return Image{}, err
	}
	dir := filepath.Join(s.Layout.LinuxImages(), digest.Hex)
	final := filepath.Join(dir, archiveName)
	out := Image{
		Ref: r.Name(), Digest: digest.String(), OS: Linux, Arch: cf.Architecture, Dir: dir, PulledAt: time.Now().UTC(),
		Config: Config{Env: cf.Config.Env, Entrypoint: cf.Config.Entrypoint, Cmd: cf.Config.Cmd, WorkingDir: cf.Config.WorkingDir, User: cf.Config.User},
	}
	if fi, err := os.Stat(final); err == nil {
		s.Log.Info("image already cached", "ref", r.Name(), "digest", digest.String())
		out.SizeBytes = readSizeHint(dir, fi.Size())
		return out, s.put(r.Name(), out)
	}
	if hasDisk(dir) {
		// Cached, with its archive dropped (images.keep_blobs = false).
		s.Log.Info("image already cached", "ref", r.Name(), "digest", digest.String())
		out.SizeBytes = readSizeHint(dir, 0)
		return out, s.put(r.Name(), out)
	}
	var total int64
	if layers, err := img.Layers(); err == nil {
		for _, l := range layers {
			if sz, err := l.Size(); err == nil {
				total += sz
			}
		}
	}
	s.Log.Info("pulling linux image", "ref", r.Name(), "digest", digest.String(), "compressedBytes", total)
	n, err := writeArchive(img, dir, opt.Progress)
	if err != nil {
		return Image{}, fmt.Errorf("image: extract %s: %w", r, err)
	}
	out.SizeBytes = n
	return out, s.put(r.Name(), out)
}

// archiveName is a Linux image's flattened root file system, gzip-compressed: the source of
// its ext4 disks.
const archiveName = "rootfs.tar.gz"

// writeArchive flattens img into dir/rootfs.tar.gz and returns its uncompressed size.
func writeArchive(img v1.Image, dir string, progress Progress) (int64, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return 0, err
	}
	// mutate.Extract flattens all layers and applies whiteouts. The stream is recompressed
	// with gzip so other disk sizes can be built later without pulling again.
	rc := mutate.Extract(img)
	defer rc.Close()
	tmp, err := os.CreateTemp(dir, ".rootfs-*.tar.gz")
	if err != nil {
		return 0, err
	}
	defer os.Remove(tmp.Name())
	gz, _ := gzip.NewWriterLevel(tmp, gzip.BestSpeed)
	cnt := &countingReader{r: rc, progress: progress}
	n, err := io.Copy(gz, cnt)
	if err == nil {
		err = gz.Close()
	}
	if err == nil {
		err = tmp.Close()
	}
	if err != nil {
		tmp.Close()
		return 0, err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, archiveName)); err != nil {
		return 0, err
	}
	_ = os.WriteFile(filepath.Join(dir, "size"), []byte(fmt.Sprint(n)), 0o640)
	return n, nil
}

// hasDisk reports whether an ext4 disk was built in the image directory dir.
func hasDisk(dir string) bool {
	m, _ := filepath.Glob(filepath.Join(dir, "rootfs-*g.ext4"))
	return len(m) > 0
}

// openArchive opens img's root file system archive, fetching it again by digest when it
// was dropped. The open file stays readable if the archive is dropped meanwhile.
func (s *Store) openArchive(ctx context.Context, img Image) (*os.File, error) {
	path := filepath.Join(img.Dir, archiveName)
	l := s.buildLock(path)
	l.Lock()
	defer l.Unlock()
	f, err := os.Open(path)
	if !errors.Is(err, os.ErrNotExist) {
		return f, err
	}
	if err := s.refetch(ctx, img); err != nil {
		return nil, fmt.Errorf("image: the root file system archive of %s was dropped (images.keep_blobs = false) and fetching it again failed: %w", img.Ref, err)
	}
	return os.Open(path)
}

// refetch downloads img's root file system archive again, by digest.
func (s *Store) refetch(ctx context.Context, img Image) error {
	r, err := name.ParseReference(img.Ref)
	if err != nil {
		return err
	}
	d := r.Context().Digest(img.Digest)
	s.Log.Info("fetching the root file system archive again", "image", img.Ref, "digest", img.Digest)
	ri, err := remote.Image(d, s.Refetch.remoteOpts(ctx)...)
	if err != nil {
		return err
	}
	if got, err := ri.Digest(); err != nil || got.String() != img.Digest {
		return fmt.Errorf("the registry served %v for %s", got, d)
	}
	_, err = writeArchive(ri, img.Dir, nil)
	return err
}

// dropArchive removes img's root file system archive once a disk has been built from it.
func (s *Store) dropArchive(img Image) {
	path := filepath.Join(img.Dir, archiveName)
	l := s.buildLock(path)
	l.Lock()
	defer l.Unlock()
	if !hasDisk(img.Dir) {
		return
	}
	if err := os.Remove(path); err == nil {
		s.Log.Info("dropped the root file system archive (images.keep_blobs = false)", "image", img.Ref)
	}
}

// DropBuiltArchives removes the root file system archive of every Linux image that has a disk
// built (images.keep_blobs = false). Images pulled before the setting changed converge.
func (s *Store) DropBuiltArchives() {
	entries, err := s.Entries()
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.OS == Linux && e.Dir != "" {
			if _, err := os.Stat(filepath.Join(e.Dir, archiveName)); err == nil {
				s.dropArchive(e.Image)
			}
		}
	}
}

func readSizeHint(dir string, fallback int64) int64 {
	b, err := os.ReadFile(filepath.Join(dir, "size"))
	if err != nil {
		return fallback
	}
	var n int64
	if _, err := fmt.Sscan(string(b), &n); err != nil {
		return fallback
	}
	return n
}

type countingReader struct {
	r        io.Reader
	n        int64
	progress Progress
	last     time.Time
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.progress != nil && (time.Since(c.last) > 200*time.Millisecond || errors.Is(err, io.EOF)) {
		c.last = time.Now()
		c.progress(c.n, 0)
	}
	return n, err
}

// RootFSPath returns the ext4 root filesystem for img at exactly sizeBytes, building and
// caching it on first use. Sandboxes then get an APFS clone of this file.
func (s *Store) RootFSPath(ctx context.Context, img Image, sizeBytes int64) (string, error) {
	if img.OS != Linux {
		return "", fmt.Errorf("image: %s is not a linux image", img.Ref)
	}
	gib := sizeBytes >> 30
	path := filepath.Join(img.Dir, fmt.Sprintf("rootfs-%dg.ext4", gib))
	lock := s.buildLock(path)
	lock.Lock()
	defer lock.Unlock()
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	src, err := s.openArchive(ctx, img)
	if err != nil {
		return "", err
	}
	defer src.Close()
	gz, err := gzip.NewReader(src)
	if err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(img.Dir, ".rootfs-*.ext4")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	t0 := time.Now()
	warned := 0
	st, err := ext4.Build(tmp, gz, ext4.Options{
		Size: gib << 30, Label: "tupac-root",
		Warn: func(m string) {
			if warned < 20 {
				s.Log.Warn("rootfs build", "msg", m)
			}
			warned++
		},
	})
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("image: build ext4 rootfs for %s: %w", img.Ref, err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	s.Log.Info("built rootfs", "image", img.Ref, "sizeGiB", gib, "files", st.Files, "usedBlocks", st.UsedBlocks, "took", time.Since(t0).Round(time.Millisecond))
	if s.DropArchives {
		s.dropArchive(img)
	}
	return path, nil
}
