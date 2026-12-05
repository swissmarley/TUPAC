package engine

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/vmm"
)

// withPool configures one warm-pool class of the harness's Linux image.
func withPool(h *harness, size int) config.PoolSpec {
	p := config.PoolSpec{Image: h.linux, CPU: 1, Memory: config.GiB, Size: size}
	h.e.Cfg.Compute.Linux.WarmPool = []config.PoolSpec{p}
	return p
}

// members returns the warm-pool members, by state.
func members(t *testing.T, h *harness) map[sandbox.State][]string {
	t.Helper()
	all, err := h.e.Store.ListSandboxes(false)
	if err != nil {
		t.Fatal(err)
	}
	out := map[sandbox.State][]string{}
	for _, sb := range all {
		if sb.Pool != "" {
			out[sb.State] = append(out[sb.State], sb.ID)
		}
	}
	return out
}

func ready(t *testing.T, h *harness) []string { return members(t, h)[sandbox.Sleeping] }

// resumed reports whether the sandbox's last start restored a saved state.
func resumed(t *testing.T, h *harness, id string) bool {
	t.Helper()
	var spec vmm.Spec
	if err := vmm.ReadJSON(vmm.RuntimePaths(h.cfg.Server.RuntimeDir, id).Spec, &spec); err != nil {
		t.Fatal(err)
	}
	return spec.RestoreState != ""
}

func TestWarmPoolFillClaimRefill(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	withPool(h, 2)
	h.e.FillPools(ctx)
	pool := ready(t, h)
	if len(pool) != 2 {
		t.Fatalf("the pool must hold two sleeping members: %v", members(t, h))
	}
	if list, _ := h.e.List(false); len(list) != 0 {
		t.Fatalf("pool members must not be listed: %v", list)
	}
	if p := h.e.Pools(); len(p) != 1 || p[0].Ready != 2 || p[0].Size != 2 || p[0].MemoryMiB != 1024 {
		t.Fatalf("pool status: %+v", p)
	}

	spec := linuxSpec(h)
	spec.Name = "claimed"
	spec.Labels = map[string]string{"team": "a"}
	sb, err := h.e.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if sb.ID != pool[0] && sb.ID != pool[1] {
		t.Fatalf("a matching create must take over a pool member, got %s (pool %v)", sb.ID, pool)
	}
	if sb.State != sandbox.Running || sb.Pool != "" || sb.Spec.Name != "claimed" || sb.Spec.Labels["team"] != "a" {
		t.Fatalf("claimed sandbox: %+v", sb)
	}
	if !resumed(t, h, sb.ID) {
		t.Fatal("a claimed member must wake from its saved state, not boot")
	}
	// The request's environment applies, although the guest booted for the pool.
	res, err := h.e.Exec(ctx, sb.ID, agentclient.ExecRequest{Argv: []string{"sh", "-c", "echo $IMAGE_VAR $SPEC_VAR"}}, 0)
	if err != nil || strings.TrimSpace(string(res.Stdout)) != "from-image from-spec" {
		t.Fatalf("exec in the claimed sandbox: %q %v", res.Stdout, err)
	}
	if list, _ := h.e.List(false); len(list) != 1 || list[0].ID != sb.ID {
		t.Fatalf("the claimed sandbox must be listed: %v", list)
	}
	if got, _ := h.e.Get("claimed"); got == nil || got.ID != sb.ID {
		t.Fatal("the claimed sandbox must be found by its name")
	}
	if p := h.e.Pools(); p[0].Ready != 1 {
		t.Fatalf("after a claim the pool has one ready member: %+v", p)
	}

	h.e.FillPools(ctx)
	if now := ready(t, h); len(now) != 2 || now[0] == sb.ID || now[1] == sb.ID {
		t.Fatalf("the pool must be refilled with a new member: %v", now)
	}
}

// Creates the saved state cannot serve boot as usual and leave the pool alone.
func TestWarmPoolOnlyServesMatchingCreates(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	withPool(h, 1)
	h.e.FillPools(ctx)
	pool := ready(t, h)
	if len(pool) != 1 {
		t.Fatalf("pool: %v", members(t, h))
	}
	src := t.TempDir()
	h.e.Cfg.Storage.AllowedMountRoots = []string{filepath.Dir(src)}
	for name, change := range map[string]func(*sandbox.Spec){
		"cpu":     func(s *sandbox.Spec) { s.Resources.CPU = 2 },
		"memory":  func(s *sandbox.Spec) { s.Resources.MemoryMiB = 2048 },
		"disk":    func(s *sandbox.Spec) { s.Resources.DiskGiB = 2 },
		"mount":   func(s *sandbox.Spec) { s.Mounts = []sandbox.Mount{{HostPath: src, Target: "/src"}} },
		"rosetta": func(s *sandbox.Spec) { s.Rosetta = true },
	} {
		spec := linuxSpec(h)
		change(&spec)
		sb, err := h.e.Create(ctx, spec)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if sb.ID == pool[0] || resumed(t, h, sb.ID) {
			t.Fatalf("%s: a create that differs from the pool class must boot its own VM", name)
		}
		if _, err := h.e.Destroy(ctx, sb.ID); err != nil {
			t.Fatal(err)
		}
	}
	if now := ready(t, h); len(now) != 1 || now[0] != pool[0] {
		t.Fatalf("the pool must be untouched: %v", members(t, h))
	}
	// The network profile is only policy with the netstack: any profile is served.
	spec := linuxSpec(h)
	spec.Network.Profile = sandbox.NetIsolated
	sb, err := h.e.Create(ctx, spec)
	if err != nil || sb.ID != pool[0] {
		t.Fatalf("an isolated sandbox must take the member too: %v %v", sb, err)
	}
}

// Members no class wants any more, members of an older image, excess and failed members
// are removed.
func TestWarmPoolRemovesStaleMembers(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	withPool(h, 2)
	h.e.FillPools(ctx)
	pool := ready(t, h)
	if len(pool) != 2 {
		t.Fatalf("pool: %v", members(t, h))
	}

	// The image was pulled again under the same tag, with new content.
	_ = h.e.locked(func() error {
		sb, _ := h.e.Store.GetSandbox(pool[0])
		sb.ImageDigest = "sha256:older"
		return h.e.Store.SaveSandbox(sb)
	})
	h.e.FillPools(ctx)
	if got, _ := h.e.Store.GetSandbox(pool[0]); got.State != sandbox.Destroyed {
		t.Fatalf("a member of an older image must be removed: %s", got.State)
	}
	if now := ready(t, h); len(now) != 2 {
		t.Fatalf("the pool must be refilled: %v", members(t, h))
	}

	withPool(h, 1)
	h.e.FillPools(ctx)
	if now := ready(t, h); len(now) != 1 {
		t.Fatalf("a smaller pool must lose its excess member: %v", members(t, h))
	}

	h.e.Cfg.Compute.Linux.WarmPool = nil
	h.e.FillPools(ctx)
	if m := members(t, h); len(m[sandbox.Sleeping]) != 0 {
		t.Fatalf("members of a removed class must be removed: %v", m)
	}
	if p := h.e.Pools(); len(p) != 0 {
		t.Fatalf("no class, no status: %+v", p)
	}
}

// A member that tupacd left running (it stopped between boot and sleep) is put to sleep.
func TestWarmPoolSleepsRunningMember(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	p := withPool(h, 1)
	sb, img, _, err := h.e.admitNew(ctx, poolSpec(p), poolKey(p))
	if err != nil {
		t.Fatal(err)
	}
	if err := h.e.boot(ctx, sb, img, false); err != nil {
		t.Fatal(err)
	}
	h.e.FillPools(ctx)
	if now := ready(t, h); len(now) != 1 || now[0] != sb.ID {
		t.Fatalf("the running member must be put to sleep, not replaced: %v", members(t, h))
	}
}

// The pool waits while users wait: nothing is added while the kill switch is engaged.
func TestWarmPoolYieldsWhenFrozen(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	withPool(h, 1)
	h.e.Freeze(true)
	h.e.FillPools(ctx)
	if m := members(t, h); len(m) != 0 {
		t.Fatalf("no member may be added while frozen: %v", m)
	}
}

func TestPoolKeepsImage(t *testing.T) {
	h := newHarness(t)
	if h.e.PoolKeeps(h.linux) || h.e.ImageUser(h.linux) != "" {
		t.Fatal("no pool configured")
	}
	withPool(h, 1)
	if !h.e.PoolKeeps(h.linux) || !strings.Contains(h.e.ImageUser(h.linux), "warm_pool") {
		t.Fatal("a configured class keeps its image")
	}
}

func TestCreateRejectsTakenName(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	spec := linuxSpec(h)
	spec.Name = "web"
	if _, err := h.e.Create(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Create(ctx, spec); !sandbox.IsProblem(err, sandbox.ProblemNameTaken) {
		t.Fatalf("a second sandbox named web: %v", err)
	}
	withPool(h, 1)
	h.e.FillPools(ctx)
	if _, err := h.e.Create(ctx, spec); !sandbox.IsProblem(err, sandbox.ProblemNameTaken) {
		t.Fatalf("a second sandbox named web, from the pool: %v", err)
	}
	if len(ready(t, h)) != 1 {
		t.Fatal("a refused create must leave the pool member")
	}
}
