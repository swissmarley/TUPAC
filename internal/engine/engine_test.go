package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"net/http/httptest"
	"net/url"

	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/scheduler"
	"github.com/swissmarley/tupac/internal/vmm"
)

var fakeVMM string

// TestMain builds the fake tupac-vmm once for all engine tests.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tupac-fakevmm")
	if err != nil {
		panic(err)
	}
	fakeVMM = filepath.Join(dir, "tupac-vmm")
	out, err := exec.Command("go", "build", "-o", fakeVMM, "github.com/swissmarley/tupac/internal/vmm/fakevmm").CombinedOutput()
	if err != nil {
		panic("building fake vmm: " + err.Error() + "\n" + string(out))
	}
	os.Setenv("TUPAC_ALLOW_NON_DARWIN", "1")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type harness struct {
	t     *testing.T
	cfg   config.Config
	e     *Engine
	linux string
	macos string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	root := t.TempDir()
	rt, err := os.MkdirTemp("/tmp", "tpcrt")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultUser()
	cfg.Storage.Root = root
	cfg.Storage.AllowCopyFallback = true
	cfg.Storage.MinFree = 0
	cfg.Server.RuntimeDir = rt
	cfg.VMM.Path = fakeVMM
	cfg.Compute.Linux.DefaultDisk = config.GiB
	keep := true
	cfg.Images.KeepBlobs = &keep // tests that drop archives say so
	h := &harness{t: t, cfg: cfg}
	h.e = h.open()
	t.Cleanup(func() {
		// Kill every VM this test started.
		live, _ := os.ReadDir(rt)
		for _, d := range live {
			var rec vmm.Record
			if vmm.ReadJSON(filepath.Join(rt, d.Name(), "record.json"), &rec) == nil {
				_ = vmm.Terminate(rec, 2*time.Second)
			}
		}
		os.RemoveAll(rt)
	})
	h.installAssets()
	return h
}

// open simulates a (re)started worker process: a fresh Engine over the same state.
func (h *harness) open() *Engine {
	e, err := Open(h.cfg, logging.Discard())
	if err != nil {
		h.t.Fatal(err)
	}
	e.Host = func() (scheduler.HostCapacity, error) {
		return scheduler.HostCapacity{CPUs: 8, MemoryBytes: 16 << 30, DiskAvail: 200 << 30, Pressure: platform.PressureNormal}, nil
	}
	return e
}

func (h *harness) installAssets() {
	t := h.t
	l := h.e.Storage.Layout
	v := filepath.Join(l.GuestAssets(), "v1")
	os.MkdirAll(v, 0o750)
	os.WriteFile(filepath.Join(v, "vmlinux"), []byte("kernel"), 0o640)
	os.WriteFile(filepath.Join(v, "initramfs.cpio.gz"), []byte("initrd"), 0o640)
	os.Symlink("v1", filepath.Join(l.GuestAssets(), "current"))

	// Linux image via a local registry.
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	img, _ := random.Image(1024, 2)
	cf, _ := img.ConfigFile()
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", "arm64"
	cf.Config = v1.Config{Env: []string{"IMAGE_VAR=from-image"}}
	img, _ = mutate.ConfigFile(img, cf)
	ref, _ := name.ParseReference(u.Host + "/t/linux:1")
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	li, err := h.e.Images.Pull(context.Background(), ref.String(), image.PullOptions{})
	if err != nil {
		t.Fatal(err)
	}
	h.linux = li.Ref

	// macOS image registered directly (as an imported Tart image would be).
	md := filepath.Join(l.MacOSImages(), "abc123")
	os.MkdirAll(md, 0o750)
	f, _ := os.Create(filepath.Join(md, "disk.img"))
	f.Truncate(64 << 20)
	f.Close()
	os.WriteFile(filepath.Join(md, "aux.img"), []byte("nvram"), 0o640)
	os.WriteFile(filepath.Join(md, "hw-model.bin"), []byte("hw"), 0o640)
	// Tart config with the machine identifier the aux storage belongs to (base64 "base-ecid").
	os.WriteFile(filepath.Join(md, "tart-config.json"), []byte(`{"version":1,"ecid":"YmFzZS1lY2lk"}`), 0o640)
	mi := image.Image{Digest: "sha256:abc123", OS: image.MacOS, Arch: "arm64", Dir: md,
		MacOS: &image.MacOSMeta{DiskBytes: 64 << 20, CPUMin: 2, MemoryMin: 4 << 30, Source: "tart-oci"}}
	if err := h.e.Images.Register("local/macos-15:latest", mi); err != nil {
		t.Fatal(err)
	}
	h.macos = "local/macos-15:latest"
}

func ctxT(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func linuxSpec(h *harness) sandbox.Spec {
	return sandbox.Spec{Image: h.linux, Network: sandbox.Network{Profile: sandbox.NetBridge}, Env: map[string]string{"SPEC_VAR": "from-spec"}}
}

func macSpec(h *harness) sandbox.Spec {
	return sandbox.Spec{Image: h.macos, Network: sandbox.Network{Profile: sandbox.NetIsolated}}
}

func TestLinuxLifecycle(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	sb, err := h.e.Create(ctx, linuxSpec(h))
	if err != nil {
		t.Fatal(err)
	}
	if sb.State != sandbox.Running || sb.Spec.Resources.CPU != 1 || sb.Spec.Resources.MemoryMiB != 1024 {
		t.Fatalf("unexpected sandbox %+v", sb)
	}
	res, err := h.e.Exec(ctx, sb.ID, agentclient.ExecRequest{Argv: []string{"sh", "-c", "echo $IMAGE_VAR $SPEC_VAR"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(res.Stdout)) != "from-image from-spec" {
		t.Fatalf("exec stdout %q", res.Stdout)
	}
	// The rootfs was built once (ext4) and cloned into the sandbox.
	if _, err := os.Stat(filepath.Join(h.e.Storage.Layout.Sandbox(sb.ID), "disk.img")); err != nil {
		t.Fatal(err)
	}

	if sb, err = h.e.Stop(ctx, sb.ID, false); err != nil || sb.State != sandbox.Stopped {
		t.Fatalf("stop: %+v %v", sb, err)
	}
	if _, err := h.e.Exec(ctx, sb.ID, agentclient.ExecRequest{Argv: []string{"true"}}, 0); !sandbox.IsProblem(err, sandbox.ProblemTransition) {
		t.Fatalf("exec on stopped sandbox must be a state problem, got %v", err)
	}
	if sb, err = h.e.Start(ctx, sb.ID); err != nil || sb.State != sandbox.Running {
		t.Fatalf("start: %+v %v", sb, err)
	}
	if sb, err = h.e.Sleep(ctx, sb.ID); err != nil || sb.State != sandbox.Sleeping {
		t.Fatalf("sleep: %+v %v", sb, err)
	}
	// Resume restores the saved state (the fake VMM verifies it).
	if sb, err = h.e.Start(ctx, sb.ID); err != nil || sb.State != sandbox.Running {
		t.Fatalf("wake: %+v %v", sb, err)
	}
	if sb, err = h.e.Destroy(ctx, sb.ID); err != nil || sb.State != sandbox.Destroyed {
		t.Fatalf("destroy: %+v %v", sb, err)
	}
	if _, err := os.Stat(h.e.Storage.Layout.Sandbox(sb.ID)); !os.IsNotExist(err) {
		t.Fatal("sandbox dir should have moved to trash")
	}
	if list, _ := h.e.List(false); len(list) != 0 {
		t.Fatalf("destroyed sandboxes must not be listed: %v", list)
	}
}

func TestInternetOnlyRejectedInNATMode(t *testing.T) {
	h := newHarness(t)
	h.cfg.Network.Mode = "nat"
	h.e = h.open()
	spec := linuxSpec(h)
	spec.Network.Profile = sandbox.NetInternetOnly
	_, err := h.e.Create(ctxT(t), spec)
	if !sandbox.IsProblem(err, sandbox.ProblemInvalidSpec) || !strings.Contains(err.Error(), "netstack") {
		t.Fatalf("expected invalid-spec problem mentioning netstack, got %v", err)
	}
	spec.Network.Profile = sandbox.NetBridge
	spec.Network.Egress.Deny = []string{"10.0.0.0/8"}
	if _, err := h.e.Create(ctxT(t), spec); !sandbox.IsProblem(err, sandbox.ProblemInvalidSpec) {
		t.Fatalf("egress rules must be rejected in nat mode, got %v", err)
	}
}

func TestAdoptionAfterWorkerRestartAndCrashDetection(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	sb, err := h.e.Create(ctx, linuxSpec(h))
	if err != nil {
		t.Fatal(err)
	}
	// "Restart" the worker: a brand-new engine instance must re-adopt the running VM.
	e2 := h.open()
	rep, err := e2.Recover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Adopted) != 1 || rep.Adopted[0] != sb.ID {
		t.Fatalf("expected adoption of %s, got %+v", sb.ID, rep)
	}
	if res, err := e2.Exec(ctx, sb.ID, agentclient.ExecRequest{Argv: []string{"echo", "still-alive"}}, 0); err != nil || strings.TrimSpace(string(res.Stdout)) != "still-alive" {
		t.Fatalf("exec after adoption: %v %v", res, err)
	}
	// Hard-kill the VM process (no exit file): recovery must flag it as lost.
	var rec vmm.Record
	if err := vmm.ReadJSON(vmm.RuntimePaths(h.cfg.Server.RuntimeDir, sb.ID).Record, &rec); err != nil {
		t.Fatal(err)
	}
	syscall.Kill(rec.PID, syscall.SIGKILL)
	for i := 0; i < 50 && vmm.Identify(rec) == nil; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	rep, err = h.open().Recover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Crashed) != 1 {
		t.Fatalf("expected crash detection, got %+v", rep)
	}
	got, _ := e2.Get(sb.ID)
	if got.State != sandbox.Error || got.StateReason != "vmm_lost" {
		t.Fatalf("state after crash: %s %q", got.State, got.StateReason)
	}
	// An errored sandbox can be started again.
	if got, err = e2.Start(ctx, sb.ID); err != nil || got.State != sandbox.Running {
		t.Fatalf("restart after crash: %+v %v", got, err)
	}
}

// A boot that fails stops its VM and then works out why (a macOS post-mortem can take a
// while). Recovery running meanwhile must not report the stopped VM as lost: the failing
// boot records the real reason.
func TestRecoverLeavesBootsInProgressAlone(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	sb, err := h.e.Create(ctx, linuxSpec(h))
	if err != nil {
		t.Fatal(err)
	}
	var rec vmm.Record
	if err := vmm.ReadJSON(vmm.RuntimePaths(h.cfg.Server.RuntimeDir, sb.ID).Record, &rec); err != nil {
		t.Fatal(err)
	}
	syscall.Kill(rec.PID, syscall.SIGKILL)
	for i := 0; i < 50 && vmm.Identify(rec) == nil; i++ {
		time.Sleep(50 * time.Millisecond)
	}
	h.e.booting.Store(sb.ID, true)
	rep, err := h.e.Recover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := h.e.Get(sb.ID); len(rep.Crashed) != 0 || got.State == sandbox.Error {
		t.Fatalf("recovery took over a boot in progress: %+v, state %s %q", rep, got.State, got.StateReason)
	}
	h.e.booting.Delete(sb.ID)
	if rep, err = h.e.Recover(ctx); err != nil || len(rep.Crashed) != 1 {
		t.Fatalf("once no boot owns it, the lost VM must be detected: %+v %v", rep, err)
	}
}

func TestMacOSTwoSlotRuleQueueAndRelease(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	a, err := h.e.Create(ctx, macSpec(h))
	if err != nil {
		t.Fatal(err)
	}
	if a.Spec.Resources.MemoryMiB != 4096 || a.Spec.Resources.CPU != 4 || a.LeaseID == "" {
		t.Fatalf("macOS defaults/lease: %+v", a)
	}
	b, err := h.e.Create(ctx, macSpec(h))
	if err != nil {
		t.Fatal(err)
	}
	// Third macOS VM: memory would still fit (12 GiB of 12.5), so the slot rule must reject.
	_, err = h.e.Create(ctx, macSpec(h))
	p, ok := sandbox.AsProblem(err)
	if !ok || p.Type != sandbox.ProblemMacOSSlots || p.Status != 429 || p.RetryAfter == 0 {
		t.Fatalf("expected 429 macos-slots-exhausted, got %v", err)
	}
	// With queueing the request is accepted as "queued".
	qs := macSpec(h)
	qs.Scheduling.OnCapacity = "queue"
	q, err := h.e.Create(ctx, qs)
	if err != nil || q.State != sandbox.Queued {
		t.Fatalf("expected queued sandbox, got %+v %v", q, err)
	}
	// Sleeping a macOS sandbox releases its slot; the queued one is dispatched.
	if _, err := h.e.Sleep(ctx, a.ID); err != nil {
		t.Fatal(err)
	}
	got, _ := h.e.Get(q.ID)
	if got.State != sandbox.Running {
		t.Fatalf("queued sandbox should run after a slot freed, state %s (%s)", got.State, got.StateReason)
	}
	// Now 2 running again: waking the sleeping one must be refused by the slot rule.
	if _, err := h.e.Start(ctx, a.ID); !sandbox.IsProblem(err, sandbox.ProblemMacOSSlots) {
		t.Fatalf("waking a third macOS VM must be refused, got %v", err)
	}
	leases, _ := h.e.Slots.Store.List(ctx, NodeID)
	if len(leases) != 2 {
		t.Fatalf("expected exactly 2 leases, got %d", len(leases))
	}
	if _, err := h.e.Destroy(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if got, err := h.e.Start(ctx, a.ID); err != nil || got.State != sandbox.Running {
		t.Fatalf("wake after destroy: %+v %v", got, err)
	}
}

func TestForeignMacOSVMDetectedViaPlatformLimit(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	// The fake VMM refuses to start if one other macOS VM runs, as if a Tart VM held slot 2.
	t.Setenv("TUPAC_FAKE_MACOS_LIMIT", "1")
	if _, err := h.e.Create(ctx, macSpec(h)); err != nil {
		t.Fatal(err)
	}
	_, err := h.e.Create(ctx, macSpec(h))
	if !sandbox.IsProblem(err, sandbox.ProblemForeignMacOSVM) {
		t.Fatalf("expected foreign VM problem, got %v", err)
	}
	// The inferred foreign VM now counts against the pool: rejected up front with 429.
	_, err = h.e.Create(ctx, macSpec(h))
	p, ok := sandbox.AsProblem(err)
	if !ok || p.Type != sandbox.ProblemMacOSSlots {
		t.Fatalf("expected slots problem, got %v", err)
	}
	info, _ := h.e.Slots.Info(ctx)
	if info.Foreign != 1 || info.Used != 1 {
		t.Fatalf("slots info %+v", info)
	}
}

func TestRecoverKillsStrayVMM(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	// A tupac-vmm whose record was lost (e.g. crash between spawn and record write).
	p := vmm.RuntimePaths(h.cfg.Server.RuntimeDir, "sbx-stray00000")
	os.MkdirAll(p.Dir, 0o700)
	spec := vmm.Spec{Version: 1, SandboxID: "sbx-stray00000", OS: "linux", CPU: 1, MemoryBytes: 1 << 30,
		Disks: []vmm.Disk{{Path: "/dev/null"}}, Linux: &vmm.LinuxBoot{Kernel: "k", Cmdline: "x"}, Network: vmm.Network{Mode: vmm.NetNone},
		Vsock: vmm.Vsock{AgentPort: 1024, BridgeSocket: p.Agent}, Control: vmm.Control{Socket: p.Control}, ExitFile: p.Exit}
	vmm.WriteJSON(p.Spec, spec)
	cmd := exec.Command(fakeVMM, "run", "--spec", p.Spec)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	time.Sleep(300 * time.Millisecond)
	rep, err := h.e.Recover(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.StrayKilled) != 1 || rep.StrayKilled[0] != cmd.Process.Pid {
		t.Fatalf("expected stray %d to be killed, got %+v", cmd.Process.Pid, rep)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stray VMM did not exit")
	}
}

func TestQueueTimeout(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	for i := 0; i < 2; i++ {
		if _, err := h.e.Create(ctx, macSpec(h)); err != nil {
			t.Fatal(err)
		}
	}
	qs := macSpec(h)
	qs.Scheduling.OnCapacity = "queue"
	qs.Scheduling.QueueTimeout = time.Minute
	q, err := h.e.Create(ctx, qs)
	if err != nil || q.State != sandbox.Queued {
		t.Fatalf("%+v %v", q, err)
	}
	h.e.Now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	h.e.DispatchQueue(ctx)
	got, _ := h.e.Store.GetSandbox(q.ID)
	if got.State != sandbox.Destroyed || got.StateReason != sandbox.ProblemQueueTimeout {
		t.Fatalf("expected queue timeout, got %s %q", got.State, got.StateReason)
	}
}
