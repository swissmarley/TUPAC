// Package vz implements the Virtualization.framework drivers ("vz-linux" and "vz-macos").
// Each VM runs in its own detached tupac-vmm process; this package renders the VM spec,
// spawns and supervises that process and talks to the guest agent through the bridge.
package vz

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"github.com/swissmarley/tupac/internal/platform"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/driver"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/netstack"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/internal/vmm"
)

// Driver is a Virtualization.framework driver for one guest OS.
type Driver struct {
	GuestOS    sandbox.OS
	VMMPath    string
	RuntimeDir string
	Storage    *storage.Manager
	Images     *image.Store
	Log        *slog.Logger
	// BootTimeout bounds VM start + agent readiness.
	BootTimeout time.Duration
	// NetMode is "netstack" or "nat" (config network.mode).
	NetMode string
	// AllowUnenforcedNetwork maps internet-only to plain NAT in nat mode (development only).
	AllowUnenforcedNetwork bool
}

// New returns a driver for guestOS.
func New(cfg config.Config, guestOS sandbox.OS, sm *storage.Manager, imgs *image.Store, log *slog.Logger) *Driver {
	timeout := cfg.Compute.Linux.BootTimeout.D()
	if guestOS == sandbox.MacOS {
		timeout = cfg.Compute.MacOS.BootTimeout.D()
		if timeout <= 0 {
			timeout = 10 * time.Minute
		}
	}
	return &Driver{
		GuestOS: guestOS, VMMPath: ResolveVMMPath(cfg.VMM.Path), RuntimeDir: cfg.Server.RuntimeDir,
		Storage: sm, Images: imgs, Log: log, BootTimeout: timeout,
		AllowUnenforcedNetwork: cfg.Network.AllowUnenforced, NetMode: cfg.Network.Mode,
	}
}

// ResolveVMMPath finds tupac-vmm: explicit path, next to the running executable, or PATH.
func ResolveVMMPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	if p := platform.FindSibling(vmm.ProcessName); p != "" {
		return p
	}
	if p, err := exec.LookPath(vmm.ProcessName); err == nil {
		return p
	}
	return vmm.ProcessName
}

// Name returns "vz-linux" or "vz-macos".
func (d *Driver) Name() string { return "vz-" + string(d.GuestOS) }

// Capabilities implements driver.Driver.
func (d *Driver) Capabilities(context.Context) driver.Capabilities {
	c := driver.Capabilities{Name: d.Name(), OS: d.GuestOS, SaveRestore: true, Available: true}
	if d.GuestOS == sandbox.MacOS {
		c.MaxConcurrent = config.MacOSMaxSlotsHardLimit
	}
	if runtime.GOOS != "darwin" && os.Getenv("TUPAC_ALLOW_NON_DARWIN") == "" {
		c.Available, c.Reason = false, "Virtualization.framework requires macOS"
	}
	if _, err := os.Stat(d.VMMPath); err != nil {
		if _, lerr := exec.LookPath(d.VMMPath); lerr != nil {
			c.Available, c.Reason = false, "tupac-vmm not found ("+d.VMMPath+")"
		}
	}
	return c
}

func (d *Driver) paths(sb *sandbox.Sandbox) vmm.Paths { return vmm.RuntimePaths(d.RuntimeDir, sb.ID) }
func (d *Driver) sbDir(sb *sandbox.Sandbox) string    { return d.Storage.Layout.Sandbox(sb.ID) }
func (d *Driver) statePath(sb *sandbox.Sandbox) string {
	return filepath.Join(d.sbDir(sb), "state.vzsave")
}

// Prepare implements driver.Driver.
func (d *Driver) Prepare(ctx context.Context, sb *sandbox.Sandbox, img image.Image) error {
	dir := d.sbDir(sb)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	disk := filepath.Join(dir, "disk.img")
	if _, err := os.Stat(disk); err == nil {
		return nil // already prepared
	}
	switch d.GuestOS {
	case sandbox.Linux:
		base, err := d.Images.RootFSPath(ctx, img, int64(sb.Spec.Resources.DiskBytes()))
		if err != nil {
			return err
		}
		if _, err := d.Storage.Clone(base, disk); err != nil {
			return err
		}
	case sandbox.MacOS:
		if _, err := d.Storage.Clone(filepath.Join(img.Dir, "aux.img"), filepath.Join(dir, "aux.img")); err != nil {
			return err
		}
		// The clone boots with the identity its auxiliary storage was created for (images
		// without one get a fresh identifier from tupac-vmm on first boot).
		if mid, ok := image.MacOSMachineID(img.Dir); ok {
			if err := os.WriteFile(filepath.Join(dir, image.MachineIDFile), mid, 0o600); err != nil {
				return err
			}
		}
		if _, err := d.Storage.Clone(filepath.Join(img.Dir, "disk.img"), disk); err != nil {
			return err
		}
		// Grow the (sparse) disk if more space was requested than the base provides.
		if want := int64(sb.Spec.Resources.DiskBytes()); want > img.MacOS.DiskBytes {
			if err := storage.Grow(disk, want); err != nil {
				return err
			}
		}
		for _, tc := range sb.Spec.Toolchains {
			src := filepath.Join(d.Storage.Layout.Toolchains(), tc+".img")
			if _, err := d.Storage.Clone(src, filepath.Join(dir, "toolchain-"+tc+".img")); err != nil {
				return fmt.Errorf("toolchain %s: %w", tc, err)
			}
		}
	}
	return nil
}

// CheckNetwork reports whether this build can honour the network profile.
func (d *Driver) CheckNetwork(p sandbox.NetworkProfile) error {
	_, err := netMode(p, d.NetMode, d.AllowUnenforcedNetwork)
	return err
}

// netMode maps a profile to the VM NIC. With the netstack every profile (isolated
// included, for previews) gets a file-handle NIC whose traffic the netstack polices.
func netMode(p sandbox.NetworkProfile, mode string, allowUnenforced bool) (string, error) {
	switch p {
	case sandbox.NetIsolated, sandbox.NetBridge, sandbox.NetInternetOnly:
	default:
		return "", fmt.Errorf("unknown network profile %q", p)
	}
	if mode != "nat" {
		return vmm.NetFileHandle, nil
	}
	switch {
	case p == sandbox.NetIsolated:
		return vmm.NetNone, nil
	case p == sandbox.NetBridge, allowUnenforced:
		return vmm.NetNAT, nil
	}
	return "", fmt.Errorf("%w: internet-only needs network.mode = \"netstack\"", driver.ErrUnsupportedNetwork)
}

// macAddress derives a stable locally administered unicast MAC from the sandbox ID.
func macAddress(id string) string {
	var b [6]byte
	copy(b[:], []byte(strings.TrimPrefix(id, "sbx-")))
	if id == "" {
		rand.Read(b[:])
	}
	b[0] = (b[0] | 0x02) &^ 0x01
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", b[0], b[1], b[2], b[3], b[4], b[5])
}

// MACAddress exposes the sandbox MAC (used to find DHCP leases for NAT guests).
func MACAddress(sandboxID string) string { return macAddress(sandboxID) }

// BuildSpec renders the tupac-vmm spec for a sandbox.
func (d *Driver) BuildSpec(sb *sandbox.Sandbox, img image.Image, resume bool) (*vmm.Spec, error) {
	p := d.paths(sb)
	dir := d.sbDir(sb)
	mode, err := netMode(sb.Spec.Network.Profile, d.NetMode, d.AllowUnenforcedNetwork)
	if err != nil {
		return nil, err
	}
	spec := &vmm.Spec{
		Version: vmm.SpecVersion, SandboxID: sb.ID, OS: string(d.GuestOS),
		CPU: sb.Spec.Resources.CPU, MemoryBytes: sb.Spec.Resources.MemoryBytes(),
		Disks:    []vmm.Disk{{Path: filepath.Join(dir, "disk.img"), Sync: "full"}},
		Network:  vmm.Network{Mode: mode, MACAddress: macAddress(sb.ID)},
		Vsock:    vmm.Vsock{AgentPort: vmm.AgentVsockPort, BridgeSocket: p.Agent},
		Console:  vmm.Console{LogPath: filepath.Join(dir, "console.log")},
		Control:  vmm.Control{Socket: p.Control},
		Balloon:  true,
		ExitFile: p.Exit,
	}
	if mode == vmm.NetFileHandle {
		spec.Network.SocketPath, spec.Network.LocalSocket = p.Net, p.VMMNet
	}
	switch d.GuestOS {
	case sandbox.Linux:
		ga, err := d.Images.CurrentGuestAssets()
		if err != nil {
			return nil, err
		}
		netArg := "none"
		switch mode {
		case vmm.NetNAT:
			netArg = "dhcp"
		case vmm.NetFileHandle:
			netArg = netstack.GuestCmdline() // static: no DHCP round trip at boot
		}
		spec.Linux = &vmm.LinuxBoot{
			Kernel: ga.Kernel, Initrd: ga.Initramfs, Rosetta: sb.Spec.Rosetta,
			Cmdline:           fmt.Sprintf("console=hvc0 quiet loglevel=3 tupac.id=%s tupac.root=/dev/vda tupac.net=%s", sb.ID, netArg),
			MachineIdentifier: filepath.Join(dir, image.MachineIDFile), // kept for the sandbox's lifetime: sleep/wake needs it
		}
	case sandbox.MacOS:
		w, h := 1920, 1080
		if img.MacOS != nil && img.MacOS.DisplayW > 0 {
			w, h = img.MacOS.DisplayW, img.MacOS.DisplayH
		}
		spec.MacOS = &vmm.MacOSBoot{
			HardwareModel:     filepath.Join(img.Dir, "hw-model.bin"),
			MachineIdentifier: filepath.Join(dir, image.MachineIDFile), // from the image (Prepare), else generated on first boot
			AuxStorage:        filepath.Join(dir, "aux.img"),
			Display:           vmm.Display{Width: w, Height: h, PPI: 80},
		}
		for _, tc := range sb.Spec.Toolchains {
			spec.Disks = append(spec.Disks, vmm.Disk{Path: filepath.Join(dir, "toolchain-"+tc+".img"), Sync: "fsync"})
		}
	}
	for i, m := range sb.Spec.Mounts {
		src := m.HostPath
		if m.Volume != "" {
			src = d.Storage.Layout.Volume(m.Volume)
			if err := os.MkdirAll(src, 0o750); err != nil {
				return nil, err
			}
		}
		spec.Shares = append(spec.Shares, vmm.Share{Tag: vmm.ShareTag(i), Path: src, ReadOnly: m.ReadOnly})
	}
	if resume {
		if _, err := os.Stat(d.statePath(sb)); err == nil {
			spec.RestoreState = d.statePath(sb)
		}
	}
	return spec, spec.Validate()
}

// Start implements driver.Driver.
func (d *Driver) Start(ctx context.Context, sb *sandbox.Sandbox, img image.Image, opt driver.StartOptions) error {
	if alive, _ := d.Alive(ctx, sb); alive {
		return nil
	}
	spec, err := d.BuildSpec(sb, img, opt.Resume)
	if err != nil {
		return err
	}
	p := d.paths(sb)
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		return err
	}
	for _, s := range []string{p.Control, p.Agent} {
		_ = os.Remove(s)
	}
	if err := vmm.WriteJSON(p.Spec, spec); err != nil {
		return err
	}
	rec, err := vmm.Spawn(d.VMMPath, p, string(d.GuestOS), sb.ID)
	if err != nil {
		return err
	}
	d.Log.Info("vmm spawned", "sandbox", sb.ID, "pid", rec.PID, "os", d.GuestOS, "resume", spec.RestoreState != "")

	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, d.BootTimeout)
	defer cancel()
	// Stop waiting as soon as tupac-vmm exits: its exit file says why, now rather than at
	// the end of the boot timeout.
	ctx, stopWatch := watchVMM(ctx, rec)
	defer stopWatch()
	fail := func(err error) error {
		if errors.Is(context.Cause(ctx), errVMMExited) {
			err = errVMMExited // the exit file, added by startFailure, says why
		}
		return d.startFailure(sb, rec, err)
	}
	c := vmm.NewClient(p.Control)
	err = waitSocket(ctx, p.Control, rec)
	if err == nil {
		_, err = c.WaitState(ctx, vmm.StateRunning)
	}
	if err != nil {
		if ex, xerr := vmm.ReadExit(p.Exit); xerr == nil && ex.Code == vmm.ExitRestoreFailed && spec.RestoreState != "" {
			// The saved state cannot be restored (a host or TUPAC update, or a state saved by
			// an older TUPAC). Boot from the disk instead: the memory state is lost, the
			// sandbox is not.
			_ = vmm.Terminate(rec, 3*time.Second)
			_ = os.Remove(spec.RestoreState)
			d.Log.Warn("restoring the saved state failed; booting from the disk instead (memory state lost)",
				"sandbox", sb.ID, "err", ex.Message)
			opt.Resume = false
			return d.Start(outer, sb, img, opt)
		}
		return fail(err)
	}
	if spec.RestoreState != "" {
		_ = os.Remove(spec.RestoreState) // consumed; never resume twice from the same state
	}
	if opt.SkipAgent {
		return nil
	}
	ac, err := agentclient.Dial(p.Agent)
	if err != nil {
		return fail(err)
	}
	defer ac.Close()
	info, err := ac.WaitReady(ctx)
	if err != nil {
		return fail(fmt.Errorf("agent did not become ready: %w", err))
	}
	cfg := &agentv1.ConfigureRequest{Hostname: sb.ID, SandboxId: sb.ID, Env: map[string]string{}}
	for _, kv := range img.Config.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			cfg.Env[k] = v
		}
	}
	for k, v := range sb.Spec.Env {
		cfg.Env[k] = v
	}
	cfg.DefaultCwd = img.Config.WorkingDir
	if u := img.Config.User; u != "" && !strings.ContainsAny(u, ":0123456789") {
		cfg.DefaultUser = u
	}
	for i, m := range sb.Spec.Mounts {
		cfg.Mounts = append(cfg.Mounts, &agentv1.ShareMount{Tag: vmm.ShareTag(i), Target: m.Target, ReadOnly: m.ReadOnly})
	}
	if spec.Linux != nil && spec.Linux.Rosetta {
		cfg.RosettaTag = vmm.RosettaShareTag
	}
	cfg.HostTimeUnixNano = time.Now().UnixNano() // a woken guest's clock is behind
	res, err := ac.API.Configure(ctx, cfg)
	if err != nil {
		return fail(fmt.Errorf("configure agent: %w", err))
	}
	if (len(cfg.Mounts) > 0 || cfg.RosettaTag != "") && !res.MountsApplied {
		hint := "run `tupac guest install` again to update the Linux guest agent"
		if d.GuestOS == sandbox.MacOS {
			hint = "seal the image again to update its agent"
		}
		d.Log.Warn("the guest agent is too old to mount shares and Rosetta; mount them by hand, or "+hint,
			"sandbox", sb.ID, "agent", info.AgentVersion)
	}
	if len(info.IpAddresses) > 0 {
		sb.GuestIP = info.IpAddresses[0]
	}
	return nil
}

// errVMMExited cancels a start's waits when tupac-vmm exits during the start.
var errVMMExited = errors.New("tupac-vmm exited")

// watchVMM returns a context that is cancelled (cause errVMMExited) once rec's process exits.
func watchVMM(ctx context.Context, rec vmm.Record) (context.Context, context.CancelFunc) {
	wctx, cancel := context.WithCancelCause(ctx)
	go func() {
		t := time.NewTicker(250 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
				if vmm.Identify(rec) != nil {
					cancel(errVMMExited)
					return
				}
			}
		}
	}()
	return wctx, func() { cancel(nil) }
}

func waitSocket(ctx context.Context, path string, rec vmm.Record) error {
	for {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if err := vmm.Identify(rec); err != nil {
			return fmt.Errorf("tupac-vmm exited during startup: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("control socket %s did not appear: %w", path, ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// startFailure kills a half-started VMM and translates its exit status into an error. For a
// macOS sandbox that never ran, it adds what the guest's own logs say (see postmortem.go).
func (d *Driver) startFailure(sb *sandbox.Sandbox, rec vmm.Record, cause error) error {
	p := d.paths(sb)
	_ = vmm.Terminate(rec, 3*time.Second)
	ex, err := vmm.ReadExit(p.Exit)
	if err == nil {
		if ex.Code == vmm.ExitVMLimit {
			return fmt.Errorf("%w: %s", driver.ErrVMLimit, ex.Message)
		}
		return fmt.Errorf("start %s: %w (vmm exit %d %s: %s)%s", sb.ID, cause, ex.Code, ex.Reason, ex.Message, d.guestReport(sb, rec))
	}
	tail := tailFile(p.Log, 2048)
	return fmt.Errorf("start %s: %w\nvmm log tail:\n%s%s", sb.ID, cause, tail, d.guestReport(sb, rec))
}

// guestReport describes, for a macOS sandbox that never reached running, the other macOS VMs
// running at the time and what the guest's disk says about the failed boot. A sandbox that
// ran, or was created from a snapshot of one that did, may hold disk content written by its
// workload: its disk is never attached on the host.
func (d *Driver) guestReport(sb *sandbox.Sandbox, rec vmm.Record) string {
	if d.GuestOS != sandbox.MacOS || sb.ObservedGen != 0 || (sb.Spec.Source != nil && sb.Spec.Source.Snapshot != "") {
		return ""
	}
	var b strings.Builder
	var others []string
	if live, err := LiveRecords(d.RuntimeDir); err == nil {
		for id, r := range live {
			if id != sb.ID && r.OS == string(sandbox.MacOS) {
				others = append(others, id)
			}
		}
	}
	sort.Strings(others)
	if len(others) == 0 {
		b.WriteString("\nother macOS VMs running: none\n")
	} else {
		fmt.Fprintf(&b, "\nother macOS VMs running: %s\n", strings.Join(others, ", "))
	}
	since := rec.SpawnedAt
	if since.IsZero() {
		since = time.Now().Add(-d.BootTimeout)
	}
	b.WriteString(postMortem(context.Background(), filepath.Join(d.sbDir(sb), "disk.img"), since))
	return b.String()
}

func tailFile(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, _ := f.Stat()
	off := fi.Size() - n
	if off < 0 {
		off = 0
	}
	buf := make([]byte, fi.Size()-off)
	_, _ = f.ReadAt(buf, off)
	return string(buf)
}

func (d *Driver) record(sb *sandbox.Sandbox) (vmm.Record, error) {
	var rec vmm.Record
	err := vmm.ReadJSON(d.paths(sb).Record, &rec)
	return rec, err
}

// Alive implements driver.Driver.
func (d *Driver) Alive(_ context.Context, sb *sandbox.Sandbox) (bool, error) {
	rec, err := d.record(sb)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := vmm.Identify(rec); err != nil {
		if errors.Is(err, vmm.ErrGone) || errors.Is(err, vmm.ErrNotOurs) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// Stop implements driver.Driver.
func (d *Driver) Stop(ctx context.Context, sb *sandbox.Sandbox, force bool) error {
	rec, err := d.record(sb)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if vmm.Identify(rec) != nil {
		return nil
	}
	p := d.paths(sb)
	c := vmm.NewClient(p.Control)
	if !force {
		// Ask the guest to power off cleanly (syncs filesystems), then let the VM exit.
		if ac, err := agentclient.Dial(p.Agent); err == nil {
			sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_, aerr := ac.API.Shutdown(sctx, &agentv1.ShutdownRequest{})
			cancel()
			ac.Close()
			if aerr == nil && waitGone(rec, 20*time.Second) {
				return nil
			}
		}
		if err := c.Stop(ctx, vmm.StopParams{Graceful: true, TimeoutSec: 15}); err == nil && waitGone(rec, 20*time.Second) {
			return nil
		}
	}
	_ = c.Kill(ctx)
	if waitGone(rec, 5*time.Second) {
		return nil
	}
	return vmm.Terminate(rec, 5*time.Second)
}

func waitGone(rec vmm.Record, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if vmm.Identify(rec) != nil {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// Suspend implements driver.Driver.
func (d *Driver) Suspend(ctx context.Context, sb *sandbox.Sandbox) error {
	rec, err := d.record(sb)
	if err != nil {
		return err
	}
	if err := vmm.Identify(rec); err != nil {
		return fmt.Errorf("suspend %s: VM not running: %w", sb.ID, err)
	}
	c := vmm.NewClient(d.paths(sb).Control)
	c.Timeout = 5 * time.Minute // saving guest memory can take a while
	if err := c.Save(ctx, vmm.SaveParams{Path: d.statePath(sb), ExitAfter: true}); err != nil {
		return fmt.Errorf("suspend %s: %w", sb.ID, err)
	}
	if !waitGone(rec, 30*time.Second) {
		return fmt.Errorf("suspend %s: VM process did not exit after saving", sb.ID)
	}
	if _, err := os.Stat(d.statePath(sb)); err != nil {
		return fmt.Errorf("suspend %s: saved state missing: %w", sb.ID, err)
	}
	return nil
}

func (d *Driver) control(sb *sandbox.Sandbox) (*vmm.Client, error) {
	rec, err := d.record(sb)
	if err != nil {
		return nil, err
	}
	if err := vmm.Identify(rec); err != nil {
		return nil, fmt.Errorf("%s: VM not running: %w", sb.ID, err)
	}
	return vmm.NewClient(d.paths(sb).Control), nil
}

// Pause implements driver.Snapshotter.
func (d *Driver) Pause(ctx context.Context, sb *sandbox.Sandbox) error {
	c, err := d.control(sb)
	if err != nil {
		return err
	}
	return c.Pause(ctx)
}

// Resume implements driver.Snapshotter.
func (d *Driver) Resume(ctx context.Context, sb *sandbox.Sandbox) error {
	c, err := d.control(sb)
	if err != nil {
		return err
	}
	return c.Resume(ctx)
}

// SaveState implements driver.Snapshotter. A VM paused by the caller stays paused after
// saving (tupac-vmm only resumes VMs it paused itself).
func (d *Driver) SaveState(ctx context.Context, sb *sandbox.Sandbox, path string) error {
	c, err := d.control(sb)
	if err != nil {
		return err
	}
	c.Timeout = 5 * time.Minute
	return c.Save(ctx, vmm.SaveParams{Path: path, ExitAfter: false})
}

// Disks implements driver.Snapshotter.
func (d *Driver) Disks(sb *sandbox.Sandbox) []string {
	dir := d.sbDir(sb)
	files := []string{filepath.Join(dir, "disk.img")}
	if d.GuestOS == sandbox.MacOS {
		files = append(files, filepath.Join(dir, "aux.img"))
		for _, tc := range sb.Spec.Toolchains {
			files = append(files, filepath.Join(dir, "toolchain-"+tc+".img"))
		}
	}
	return files
}

// StatePath implements driver.Snapshotter.
func (d *Driver) StatePath(sb *sandbox.Sandbox) string { return d.statePath(sb) }

// Destroy implements driver.Driver.
func (d *Driver) Destroy(ctx context.Context, sb *sandbox.Sandbox) error {
	if err := d.Stop(ctx, sb, true); err != nil {
		return err
	}
	return os.RemoveAll(d.paths(sb).Dir)
}

// Agent implements driver.Driver.
func (d *Driver) Agent(sb *sandbox.Sandbox) (*agentclient.Client, error) {
	return agentclient.Dial(d.paths(sb).Agent)
}

// LogTail implements driver.LogTailer: the last n bytes of the VM's tupac-vmm log.
func (d *Driver) LogTail(sb *sandbox.Sandbox, n int64) string {
	return tailFile(d.paths(sb).Log, n)
}

// LastExit implements driver.ExitInspector.
func (d *Driver) LastExit(sb *sandbox.Sandbox) (int, string, bool) {
	ex, err := vmm.ReadExit(d.paths(sb).Exit)
	if err != nil {
		return 0, "", false
	}
	return ex.Code, ex.Reason, true
}

// LiveRecords returns runtime records whose VMM process is still alive, keyed by sandbox.
func LiveRecords(runtimeDir string) (map[string]vmm.Record, error) {
	entries, err := os.ReadDir(runtimeDir)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]vmm.Record{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]vmm.Record{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		var rec vmm.Record
		if err := vmm.ReadJSON(filepath.Join(runtimeDir, e.Name(), "record.json"), &rec); err != nil {
			continue
		}
		if vmm.Identify(rec) == nil {
			out[rec.SandboxID] = rec
		}
	}
	return out, nil
}

// KillStray terminates tupac-vmm processes that no runtime record accounts for.
func KillStray(runtimeDir string, log *slog.Logger) ([]int, error) {
	live, err := LiveRecords(runtimeDir)
	if err != nil {
		return nil, err
	}
	known := map[int]bool{}
	for _, r := range live {
		known[r.PID] = true
	}
	stray, err := vmm.FindStray(known, runtimeDir)
	if err != nil {
		return nil, err
	}
	var killed []int
	for _, p := range stray {
		log.Warn("killing stray tupac-vmm", "pid", p.PID)
		_ = syscall.Kill(p.PID, syscall.SIGTERM)
		killed = append(killed, p.PID)
	}
	return killed, nil
}
