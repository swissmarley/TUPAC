//go:build linux

package agent

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/swissmarley/tupac/internal/ext4"
)

const (
	newRoot    = "/newroot"
	agentDir   = "/.tupac"
	agentPath  = agentDir + "/tupac-agent"
	initSource = "/init"
)

// RunInit is the PID 1 entrypoint inside the TUPAC initramfs. It mounts the image rootfs,
// grows it, switches root while staying PID 1, configures networking, then supervises
// `tupac-agent serve` and reaps orphaned processes. It never returns on success.
func RunInit(log *slog.Logger) error {
	if os.Getpid() != 1 {
		return errors.New("init: must run as PID 1")
	}
	for _, m := range []struct{ src, dst, fs string }{
		{"proc", "/proc", "proc"}, {"sysfs", "/sys", "sysfs"}, {"devtmpfs", "/dev", "devtmpfs"},
	} {
		_ = os.MkdirAll(m.dst, 0o755)
		if err := unix.Mount(m.src, m.dst, m.fs, unix.MS_NOSUID|unix.MS_NOEXEC, ""); err != nil && !errors.Is(err, unix.EBUSY) {
			return fmt.Errorf("init: mount %s: %w", m.dst, err)
		}
	}
	cmdline, _ := os.ReadFile("/proc/cmdline")
	bp := ParseCmdline(string(cmdline))
	log.Info("tupac init", "root", bp.Root, "net", bp.Net, "sandbox", bp.SandboxID)

	if err := waitForDevice(bp.Root, 10*time.Second); err != nil {
		return err
	}
	_ = os.MkdirAll(newRoot, 0o755)
	if err := unix.Mount(bp.Root, newRoot, bp.RootFS, 0, ""); err != nil {
		return fmt.Errorf("init: mount root %s: %w", bp.Root, err)
	}
	if bp.RootFS == "ext4" {
		if grown, msg, err := ext4.GrowMounted(newRoot, bp.Root); err != nil {
			log.Warn("online resize failed", "err", err)
		} else if grown {
			log.Info("root filesystem grown", "detail", msg)
		}
	}

	// Put the agent on a tmpfs inside the new root so the image itself is not modified.
	if err := os.MkdirAll(newRoot+agentDir, 0o755); err != nil {
		return err
	}
	if err := unix.Mount("tmpfs", newRoot+agentDir, "tmpfs", unix.MS_NOSUID, "mode=0755,size=64m"); err != nil {
		return fmt.Errorf("init: mount agent tmpfs: %w", err)
	}
	if err := copyFile("/proc/self/exe", newRoot+agentPath, 0o755); err != nil {
		return fmt.Errorf("init: install agent: %w", err)
	}
	_ = os.Remove(initSource) // free initramfs memory

	for _, d := range []string{"/dev", "/proc", "/sys"} {
		_ = os.MkdirAll(newRoot+d, 0o755)
		if err := unix.Mount(d, newRoot+d, "", unix.MS_MOVE, ""); err != nil {
			return fmt.Errorf("init: move %s: %w", d, err)
		}
	}
	if err := unix.Chdir(newRoot); err != nil {
		return err
	}
	if err := unix.Mount(".", "/", "", unix.MS_MOVE, ""); err != nil {
		return fmt.Errorf("init: move root: %w", err)
	}
	if err := unix.Chroot("."); err != nil {
		return fmt.Errorf("init: chroot: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return err
	}
	setupRuntimeMounts(log)

	go func() {
		if err := configureNetwork(log, bp.Net); err != nil {
			log.Error("network configuration failed", "err", err)
		}
	}()
	return supervise(log, bp)
}

func waitForDevice(dev string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(dev); err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("init: root device %s did not appear", dev)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func setupRuntimeMounts(log *slog.Logger) {
	mounts := []struct {
		src, dst, fs string
		flags        uintptr
		data         string
	}{
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "gid=5,mode=620,ptmxmode=666"},
		{"tmpfs", "/dev/shm", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777"},
		{"tmpfs", "/run", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=0755"},
		{"tmpfs", "/tmp", "tmpfs", unix.MS_NOSUID | unix.MS_NODEV, "mode=1777"},
		{"cgroup2", "/sys/fs/cgroup", "cgroup2", unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC, ""},
	}
	for _, m := range mounts {
		_ = os.MkdirAll(m.dst, 0o755)
		if err := unix.Mount(m.src, m.dst, m.fs, m.flags, m.data); err != nil && !errors.Is(err, unix.EBUSY) {
			log.Warn("mount failed", "target", m.dst, "err", err)
		}
	}
	if _, err := os.Lstat("/dev/ptmx"); err != nil {
		_ = os.Symlink("pts/ptmx", "/dev/ptmx")
	}
	for _, l := range [][2]string{{"/proc/self/fd", "/dev/fd"}, {"/proc/self/fd/0", "/dev/stdin"}, {"/proc/self/fd/1", "/dev/stdout"}, {"/proc/self/fd/2", "/dev/stderr"}} {
		if _, err := os.Lstat(l[1]); err != nil {
			_ = os.Symlink(l[0], l[1])
		}
	}
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// supervise runs `tupac-agent serve` as a child, restarts it if it dies, reaps zombies and
// handles power-off/reboot requests (SIGUSR2 / SIGUSR1, or SIGTERM from the host).
func supervise(log *slog.Logger, bp BootParams) error {
	sigs := make(chan os.Signal, 16)
	signal.Notify(sigs, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGINT)

	start := func() (*os.Process, error) {
		cmd := exec.Command(agentPath, "serve", "--listen", bp.Listen, "--supervised")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		cmd.Env = []string{"PATH=" + defaultPATH, "TUPAC_SANDBOX_ID=" + bp.SandboxID}
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd.Process, nil
	}
	child, err := start()
	if err != nil {
		return fmt.Errorf("init: start agent: %w", err)
	}
	restarts := 0
	for sig := range sigs {
		switch sig {
		case syscall.SIGCHLD:
			for {
				var ws unix.WaitStatus
				pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
				if pid <= 0 || err != nil {
					break
				}
				if child != nil && pid == child.Pid {
					log.Error("agent exited, restarting", "status", ws.ExitStatus(), "restarts", restarts)
					restarts++
					time.Sleep(time.Duration(min(restarts, 10)) * 200 * time.Millisecond)
					if child, err = start(); err != nil {
						log.Error("agent restart failed", "err", err)
					}
				}
			}
		case syscall.SIGUSR1:
			shutdownAll(log, true)
		default: // SIGUSR2, SIGTERM, SIGINT
			shutdownAll(log, false)
		}
	}
	return nil
}

func shutdownAll(log *slog.Logger, reboot bool) {
	log.Info("init: shutting down", "reboot", reboot)
	_ = unix.Kill(-1, unix.SIGTERM)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if errors.Is(err, unix.ECHILD) {
			break
		}
		if pid <= 0 {
			time.Sleep(50 * time.Millisecond)
		}
	}
	_ = unix.Kill(-1, unix.SIGKILL)
	unix.Sync()
	// Remount root read-only so the ext4 journal is clean.
	_ = unix.Mount("", "/", "", unix.MS_REMOUNT|unix.MS_RDONLY, "")
	unix.Sync()
	cmd := unix.LINUX_REBOOT_CMD_POWER_OFF
	if reboot {
		cmd = unix.LINUX_REBOOT_CMD_RESTART
	}
	if err := unix.Reboot(cmd); err != nil {
		log.Error("reboot syscall failed", "err", err)
	}
	select {} // unreachable
}

// resolvConf writes nameservers into /etc/resolv.conf (replacing broken symlinks).
func resolvConf(servers []string) error {
	if len(servers) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("# written by tupac-agent\n")
	for _, s := range servers {
		b.WriteString("nameserver " + s + "\n")
	}
	if fi, err := os.Lstat("/etc/resolv.conf"); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		_ = os.Remove("/etc/resolv.conf")
	}
	_ = os.MkdirAll(filepath.Dir("/etc/resolv.conf"), 0o755)
	return os.WriteFile("/etc/resolv.conf", []byte(b.String()), 0o644)
}

// EmergencyPowerOff stops the VM when init cannot continue (PID 1 must never exit, or the
// kernel panics and the host only sees a hung guest).
func EmergencyPowerOff() {
	unix.Sync()
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF)
}
