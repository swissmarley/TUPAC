package engine

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/vmm"
)

// mountRecord mirrors what the fake tupac-vmm records for each Configure (see fakevmm).
type mountRecord struct {
	Calls  int `json:"calls"`
	Mounts []struct {
		Tag      string `json:"tag"`
		Target   string `json:"target"`
		ReadOnly bool   `json:"readOnly"`
	} `json:"mounts"`
	Rosetta string `json:"rosetta"`
}

func readMounts(t *testing.T, h *harness, id string) mountRecord {
	t.Helper()
	var r mountRecord
	if err := vmm.ReadJSON(filepath.Join(vmm.RuntimePaths(h.cfg.Server.RuntimeDir, id).Dir, "mounts.json"), &r); err != nil {
		t.Fatalf("no mount request reached the agent: %v", err)
	}
	return r
}

// Shares and Rosetta are mounted by the agent on every boot and wake, by the tags tupac-vmm
// gives the virtio-fs devices.
func TestLinuxSharesAndRosettaAreMounted(t *testing.T) {
	h := newHarness(t)
	src := t.TempDir()
	h.e.Cfg.Storage.AllowedMountRoots = []string{filepath.Dir(src)}
	ctx := ctxT(t)
	spec := linuxSpec(h)
	spec.Rosetta = true
	spec.Mounts = []sandbox.Mount{
		{Volume: "cache", Target: "/cache"},
		{HostPath: src, Target: "/src", ReadOnly: true},
	}
	sb, err := h.e.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	r := readMounts(t, h, sb.ID)
	type m = struct {
		Tag      string
		Target   string
		ReadOnly bool
	}
	var got []m
	for _, x := range r.Mounts {
		got = append(got, m{x.Tag, x.Target, x.ReadOnly})
	}
	want := []m{{"tupac0", "/cache", false}, {"tupac1", "/src", true}}
	if r.Calls != 1 || !reflect.DeepEqual(got, want) || r.Rosetta != vmm.RosettaShareTag {
		t.Fatalf("mount request: calls=%d mounts=%v rosetta=%q", r.Calls, got, r.Rosetta)
	}

	if sb, err = h.e.Sleep(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
	if sb, err = h.e.Start(ctx, sb.ID); err != nil || sb.State != sandbox.Running {
		t.Fatalf("wake: %+v %v", sb, err)
	}
	if r := readMounts(t, h, sb.ID); r.Calls != 2 || len(r.Mounts) != 2 {
		t.Fatalf("a wake must apply the mounts again: %+v", r)
	}
}

func TestMacOSShareIsMounted(t *testing.T) {
	h := newHarness(t)
	ctx := ctxT(t)
	spec := macSpec(h)
	spec.Mounts = []sandbox.Mount{{Volume: "src", Target: "/Users/admin/src"}}
	sb, err := h.e.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	r := readMounts(t, h, sb.ID)
	if r.Calls != 1 || len(r.Mounts) != 1 || r.Mounts[0].Tag != "tupac0" || r.Mounts[0].Target != "/Users/admin/src" || r.Rosetta != "" {
		t.Fatalf("mount request: %+v", r)
	}

	spec.Mounts = []sandbox.Mount{{Volume: "src", Target: "/data"}}
	if _, err := h.e.Create(ctx, spec); err == nil {
		t.Fatal("a macOS mount on the read-only system volume must be refused at create")
	}
}

// Host paths and allowed roots are compared as real paths: on macOS /tmp and /var are
// symlinks into /private, so a root given as /tmp/x must admit /private/tmp/x/y, and the
// other way round. A symlink inside a root that leads out of it is still refused.
func TestMountRootsAreComparedAsRealPaths(t *testing.T) {
	h := newHarness(t)
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "roots")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(real, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	escape := filepath.Join(real, "escape")
	if err := os.Symlink(t.TempDir(), escape); err != nil {
		t.Fatal(err)
	}
	check := func(root, host string) error {
		h.e.Cfg.Storage.AllowedMountRoots = []string{root}
		spec := linuxSpec(h)
		spec.Mounts = []sandbox.Mount{{HostPath: host, Target: "/src"}}
		return h.e.checkMounts(&spec)
	}
	for _, c := range []struct{ root, host string }{
		{link, filepath.Join(real, "src")},
		{link, filepath.Join(link, "src")},
		{real, filepath.Join(link, "src")},
		{link + "/", filepath.Join(real, "src")},
	} {
		if err := check(c.root, c.host); err != nil {
			t.Errorf("root %s, host %s: %v", c.root, c.host, err)
		}
	}
	for _, root := range []string{link, real} {
		if err := check(root, escape); err == nil || !strings.Contains(err.Error(), "allowed_mount_roots") {
			t.Errorf("root %s: a symlink out of the root must be refused, got %v", root, err)
		}
	}
	// A root that does not exist admits nothing, and does not break the check.
	if err := check(filepath.Join(real, "missing"), filepath.Join(real, "src")); err == nil {
		t.Error("a missing root admitted a path outside it")
	}
}
