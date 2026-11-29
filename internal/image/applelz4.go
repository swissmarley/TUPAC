package image

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/pierrec/lz4/v4"
)

// Apple's Compression framework (COMPRESSION_LZ4, used by Tart for macOS disk chunks)
// frames raw LZ4 blocks with 4-byte magics:
//
//	"bv41" u32 decodedSize u32 encodedSize <LZ4 raw block>
//	"bv4-" u32 size <uncompressed bytes>
//	"bv4$"                                  (end of stream)
//
// Matches may reference the previous 64 KiB of output, so each block is decoded with the
// trailing window of prior output as dictionary.
var (
	magicCompressed   = [4]byte{'b', 'v', '4', '1'}
	magicUncompressed = [4]byte{'b', 'v', '4', '-'}
	magicEnd          = [4]byte{'b', 'v', '4', '$'}
)

const (
	lz4Window        = 64 * 1024
	maxAppleLZ4Block = 64 << 20 // sanity bound against hostile input
)

// ErrBadAppleLZ4 reports a malformed stream.
var ErrBadAppleLZ4 = errors.New("image: malformed Apple LZ4 stream")

type appleLZ4Reader struct {
	r      *bufio.Reader
	out    []byte // decoded but not yet returned
	window []byte // last <=64 KiB of output
	done   bool
	src    []byte
}

// NewAppleLZ4Reader returns a reader that decompresses an Apple LZ4 stream.
func NewAppleLZ4Reader(r io.Reader) io.Reader {
	return &appleLZ4Reader{r: bufio.NewReaderSize(r, 1<<20)}
}

func (a *appleLZ4Reader) Read(p []byte) (int, error) {
	for len(a.out) == 0 {
		if a.done {
			return 0, io.EOF
		}
		if err := a.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, a.out)
	a.out = a.out[n:]
	return n, nil
}

func (a *appleLZ4Reader) next() error {
	var magic [4]byte
	if _, err := io.ReadFull(a.r, magic[:]); err != nil {
		if errors.Is(err, io.EOF) {
			// Streams without an explicit end marker are accepted.
			a.done = true
			return nil
		}
		return fmt.Errorf("%w: %v", ErrBadAppleLZ4, err)
	}
	switch magic {
	case magicEnd:
		a.done = true
		return nil
	case magicUncompressed:
		var hdr [4]byte
		if _, err := io.ReadFull(a.r, hdr[:]); err != nil {
			return fmt.Errorf("%w: %v", ErrBadAppleLZ4, err)
		}
		n := binary.LittleEndian.Uint32(hdr[:])
		if n > maxAppleLZ4Block {
			return fmt.Errorf("%w: block of %d bytes", ErrBadAppleLZ4, n)
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(a.r, buf); err != nil {
			return fmt.Errorf("%w: %v", ErrBadAppleLZ4, err)
		}
		a.emit(buf)
		return nil
	case magicCompressed:
		var hdr [8]byte
		if _, err := io.ReadFull(a.r, hdr[:]); err != nil {
			return fmt.Errorf("%w: %v", ErrBadAppleLZ4, err)
		}
		dec := binary.LittleEndian.Uint32(hdr[0:4])
		enc := binary.LittleEndian.Uint32(hdr[4:8])
		if dec > maxAppleLZ4Block || enc > maxAppleLZ4Block {
			return fmt.Errorf("%w: block sizes %d/%d", ErrBadAppleLZ4, dec, enc)
		}
		if cap(a.src) < int(enc) {
			a.src = make([]byte, enc)
		}
		src := a.src[:enc]
		if _, err := io.ReadFull(a.r, src); err != nil {
			return fmt.Errorf("%w: %v", ErrBadAppleLZ4, err)
		}
		dst := make([]byte, dec)
		var n int
		var err error
		if len(a.window) > 0 {
			n, err = lz4.UncompressBlockWithDict(src, dst, a.window)
		} else {
			n, err = lz4.UncompressBlock(src, dst)
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrBadAppleLZ4, err)
		}
		if n != int(dec) {
			return fmt.Errorf("%w: decoded %d bytes, header says %d", ErrBadAppleLZ4, n, dec)
		}
		a.emit(dst)
		return nil
	default:
		return fmt.Errorf("%w: unknown block magic %q", ErrBadAppleLZ4, magic[:])
	}
}

func (a *appleLZ4Reader) emit(b []byte) {
	a.out = b
	if len(b) >= lz4Window {
		a.window = append(a.window[:0], b[len(b)-lz4Window:]...)
		return
	}
	a.window = append(a.window, b...)
	if len(a.window) > lz4Window {
		a.window = append([]byte(nil), a.window[len(a.window)-lz4Window:]...)
	}
}

// EncodeAppleLZ4 produces an Apple LZ4 stream (used for tests and for publishing
// snapshots in a Tart-compatible layout).
func EncodeAppleLZ4(w io.Writer, data []byte, blockSize int) error {
	if blockSize <= 0 {
		blockSize = 64 * 1024
	}
	dst := make([]byte, lz4.CompressBlockBound(blockSize))
	for off := 0; off < len(data); off += blockSize {
		chunk := data[off:min(off+blockSize, len(data))]
		n, err := lz4.CompressBlock(chunk, dst, nil)
		if err != nil {
			return err
		}
		var hdr [12]byte
		if n == 0 || n >= len(chunk) { // incompressible: store raw
			copy(hdr[:4], magicUncompressed[:])
			binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(chunk)))
			if _, err := w.Write(hdr[:8]); err != nil {
				return err
			}
			if _, err := w.Write(chunk); err != nil {
				return err
			}
			continue
		}
		copy(hdr[:4], magicCompressed[:])
		binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(chunk)))
		binary.LittleEndian.PutUint32(hdr[8:12], uint32(n))
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
		if _, err := w.Write(dst[:n]); err != nil {
			return err
		}
	}
	_, err := w.Write(magicEnd[:])
	return err
}
