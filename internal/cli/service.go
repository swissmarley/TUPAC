package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/initsetup"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/storage"
)

const launchdLabel = "dev.tupac.tupacd"
const launchdPlist = "/Library/LaunchDaemons/" + launchdLabel + ".plist"

// tupacdPath finds the daemon binary next to tupac, or in PATH.
func tupacdPath() string {
	if p := platform.FindSibling("tupacd"); p != "" {
		return p
	}
	if p, err := exec.LookPath("tupacd"); err == nil {
		return p
	}
	return "tupacd"
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

const daemonName = "tupacd"

// daemonPIDs finds the running tupacd: the PID file in the runtime directory, then the lock
// on the storage volume and, when neither names a live tupacd (the volume was detached or
// erased, or an older tupacd wrote no PID file), any tupacd process this user may signal.
func daemonPIDs(cfg config.Config) []int {
	var out []int
	add := func(pid int) {
		if pid > 0 && pid != os.Getpid() && !slices.Contains(out, pid) && isDaemon(pid) {
			out = append(out, pid)
		}
	}
	add(readPID(cfg.DaemonPIDFile()))
	add(readPID(filepath.Join(storage.NewLayout(cfg.Storage.Root).State(), "tupacd.lock")))
	if len(out) == 0 {
		if procs, err := platform.ListProcesses(); err == nil {
			for _, p := range procs {
				if p.Comm == daemonName {
					add(p.PID)
				}
			}
		}
	}
	return out
}

func daemonPID(cfg config.Config) int {
	if pids := daemonPIDs(cfg); len(pids) > 0 {
		return pids[0]
	}
	return 0
}

func readPID(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return pid
}

// isDaemon reports whether pid is a tupacd this process may signal (not a reused PID).
func isDaemon(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	p, err := platform.ProcessInfo(pid)
	return err == nil && p.Comm == daemonName
}

// stopDaemon sends tupacd SIGTERM and waits for it to exit; with kill, it sends SIGKILL after
// the grace period.
func stopDaemon(pid int, grace time.Duration, kill bool) error {
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if !isDaemon(pid) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !kill {
		return fmt.Errorf("tupacd (pid %d) did not exit within %s", pid, grace)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	for i := 0; i < 25; i++ {
		if !isDaemon(pid) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("tupacd (pid %d) did not exit after SIGKILL", pid)
}

func (a *App) upCmd() *cobra.Command {
	var foreground bool
	cmd := &cobra.Command{
		Use:   "up",
		Short: "Start the TUPAC daemon (launchd service if installed, otherwise in the background)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			if fileExists(launchdPlist) && !foreground {
				out, err := exec.Command("launchctl", "kickstart", "system/"+launchdLabel).CombinedOutput()
				if err != nil {
					return fmt.Errorf("launchctl kickstart: %v %s (try sudo)", err, out)
				}
				fmt.Fprintln(a.Out, "started launchd service", launchdLabel)
				return nil
			}
			rootErr := storage.CheckRoot(cfg.Storage.Root)
			if pid := daemonPID(cfg); pid > 0 {
				if rootErr != nil {
					return fmt.Errorf("tupacd is running (pid %d), but %w; stop it with `tupac down`", pid, rootErr)
				}
				fmt.Fprintf(a.Out, "tupacd already running (pid %d)\n", pid)
				return nil
			}
			if rootErr != nil {
				return rootErr
			}
			args := []string{}
			if cfg.Source != "" {
				args = append(args, "--config", cfg.Source)
			}
			bin := tupacdPath()
			if foreground {
				c := exec.CommandContext(cmd.Context(), bin, args...)
				c.Stdout, c.Stderr, c.Stdin = os.Stdout, os.Stderr, nil
				return c.Run()
			}
			l := storage.NewLayout(cfg.Storage.Root)
			if err := l.Ensure(); err != nil {
				return err
			}
			logPath := filepath.Join(l.Logs(), "tupacd.log")
			logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
			if err != nil {
				return err
			}
			defer logf.Close()
			c := exec.Command(bin, args...)
			c.Stdout, c.Stderr = logf, logf
			c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			if err := c.Start(); err != nil {
				if errors.Is(err, exec.ErrNotFound) {
					return fmt.Errorf("tupacd not found next to this tupac (%s) or in $PATH: run `make build` and use bin/tupac, or copy bin/tupacd and bin/tupac-vmm next to it", strings.Join(platform.ExecutableDirs(), ", "))
				}
				return fmt.Errorf("start %s: %w", bin, err)
			}
			go func() { _ = c.Wait() }()
			ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
			defer cancel()
			for ctx.Err() == nil {
				if _, err := a.client(ctx); err == nil {
					fmt.Fprintf(a.Out, "tupacd started (pid %d), logs: %s\n", c.Process.Pid, logPath)
					return nil
				}
				time.Sleep(200 * time.Millisecond)
			}
			return fmt.Errorf("tupacd did not become healthy; see %s", logPath)
		},
	}
	cmd.Flags().BoolVar(&foreground, "foreground", false, "run in the foreground (logs to the terminal)")
	return cmd
}

func (a *App) downCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "down",
		Short: "Stop the TUPAC daemon (running sandboxes keep running and are re-adopted on `up`)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			if fileExists(launchdPlist) {
				out, err := exec.Command("launchctl", "kill", "TERM", "system/"+launchdLabel).CombinedOutput()
				if err != nil {
					return fmt.Errorf("launchctl kill: %v %s (try sudo)", err, out)
				}
				fmt.Fprintln(a.Out, "stopping launchd service (it restarts automatically unless disabled: sudo tupac service uninstall)")
				return nil
			}
			pids := daemonPIDs(cfg)
			if len(pids) == 0 {
				fmt.Fprintln(a.Out, "tupacd is not running")
				return nil
			}
			for _, pid := range pids {
				if err := stopDaemon(pid, 30*time.Second, false); err != nil {
					return err
				}
				fmt.Fprintf(a.Out, "tupacd stopped (pid %d)\n", pid)
			}
			return nil
		},
	}
}

var plistTmpl = template.Must(template.New("plist").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>{{.Label}}</string>
	<key>ProgramArguments</key>
	<array>
		<string>{{.Binary}}</string>
		<string>--config</string>
		<string>{{.Config}}</string>
	</array>
{{- if .User}}
	<key>UserName</key>
	<string>{{.User}}</string>
	<key>GroupName</key>
	<string>{{.User}}</string>
{{- end}}
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ThrottleInterval</key>
	<integer>10</integer>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>{{.Log}}</string>
	<key>StandardErrorPath</key>
	<string>{{.Log}}</string>
</dict>
</plist>
`))

// RenderPlist renders the LaunchDaemon plist.
func RenderPlist(binary, cfgPath, user, logPath string) ([]byte, error) {
	var b bytes.Buffer
	err := plistTmpl.Execute(&b, map[string]string{"Label": launchdLabel, "Binary": binary, "Config": cfgPath, "User": user, "Log": logPath})
	return b.Bytes(), err
}

func (a *App) serviceCmd() *cobra.Command {
	c := &cobra.Command{Use: "service", Short: "Manage the tupacd LaunchDaemon (24/7 operation, needs root)"}
	var user string
	install := &cobra.Command{
		Use:   "install",
		Short: "Install and start the LaunchDaemon (runs headless at boot)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return fmt.Errorf("run with sudo")
			}
			cfg, err := config.LoadFile(config.SystemConfigPath, config.Default())
			if err != nil {
				return fmt.Errorf("system config: %w (run `sudo tupac init --system` first)", err)
			}
			if user == "" {
				if out, err := exec.Command("dscl", ".", "-read", "/Users/"+initsetup.ServiceUser).CombinedOutput(); err == nil && len(out) > 0 {
					user = initsetup.ServiceUser
				}
			}
			logPath := filepath.Join(storage.NewLayout(cfg.Storage.Root).Logs(), "tupacd.log")
			bin, err := filepath.Abs(tupacdPath())
			if err != nil {
				return err
			}
			b, err := RenderPlist(bin, config.SystemConfigPath, user, logPath)
			if err != nil {
				return err
			}
			if err := os.WriteFile(launchdPlist, b, 0o644); err != nil {
				return err
			}
			_ = exec.Command("launchctl", "bootout", "system/"+launchdLabel).Run()
			if out, err := exec.Command("launchctl", "bootstrap", "system", launchdPlist).CombinedOutput(); err != nil {
				return fmt.Errorf("launchctl bootstrap: %v %s", err, out)
			}
			fmt.Fprintf(a.Out, "installed %s (user %q), logs: %s\n", launchdPlist, user, logPath)
			return nil
		},
	}
	install.Flags().StringVar(&user, "user", "", "run as this user (default: _tupac if it exists, else root)")
	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop and remove the LaunchDaemon",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Geteuid() != 0 {
				return fmt.Errorf("run with sudo")
			}
			_ = exec.Command("launchctl", "bootout", "system/"+launchdLabel).Run()
			if err := os.Remove(launchdPlist); err != nil && !os.IsNotExist(err) {
				return err
			}
			fmt.Fprintln(a.Out, "removed", launchdPlist)
			return nil
		},
	}
	print := &cobra.Command{
		Use:   "print",
		Short: "Print the LaunchDaemon plist that `install` would write",
		RunE: func(cmd *cobra.Command, _ []string) error {
			b, err := RenderPlist(tupacdPath(), config.SystemConfigPath, initsetup.ServiceUser, "/Volumes/TupacData/tupac/logs/tupacd.log")
			if err != nil {
				return err
			}
			_, err = a.Out.Write(b)
			return err
		},
	}
	c.AddCommand(install, uninstall, print)
	return c
}
