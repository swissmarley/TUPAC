// Package ext4 builds ext4 filesystem images from a tar stream in pure Go, so Linux
// sandbox root filesystems can be produced on macOS without e2fsprogs, root privileges or a
// case-sensitive host filesystem.
//
// The produced filesystem uses 4 KiB blocks, 256-byte inodes, extents, an internal jbd2
// journal, sparse superblock backups and linear (non-hashed) directories. Metadata checksums
// and flex_bg are intentionally not used: the kernel and e2fsck accept this feature set and
// it keeps the writer small and auditable. All-zero data blocks are skipped (left as holes),
// so images stay sparse on APFS.
package ext4

import (
	"archive/tar"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"
)

const (
	blockSize      = 4096
	inodeSize      = 256
	blocksPerGroup = 8 * blockSize // one block bitmap block
	inodeRatio     = 16384         // bytes per inode
	maxExtentLen   = 32768
	firstIno       = 11
	rootIno        = 2
	journalIno     = 8
	lostFoundIno   = 11

	sMagic        = 0xEF53
	extentMagic   = 0xF30A
	extentsFlag   = 0x80000
	compatJournal = 0x4
	incompatFType = 0x2
	incompatExt   = 0x40
	roSparseSuper = 0x1
	roLargeFile   = 0x2
	roDirNlink    = 0x20
	roExtraIsize  = 0x40
)

// File type bits for i_mode.
const (
	sIFIFO  = 0x1000
	sIFCHR  = 0x2000
	sIFDIR  = 0x4000
	sIFBLK  = 0x6000
	sIFREG  = 0x8000
	sIFLNK  = 0xA000
	sIFSOCK = 0xC000
)

// Directory entry file types.
const (
	ftReg  = 1
	ftDir  = 2
	ftChr  = 3
	ftBlk  = 4
	ftFifo = 5
	ftSock = 6
	ftLnk  = 7
)

// Options configures Build.
type Options struct {
	// Size is the filesystem size in bytes (rounded down to a block multiple).
	Size int64
	// Label is the volume label (max 16 bytes).
	Label string
	// Now is used for filesystem timestamps (default time.Now).
	Now time.Time
	// Warn receives non-fatal notices (unsupported tar entries, dropped xattrs).
	Warn func(msg string)
}

// Stats summarizes a build.
type Stats struct {
	Files, Dirs, Symlinks, Hardlinks, Devices int
	DataBlocks                                uint64
	UsedBlocks, TotalBlocks                   uint64
	UsedInodes, TotalInodes                   uint32
}

// ErrNoSpace means the content does not fit into the requested size.
var ErrNoSpace = errors.New("ext4: filesystem too small for content")

type extent struct {
	logical uint32
	start   uint64
	length  uint32
}

type node struct {
	ino      uint32
	mode     uint16 // type | perms
	uid, gid uint32
	size     uint64
	mtime    time.Time
	links    uint16
	extents  []extent
	dataBlks uint64 // blocks owned (data + extent tree), for i_blocks
	children map[string]*node
	parent   *node
	symlink  string
	rdev     [2]uint32 // major, minor
	isDir    bool
}

type builder struct {
	f           *os.File
	opt         Options
	totalBlocks uint64
	groups      uint32
	ipg         uint32 // inodes per group
	itbPerGroup uint32 // inode table blocks per group
	gdtBlocks   uint32
	used        []uint64 // block bitmap (whole fs), 1 bit per block
	nextIno     uint32
	inodes      map[uint32]*node
	root        *node
	byPath      map[string]*node
	cursor      uint64 // next candidate data block
	uuid        [16]byte
	stats       Stats
	journalNode *node
	zero        []byte
}

// Build reads a (flattened) tar stream from r and writes an ext4 image to out, which must
// be an empty, writable file. The file is truncated to opt.Size.
func Build(out *os.File, r io.Reader, opt Options) (Stats, error) {
	if opt.Now.IsZero() {
		opt.Now = time.Now()
	}
	if opt.Warn == nil {
		opt.Warn = func(string) {}
	}
	b, err := newBuilder(out, opt)
	if err != nil {
		return Stats{}, err
	}
	if err := b.readTar(r); err != nil {
		return Stats{}, err
	}
	if err := b.finish(); err != nil {
		return Stats{}, err
	}
	return b.stats, nil
}

func hasSuperBackup(g uint32) bool {
	if g <= 1 {
		return true
	}
	for _, base := range []uint32{3, 5, 7} {
		n := base
		for n < g {
			n *= base
		}
		if n == g {
			return true
		}
	}
	return false
}

func newBuilder(f *os.File, opt Options) (*builder, error) {
	total := uint64(opt.Size) / blockSize
	if total < 2048 {
		return nil, fmt.Errorf("ext4: size %d too small (minimum 8 MiB)", opt.Size)
	}
	if total > 1<<32-1 {
		return nil, fmt.Errorf("ext4: size %d exceeds 16 TiB (64bit feature not supported)", opt.Size)
	}
	b := &builder{f: f, opt: opt, totalBlocks: total, inodes: map[uint32]*node{}, byPath: map[string]*node{}, zero: make([]byte, blockSize)}
	// Size the geometry; drop a trailing group that is too small to hold its own metadata.
	for {
		b.groups = uint32((total + blocksPerGroup - 1) / blocksPerGroup)
		inodes := total * blockSize / inodeRatio
		ipg := uint32((inodes + uint64(b.groups) - 1) / uint64(b.groups))
		ipg = (ipg + 15) &^ 15 // whole inode-table blocks (16 inodes per block)
		if ipg < 16 {
			ipg = 16
		}
		if ipg > blocksPerGroup {
			ipg = blocksPerGroup
		}
		b.ipg = ipg
		b.itbPerGroup = ipg * inodeSize / blockSize
		b.gdtBlocks = (b.groups*32 + blockSize - 1) / blockSize
		last := total - uint64(b.groups-1)*blocksPerGroup
		need := uint64(2+b.itbPerGroup) + 64
		if hasSuperBackup(b.groups - 1) {
			need += 1 + uint64(b.gdtBlocks)
		}
		if b.groups == 1 || last >= need {
			break
		}
		total -= last
	}
	b.totalBlocks = total
	b.used = make([]uint64, (total+63)/64)
	if _, err := rand.Read(b.uuid[:]); err != nil {
		return nil, err
	}
	if err := f.Truncate(int64(total) * blockSize); err != nil {
		return nil, err
	}
	// Reserve per-group metadata.
	for g := uint32(0); g < b.groups; g++ {
		start := uint64(g) * blocksPerGroup
		n := uint64(0)
		if hasSuperBackup(g) {
			n = 1 + uint64(b.gdtBlocks)
		}
		n += 2 + uint64(b.itbPerGroup)
		if start+n > total {
			return nil, fmt.Errorf("ext4: group %d too small for metadata", g)
		}
		for i := uint64(0); i < n; i++ {
			b.mark(start + i)
		}
	}
	b.nextIno = firstIno
	// Root and lost+found.
	b.root = &node{ino: rootIno, mode: sIFDIR | 0o755, links: 2, isDir: true, children: map[string]*node{}, mtime: opt.Now}
	b.root.parent = b.root
	b.inodes[rootIno] = b.root
	b.byPath[""] = b.root
	lf := b.newNode(sIFDIR|0o700, opt.Now)
	lf.isDir = true
	lf.children = map[string]*node{}
	b.link(b.root, "lost+found", lf)
	b.stats.Dirs++
	// Journal (inode 8).
	if jb := journalBlocks(total); jb > 0 {
		j := &node{ino: journalIno, mode: sIFREG | 0o600, links: 1, mtime: opt.Now}
		runs, err := b.alloc(uint64(jb))
		if err != nil {
			return nil, err
		}
		j.extents = runsToExtents(runs)
		j.size = uint64(jb) * blockSize
		j.dataBlks = uint64(jb)
		b.inodes[journalIno] = j
		b.journalNode = j
		if err := b.writeJournalSuper(j, jb); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// journalBlocks mirrors mke2fs's default journal sizing.
func journalBlocks(total uint64) uint32 {
	switch {
	case total < 2048:
		return 0
	case total < 32768:
		return 1024
	case total < 256*1024:
		return 4096
	case total < 512*1024:
		return 8192
	case total < 4096*1024:
		return 16384
	default:
		return 32768
	}
}

func (b *builder) isUsed(blk uint64) bool { return b.used[blk/64]&(1<<(blk%64)) != 0 }
func (b *builder) mark(blk uint64)        { b.used[blk/64] |= 1 << (blk % 64) }
func (b *builder) unmark(blk uint64)      { b.used[blk/64] &^= 1 << (blk % 64) }

// alloc returns n blocks as contiguous runs, scanning forward from the cursor.
func (b *builder) alloc(n uint64) ([]extent, error) {
	var runs []extent
	for n > 0 {
		for b.cursor < b.totalBlocks && b.isUsed(b.cursor) {
			b.cursor++
		}
		if b.cursor >= b.totalBlocks {
			// Wrap once to reuse blocks freed by overwritten entries.
			b.cursor = 0
			for b.cursor < b.totalBlocks && b.isUsed(b.cursor) {
				b.cursor++
			}
			if b.cursor >= b.totalBlocks {
				for _, r := range runs {
					for i := uint64(0); i < uint64(r.length); i++ {
						b.unmark(r.start + i)
					}
				}
				return nil, ErrNoSpace
			}
		}
		start := b.cursor
		var l uint64
		for l < n && b.cursor < b.totalBlocks && !b.isUsed(b.cursor) {
			b.mark(b.cursor)
			b.cursor++
			l++
		}
		runs = append(runs, extent{start: start, length: uint32(l)})
		n -= l
	}
	return runs, nil
}

// runsToExtents splits physical runs into extents of at most maxExtentLen blocks.
func runsToExtents(runs []extent) []extent {
	var out []extent
	var logical uint32
	for _, r := range runs {
		start, left := r.start, r.length
		for left > 0 {
			l := left
			if l > maxExtentLen {
				l = maxExtentLen
			}
			out = append(out, extent{logical: logical, start: start, length: l})
			logical += l
			start += uint64(l)
			left -= l
		}
	}
	return out
}

func (b *builder) freeExtents(n *node) {
	for _, e := range n.extents {
		for i := uint64(0); i < uint64(e.length); i++ {
			b.unmark(e.start + i)
		}
	}
	n.extents = nil
	n.dataBlks = 0
}

func (b *builder) newNode(mode uint16, mtime time.Time) *node {
	n := &node{ino: b.nextIno, mode: mode, links: 1, mtime: mtime}
	b.inodes[n.ino] = n
	b.nextIno++
	if n.ino == lostFoundIno || mode&0xF000 == sIFDIR {
		n.links = 2
	}
	return n
}

func (b *builder) link(dir *node, name string, n *node) {
	dir.children[name] = n
	if n.isDir && n.parent == nil {
		n.parent = dir
		dir.links++
	}
}

func (b *builder) readTar(r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("ext4: read tar: %w", err)
		}
		if err := b.addEntry(h, tr); err != nil {
			return err
		}
	}
}

func cleanPath(p string) string {
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

// ensureDir returns the directory node for p, creating missing parents (0755).
func (b *builder) ensureDir(p string, mtime time.Time) (*node, error) {
	if n, ok := b.byPath[p]; ok {
		if !n.isDir {
			return nil, fmt.Errorf("ext4: %q is not a directory", p)
		}
		return n, nil
	}
	parent, err := b.ensureDir(parentOf(p), mtime)
	if err != nil {
		return nil, err
	}
	n := b.newNode(sIFDIR|0o755, mtime)
	n.isDir = true
	n.children = map[string]*node{}
	b.link(parent, path.Base(p), n)
	b.byPath[p] = n
	b.stats.Dirs++
	return n, nil
}

func parentOf(p string) string {
	d := path.Dir(p)
	if d == "." || d == "/" {
		return ""
	}
	return d
}

func (b *builder) addEntry(h *tar.Header, r io.Reader) error {
	p := cleanPath(h.Name)
	if p == "" { // the root directory itself: take its metadata
		if h.Typeflag == tar.TypeDir {
			b.root.mode = sIFDIR | uint16(h.Mode&0o7777)
			b.root.uid, b.root.gid = uint32(h.Uid), uint32(h.Gid)
			b.root.mtime = h.ModTime
		}
		return nil
	}
	if p == "lost+found" && h.Typeflag == tar.TypeDir {
		return nil
	}
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "SCHILY.xattr.") {
			b.opt.Warn(fmt.Sprintf("xattr %s on %s dropped (extended attributes not supported yet)", strings.TrimPrefix(k, "SCHILY.xattr."), p))
		}
	}
	parent, err := b.ensureDir(parentOf(p), h.ModTime)
	if err != nil {
		return err
	}
	name := path.Base(p)
	if len(name) > 255 {
		return fmt.Errorf("ext4: name too long: %q", p)
	}
	perm := uint16(h.Mode & 0o7777)

	// Replace an existing entry (later tar entries win), except dir-over-dir which merges.
	if old, ok := parent.children[name]; ok {
		if old.isDir && h.Typeflag == tar.TypeDir {
			old.mode = sIFDIR | perm
			old.uid, old.gid, old.mtime = uint32(h.Uid), uint32(h.Gid), h.ModTime
			return nil
		}
		b.unlink(parent, name, old)
	}

	switch h.Typeflag {
	case tar.TypeDir:
		n := b.newNode(sIFDIR|perm, h.ModTime)
		n.isDir = true
		n.children = map[string]*node{}
		n.uid, n.gid = uint32(h.Uid), uint32(h.Gid)
		b.link(parent, name, n)
		b.byPath[p] = n
		b.stats.Dirs++
	case tar.TypeReg, tar.TypeRegA:
		n := b.newNode(sIFREG|perm, h.ModTime)
		n.uid, n.gid = uint32(h.Uid), uint32(h.Gid)
		if err := b.writeData(n, r, h.Size); err != nil {
			return fmt.Errorf("ext4: %s: %w", p, err)
		}
		b.link(parent, name, n)
		b.byPath[p] = n
		b.stats.Files++
	case tar.TypeSymlink:
		n := b.newNode(sIFLNK|0o777, h.ModTime)
		n.uid, n.gid = uint32(h.Uid), uint32(h.Gid)
		n.symlink = h.Linkname
		n.size = uint64(len(h.Linkname))
		b.link(parent, name, n)
		b.byPath[p] = n
		b.stats.Symlinks++
	case tar.TypeLink:
		target, ok := b.byPath[cleanPath(h.Linkname)]
		if !ok || target.isDir {
			b.opt.Warn(fmt.Sprintf("hard link %s -> %s: target missing, skipped", p, h.Linkname))
			return nil
		}
		target.links++
		parent.children[name] = target
		b.byPath[p] = target
		b.stats.Hardlinks++
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		t := map[byte]uint16{tar.TypeChar: sIFCHR, tar.TypeBlock: sIFBLK, tar.TypeFifo: sIFIFO}[h.Typeflag]
		n := b.newNode(t|perm, h.ModTime)
		n.uid, n.gid = uint32(h.Uid), uint32(h.Gid)
		n.rdev = [2]uint32{uint32(h.Devmajor), uint32(h.Devminor)}
		b.link(parent, name, n)
		b.byPath[p] = n
		b.stats.Devices++
	default:
		b.opt.Warn(fmt.Sprintf("tar entry %s of type %q skipped", p, h.Typeflag))
	}
	return nil
}

// unlink removes name from parent, releasing the inode when its last link goes.
func (b *builder) unlink(parent *node, name string, n *node) {
	delete(parent.children, name)
	if n.isDir {
		parent.links--
		// Children of a replaced directory become unreachable; release them recursively.
		for cn, c := range n.children {
			b.unlink(n, cn, c)
		}
		delete(b.inodes, n.ino)
		return
	}
	n.links--
	if n.links == 0 {
		b.freeExtents(n)
		delete(b.inodes, n.ino)
	}
}

func (b *builder) writeData(n *node, r io.Reader, size int64) error {
	n.size = uint64(size)
	if size == 0 {
		return nil
	}
	nblk := (uint64(size) + blockSize - 1) / blockSize
	runs, err := b.alloc(nblk)
	if err != nil {
		return err
	}
	n.extents = runsToExtents(runs)
	n.dataBlks = nblk
	buf := make([]byte, blockSize)
	left := size
	for _, run := range runs {
		for i := uint64(0); i < uint64(run.length); i++ {
			want := int64(blockSize)
			if left < want {
				want = left
				clear(buf)
			}
			if _, err := io.ReadFull(r, buf[:want]); err != nil {
				return err
			}
			left -= want
			if !isZero(buf) {
				if _, err := b.f.WriteAt(buf, int64(run.start+i)*blockSize); err != nil {
					return err
				}
			}
		}
	}
	b.stats.DataBlocks += nblk
	return nil
}

func isZero(p []byte) bool {
	for _, v := range p {
		if v != 0 {
			return false
		}
	}
	return true
}

// writeBlocks allocates and writes raw content blocks for n (directories, slow symlinks).
func (b *builder) writeBlocks(n *node, content []byte) error {
	nblk := (uint64(len(content)) + blockSize - 1) / blockSize
	runs, err := b.alloc(nblk)
	if err != nil {
		return err
	}
	n.extents = runsToExtents(runs)
	n.dataBlks = nblk
	off := 0
	for _, run := range runs {
		chunk := content[off:min(off+int(run.length)*blockSize, len(content))]
		if _, err := b.f.WriteAt(chunk, int64(run.start)*blockSize); err != nil {
			return err
		}
		off += int(run.length) * blockSize
	}
	return nil
}

func fileType(mode uint16) uint8 {
	switch mode & 0xF000 {
	case sIFREG:
		return ftReg
	case sIFDIR:
		return ftDir
	case sIFCHR:
		return ftChr
	case sIFBLK:
		return ftBlk
	case sIFIFO:
		return ftFifo
	case sIFSOCK:
		return ftSock
	case sIFLNK:
		return ftLnk
	}
	return 0
}

// dirContent serializes a directory into blocks of ext4_dir_entry_2 records.
func dirContent(n *node, minBlocks int) []byte {
	type ent struct {
		ino  uint32
		name string
		ft   uint8
	}
	ents := []ent{{n.ino, ".", ftDir}, {n.parent.ino, "..", ftDir}}
	names := make([]string, 0, len(n.children))
	for k := range n.children {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		c := n.children[k]
		ents = append(ents, ent{c.ino, k, fileType(c.mode)})
	}
	var blocks [][]byte
	cur := make([]byte, 0, blockSize)
	lastOff := -1
	flush := func() {
		// Stretch the last record to the end of the block.
		if lastOff >= 0 {
			binary.LittleEndian.PutUint16(cur[lastOff+4:], uint16(blockSize-lastOff))
		}
		blk := make([]byte, blockSize)
		copy(blk, cur)
		blocks = append(blocks, blk)
		cur = cur[:0]
		lastOff = -1
	}
	for _, e := range ents {
		recLen := (8 + len(e.name) + 3) &^ 3
		if len(cur)+recLen > blockSize {
			flush()
		}
		rec := make([]byte, recLen)
		binary.LittleEndian.PutUint32(rec[0:], e.ino)
		binary.LittleEndian.PutUint16(rec[4:], uint16(recLen))
		rec[6] = uint8(len(e.name))
		rec[7] = e.ft
		copy(rec[8:], e.name)
		lastOff = len(cur)
		cur = append(cur, rec...)
	}
	flush()
	for len(blocks) < minBlocks { // empty blocks: a single unused record spanning the block
		blk := make([]byte, blockSize)
		binary.LittleEndian.PutUint16(blk[4:], blockSize)
		blocks = append(blocks, blk)
	}
	out := make([]byte, 0, len(blocks)*blockSize)
	for _, blk := range blocks {
		out = append(out, blk...)
	}
	return out
}

func (b *builder) finish() error {
	// Directories (depth-first so every child inode number is final).
	var dirs []*node
	var walk func(*node)
	seen := map[*node]bool{}
	walk = func(n *node) {
		if seen[n] {
			return
		}
		seen[n] = true
		if n.isDir {
			dirs = append(dirs, n)
			names := make([]string, 0, len(n.children))
			for k := range n.children {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				walk(n.children[k])
			}
		}
	}
	walk(b.root)
	for _, d := range dirs {
		minBlocks := 1
		if d.ino == lostFoundIno {
			minBlocks = 4 // like mke2fs: room for e2fsck to reconnect orphans without allocating
		}
		content := dirContent(d, minBlocks)
		d.size = uint64(len(content))
		if err := b.writeBlocks(d, content); err != nil {
			return err
		}
	}
	// Slow symlinks (targets that do not fit in i_block).
	for _, n := range b.inodes {
		if n.mode&0xF000 == sIFLNK && len(n.symlink) >= 60 {
			if err := b.writeBlocks(n, []byte(n.symlink)); err != nil {
				return err
			}
		}
	}
	// Extent tree leaves for inodes with more than 4 extents.
	inodeBytes := map[uint32][]byte{}
	inos := make([]uint32, 0, len(b.inodes))
	for ino := range b.inodes {
		inos = append(inos, ino)
	}
	sort.Slice(inos, func(i, j int) bool { return inos[i] < inos[j] })
	for _, ino := range inos {
		n := b.inodes[ino]
		raw, err := b.encodeInode(n)
		if err != nil {
			return err
		}
		inodeBytes[ino] = raw
	}
	if b.nextIno-1 > b.ipg*b.groups {
		return fmt.Errorf("%w: %d inodes needed, %d available", ErrNoSpace, b.nextIno-1, b.ipg*b.groups)
	}
	return b.writeMetadata(inodeBytes)
}

func (b *builder) encodeInode(n *node) ([]byte, error) {
	raw := make([]byte, inodeSize)
	le := binary.LittleEndian
	t := uint32(n.mtime.Unix())
	if n.mtime.IsZero() || n.mtime.Unix() < 0 {
		t = uint32(b.opt.Now.Unix())
	}
	le.PutUint16(raw[0x0:], n.mode)
	le.PutUint16(raw[0x2:], uint16(n.uid))
	le.PutUint32(raw[0x4:], uint32(n.size))
	le.PutUint32(raw[0x8:], t)
	le.PutUint32(raw[0xC:], t)
	le.PutUint32(raw[0x10:], t)
	le.PutUint16(raw[0x18:], uint16(n.gid))
	links := n.links
	if n.isDir && n.links >= 65000 {
		links = 1 // dir_nlink semantics
	}
	le.PutUint16(raw[0x1A:], links)
	le.PutUint32(raw[0x6C:], uint32(n.size>>32))
	le.PutUint16(raw[0x78:], uint16(n.uid>>16))
	le.PutUint16(raw[0x7A:], uint16(n.gid>>16))
	le.PutUint16(raw[0x80:], 32) // i_extra_isize
	le.PutUint32(raw[0x90:], t)  // crtime

	iblock := raw[0x28 : 0x28+60]
	switch n.mode & 0xF000 {
	case sIFCHR, sIFBLK:
		maj, minr := n.rdev[0], n.rdev[1]
		if maj < 256 && minr < 256 {
			le.PutUint32(iblock[0:], maj<<8|minr) // old encoding
		} else {
			le.PutUint32(iblock[4:], (minr&0xff)|(maj<<8)|((minr&^0xff)<<12)) // new encoding
		}
		return raw, nil
	case sIFIFO, sIFSOCK:
		return raw, nil
	case sIFLNK:
		if len(n.symlink) < 60 {
			copy(iblock, n.symlink) // fast symlink
			return raw, nil
		}
	}
	if n.size == 0 && len(n.extents) == 0 && n.mode&0xF000 == sIFREG {
		// Empty regular file: still an (empty) extent tree.
		le.PutUint32(raw[0x20:], extentsFlag)
		putExtentHeader(iblock, 0, 4, 0)
		return raw, nil
	}
	le.PutUint32(raw[0x20:], extentsFlag)
	blocks := n.dataBlks
	if len(n.extents) <= 4 {
		putExtentHeader(iblock, uint16(len(n.extents)), 4, 0)
		for i, e := range n.extents {
			putExtent(iblock[12+12*i:], e)
		}
	} else {
		const perLeaf = (blockSize - 12) / 12
		leaves := (len(n.extents) + perLeaf - 1) / perLeaf
		if leaves > 4 {
			return nil, fmt.Errorf("ext4: inode %d needs %d extent leaves (max 4)", n.ino, leaves)
		}
		putExtentHeader(iblock, uint16(leaves), 4, 1)
		for li := 0; li < leaves; li++ {
			chunk := n.extents[li*perLeaf : min((li+1)*perLeaf, len(n.extents))]
			runs, err := b.alloc(1)
			if err != nil {
				return nil, err
			}
			leafBlk := runs[0].start
			blk := make([]byte, blockSize)
			putExtentHeader(blk, uint16(len(chunk)), perLeaf, 0)
			for i, e := range chunk {
				putExtent(blk[12+12*i:], e)
			}
			if _, err := b.f.WriteAt(blk, int64(leafBlk)*blockSize); err != nil {
				return nil, err
			}
			idx := iblock[12+12*li:]
			le.PutUint32(idx[0:], chunk[0].logical)
			le.PutUint32(idx[4:], uint32(leafBlk))
			le.PutUint16(idx[8:], uint16(leafBlk>>32))
			blocks++
		}
	}
	le.PutUint32(raw[0x1C:], uint32(blocks*(blockSize/512)))
	return raw, nil
}

func putExtentHeader(p []byte, entries, max, depth uint16) {
	le := binary.LittleEndian
	le.PutUint16(p[0:], extentMagic)
	le.PutUint16(p[2:], entries)
	le.PutUint16(p[4:], max)
	le.PutUint16(p[6:], depth)
}

func putExtent(p []byte, e extent) {
	le := binary.LittleEndian
	le.PutUint32(p[0:], e.logical)
	le.PutUint16(p[4:], uint16(e.length))
	le.PutUint16(p[6:], uint16(e.start>>32))
	le.PutUint32(p[8:], uint32(e.start))
}

func (b *builder) writeJournalSuper(j *node, jblocks uint32) error {
	sb := make([]byte, blockSize)
	be := binary.BigEndian
	be.PutUint32(sb[0x0:], 0xC03B3998) // JBD2 magic
	be.PutUint32(sb[0x4:], 4)          // superblock v2
	be.PutUint32(sb[0xC:], blockSize)
	be.PutUint32(sb[0x10:], jblocks)
	be.PutUint32(sb[0x14:], 1) // s_first
	be.PutUint32(sb[0x18:], 1) // s_sequence
	copy(sb[0x30:], b.uuid[:])
	be.PutUint32(sb[0x40:], 1) // s_nr_users
	copy(sb[0x100:], b.uuid[:])
	_, err := b.f.WriteAt(sb, int64(j.extents[0].start)*blockSize)
	return err
}

func (b *builder) writeMetadata(inodeBytes map[uint32][]byte) error {
	le := binary.LittleEndian
	type gstat struct{ freeBlocks, freeInodes, usedDirs uint32 }
	gs := make([]gstat, b.groups)
	usedInodes := b.nextIno - 1
	var totalFreeBlocks uint64
	var totalFreeInodes uint32

	gdt := make([]byte, int(b.gdtBlocks)*blockSize)
	for g := uint32(0); g < b.groups; g++ {
		start := uint64(g) * blocksPerGroup
		count := uint64(blocksPerGroup)
		if start+count > b.totalBlocks {
			count = b.totalBlocks - start
		}
		meta := uint64(0)
		if hasSuperBackup(g) {
			meta = 1 + uint64(b.gdtBlocks)
		}
		bbm, ibm, itb := start+meta, start+meta+1, start+meta+2

		// Block bitmap; bits past the end of a short last group are set.
		bm := make([]byte, blockSize)
		var free uint32
		for i := uint64(0); i < blocksPerGroup; i++ {
			if i >= count || b.isUsed(start+i) {
				bm[i/8] |= 1 << (i % 8)
			} else {
				free++
			}
		}
		if _, err := b.f.WriteAt(bm, int64(bbm)*blockSize); err != nil {
			return err
		}
		// Inode bitmap; bits past inodes-per-group are set.
		im := make([]byte, blockSize)
		var freeIno, dirs uint32
		for i := uint32(0); i < blockSize*8; i++ {
			ino := g*b.ipg + i + 1
			switch {
			case i >= b.ipg:
				im[i/8] |= 1 << (i % 8)
			case ino < firstIno || ino <= usedInodes && b.inodeAllocated(ino):
				im[i/8] |= 1 << (i % 8)
				if n, ok := b.inodes[ino]; ok && n.isDir {
					dirs++
				}
			default:
				freeIno++
			}
		}
		if _, err := b.f.WriteAt(im, int64(ibm)*blockSize); err != nil {
			return err
		}
		gs[g] = gstat{free, freeIno, dirs}
		totalFreeBlocks += uint64(free)
		totalFreeInodes += freeIno

		d := gdt[g*32:]
		le.PutUint32(d[0x0:], uint32(bbm))
		le.PutUint32(d[0x4:], uint32(ibm))
		le.PutUint32(d[0x8:], uint32(itb))
		le.PutUint16(d[0xC:], uint16(free))
		le.PutUint16(d[0xE:], uint16(freeIno))
		le.PutUint16(d[0x10:], uint16(dirs))
	}
	// Inode tables: only used inodes are written; the rest are holes (zeros).
	for ino, raw := range inodeBytes {
		g := (ino - 1) / b.ipg
		idx := (ino - 1) % b.ipg
		meta := uint64(0)
		if hasSuperBackup(g) {
			meta = 1 + uint64(b.gdtBlocks)
		}
		itb := uint64(g)*blocksPerGroup + meta + 2
		off := int64(itb)*blockSize + int64(idx)*inodeSize
		if _, err := b.f.WriteAt(raw, off); err != nil {
			return err
		}
	}

	// Superblock.
	sb := make([]byte, 1024)
	now := uint32(b.opt.Now.Unix())
	totalInodes := b.ipg * b.groups
	le.PutUint32(sb[0x0:], totalInodes)
	le.PutUint32(sb[0x4:], uint32(b.totalBlocks))
	le.PutUint32(sb[0xC:], uint32(totalFreeBlocks))
	le.PutUint32(sb[0x10:], totalFreeInodes)
	le.PutUint32(sb[0x14:], 0) // first data block (4K blocks)
	le.PutUint32(sb[0x18:], 2) // log2(4096) - 10
	le.PutUint32(sb[0x1C:], 2)
	le.PutUint32(sb[0x20:], blocksPerGroup)
	le.PutUint32(sb[0x24:], blocksPerGroup)
	le.PutUint32(sb[0x28:], b.ipg)
	le.PutUint32(sb[0x30:], now)
	le.PutUint16(sb[0x36:], 0xFFFF) // max mount count: -1 (no forced checks)
	le.PutUint16(sb[0x38:], sMagic)
	le.PutUint16(sb[0x3A:], 1) // clean
	le.PutUint16(sb[0x3C:], 1) // errors: continue
	le.PutUint32(sb[0x40:], now)
	le.PutUint32(sb[0x4C:], 1) // dynamic rev
	le.PutUint32(sb[0x54:], firstIno)
	le.PutUint16(sb[0x58:], inodeSize)
	compat := uint32(0)
	if b.journalNode != nil {
		compat |= compatJournal
	}
	le.PutUint32(sb[0x5C:], compat)
	le.PutUint32(sb[0x60:], incompatFType|incompatExt)
	le.PutUint32(sb[0x64:], roSparseSuper|roLargeFile|roDirNlink|roExtraIsize)
	copy(sb[0x68:], b.uuid[:])
	copy(sb[0x78:], []byte(b.opt.Label)[:min(16, len(b.opt.Label))])
	if b.journalNode != nil {
		le.PutUint32(sb[0xE0:], journalIno)
		sb[0xFD] = 1 // s_jnl_backup_type = EXT3_JNL_BACKUP_BLOCKS
		jraw := inodeBytes[journalIno]
		copy(sb[0x10C:0x10C+60], jraw[0x28:0x28+60])
		le.PutUint32(sb[0x10C+60:], le.Uint32(jraw[0x6C:])) // i_size_high
		le.PutUint32(sb[0x10C+64:], le.Uint32(jraw[0x4:]))  // i_size
	}
	var seed [16]byte
	_, _ = rand.Read(seed[:])
	copy(sb[0xEC:], seed[:])
	sb[0xFC] = 1 // def hash version: half_md4
	le.PutUint32(sb[0x108:], now)
	le.PutUint16(sb[0x15C:], 32)
	le.PutUint16(sb[0x15E:], 32)

	for g := uint32(0); g < b.groups; g++ {
		if !hasSuperBackup(g) {
			continue
		}
		start := int64(g) * blocksPerGroup * blockSize
		cp := append([]byte(nil), sb...)
		le.PutUint16(cp[0x5A:], uint16(g))
		sbOff := start
		if g == 0 {
			sbOff = 1024
		}
		if _, err := b.f.WriteAt(cp, sbOff); err != nil {
			return err
		}
		if _, err := b.f.WriteAt(gdt, start+blockSize); err != nil {
			return err
		}
	}

	b.stats.TotalBlocks = b.totalBlocks
	b.stats.UsedBlocks = b.totalBlocks - totalFreeBlocks
	b.stats.TotalInodes = totalInodes
	b.stats.UsedInodes = totalInodes - totalFreeInodes
	return nil
}

// inodeAllocated reports whether ino is in use (reserved inodes 1-10 always are).
func (b *builder) inodeAllocated(ino uint32) bool {
	if ino < firstIno {
		return true
	}
	_, ok := b.inodes[ino]
	return ok
}
