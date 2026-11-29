package ext4

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

type entry struct {
	h    tar.Header
	data []byte
	// zeroSize streams this many zero bytes as content (for large sparse files).
	zeroSize int64
}

func buildTar(t *testing.T, entries []entry) io.Reader {
	t.Helper()
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		for _, e := range entries {
			h := e.h
			if h.Typeflag == tar.TypeReg {
				h.Size = int64(len(e.data))
				if e.zeroSize > 0 {
					h.Size = e.zeroSize
				}
			}
			if h.ModTime.IsZero() {
				h.ModTime = time.Unix(1_700_000_000, 0)
			}
			if err := tw.WriteHeader(&h); err != nil {
				pw.CloseWithError(err)
				return
			}
			if e.zeroSize > 0 {
				if _, err := io.CopyN(tw, zeroReader{}, e.zeroSize); err != nil {
					pw.CloseWithError(err)
					return
				}
			} else if len(e.data) > 0 {
				tw.Write(e.data)
			}
		}
		pw.CloseWithError(tw.Close())
	}()
	return pr
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func need(t *testing.T, tool string) string {
	p, err := exec.LookPath(tool)
	if err != nil {
		t.Skipf("%s not installed", tool)
	}
	return p
}

func fsck(t *testing.T, img string) {
	t.Helper()
	out, err := exec.Command(need(t, "e2fsck"), "-fn", img).CombinedOutput()
	if err != nil {
		t.Fatalf("e2fsck reported problems: %v\n%s", err, out)
	}
}

func debugfs(t *testing.T, img, cmd string) string {
	t.Helper()
	out, err := exec.Command(need(t, "debugfs"), "-R", cmd, img).CombinedOutput()
	if err != nil {
		t.Fatalf("debugfs %q: %v\n%s", cmd, err, out)
	}
	// Drop the "debugfs 1.47.0 (...)" banner line.
	if _, rest, ok := strings.Cut(string(out), "\n"); ok && strings.HasPrefix(string(out), "debugfs ") {
		return rest
	}
	return string(out)
}

func build(t *testing.T, size int64, entries []entry) (string, Stats) {
	t.Helper()
	img := filepath.Join(t.TempDir(), "rootfs.ext4")
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var warnings []string
	st, err := Build(f, buildTar(t, entries), Options{Size: size, Label: "tupac-root", Warn: func(m string) { warnings = append(warnings, m) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("stats %+v warnings %v", st, warnings)
	return img, st
}

func TestBuildRealisticTree(t *testing.T) {
	longTarget := strings.Repeat("x/", 40) + "target"
	big := bytes.Repeat([]byte("0123456789abcdef"), 70_000) // ~1.1 MB, many blocks
	entries := []entry{
		{h: tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755}},
		{h: tar.Header{Name: "bin/", Typeflag: tar.TypeDir, Mode: 0o755}},
		{h: tar.Header{Name: "bin/sh", Typeflag: tar.TypeReg, Mode: 0o755}, data: []byte("#!fake shell\n")},
		{h: tar.Header{Name: "bin/su", Typeflag: tar.TypeReg, Mode: 0o4755}, data: []byte("setuid")},
		{h: tar.Header{Name: "bin/link", Typeflag: tar.TypeLink, Linkname: "bin/sh"}},
		{h: tar.Header{Name: "etc/os-release", Typeflag: tar.TypeReg, Mode: 0o644}, data: []byte("PRETTY_NAME=\"Test\"\n")}, // implicit etc/
		{h: tar.Header{Name: "etc/short", Typeflag: tar.TypeSymlink, Linkname: "os-release"}},
		{h: tar.Header{Name: "etc/long", Typeflag: tar.TypeSymlink, Linkname: longTarget}},
		{h: tar.Header{Name: "dev/null", Typeflag: tar.TypeChar, Mode: 0o666, Devmajor: 1, Devminor: 3}},
		{h: tar.Header{Name: "dev/big", Typeflag: tar.TypeBlock, Mode: 0o660, Devmajor: 259, Devminor: 300}},
		{h: tar.Header{Name: "run/fifo", Typeflag: tar.TypeFifo, Mode: 0o600}},
		{h: tar.Header{Name: "home/user/", Typeflag: tar.TypeDir, Mode: 0o700, Uid: 1000, Gid: 1000}},
		{h: tar.Header{Name: "home/user/big.bin", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 1000, Gid: 1000}, data: big},
		{h: tar.Header{Name: "home/user/empty", Typeflag: tar.TypeReg, Mode: 0o644}},
		{h: tar.Header{Name: "tmp/replaced", Typeflag: tar.TypeReg, Mode: 0o644}, data: bytes.Repeat([]byte("A"), 10000)},
		{h: tar.Header{Name: "tmp/replaced", Typeflag: tar.TypeReg, Mode: 0o600}, data: []byte("B")},
		{h: tar.Header{Name: "uid32", Typeflag: tar.TypeReg, Mode: 0o644, Uid: 100000, Gid: 200000}, data: []byte("hi")},
	}
	// Many entries in one directory to force multi-block directories.
	for i := 0; i < 400; i++ {
		entries = append(entries, entry{h: tar.Header{Name: "usr/lib/file-with-a-fairly-long-name-" + strings.Repeat("z", i%50) + "-" + string(rune('a'+i%26)) + itoa(i), Typeflag: tar.TypeReg, Mode: 0o644}, data: []byte(itoa(i))})
	}
	img, st := build(t, 64<<20, entries)
	fsck(t, img)

	if st.Hardlinks != 1 || st.Symlinks != 2 || st.Devices != 3 {
		t.Errorf("unexpected stats %+v", st)
	}
	if out := debugfs(t, img, "cat /etc/os-release"); !strings.Contains(out, `PRETTY_NAME="Test"`) {
		t.Errorf("os-release content: %q", out)
	}
	if out := debugfs(t, img, "stat /bin/su"); !strings.Contains(out, "Mode:  04755") {
		t.Errorf("setuid bit lost: %s", out)
	}
	if out := debugfs(t, img, "stat /bin/sh"); !strings.Contains(out, "Links: 2") {
		t.Errorf("hard link count: %s", out)
	}
	if out := debugfs(t, img, "stat /etc/long"); !strings.Contains(out, longTarget) && !strings.Contains(out, "EXTENTS") {
		t.Errorf("slow symlink: %s", out)
	}
	if out := debugfs(t, img, "stat /dev/big"); !strings.Contains(out, "259:300") {
		t.Errorf("block device numbers: %s", out)
	}
	if out := debugfs(t, img, "stat /uid32"); !strings.Contains(out, "User: 100000") || !strings.Contains(out, "Group: 200000") {
		t.Errorf("32-bit ids: %s", out)
	}
	if out := debugfs(t, img, "cat /tmp/replaced"); strings.TrimSpace(out) != "B" {
		t.Errorf("replaced file content %q", out)
	}
	dump := filepath.Join(t.TempDir(), "big.out")
	debugfs(t, img, "dump /home/user/big.bin "+dump)
	if got, _ := os.ReadFile(dump); !bytes.Equal(got, big) {
		t.Errorf("big file content mismatch (%d vs %d bytes)", len(got), len(big))
	}
	if out := debugfs(t, img, "ls -l /usr/lib"); strings.Count(out, "file-with") != 400 {
		t.Errorf("expected 400 entries in /usr/lib, got %d", strings.Count(out, "file-with"))
	}
	if out := debugfs(t, img, "stats"); !strings.Contains(out, "has_journal") || !strings.Contains(out, "extent") {
		t.Errorf("features: %s", out)
	}
}

func TestBuildIsSparse(t *testing.T) {
	img, _ := build(t, 1<<30, []entry{
		{h: tar.Header{Name: "zeros", Typeflag: tar.TypeReg, Mode: 0o644}, zeroSize: 50 << 20},
		{h: tar.Header{Name: "data", Typeflag: tar.TypeReg, Mode: 0o644}, data: []byte("payload")},
	})
	fsck(t, img)
	fi, _ := os.Stat(img)
	if fi.Size() != 1<<30 {
		t.Fatalf("image size %d", fi.Size())
	}
	var alloc int64
	if out, err := exec.Command("du", "-k", img).Output(); err == nil {
		f := strings.Fields(string(out))
		alloc, _ = parseInt(f[0])
	}
	if alloc > 8*1024 { // 8 MiB: superblocks, bitmaps, journal header, inodes
		t.Fatalf("image not sparse: %d KiB allocated", alloc)
	}
}

func TestBuildManyExtentsUsesExtentTree(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	// 700 MiB file: > 4 extents of 128 MiB, so it needs a depth-1 extent tree.
	img, _ := build(t, 2<<30, []entry{
		{h: tar.Header{Name: "huge", Typeflag: tar.TypeReg, Mode: 0o644}, zeroSize: 700 << 20},
	})
	fsck(t, img)
	if out := debugfs(t, img, "stat /huge"); !strings.Contains(out, "Size: 734003200") {
		t.Fatalf("huge stat: %s", out)
	}
}

func TestBuildMultiGroup(t *testing.T) {
	// 300 MiB spans 3 block groups (incl. a sparse_super backup in group 1).
	var entries []entry
	for i := 0; i < 50; i++ {
		entries = append(entries, entry{h: tar.Header{Name: "d" + itoa(i%5) + "/f" + itoa(i), Typeflag: tar.TypeReg, Mode: 0o644}, data: bytes.Repeat([]byte{byte(i + 1)}, 3<<20)})
	}
	img, st := build(t, 300<<20, entries)
	fsck(t, img)
	if st.TotalBlocks != (300<<20)/4096 {
		t.Fatalf("total blocks %d", st.TotalBlocks)
	}
}

func TestBuildNoSpace(t *testing.T) {
	img := filepath.Join(t.TempDir(), "small.ext4")
	f, _ := os.Create(img)
	defer f.Close()
	_, err := Build(f, buildTar(t, []entry{{h: tar.Header{Name: "big", Typeflag: tar.TypeReg, Mode: 0o644}, data: bytes.Repeat([]byte{1}, 20<<20)}}), Options{Size: 16 << 20})
	if err == nil {
		t.Fatal("expected ErrNoSpace")
	}
}

func TestSuperBackupGroups(t *testing.T) {
	want := map[uint32]bool{0: true, 1: true, 3: true, 5: true, 7: true, 9: true, 25: true, 27: true, 49: true, 81: true}
	for g := uint32(0); g < 100; g++ {
		if hasSuperBackup(g) != want[g] {
			t.Errorf("group %d: got %v", g, hasSuperBackup(g))
		}
	}
}

func itoa(i int) string { return strconv.Itoa(i) }

func parseInt(s string) (int64, error) {
	var n int64
	for _, c := range s {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int64(c-'0')
	}
	return n, nil
}
