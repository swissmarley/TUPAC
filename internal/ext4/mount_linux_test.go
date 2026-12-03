//go:build linux

package ext4

import (
	"archive/tar"
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestKernelMountReadWriteResize builds an image, loop-mounts it with the real Linux ext4
// driver, verifies content, writes to it, grows it online with GrowMounted (the code path
// the guest init uses) and finally re-checks it with e2fsck. Requires root + loop devices.
func TestKernelMountReadWriteResize(t *testing.T) {
	if os.Getuid() != 0 {
		t.Skip("needs root")
	}
	if _, err := os.Stat("/dev/loop-control"); err != nil {
		t.Skip("no loop devices")
	}
	need(t, "losetup")
	img, _ := build(t, 64<<20, []entry{
		{h: tar.Header{Name: "etc/hostname", Typeflag: tar.TypeReg, Mode: 0o644}, data: []byte("tupac\n")},
		{h: tar.Header{Name: "bin/tool", Typeflag: tar.TypeReg, Mode: 0o755}, data: bytes.Repeat([]byte("x"), 300_000)},
		{h: tar.Header{Name: "bin/alias", Typeflag: tar.TypeSymlink, Linkname: "tool"}},
	})
	out, err := exec.Command("losetup", "--find", "--show", img).Output()
	if err != nil {
		t.Skipf("losetup failed (unprivileged container?): %v", err)
	}
	dev := strings.TrimSpace(string(out))
	defer exec.Command("losetup", "-d", dev).Run()
	mnt := t.TempDir()
	if out, err := exec.Command("mount", "-t", "ext4", dev, mnt).CombinedOutput(); err != nil {
		t.Skipf("mount failed: %v %s", err, out)
	}
	mounted := true
	defer func() {
		if mounted {
			exec.Command("umount", mnt).Run()
		}
	}()

	if b, _ := os.ReadFile(filepath.Join(mnt, "etc/hostname")); string(b) != "tupac\n" {
		t.Fatalf("hostname content %q", b)
	}
	if target, _ := os.Readlink(filepath.Join(mnt, "bin/alias")); target != "tool" {
		t.Fatalf("symlink target %q", target)
	}
	payload := bytes.Repeat([]byte("written by the kernel"), 50_000)
	if err := os.WriteFile(filepath.Join(mnt, "new.bin"), payload, 0o644); err != nil {
		t.Fatalf("write on mounted image: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(mnt, "a/b/c"), 0o755); err != nil {
		t.Fatal(err)
	}

	if !hasCapSysResource() {
		t.Log("CAP_SYS_RESOURCE missing (container): skipping online resize; mount/read/write verified")
		if out, err := exec.Command("umount", mnt).CombinedOutput(); err != nil {
			t.Fatalf("umount: %v %s", err, out)
		}
		mounted = false
		fsck(t, img)
		return
	}
	// Grow the backing file and the loop device, then resize online.
	if err := os.Truncate(img, 256<<20); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("losetup", "-c", dev).CombinedOutput(); err != nil {
		t.Fatalf("losetup -c: %v %s", err, out)
	}
	grown, msg, err := GrowMounted(mnt, dev)
	if err != nil {
		t.Fatalf("online resize: %v", err)
	}
	if !grown {
		t.Fatalf("expected growth, got %q", msg)
	}
	t.Log(msg)
	again, _, err := GrowMounted(mnt, dev)
	if err != nil || again {
		t.Fatalf("second resize should be a no-op: %v %v", again, err)
	}

	if out, err := exec.Command("umount", mnt).CombinedOutput(); err != nil {
		t.Fatalf("umount: %v %s", err, out)
	}
	mounted = false
	fsck(t, img)
	if out := debugfs(t, img, "stats"); !strings.Contains(out, "Block count:              65536") {
		t.Fatalf("expected 65536 blocks after resize:\n%s", out)
	}
}

// hasCapSysResource reports whether CAP_SYS_RESOURCE (bit 24) is effective; the kernel
// requires it for EXT4_IOC_RESIZE_FS.
func hasCapSysResource() bool {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "CapEff:"); ok {
			n, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			return err == nil && n&(1<<24) != 0
		}
	}
	return false
}
