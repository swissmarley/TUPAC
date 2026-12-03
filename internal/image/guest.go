package image

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// GuestAssets are the files needed to boot Linux microVMs.
type GuestAssets struct {
	Dir       string `json:"dir"`
	Kernel    string `json:"kernel"`
	Initramfs string `json:"initramfs"`
	Version   string `json:"version"`
}

// CurrentGuestAssets returns the installed guest assets (images/guest/current).
func (s *Store) CurrentGuestAssets() (GuestAssets, error) {
	dir := filepath.Join(s.Layout.GuestAssets(), "current")
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return GuestAssets{}, fmt.Errorf("image: guest assets not installed (run `tupac guest install`): %w", err)
	}
	ga := GuestAssets{Dir: resolved, Kernel: filepath.Join(resolved, "vmlinux"), Initramfs: filepath.Join(resolved, "initramfs.cpio.gz"), Version: filepath.Base(resolved)}
	for _, p := range []string{ga.Kernel, ga.Initramfs} {
		if _, err := os.Stat(p); err != nil {
			return GuestAssets{}, fmt.Errorf("image: guest asset missing: %w", err)
		}
	}
	return ga, nil
}

// InstallGuestAssets installs a kernel and builds the TUPAC initramfs around a linux/arm64
// tupac-agent binary. The version directory is named after both inputs' digests, and
// "current" is switched atomically.
func (s *Store) InstallGuestAssets(kernelPath, agentPath string) (GuestAssets, error) {
	kd, err := fileDigest(kernelPath)
	if err != nil {
		return GuestAssets{}, fmt.Errorf("image: kernel: %w", err)
	}
	ad, err := fileDigest(agentPath)
	if err != nil {
		return GuestAssets{}, fmt.Errorf("image: agent: %w", err)
	}
	if err := checkELFArm64(agentPath); err != nil {
		return GuestAssets{}, err
	}
	version := kd[:8] + "-" + ad[:8]
	dir := filepath.Join(s.Layout.GuestAssets(), version)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return GuestAssets{}, err
	}
	if err := copyFile(kernelPath, filepath.Join(dir, "vmlinux")); err != nil {
		return GuestAssets{}, err
	}
	if err := BuildInitramfs(agentPath, filepath.Join(dir, "initramfs.cpio.gz")); err != nil {
		return GuestAssets{}, err
	}
	cur := filepath.Join(s.Layout.GuestAssets(), "current")
	tmp := cur + ".tmp"
	_ = os.Remove(tmp)
	if err := os.Symlink(version, tmp); err != nil {
		return GuestAssets{}, err
	}
	if err := os.Rename(tmp, cur); err != nil {
		return GuestAssets{}, err
	}
	return s.CurrentGuestAssets()
}

func checkELFArm64(p string) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	hdr := make([]byte, 20)
	if _, err := io.ReadFull(f, hdr); err != nil {
		return fmt.Errorf("image: agent binary: %w", err)
	}
	if string(hdr[:4]) != "\x7fELF" {
		return errors.New("image: agent binary is not an ELF executable (build with GOOS=linux GOARCH=arm64)")
	}
	if machine := uint16(hdr[18]) | uint16(hdr[19])<<8; machine != 183 { // EM_AARCH64
		return fmt.Errorf("image: agent binary is for ELF machine %d, need aarch64 (183)", machine)
	}
	return nil
}

func fileDigest(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// BuildInitramfs writes a gzip-compressed newc cpio archive containing the agent as /init
// plus the mount points and /dev/console it needs before devtmpfs is mounted.
func BuildInitramfs(agentPath, out string) error {
	agent, err := os.ReadFile(agentPath)
	if err != nil {
		return err
	}
	tmp := out + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	gz, _ := gzip.NewWriterLevel(f, gzip.BestCompression)
	w := &cpioWriter{w: gz, mtime: uint32(time.Now().Unix())}
	for _, d := range []string{"dev", "proc", "sys", "newroot", "tmp"} {
		w.add(d, 0o040755, nil, 0, 0)
	}
	w.add("dev/console", 0o020600, nil, 5, 1)
	w.add("init", 0o100755, agent, 0, 0)
	w.trailer()
	if w.err == nil {
		w.err = gz.Close()
	}
	if cerr := f.Close(); w.err == nil {
		w.err = cerr
	}
	if w.err != nil {
		os.Remove(tmp)
		return w.err
	}
	return os.Rename(tmp, out)
}

type cpioWriter struct {
	w     io.Writer
	ino   uint32
	mtime uint32
	n     int64
	err   error
}

func (c *cpioWriter) write(b []byte) {
	if c.err != nil {
		return
	}
	n, err := c.w.Write(b)
	c.n += int64(n)
	c.err = err
}

func (c *cpioWriter) pad() {
	if r := c.n % 4; r != 0 {
		c.write(make([]byte, 4-r))
	}
}

// add writes one newc entry ("070701" ASCII-hex header).
func (c *cpioWriter) add(name string, mode uint32, data []byte, rdevMajor, rdevMinor uint32) {
	c.ino++
	nlink := uint32(1)
	if mode&0o170000 == 0o040000 {
		nlink = 2
	}
	hdr := fmt.Sprintf("070701%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X%08X",
		c.ino, mode, 0, 0, nlink, c.mtime, len(data), 0, 0, rdevMajor, rdevMinor, len(name)+1, 0)
	c.write([]byte(hdr))
	c.write(append([]byte(name), 0))
	c.pad()
	c.write(data)
	c.pad()
}

func (c *cpioWriter) trailer() {
	c.ino = 0
	c.add("TRAILER!!!", 0, nil, 0, 0)
}
