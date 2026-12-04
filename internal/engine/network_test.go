package engine

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/netstack"
	"github.com/swissmarley/tupac/internal/sandbox"
)

// localDialer sends every allowed guest flow to one local echo server.
type localDialer struct{ addr string }

func (d localDialer) DialContext(ctx context.Context, network, _ string) (net.Conn, error) {
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.addr)
}

func echoServer(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()
	return l.Addr().String()
}

func withNetstack(t *testing.T, h *harness) *netstack.Manager {
	m := netstack.NewManager(logging.Discard())
	m.Dialer = localDialer{echoServer(t)}
	m.HostAddrsFunc = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.168.1.20")} }
	t.Cleanup(m.Close)
	h.e.Network = &NetstackNetwork{M: m, RuntimeDir: h.cfg.Server.RuntimeDir}
	return m
}

// guestGet performs an HTTP request against the fake guest's app through the netstack.
func guestGet(t *testing.T, m *netstack.Manager, id, path string) string {
	t.Helper()
	c := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return m.DialGuest(ctx, id, 8080) },
	}}
	resp, err := c.Get("http://guest" + path)
	if err != nil {
		return "error: " + err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return strings.TrimSpace(string(b))
}

func TestNetstackEgressEndToEnd(t *testing.T) {
	h := newHarness(t)
	m := withNetstack(t, h)
	ctx := ctxT(t)
	spec := linuxSpec(h)
	spec.Network = sandbox.Network{Profile: sandbox.NetInternetOnly, Egress: sandbox.Egress{Deny: []string{"8.8.4.4/32"}}}
	sb, err := h.e.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := guestGet(t, m, sb.ID, "/"); !strings.Contains(got, "hello from "+sb.ID) {
		t.Fatalf("guest app via netstack: %q", got)
	}
	probe := func(dst string) string { return guestGet(t, m, sb.ID, "/probe?send=ping&dst="+dst) }
	if got := probe("93.184.216.34:80"); got != "ok ping" {
		t.Fatalf("public egress should pass: %q", got)
	}
	for _, dst := range []string{"10.0.0.5:80", "192.168.1.20:22", "8.8.4.4:53", "169.254.169.254:80"} {
		if got := probe(dst); !strings.HasPrefix(got, "blocked") {
			t.Fatalf("egress to %s must be blocked: %q", dst, got)
		}
	}
	// Live policy update.
	if _, err := h.e.UpdateEgress(sb.ID, sandbox.Egress{Deny: []string{"93.184.216.0/24"}}); err != nil {
		t.Fatal(err)
	}
	if got := probe("93.184.216.34:80"); !strings.HasPrefix(got, "blocked") {
		t.Fatalf("updated deny rule not applied: %q", got)
	}
	if _, err := h.e.UpdateEgress(sb.ID, sandbox.Egress{Allow: []string{"not a rule!"}}); !sandbox.IsProblem(err, sandbox.ProblemInvalidSpec) {
		t.Fatalf("bad rule must be invalid-spec: %v", err)
	}
	if _, err := h.e.UpdateEgress(sb.ID, sandbox.Egress{}); err != nil {
		t.Fatal(err)
	}
	// Kill switch cuts egress for everyone, release restores it.
	if _, err := h.e.EngageKillSwitch(ctx, "freeze"); err != nil {
		t.Fatal(err)
	}
	if got := probe("93.184.216.34:80"); !strings.HasPrefix(got, "blocked") {
		t.Fatalf("kill switch must cut egress: %q", got)
	}
	if err := h.e.ReleaseKillSwitch(ctx); err != nil {
		t.Fatal(err)
	}
	if got := probe("93.184.216.34:80"); got != "ok ping" {
		t.Fatalf("egress after release: %q", got)
	}
	// Worker restart: the network is re-attached on adoption.
	e2 := h.open()
	e2.Network = h.e.Network
	m.Detach(sb.ID)
	if _, err := e2.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if got := guestGet(t, m, sb.ID, "/"); !strings.Contains(got, "hello") {
		t.Fatalf("guest unreachable after re-adoption: %q", got)
	}
	// Stop detaches the network.
	if _, err := h.e.Stop(ctx, sb.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Get(sb.ID); err == nil {
		t.Fatal("network still attached after stop")
	}
}

func TestIsolatedSandboxReachableOnlyFromHost(t *testing.T) {
	h := newHarness(t)
	m := withNetstack(t, h)
	ctx := ctxT(t)
	spec := linuxSpec(h)
	spec.Network.Profile = sandbox.NetIsolated
	sb, err := h.e.Create(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := guestGet(t, m, sb.ID, "/"); !strings.Contains(got, "hello") {
		t.Fatalf("previews must work for isolated sandboxes: %q", got)
	}
	if got := guestGet(t, m, sb.ID, "/probe?dst=93.184.216.34:443"); !strings.HasPrefix(got, "blocked") {
		t.Fatalf("isolated sandbox reached the internet: %q", got)
	}
	if got := guestGet(t, m, sb.ID, "/dns?name=example.com"); got != "REFUSED" {
		t.Fatalf("isolated DNS must be refused: %q", got)
	}
	spec.Network.Egress.Allow = []string{"example.com"}
	if _, err := h.e.Create(ctx, spec); !sandbox.IsProblem(err, sandbox.ProblemInvalidSpec) {
		t.Fatalf("allow rules on isolated must be invalid-spec: %v", err)
	}
	if _, err := h.e.Destroy(ctx, sb.ID); err != nil {
		t.Fatal(err)
	}
}

// TestSealMacOSOverNetstack: with the netstack (default) the seal VM gets its address from
// the netstack's DHCP and SSH is reached through the sandbox network — no vmnet lease file.
// The fake VMM emulates Remote Login (admin/admin) and the agent over vsock.
func TestSealMacOSOverNetstack(t *testing.T) {
	h := newHarness(t)
	withNetstack(t, h)
	agent := filepath.Join(t.TempDir(), "tupac-agent-darwin-arm64")
	if err := os.WriteFile(agent, append([]byte{0xcf, 0xfa, 0xed, 0xfe}, make([]byte, 64)...), 0o755); err != nil {
		t.Fatal(err)
	}
	var steps []string
	img, err := h.e.SealMacOS(ctxT(t), h.macos, "local/macos-15-sealed:latest", SealOptions{
		AgentBinary: agent,
		StableFor:   300 * time.Millisecond,
		LeasesFile:  filepath.Join(t.TempDir(), "no-such-leases-file"), // must not be needed
		Progress:    func(s string) { steps = append(steps, s) },
	})
	if err != nil {
		t.Fatalf("seal: %v (steps %q)", err, steps)
	}
	if img.OS != "macos" || !strings.HasSuffix(img.MacOS.Source, "+sealed") {
		t.Fatalf("sealed image: %+v", img)
	}
	if img.Ref != "local/macos-15-sealed:latest" {
		t.Fatalf("sealed image ref = %q", img.Ref)
	}
	if _, err := h.e.Images.Get("local/macos-15-sealed:latest"); err != nil {
		t.Fatalf("sealed image not registered: %v", err)
	}
	// The seal VM booted with the base image's identity, and the sealed image keeps it for
	// its sandboxes.
	if mid, err := os.ReadFile(filepath.Join(img.Dir, image.MachineIDFile)); err != nil || string(mid) != "base-ecid" {
		t.Fatalf("sealed machine id = %q, %v; want the base image's ecid", mid, err)
	}
	joined := strings.Join(steps, " | ")
	if strings.Contains(joined, "DHCP lease") || !strings.Contains(joined, "sandbox network") {
		t.Fatalf("seal must use the netstack, steps: %s", joined)
	}
	if !strings.Contains(joined, "Tart guest agent off") || !strings.Contains(joined, "macOS stayed up") {
		t.Fatalf("seal must prepare the image and check that macOS stays up, steps: %s", joined)
	}
	if !strings.Contains(joined, "agent started at boot") {
		t.Fatalf("seal must verify the agent starts at boot, steps: %s", joined)
	}
	// The temporary seal sandbox is gone and the slot is free again.
	list, _ := h.e.List(false)
	for _, sb := range list {
		if sb.Spec.Labels["tupac.dev/purpose"] == "seal" {
			t.Fatalf("seal sandbox left behind: %s %s", sb.ID, sb.State)
		}
	}
	// Wrong credentials fail fast with a clear message.
	_, err = h.e.SealMacOS(ctxT(t), h.macos, "local/x:latest", SealOptions{AgentBinary: agent, SSHUser: "admin", SSHPassword: "nope"})
	if err == nil || !strings.Contains(err.Error(), "wrong credentials") {
		t.Fatalf("bad password: %v", err)
	}
}
