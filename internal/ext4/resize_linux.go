//go:build linux

package ext4

import (
	"encoding/binary"
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// ioctl numbers (generic Linux encoding, valid on arm64 and amd64).
const (
	blkGetSize64  = 0x80081272 // _IOR(0x12, 114, size_t)
	ext4IocResize = 0x40086610 // _IOW('f', 16, __u64)
)

// GrowMounted grows the mounted ext4 filesystem at mountpoint to fill dev using the kernel's
// online resize ioctl, so the guest image does not need e2fsprogs.
func GrowMounted(mountpoint, dev string) (bool, string, error) {
	df, err := os.Open(dev)
	if err != nil {
		return false, "", err
	}
	var devSize uint64
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, df.Fd(), blkGetSize64, uintptr(unsafe.Pointer(&devSize)))
	df.Close()
	if e != 0 {
		return false, "", fmt.Errorf("BLKGETSIZE64 %s: %w", dev, e)
	}
	// Read the block count from the on-disk superblock: statfs(2) reports blocks net of
	// metadata overhead and would make an unchanged disk look "bigger" than its filesystem.
	cur, bs, err := superblockBlocks(dev)
	if err != nil {
		return false, "", err
	}
	want := devSize / bs
	if want <= cur {
		return false, fmt.Sprintf("already %d blocks", cur), nil
	}
	mf, err := os.Open(mountpoint)
	if err != nil {
		return false, "", err
	}
	defer mf.Close()
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, mf.Fd(), ext4IocResize, uintptr(unsafe.Pointer(&want))); e != 0 {
		return false, "", fmt.Errorf("EXT4_IOC_RESIZE_FS: %w", e)
	}
	return true, fmt.Sprintf("grown from %d to %d blocks of %d bytes", cur, want, bs), nil
}

// superblockBlocks reads s_blocks_count and the block size from an ext4 superblock.
func superblockBlocks(dev string) (blocks, blockSize uint64, err error) {
	f, err := os.Open(dev)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	sb := make([]byte, 1024)
	if _, err := f.ReadAt(sb, 1024); err != nil {
		return 0, 0, err
	}
	if binary.LittleEndian.Uint16(sb[0x38:]) != sMagic {
		return 0, 0, fmt.Errorf("%s: not an ext4 filesystem", dev)
	}
	lo := uint64(binary.LittleEndian.Uint32(sb[0x4:]))
	hi := uint64(binary.LittleEndian.Uint32(sb[0x150:]))
	if binary.LittleEndian.Uint32(sb[0x60:])&0x80 == 0 { // INCOMPAT_64BIT unset: hi is unused
		hi = 0
	}
	return hi<<32 | lo, 1024 << binary.LittleEndian.Uint32(sb[0x18:]), nil
}
