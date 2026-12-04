package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Tart OCI layout (compatibility with existing public macOS base images):
//
//	layers[0]      application/vnd.cirruslabs.tart.config.v1   VM config JSON
//	layers[1..n-1] application/vnd.cirruslabs.tart.disk.v2     disk chunks, Apple LZ4 each
//	layers[n]      application/vnd.cirruslabs.tart.nvram.v1    NVRAM (aux storage)
//
// Disk chunk layers carry org.cirruslabs.tart.uncompressed-size and
// org.cirruslabs.tart.uncompressed-content-digest annotations and are written at
// consecutive offsets.
const (
	tartConfigType   = "application/vnd.cirruslabs.tart.config.v1"
	tartDiskV2Type   = "application/vnd.cirruslabs.tart.disk.v2"
	tartASIFType     = "application/vnd.cirruslabs.tart.disk.asif.overlay.v1"
	tartNVRAMType    = "application/vnd.cirruslabs.tart.nvram.v1"
	annUncompSize    = "org.cirruslabs.tart.uncompressed-size"
	annUncompDigest  = "org.cirruslabs.tart.uncompressed-content-digest"
	tartPullParallel = 4
	holeGranularity  = 4 << 20
)

// TartConfig is the subset of Tart's VM config TUPAC needs.
type TartConfig struct {
	Version       int    `json:"version"`
	OS            string `json:"os"`
	Arch          string `json:"arch"`
	CPUCountMin   int    `json:"cpuCountMin"`
	MemorySizeMin uint64 `json:"memorySizeMin"`
	HardwareModel string `json:"hardwareModel"` // base64 VZMacHardwareModel.dataRepresentation
	ECID          string `json:"ecid"`          // base64 VZMacMachineIdentifier.dataRepresentation
	DiskFormat    string `json:"diskFormat"`
	Display       struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"display"`
}

func isTartManifest(desc *remote.Descriptor) bool {
	if desc.MediaType.IsIndex() {
		return false
	}
	var m v1.Manifest
	if err := json.Unmarshal(desc.Manifest, &m); err != nil {
		return false
	}
	for _, l := range m.Layers {
		if l.MediaType == tartConfigType {
			return true
		}
	}
	return false
}

func (s *Store) importTart(ctx context.Context, r name.Reference, desc *remote.Descriptor, opt PullOptions) (Image, error) {
	var m v1.Manifest
	if err := json.Unmarshal(desc.Manifest, &m); err != nil {
		return Image{}, err
	}
	var cfgL, nvramL *v1.Descriptor
	var disks []v1.Descriptor
	for i := range m.Layers {
		l := m.Layers[i]
		switch l.MediaType {
		case tartConfigType:
			cfgL = &m.Layers[i]
		case tartNVRAMType:
			nvramL = &m.Layers[i]
		case tartDiskV2Type:
			disks = append(disks, l)
		case tartASIFType:
			return Image{}, errors.New("image: Tart ASIF overlay images are not supported yet (raw disk images only)")
		default:
			return Image{}, fmt.Errorf("image: unexpected Tart layer media type %q", l.MediaType)
		}
	}
	if cfgL == nil || nvramL == nil || len(disks) == 0 {
		return Image{}, errors.New("image: incomplete Tart manifest (need config, disk and nvram layers)")
	}

	repo := r.Context()
	fetch := func(d v1.Descriptor) (io.ReadCloser, error) {
		l, err := remote.Layer(repo.Digest(d.Digest.String()), opt.remoteOpts(ctx)...)
		if err != nil {
			return nil, err
		}
		return l.Compressed()
	}
	readAll := func(d v1.Descriptor) ([]byte, error) {
		rc, err := fetch(d)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(io.LimitReader(rc, 64<<20))
	}

	cfgRaw, err := readAll(*cfgL)
	if err != nil {
		return Image{}, fmt.Errorf("image: Tart config: %w", err)
	}
	var tc TartConfig
	if err := json.Unmarshal(cfgRaw, &tc); err != nil {
		return Image{}, fmt.Errorf("image: Tart config: %w", err)
	}
	if tc.OS != "darwin" || (tc.Arch != "" && tc.Arch != "arm64") {
		return Image{}, fmt.Errorf("image: Tart image is %s/%s, expected darwin/arm64", tc.OS, tc.Arch)
	}
	if tc.DiskFormat != "" && tc.DiskFormat != "raw" {
		return Image{}, fmt.Errorf("image: Tart disk format %q not supported (raw only)", tc.DiskFormat)
	}
	hw, err := base64.StdEncoding.DecodeString(tc.HardwareModel)
	if err != nil || len(hw) == 0 {
		return Image{}, errors.New("image: Tart config has no valid hardwareModel")
	}

	digest := desc.Digest
	dir := filepath.Join(s.Layout.MacOSImages(), digest.Hex)
	out := Image{
		Ref: r.Name(), Digest: digest.String(), OS: MacOS, Arch: "arm64", Dir: dir, PulledAt: time.Now().UTC(),
		MacOS: &MacOSMeta{CPUMin: tc.CPUCountMin, MemoryMin: tc.MemorySizeMin, DisplayW: tc.Display.Width, DisplayH: tc.Display.Height, Source: "tart-oci"},
	}
	if _, err := os.Stat(filepath.Join(dir, ".complete")); err == nil {
		fi, _ := os.Stat(filepath.Join(dir, "disk.img"))
		if fi != nil {
			out.MacOS.DiskBytes = fi.Size()
			out.SizeBytes = fi.Size()
		}
		return out, s.put(r.Name(), out)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return Image{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tart-config.json"), cfgRaw, 0o640); err != nil {
		return Image{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, "hw-model.bin"), hw, 0o640); err != nil {
		return Image{}, err
	}
	nv, err := readAll(*nvramL)
	if err != nil {
		return Image{}, fmt.Errorf("image: Tart nvram: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "aux.img"), nv, 0o640); err != nil {
		return Image{}, err
	}

	// Lay out chunk offsets from the uncompressed-size annotations.
	type chunk struct {
		d      v1.Descriptor
		offset int64
		size   int64
		digest string
	}
	var chunks []chunk
	var diskSize, compressed int64
	for _, d := range disks {
		sz, err := strconv.ParseInt(d.Annotations[annUncompSize], 10, 64)
		if err != nil || sz <= 0 {
			return Image{}, fmt.Errorf("image: disk layer %s lacks %s", d.Digest, annUncompSize)
		}
		chunks = append(chunks, chunk{d: d, offset: diskSize, size: sz, digest: d.Annotations[annUncompDigest]})
		diskSize += sz
		compressed += d.Size
	}
	diskPath := filepath.Join(dir, "disk.img")
	f, err := os.OpenFile(diskPath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return Image{}, err
	}
	defer f.Close()
	if err := f.Truncate(diskSize); err != nil {
		return Image{}, err
	}
	s.Log.Info("importing macOS image", "ref", r.Name(), "chunks", len(chunks), "diskBytes", diskSize, "compressedBytes", compressed)

	var done atomic.Int64
	var progressMu sync.Mutex
	sem := make(chan struct{}, tartPullParallel)
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	setErr := func(err error) {
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
	}
	for i, c := range chunks {
		wg.Add(1)
		go func(i int, c chunk) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				setErr(ctx.Err())
				return
			}
			rc, err := fetch(c.d)
			if err != nil {
				setErr(fmt.Errorf("chunk %d: %w", i, err))
				return
			}
			defer rc.Close()
			pr := &progressReader{r: rc, add: func(n int64) {
				v := done.Add(n)
				if opt.Progress != nil {
					// Chunks download in parallel; callers get serialized progress updates.
					progressMu.Lock()
					opt.Progress(v, compressed)
					progressMu.Unlock()
				}
			}}
			if err := writeChunk(f, NewAppleLZ4Reader(pr), c.offset, c.size, c.digest); err != nil {
				setErr(fmt.Errorf("chunk %d (%s): %w", i, c.d.Digest, err))
			}
		}(i, c)
	}
	wg.Wait()
	if firstErr != nil {
		return Image{}, fmt.Errorf("image: import %s: %w", r, firstErr)
	}
	if err := f.Sync(); err != nil {
		return Image{}, err
	}
	if err := os.WriteFile(filepath.Join(dir, ".complete"), nil, 0o640); err != nil {
		return Image{}, err
	}
	out.MacOS.DiskBytes = diskSize
	out.SizeBytes = diskSize
	return out, s.put(r.Name(), out)
}

// writeChunk decompresses one disk chunk to offset, skipping all-zero 4 MiB regions so the
// disk stays sparse, and verifies the uncompressed sha256 digest when provided.
func writeChunk(f *os.File, r io.Reader, offset, size int64, wantDigest string) error {
	h := sha256.New()
	buf := make([]byte, holeGranularity)
	zero := make([]byte, holeGranularity)
	var written int64
	for written < size {
		want := min(int64(len(buf)), size-written)
		n, err := io.ReadFull(r, buf[:want])
		if n > 0 {
			h.Write(buf[:n])
			if !bytes.Equal(buf[:n], zero[:n]) {
				if _, werr := f.WriteAt(buf[:n], offset+written); werr != nil {
					return werr
				}
			}
			written += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}
	if written != size {
		return fmt.Errorf("decompressed %d bytes, expected %d", written, size)
	}
	if wantDigest != "" {
		got := "sha256:" + hex.EncodeToString(h.Sum(nil))
		if got != wantDigest {
			return fmt.Errorf("uncompressed digest %s != annotated %s", got, wantDigest)
		}
	}
	return nil
}

type progressReader struct {
	r   io.Reader
	add func(int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.add(int64(n))
	}
	return n, err
}
