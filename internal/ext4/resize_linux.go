//go:build linux

package ext4

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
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
	var sfs unix.Statfs_t
	if err := unix.Statfs(mountpoint, &sfs); err != nil {
		return false, "", err
	}
	bs := uint64(sfs.Bsize)
	want := devSize / bs
	if want <= sfs.Blocks {
		return false, fmt.Sprintf("already %d blocks", sfs.Blocks), nil
	}
	mf, err := os.Open(mountpoint)
	if err != nil {
		return false, "", err
	}
	defer mf.Close()
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, mf.Fd(), ext4IocResize, uintptr(unsafe.Pointer(&want))); e != 0 {
		return false, "", fmt.Errorf("EXT4_IOC_RESIZE_FS: %w", e)
	}
	return true, fmt.Sprintf("grown from %d to %d blocks of %d bytes", sfs.Blocks, want, bs), nil
}
