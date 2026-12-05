package engine

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	guestmacos "github.com/swissmarley/tupac/guest/macos"
	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/driver"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
)

// SealOptions configures SealMacOS.
type SealOptions struct {
	// AgentBinary is a darwin/arm64 tupac-agent build.
	AgentBinary string
	// SSHUser/SSHPassword log in to the base image (Tart images default to admin/admin).
	SSHUser     string
	SSHPassword string
	// LeasesFile is the vmnet DHCP lease database (default /var/db/dhcpd_leases).
	LeasesFile string
	// StableFor is how long the verification boot must run without the guest restarting on
	// its own (default 2 minutes).
	StableFor time.Duration
	Progress  func(step string)
}

// SealMacOS boots a freshly imported macOS image once, installs tupac-agent as a
// LaunchDaemon over SSH (NAT network), shuts it down cleanly and registers the result as a
// new local image newRef. Sandboxes created from newRef have exec/files via vsock and do not
// need SSH or networking.
func (e *Engine) SealMacOS(ctx context.Context, ref, newRef string, opt SealOptions) (image.Image, error) {
	if opt.SSHUser == "" {
		opt.SSHUser, opt.SSHPassword = "admin", "admin"
	}
	if opt.LeasesFile == "" {
		opt.LeasesFile = "/var/db/dhcpd_leases"
	}
	step := func(s string) {
		e.Log.Info("seal", "step", s)
		if opt.Progress != nil {
			opt.Progress(s)
		}
	}
	agentBin, err := os.ReadFile(opt.AgentBinary)
	if err != nil {
		return image.Image{}, fmt.Errorf("seal: agent binary: %w", err)
	}
	if len(agentBin) < 4 || !bytes.Equal(agentBin[:4], []byte{0xcf, 0xfa, 0xed, 0xfe}) {
		return image.Image{}, errors.New("seal: agent binary is not a 64-bit Mach-O (build with GOOS=darwin GOARCH=arm64)")
	}
	img, err := e.Images.Get(ref)
	if err != nil {
		return image.Image{}, err
	}
	if img.OS != image.MacOS {
		return image.Image{}, fmt.Errorf("seal: %s is not a macOS image", ref)
	}
	_ = e.Images.Touch(img.Digest, e.Now()) // the image cache policy leaves it alone meanwhile

	// With the netstack the seal VM gets its address from the netstack's DHCP and is reached
	// over SSH from inside its own network: no internet access is needed (isolated). With
	// network.mode = "nat" it uses Apple's NAT and the vmnet lease database instead.
	gd, viaNetstack := e.Network.(GuestDialer)
	viaNetstack = viaNetstack && e.Network != nil
	profile := sandbox.NetBridge
	if viaNetstack {
		profile = sandbox.NetIsolated
	}
	spec := sandbox.Spec{Image: img.Ref, Name: "seal-" + ids.New("tmp")[4:], Network: sandbox.Network{Profile: profile},
		Labels: map[string]string{"tupac.dev/purpose": "seal"}}
	e.ApplyDefaults(&spec, img)
	now := e.Now().UTC()
	sb := &sandbox.Sandbox{ID: ids.New(ids.Sandbox), Spec: spec, DesiredState: sandbox.Running, Generation: 1, NodeID: NodeID, CreatedAt: now, UpdatedAt: now}
	if err := e.locked(func() error {
		if err := e.admit(ctx, sb); err != nil {
			return err
		}
		sb.State = sandbox.Provisioning
		return e.save(sb)
	}); err != nil {
		return image.Image{}, err
	}
	defer func() {
		if _, err := e.Destroy(context.Background(), sb.ID); err != nil {
			e.Log.Error("seal: cleanup failed", "sandbox", sb.ID, "err", err)
		}
	}()
	d := e.Drivers[sandbox.MacOS]
	step("cloning base image")
	if err := d.Prepare(ctx, sb, img); err != nil {
		return image.Image{}, err
	}
	_ = e.locked(func() error { _ = sb.Transition(sandbox.Starting, "", e.Now().UTC()); return e.save(sb) })
	if viaNetstack {
		if err := e.attachNet(sb); err != nil {
			return image.Image{}, err
		}
		defer e.detachNet(sb.ID)
	}
	step("booting macOS (first boot can take a minute)")
	if err := d.Start(ctx, sb, img, driver.StartOptions{SkipAgent: true}); err != nil {
		return image.Image{}, err
	}
	_ = e.locked(func() error { _ = sb.Transition(sandbox.Running, "seal", e.Now().UTC()); return e.save(sb) })

	var dial func(ctx context.Context) (net.Conn, error)
	target := ""
	if viaNetstack {
		target = "the guest's sandbox network"
		dial = func(ctx context.Context) (net.Conn, error) { return gd.DialGuest(ctx, sb.ID, 22) }
	} else {
		mac := vz.MACAddress(sb.ID)
		step("waiting for DHCP lease of " + mac)
		ip, err := waitLease(ctx, opt.LeasesFile, mac, 5*time.Minute)
		if err != nil {
			return image.Image{}, err
		}
		target = ip
		dial = func(ctx context.Context) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, "tcp", net.JoinHostPort(ip, "22"))
		}
	}
	step("waiting for macOS to accept SSH on " + target + " (Remote Login must be on in the base image)")
	client, err := dialSSH(ctx, dial, target, opt.SSHUser, opt.SSHPassword, 10*time.Minute)
	if err != nil {
		if dg, ok := e.Network.(interface{ Diagnose(string) string }); ok && viaNetstack {
			if s := dg.Diagnose(sb.ID); s != "" {
				err = fmt.Errorf("%w (netstack: %s)", err, s)
			}
		}
		return image.Image{}, err
	}
	defer client.Close()

	step("installing tupac-agent")
	if err := sshRun(client, "cat > /tmp/tupac-agent && chmod 755 /tmp/tupac-agent", bytes.NewReader(agentBin)); err != nil {
		return image.Image{}, fmt.Errorf("seal: upload agent: %w", err)
	}
	if err := sshRun(client, "cat > /tmp/dev.tupac.agent.plist", bytes.NewReader(guestmacos.AgentLaunchDaemon)); err != nil {
		return image.Image{}, fmt.Errorf("seal: upload plist: %w", err)
	}
	install := strings.Join([]string{
		"mkdir -p /usr/local/libexec",
		"mv /tmp/tupac-agent " + guestmacos.AgentInstallPath,
		"chown root:wheel " + guestmacos.AgentInstallPath,
		"mv /tmp/dev.tupac.agent.plist " + guestmacos.LaunchDaemonPath,
		"chown root:wheel " + guestmacos.LaunchDaemonPath,
		"chmod 644 " + guestmacos.LaunchDaemonPath,
		"launchctl bootout system " + guestmacos.LaunchDaemonPath + " 2>/dev/null || true",
		"launchctl bootstrap system " + guestmacos.LaunchDaemonPath,
	}, " && ")
	// sudo -S reads the password from stdin; the command itself never contains it.
	if err := sshRun(client, "sudo -S -p '' sh -c '"+install+"'", strings.NewReader(opt.SSHPassword+"\n")); err != nil {
		return image.Image{}, fmt.Errorf("seal: install agent: %w", err)
	}
	step("preparing the image for sandboxes (Tart guest agent off, automatic macOS updates off, Screen Sharing on)")
	if err := sshRun(client, "sudo -S -p '' sh -c '"+sealPrepareScript()+"'", strings.NewReader(opt.SSHPassword+"\n")); err != nil {
		return image.Image{}, fmt.Errorf("seal: prepare image: %w", err)
	}

	step("verifying agent over vsock")
	ac, err := d.Agent(sb)
	if err != nil {
		return image.Image{}, err
	}
	actx, cancel := context.WithTimeout(ctx, 60*time.Second)
	info, err := ac.WaitReady(actx)
	cancel()
	if err != nil {
		ac.Close()
		return image.Image{}, fmt.Errorf("seal: agent did not answer over vsock: %w", err)
	}
	step("agent " + info.AgentVersion + " running on " + info.OsRelease + "; shutting macOS down cleanly")
	_ = sshRun(client, "sync", nil)
	client.Close()
	if err := e.sealShutdown(ctx, d, sb, ac); err != nil {
		return image.Image{}, err
	}

	// The agent was started by hand above; prove it also starts at boot from the sealed
	// disk before registering the image (and collect evidence over SSH if it does not).
	step("second boot: checking that the agent starts on its own")
	if err := d.Start(ctx, sb, img, driver.StartOptions{SkipAgent: true}); err != nil {
		return image.Image{}, fmt.Errorf("seal: second boot: %w", err)
	}
	ac2, err := d.Agent(sb)
	if err != nil {
		return image.Image{}, err
	}
	bootTimeout := e.Cfg.Compute.MacOS.BootTimeout.D()
	if bootTimeout <= 0 {
		bootTimeout = 10 * time.Minute
	}
	actx2, cancel2 := context.WithTimeout(ctx, bootTimeout)
	info2, err := ac2.WaitReady(actx2)
	cancel2()
	if err != nil {
		ac2.Close()
		step("agent unreachable after boot; collecting diagnostics")
		diag := sealDiagnostics(ctx, dial, opt)
		diag += e.sealRestartAgent(ctx, d, sb, dial, opt)
		if lt, ok := d.(driver.LogTailer); ok {
			if t := strings.TrimSpace(lt.LogTail(sb, 3000)); t != "" {
				diag += "\n--- tupac-vmm log (tail) ---\n" + t
			}
		}
		_ = d.Stop(ctx, sb, true)
		return image.Image{}, fmt.Errorf("seal: the agent did not start at boot within %v (compute.macos.boot_timeout): %w%s", bootTimeout, err, diag)
	}
	// A guest that restarts by itself a little later (a pending macOS update, a service of
	// the base image) would leave every sandbox of this image without an agent: watch it.
	stableFor := opt.StableFor
	if stableFor <= 0 {
		stableFor = 2 * time.Minute
	}
	step(fmt.Sprintf("agent started at boot; checking that macOS stays up for %v", stableFor))
	if err := sealWatchStable(ctx, ac2, info2.BootTimeUnix, stableFor); err != nil {
		ac2.Close()
		step("macOS did not stay up; collecting diagnostics")
		diag := sealDiagnostics(ctx, dial, opt)
		_ = d.Stop(ctx, sb, true)
		return image.Image{}, fmt.Errorf("seal: %w; sandboxes of this image would not reach their agent%s", err, diag)
	}
	step("macOS stayed up; shutting down")
	if err := e.sealShutdown(ctx, d, sb, ac2); err != nil {
		return image.Image{}, err
	}

	step("registering sealed image " + newRef)
	h := sha256.New()
	h.Write([]byte(img.Digest))
	h.Write(agentBin)
	digest := "sha256:" + hex.EncodeToString(h.Sum(nil))
	dir := filepath.Join(e.Storage.Layout.MacOSImages(), strings.TrimPrefix(digest, "sha256:"))
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return image.Image{}, err
	}
	src := e.Storage.Layout.Sandbox(sb.ID)
	for _, f := range []string{"disk.img", "aux.img"} {
		_ = os.Remove(filepath.Join(dir, f))
		if _, err := e.Storage.Clone(filepath.Join(src, f), filepath.Join(dir, f)); err != nil {
			return image.Image{}, err
		}
	}
	if _, err := e.Storage.Clone(filepath.Join(img.Dir, "hw-model.bin"), filepath.Join(dir, "hw-model.bin")); err != nil && !errors.Is(err, os.ErrExist) {
		return image.Image{}, err
	}
	// Sandboxes of the sealed image must boot with the identity the seal VM used.
	if mid, err := os.ReadFile(filepath.Join(src, image.MachineIDFile)); err == nil && len(mid) > 0 {
		if err := os.WriteFile(filepath.Join(dir, image.MachineIDFile), mid, 0o640); err != nil {
			return image.Image{}, err
		}
	}
	fi, _ := os.Stat(filepath.Join(dir, "disk.img"))
	sealed := img
	sealed.Ref, sealed.Digest, sealed.Dir, sealed.PulledAt = newRef, digest, dir, e.Now().UTC()
	meta := *img.MacOS
	meta.Source = img.MacOS.Source + "+sealed"
	if fi != nil {
		meta.DiskBytes = fi.Size()
	}
	sealed.MacOS = &meta
	if err := os.WriteFile(filepath.Join(dir, ".complete"), nil, 0o640); err != nil {
		return image.Image{}, err
	}
	return sealed, e.Images.Register(newRef, sealed)
}

// normalizeMAC strips leading zeros per octet, matching the vmnet lease file format.
func normalizeMAC(mac string) string {
	parts := strings.Split(strings.ToLower(mac), ":")
	for i, p := range parts {
		p = strings.TrimLeft(p, "0")
		if p == "" {
			p = "0"
		}
		parts[i] = p
	}
	return strings.Join(parts, ":")
}

// findLease scans a macOS bootpd lease database for hw_address=1,<mac>.
func findLease(r io.Reader, mac string) string {
	want := "1," + normalizeMAC(mac)
	sc := bufio.NewScanner(r)
	var ip, hw string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "{":
			ip, hw = "", ""
		case strings.HasPrefix(line, "ip_address="):
			ip = strings.TrimPrefix(line, "ip_address=")
		case strings.HasPrefix(line, "hw_address="):
			hw = normalizeMACField(strings.TrimPrefix(line, "hw_address="))
		case line == "}":
			if hw == want && ip != "" {
				return ip
			}
		}
	}
	return ""
}

func normalizeMACField(f string) string {
	typ, mac, ok := strings.Cut(f, ",")
	if !ok {
		return f
	}
	return typ + "," + normalizeMAC(mac)
}

func waitLease(ctx context.Context, path, mac string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if f, err := os.Open(path); err == nil {
			ip := findLease(f, mac)
			f.Close()
			if ip != "" {
				return ip, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return "", fmt.Errorf("seal: no DHCP lease for %s in %s after %v", mac, path, timeout)
}

func dialSSH(ctx context.Context, dial func(context.Context) (net.Conn, error), target, user, password string, timeout time.Duration) (*ssh.Client, error) {
	cfg := &ssh.ClientConfig{
		User: user,
		Auth: []ssh.AuthMethod{ssh.Password(password), ssh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) {
			return []string{password}, nil
		})},
		// The VM was cloned from a public base image moments ago and is only reachable on a
		// private network (the sandbox netstack or the host-local NAT): there is no prior
		// host key to pin.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		conn, err := dial(dctx)
		cancel()
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second)) // bound the handshake
			c, chans, reqs, herr := ssh.NewClientConn(conn, "guest:22", cfg)
			if herr == nil {
				_ = conn.SetDeadline(time.Time{})
				return ssh.NewClient(c, chans, reqs), nil
			}
			conn.Close()
			err = herr
			if strings.Contains(herr.Error(), "unable to authenticate") {
				return nil, fmt.Errorf("seal: ssh %s@%s: wrong credentials (use --ssh-user/--ssh-password): %w", user, target, herr)
			}
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return nil, fmt.Errorf("seal: ssh %s@%s did not answer within %v: %w", user, target, timeout, lastErr)
}

// sealShutdown powers the guest off through the agent and waits for macOS to finish (it
// flushes the disk on the way down) before the VM is stopped: killing it early can leave
// the freshly installed agent out of the sealed image.
func (e *Engine) sealShutdown(ctx context.Context, d driver.Driver, sb *sandbox.Sandbox, ac *agentclient.Client) error {
	_, _ = ac.API.Shutdown(ctx, &agentv1.ShutdownRequest{})
	ac.Close()
	deadline := time.Now().Add(5 * time.Minute)
	for time.Now().Before(deadline) {
		if alive, err := d.Alive(ctx, sb); err == nil && !alive {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return d.Stop(ctx, sb, false) // no-op once the VM has exited
}

// sealDiagnostics logs in over SSH and reports why the agent did not start at boot: the
// installed files, the agent process, launchd's and Background Task Management's view of
// the service, the agent's log and what the system log says about it.
func sealDiagnostics(ctx context.Context, dial func(context.Context) (net.Conn, error), opt SealOptions) string {
	// The guest may be in the middle of a restart: give it time to come back.
	c, err := dialSSH(ctx, dial, "guest", opt.SSHUser, opt.SSHPassword, 6*time.Minute)
	if err != nil {
		return "\n(could not log in over SSH to collect diagnostics: " + err.Error() + ")"
	}
	defer c.Close()
	root := sealDiagScript()
	cmd := "ls -l " + guestmacos.AgentInstallPath + " " + guestmacos.LaunchDaemonPath + " 2>&1; " +
		"sudo -S -p '' sh -c '" + root + "'"
	out, err := sshOutput(c, cmd, strings.NewReader(opt.SSHPassword+"\n"))
	if err != nil && out == "" {
		return "\n(diagnostics over SSH failed: " + err.Error() + ")"
	}
	return "\n--- guest diagnostics ---\n" + out
}

// sealDiagScript is the shell script sealDiagnostics runs as root in the guest (inside
// sh -c '…', so it must not contain single quotes).
func sealDiagScript() string {
	return strings.Join([]string{
		// Who restarted or shut the guest down, from launchd's own log (first: the guest may
		// restart again while the rest runs).
		"echo \"--- restarts and shutdowns (launchd)\"; cat /var/log/com.apple.xpc.launchd/launchd.log* 2>/dev/null | grep -i -E \"initiat|reboot|halt|userspace\" | grep -v \"exited due to\" | tail -30",
		"echo \"--- clock\"; date; sysctl -n kern.boottime",
		"echo \"--- process\"; pgrep -lf tupac-agent || echo \"(no tupac-agent process)\"",
		"echo \"--- launchd\"; launchctl print system/dev.tupac.agent 2>&1 | head -40",
		"launchctl print-disabled system 2>&1 | grep -i tupac",
		"echo \"--- background items\"; sfltool dumpbtm 2>&1 | grep -i -B4 -A14 tupac | head -60",
		"echo \"--- agent log\"; tail -40 /var/log/tupac-agent.log 2>&1",
		"echo \"--- system log\"; log show --last 15m --style compact --predicate \"eventMessage CONTAINS[c] \\\"tupac\\\"\" 2>&1 | tail -40",
		// A guest that resets during boot (panic, watchdog) leaves the agent no time to answer.
		"echo \"--- uptime and memory\"; uptime; sysctl hw.memsize vm.swapusage; memory_pressure -Q 2>&1 | tail -1",
		"echo \"--- previous shutdown causes\"; log show --last 1h --style compact --predicate \"eventMessage CONTAINS \\\"Previous shutdown cause\\\"\" 2>&1 | tail -6",
		"echo \"--- crash reports\"; ls -lt /Library/Logs/DiagnosticReports 2>&1 | head -10",
		"f=$(ls -t /Library/Logs/DiagnosticReports/*.panic 2>/dev/null | head -1); if [ -n \"$f\" ]; then echo \"== $f\"; head -c 2500 \"$f\"; echo; fi",
	}, "; ")
}

// sealPrepareScript is run as root over SSH during the seal (inside sh -c '…', so it must not
// contain single quotes). It turns off what must not act inside TUPAC sandboxes:
//   - Tart's guest agent and daemon: TUPAC's agent replaces them, and they expect Tart on
//     the host side.
//   - automatic macOS updates: sandboxes usually have no internet, so an update that is
//     scheduled or staged would retry, and restart the guest, at every boot.
//
// The disabled launchd files are kept in /Library/TUPAC/disabled. It also turns Screen Sharing
// on, which `tupac sandbox vnc` connects to (guest port 5900); macOS accounts log in as usual.
func sealPrepareScript() string {
	return strings.Join([]string{
		"mkdir -p /Library/TUPAC/disabled",
		"for p in /Library/LaunchDaemons/org.cirruslabs.tart-guest-daemon.plist /Library/LaunchAgents/org.cirruslabs.tart-guest-agent.plist; do " +
			"if [ -f \"$p\" ]; then launchctl bootout system \"$p\" >/dev/null 2>&1; mv -f \"$p\" /Library/TUPAC/disabled/; fi; done",
		"softwareupdate --schedule off >/dev/null 2>&1",
		"for k in AutomaticCheckEnabled AutomaticDownload AutomaticallyInstallMacOSUpdates CriticalUpdateInstall ConfigDataInstall; do " +
			"defaults write /Library/Preferences/com.apple.SoftwareUpdate \"$k\" -bool false; done",
		"defaults write /Library/Preferences/com.apple.commerce AutoUpdate -bool false",
		"launchctl enable system/com.apple.screensharing",
		"launchctl bootstrap system /System/Library/LaunchDaemons/com.apple.screensharing.plist >/dev/null 2>&1",
		"true",
	}, "; ")
}

// sealWatchStable keeps the verification boot running for window and fails if the guest
// restarts or shuts down on its own meanwhile: its agent then stops answering, or answers
// with a different boot time.
func sealWatchStable(ctx context.Context, ac *agentclient.Client, boot int64, window time.Duration) error {
	interval := 5 * time.Second
	if window/4 < interval {
		interval = window / 4
	}
	start := time.Now()
	misses := 0
	for time.Since(start) < window {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		info, err := ac.API.Info(cctx, &agentv1.InfoRequest{})
		cancel()
		if err != nil {
			if misses++; misses >= 3 {
				return fmt.Errorf("macOS restarted or shut down by itself %v after the agent started (the agent stopped answering: %v)",
					time.Since(start).Round(time.Second), err)
			}
			continue
		}
		misses = 0
		if info.BootTimeUnix != boot {
			return fmt.Errorf("macOS restarted by itself %v after the agent started (boot time %s, then %s)",
				time.Since(start).Round(time.Second), time.Unix(boot, 0).UTC().Format(time.RFC3339), time.Unix(info.BootTimeUnix, 0).UTC().Format(time.RFC3339))
		}
	}
	return nil
}

// sealRestartAgent (re)starts the agent by hand after a failed boot check and tries vsock
// again, to tell a service launchd did not keep from an agent the host cannot reach.
func (e *Engine) sealRestartAgent(ctx context.Context, d driver.Driver, sb *sandbox.Sandbox, dial func(context.Context) (net.Conn, error), opt SealOptions) string {
	c, err := dialSSH(ctx, dial, "guest", opt.SSHUser, opt.SSHPassword, time.Minute)
	if err != nil {
		// Right after a successful diagnostics login this usually means the guest reset.
		return "\n--- agent restarted by hand ---\n(could not log in over SSH again: " + err.Error() + ")"
	}
	defer c.Close()
	root := "launchctl bootstrap system " + guestmacos.LaunchDaemonPath + " 2>&1; " +
		"launchctl kickstart -k system/dev.tupac.agent 2>&1; sleep 2; pgrep -lf tupac-agent"
	out, _ := sshOutput(c, "sudo -S -p '' sh -c '"+root+"'", strings.NewReader(opt.SSHPassword+"\n"))
	report := "\n--- agent restarted by hand ---\n" + strings.TrimSpace(out)
	ac, err := d.Agent(sb)
	if err != nil {
		return report + "\nvsock after restart: " + err.Error()
	}
	defer ac.Close()
	rctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	info, err := ac.WaitReady(rctx)
	cancel()
	if err != nil {
		report += "\nvsock after restart: still unreachable: " + err.Error()
	} else {
		report += "\nvsock after restart: reachable (agent " + info.AgentVersion + ")"
	}
	tail, _ := sshOutput(c, "tail -8 /var/log/tupac-agent.log", nil)
	return report + "\n" + strings.TrimSpace(tail)
}

func sshOutput(c *ssh.Client, cmd string, stdin io.Reader) (string, error) {
	s, err := c.NewSession()
	if err != nil {
		return "", err
	}
	defer s.Close()
	s.Stdin = stdin
	out := &lockedBuffer{}
	s.Stdout, s.Stderr = out, out
	err = s.Run(cmd)
	return out.String(), err
}

func sshRun(c *ssh.Client, cmd string, stdin io.Reader) error {
	s, err := c.NewSession()
	if err != nil {
		return err
	}
	defer s.Close()
	s.Stdin = stdin
	// The SSH library copies stdout and stderr in two goroutines: share one buffer only
	// through a lock.
	out := &lockedBuffer{}
	s.Stdout, s.Stderr = out, out
	if err := s.Run(cmd); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
