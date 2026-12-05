//go:build qemu

// Package qemuboot boots the real TUPAC guest stack — kernel (guest/kernel), initramfs with
// tupac-agent as PID 1, and an ext4 rootfs built by the pure-Go writer from a real OCI image —
// in QEMU (TCG, arm64 `virt`), then drives the agent over TCP. It validates everything that
// runs inside a Linux microVM without needing a Mac.
//
//	TUPAC_KERNEL=/path/to/Image go test -tags qemu -v ./test/qemuboot/
package qemuboot

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/storage"
)

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func TestBootMicroVM(t *testing.T) {
	kernel := os.Getenv("TUPAC_KERNEL")
	if kernel == "" {
		t.Skip("TUPAC_KERNEL not set")
	}
	qemu, err := exec.LookPath("qemu-system-aarch64")
	if err != nil {
		t.Skip("qemu-system-aarch64 not installed")
	}
	ref := os.Getenv("TUPAC_TEST_IMAGE")
	if ref == "" {
		ref = "alpine:3.20"
	}
	work := t.TempDir()

	// 1. linux/arm64 agent + initramfs.
	agentBin := filepath.Join(work, "tupac-agent")
	build := exec.Command("go", "build", "-trimpath", "-ldflags", "-s -w", "-o", agentBin, "github.com/swissmarley/tupac/cmd/tupac-agent")
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build agent: %v\n%s", err, out)
	}
	initrd := filepath.Join(work, "initramfs.cpio.gz")
	if err := image.BuildInitramfs(agentBin, initrd); err != nil {
		t.Fatal(err)
	}

	// 2. Real OCI image -> ext4 rootfs (pure Go), exactly as the vz-linux driver does.
	l := storage.NewLayout(filepath.Join(work, "store"))
	if err := l.Ensure(); err != nil {
		t.Fatal(err)
	}
	store := image.NewStore(l, logging.Discard())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	img, err := store.Pull(ctx, ref, image.PullOptions{})
	if err != nil {
		t.Skipf("cannot pull %s: %v", ref, err)
	}
	base, err := store.RootFSPath(ctx, img, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(work, "disk.img")
	if err := storage.SparseCopy(base, disk); err != nil {
		t.Fatal(err)
	}
	// Give the sandbox a bigger disk than the base so init's online resize is exercised.
	if err := storage.Grow(disk, 2<<30); err != nil {
		t.Fatal(err)
	}

	// 3. Boot.
	port := freePort(t)
	console := filepath.Join(work, "console.log")
	args := []string{
		"-M", "virt", "-cpu", "cortex-a57", "-smp", "2", "-m", "1024", "-nographic", "-no-reboot",
		"-kernel", kernel, "-initrd", initrd,
		"-append", "console=ttyAMA0 loglevel=4 tupac.id=sbx-qemu000000 tupac.root=/dev/vda tupac.net=dhcp tupac.listen=tcp:0.0.0.0:1024",
		"-drive", "file=" + disk + ",if=none,id=d0,format=raw",
		"-device", "virtio-blk-pci,drive=d0",
		"-netdev", fmt.Sprintf("user,id=n0,hostfwd=tcp:127.0.0.1:%d-:1024", port),
		"-device", "virtio-net-pci,netdev=n0",
		"-serial", "file:" + console, "-monitor", "none",
	}
	cmd := exec.Command(qemu, args...)
	var qout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &qout, &qout
	t0 := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Kill()
		if t.Failed() {
			b, _ := os.ReadFile(console)
			t.Logf("guest console:\n%s\nqemu:\n%s", tail(string(b), 6000), qout.String())
		}
	}()

	// 4. Drive the agent.
	ac, err := agentclient.DialNetwork("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	defer ac.Close()
	rctx, rcancel := context.WithTimeout(ctx, 3*time.Minute)
	info, err := ac.WaitReady(rctx)
	rcancel()
	if err != nil {
		t.Fatalf("agent never became ready: %v", err)
	}
	t.Logf("agent ready after %v: %s, kernel %s, pid1=%v, ips=%v", time.Since(t0).Round(time.Millisecond), info.OsRelease, info.Kernel, info.Pid1, info.IpAddresses)
	if info.OsRelease == "" || !info.Pid1 || info.Arch != "arm64" {
		t.Errorf("unexpected info %+v", info)
	}
	hasDHCP := false
	for _, ip := range info.IpAddresses {
		hasDHCP = hasDHCP || ip == "10.0.2.15" // QEMU user-mode network's DHCP lease
	}
	if !hasDHCP {
		t.Errorf("DHCP address missing: %v", info.IpAddresses)
	}

	run := func(sh string) string {
		res, err := ac.Run(ctx, agentclient.ExecRequest{Argv: []string{sh}, Shell: true, Timeout: 30 * time.Second}, 0)
		if err != nil {
			t.Fatalf("exec %q: %v", sh, err)
		}
		if res.ExitCode != 0 {
			t.Fatalf("exec %q exited %d: %s %s", sh, res.ExitCode, res.Stdout, res.Stderr)
		}
		return strings.TrimSpace(string(res.Stdout))
	}
	if got := run("id -u"); got != "0" {
		t.Errorf("id -u = %q", got)
	}
	if got := run("awk '$2==\"/\"{print $3, $4}' /proc/mounts | head -1"); !strings.HasPrefix(got, "ext4 rw") {
		t.Errorf("root mount: %q", got)
	}
	// 2 GiB disk: online resize in init must have grown the 1 GiB filesystem.
	if got, _ := strconv.Atoi(run("df -k / | awk 'NR==2{print $2}'")); got < 1800000 {
		t.Errorf("root filesystem not grown to ~2 GiB: %d KiB", got)
	}
	if got := run("hostname"); got == "" {
		t.Error("empty hostname")
	}
	if got := run("cat /etc/resolv.conf"); !strings.Contains(got, "nameserver 10.0.2.3") {
		t.Errorf("resolv.conf from DHCP: %q", got)
	}
	if got := run("echo persisted > /root/marker && sync && cat /root/marker"); got != "persisted" {
		t.Errorf("write to rootfs: %q", got)
	}
	if got := run("ls /dev/pts /dev/shm >/dev/null && test -c /dev/null && echo devs-ok"); got != "devs-ok" {
		t.Errorf("runtime mounts: %q", got)
	}
	// PTY exec.
	res, err := ac.Run(ctx, agentclient.ExecRequest{Argv: []string{"sh", "-c", "test -t 0 && stty size"}, TTY: true, Rows: 30, Cols: 100}, 0)
	if err != nil || !strings.Contains(string(res.Stdout), "30 100") {
		t.Errorf("tty exec: %v %q", err, res.Stdout)
	}
	// File transfer round trip.
	payload := bytes.Repeat([]byte("vsock-free file transfer "), 40000)
	if _, err := ac.WriteFile(ctx, "/workspace/blob.bin", 0o600, true, true, bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	var back bytes.Buffer
	if _, err := ac.ReadFile(ctx, "/workspace/blob.bin", &back); err != nil || !bytes.Equal(back.Bytes(), payload) {
		t.Fatalf("file round trip: %v", err)
	}

	// 5. Clean shutdown: PID 1 tears down and powers off via PSCI; QEMU must exit.
	if _, err := ac.API.Shutdown(ctx, &agentv1.ShutdownRequest{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
		t.Logf("guest powered off cleanly; total %v", time.Since(t0).Round(time.Millisecond))
	case <-time.After(60 * time.Second):
		t.Fatal("guest did not power off")
	}
	b, _ := os.ReadFile(console)
	for _, bad := range []string{"EXT4-fs error", "Kernel panic", "BUG:", "Oops", "segfault"} {
		if bytes.Contains(b, []byte(bad)) {
			t.Errorf("guest console contains %q", bad)
		}
	}
	if os.Getenv("TUPAC_QEMU_VERBOSE") != "" {
		t.Logf("guest console:\n%s", string(b))
	}
	// 6. The ext4 journal must be clean after a guest-initiated shutdown.
	if e2, err := exec.LookPath("e2fsck"); err == nil {
		if out, err := exec.Command(e2, "-fn", disk).CombinedOutput(); err != nil {
			t.Errorf("rootfs not clean after shutdown: %v\n%s", err, out)
		}
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	sc := bufio.NewScanner(strings.NewReader(s[len(s)-n:]))
	sc.Scan() // drop the partial first line
	var b strings.Builder
	for sc.Scan() {
		b.WriteString(sc.Text() + "\n")
	}
	return b.String()
}
