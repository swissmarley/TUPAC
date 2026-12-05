package image

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/storage"
)

func TestAppleLZ4RoundTrip(t *testing.T) {
	data := make([]byte, 0, 3<<20)
	data = append(data, bytes.Repeat([]byte("macos disk block "), 50_000)...)
	noise := make([]byte, 200_000)
	rand.Read(noise)
	data = append(data, noise...)
	data = append(data, make([]byte, 1<<20)...)
	var buf bytes.Buffer
	if err := EncodeAppleLZ4(&buf, data, 64*1024); err != nil {
		t.Fatal(err)
	}
	if buf.Len() >= len(data) {
		t.Fatalf("no compression: %d >= %d", buf.Len(), len(data))
	}
	if !bytes.Contains(buf.Bytes(), []byte("bv41")) || !bytes.Contains(buf.Bytes(), []byte("bv4-")) || !bytes.HasSuffix(buf.Bytes(), []byte("bv4$")) {
		t.Fatal("expected compressed, raw and end blocks")
	}
	got, err := io.ReadAll(NewAppleLZ4Reader(&buf))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("round trip mismatch (%d vs %d bytes)", len(got), len(data))
	}
}

func TestAppleLZ4RejectsGarbage(t *testing.T) {
	for _, in := range [][]byte{[]byte("nope"), []byte("bv41\xff\xff\xff\xff\x01\x00\x00\x00x"), []byte("bv4-\x10\x00\x00\x00short")} {
		if _, err := io.ReadAll(NewAppleLZ4Reader(bytes.NewReader(in))); err == nil {
			t.Errorf("expected error for %q", in)
		}
	}
}

func TestNormalizeRef(t *testing.T) {
	cases := map[string]string{
		"ubuntu":                "index.docker.io/library/ubuntu:latest",
		"ubuntu:24.04":          "index.docker.io/library/ubuntu:24.04",
		"acme/app":              "index.docker.io/acme/app:latest",
		"ghcr.io/o/r:1":         "ghcr.io/o/r:1",
		"localhost:5000/x":      "localhost:5000/x:latest",
		"local/macos-15:latest": "index.docker.io/local/macos-15:latest",
	}
	for in, want := range cases {
		if got := NormalizeRef(in); got != want {
			t.Errorf("NormalizeRef(%q) = %q, want %q", in, got, want)
		}
	}
}

// withPlatform rewrites os/arch while keeping the layer diff IDs intact.
func withPlatform(t *testing.T, img v1.Image, arch string, c v1.Config) v1.Image {
	t.Helper()
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture, cf.Config = "linux", arch, c
	out, err := mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func newStore(t *testing.T) *Store {
	l := storage.NewLayout(t.TempDir())
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	return NewStore(l, logging.Discard())
}

func localRegistry(t *testing.T) string {
	s := httptest.NewServer(registry.New())
	t.Cleanup(s.Close)
	u, _ := url.Parse(s.URL)
	return u.Host
}

func TestPullLinuxAndBuildRootFS(t *testing.T) {
	host := localRegistry(t)
	img, err := random.Image(4096, 3)
	if err != nil {
		t.Fatal(err)
	}
	img = withPlatform(t, img, "arm64", v1.Config{Env: []string{"PATH=/usr/bin"}, WorkingDir: "/work"})
	ref, _ := name.ParseReference(host + "/test/linux:1")
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	s := newStore(t)
	got, err := s.Pull(context.Background(), ref.String(), PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.OS != Linux || got.Config.WorkingDir != "/work" || got.SizeBytes == 0 {
		t.Fatalf("unexpected image %+v", got)
	}
	if again, err := s.Get(ref.String()); err != nil || again.Digest != got.Digest {
		t.Fatalf("Get after pull: %+v %v", again, err)
	}
	p, err := s.RootFSPath(context.Background(), got, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Size() != 1<<30 {
		t.Fatalf("rootfs %v %v", fi, err)
	}
	if e2fsck, err := exec.LookPath("e2fsck"); err == nil {
		if out, err := exec.Command(e2fsck, "-fn", p).CombinedOutput(); err != nil {
			t.Fatalf("e2fsck: %v\n%s", err, out)
		}
	}
	// Cached: second call returns immediately with the same path.
	if p2, err := s.RootFSPath(context.Background(), got, 1<<30); err != nil || p2 != p {
		t.Fatalf("cache miss: %s %v", p2, err)
	}
	if err := s.Remove(ref.String(), storage.NewManager(filepath.Dir(s.Layout.Root))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ref.String()); err == nil {
		t.Fatal("image should be gone")
	}
}

func TestPullRejectsAmd64(t *testing.T) {
	host := localRegistry(t)
	img, _ := random.Image(128, 1)
	img = withPlatform(t, img, "amd64", v1.Config{})
	ref, _ := name.ParseReference(host + "/test/amd:1")
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	if _, err := newStore(t).Pull(context.Background(), ref.String(), PullOptions{}); err == nil || !strings.Contains(err.Error(), "linux/arm64") {
		t.Fatalf("expected arch error, got %v", err)
	}
}

// TestImportTartFormat pushes a synthetic image in Tart's OCI layout to a local registry and
// checks that the disk is reassembled from Apple-LZ4 chunks, verified and kept sparse.
func TestImportTartFormat(t *testing.T) {
	host := localRegistry(t)
	chunkSize := 2 << 20
	disk := make([]byte, 3*chunkSize+12345)
	copy(disk, bytes.Repeat([]byte("APFS"), 1000))
	copy(disk[chunkSize+100:], bytes.Repeat([]byte("data"), 5000))
	copy(disk[len(disk)-10:], []byte("END-OF-DSK"))

	hw := []byte("fake-hardware-model-data")
	cfg, _ := json.Marshal(map[string]any{
		"version": 1, "os": "darwin", "arch": "arm64", "cpuCountMin": 4, "cpuCount": 4,
		"memorySizeMin": 4 << 30, "memorySize": 4 << 30, "macAddress": "02:00:00:00:00:01",
		"hardwareModel": base64.StdEncoding.EncodeToString(hw), "ecid": "AAAA", "diskFormat": "raw",
		"display": map[string]int{"width": 1024, "height": 768},
	})
	img := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	img = mutate.ConfigMediaType(img, types.OCIConfigJSON)
	add := func(l v1.Layer, ann map[string]string) {
		var err error
		img, err = mutate.Append(img, mutate.Addendum{Layer: l, Annotations: ann})
		if err != nil {
			t.Fatal(err)
		}
	}
	add(static.NewLayer(cfg, tartConfigType), nil)
	for off := 0; off < len(disk); off += chunkSize {
		part := disk[off:min(off+chunkSize, len(disk))]
		var c bytes.Buffer
		if err := EncodeAppleLZ4(&c, part, 64*1024); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(part)
		add(static.NewLayer(c.Bytes(), tartDiskV2Type), map[string]string{
			annUncompSize: strconv.Itoa(len(part)), annUncompDigest: "sha256:" + hex.EncodeToString(sum[:]),
		})
	}
	add(static.NewLayer([]byte("nvram-bytes"), tartNVRAMType), nil)
	ref, _ := name.ParseReference(host + "/test/macos-base:15")
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}

	s := newStore(t)
	var lastDone int64
	got, err := s.Pull(context.Background(), ref.String(), PullOptions{Progress: func(d, _ int64) { lastDone = d }})
	if err != nil {
		t.Fatal(err)
	}
	if got.OS != MacOS || got.MacOS.CPUMin != 4 || got.MacOS.DiskBytes != int64(len(disk)) || lastDone == 0 {
		t.Fatalf("unexpected %+v (progress %d)", got, lastDone)
	}
	gotDisk, _ := os.ReadFile(filepath.Join(got.Dir, "disk.img"))
	if !bytes.Equal(gotDisk, disk) {
		t.Fatal("reassembled disk differs")
	}
	if b, _ := os.ReadFile(filepath.Join(got.Dir, "hw-model.bin")); !bytes.Equal(b, hw) {
		t.Fatal("hardware model not extracted")
	}
	if b, _ := os.ReadFile(filepath.Join(got.Dir, "aux.img")); string(b) != "nvram-bytes" {
		t.Fatal("nvram not extracted")
	}
	// Pulling again is a no-op thanks to the completion marker.
	if _, err := s.Pull(context.Background(), ref.String(), PullOptions{}); err != nil {
		t.Fatal(err)
	}
}

func TestBuildInitramfs(t *testing.T) {
	cpio, err := exec.LookPath("cpio")
	if err != nil {
		t.Skip("cpio not installed")
	}
	dir := t.TempDir()
	agent := filepath.Join(dir, "agent")
	os.WriteFile(agent, []byte("\x7fELF-fake-agent"), 0o755)
	out := filepath.Join(dir, "initramfs.cpio.gz")
	if err := BuildInitramfs(agent, out); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "gunzip -c "+out+" | "+cpio+" -itv 2>&1")
	listing, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cpio listing failed: %v\n%s", err, listing)
	}
	for _, want := range []string{"init", "dev/console", "newroot", "proc"} {
		if !strings.Contains(string(listing), want) {
			t.Errorf("initramfs lacks %s:\n%s", want, listing)
		}
	}
	if !strings.Contains(string(listing), "crw") {
		t.Errorf("dev/console must be a char device:\n%s", listing)
	}
}

func TestCheckELFArm64(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x")
	os.WriteFile(p, []byte("#!/bin/sh\n echo not elf....."), 0o755)
	if err := checkELFArm64(p); err == nil {
		t.Fatal("expected non-ELF error")
	}
	self, _ := os.Executable()
	if err := checkELFArm64(self); err == nil && !strings.Contains(self, "arm64") {
		// Test binaries on amd64 CI must be rejected.
		if b, _ := os.ReadFile(self); len(b) > 19 && b[18] != 183 {
			t.Fatal("amd64 ELF accepted")
		}
	}
}
