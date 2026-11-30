package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	clusterv1 "github.com/swissmarley/tupac/api/gen/cluster/v1"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/state"
	"github.com/swissmarley/tupac/pkg/types"
)

type rig struct {
	ctrl   *Controller
	addr   string
	events chan string
}

func newRig(t *testing.T) *rig {
	dir := t.TempDir()
	st, err := state.OpenSQLite(filepath.Join(dir, "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ca, err := OpenCA(filepath.Join(dir, "ca"))
	if err != nil {
		t.Fatal(err)
	}
	ca.SetControllerIPs([]net.IP{net.IPv4(127, 0, 0, 1)})
	c, err := NewController(ca, st, logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	c.Heartbeat, c.DownAfter = 100*time.Millisecond, 600*time.Millisecond
	r := &rig{ctrl: c, events: make(chan string, 100)}
	c.Emit = func(typ, subject, actor string, _ json.RawMessage) { r.events <- typ + " " + subject + " " + actor }
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.addr = l.Addr().String()
	c.Endpoints = func() []string { return []string{r.addr} }
	srv := c.GRPCServer()
	go srv.Serve(l)
	t.Cleanup(srv.Stop)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go c.Monitor(ctx)
	return r
}

func (r *rig) waitEvent(t *testing.T, prefix string) string {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case e := <-r.events:
			if strings.HasPrefix(e, prefix) {
				return e
			}
		case <-timeout:
			t.Fatalf("no %q event", prefix)
		}
	}
}

func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if f() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", what)
}

func TestJoinSessionCommandsRenewalAndDown(t *testing.T) {
	r := newRig(t)
	r.ctrl.CA.validity = 11 * time.Hour // below RenewBefore: the worker renews right away
	tok, err := r.ctrl.CreateJoinToken("test", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(tok.Token, "tpj1.") || !strings.Contains(tok.Command, tok.Token) {
		t.Fatalf("token %+v", tok)
	}
	// A token for another cluster (CA fingerprint mismatch) is refused before any secret is sent.
	other := newRig(t)
	otherTok, _ := other.ctrl.CreateJoinToken("x", time.Hour)
	if _, err := Join(context.Background(), t.TempDir(), JoinOptions{Token: otherTok.Token, Endpoint: r.addr}); err == nil {
		t.Fatal("join with a pinned CA from another cluster must fail")
	}

	dir := t.TempDir()
	id, err := Join(context.Background(), filepath.Join(dir, "cluster"), JoinOptions{Token: tok.Token, Name: "mini-2", APIURL: "https://127.0.0.1:9"})
	if err != nil {
		t.Fatal(err)
	}
	r.waitEvent(t, "node.joined "+id.NodeID)
	if _, err := Join(context.Background(), t.TempDir(), JoinOptions{Token: tok.Token}); err == nil {
		t.Fatal("a join token must be single-use")
	}
	firstSerial := id.cert.Load().Leaf.SerialNumber

	var mu sync.Mutex
	var handled []string
	evs := make(chan types.Event, 10)
	w := &Worker{ID: id, Log: logging.Discard(), Version: "test", APIURL: "https://127.0.0.1:9",
		Report: func(context.Context) (*clusterv1.Heartbeat, error) {
			sb, _ := json.Marshal([]types.Sandbox{{ID: "sbx-remote0001", Name: "far", OS: "macos", State: "running"}})
			cp, _ := json.Marshal(types.Capacity{CPUs: 8, MacOSSlots: types.Slots{Total: 2, Used: 1}})
			return &clusterv1.Heartbeat{SandboxesJson: sb, CapacityJson: cp, Images: []string{"macos-15"}}, nil
		},
		Handle: func(_ context.Context, kind, arg string) error {
			mu.Lock()
			handled = append(handled, kind+":"+arg)
			mu.Unlock()
			if kind == "killswitch" && arg == "bogus" {
				return errors.New("bad mode")
			}
			return nil
		},
		Events: func() (<-chan types.Event, func()) { return evs, func() {} },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.Run(ctx); close(done) }()

	eventually(t, "node ready with heartbeat", func() bool {
		n, ok := r.ctrl.NodeView(id.NodeID)
		return ok && n.Node.State == NodeReady && n.Node.Capacity != nil && len(n.Sandboxes) == 1
	})
	if node, sb, ok := r.ctrl.Locate("far"); !ok || node != id.NodeID || sb.ID != "sbx-remote0001" || sb.NodeID != id.NodeID {
		t.Fatalf("locate: %s %+v %v", node, sb, ok)
	}
	eventually(t, "certificate renewed", func() bool { return id.cert.Load().Leaf.SerialNumber.Cmp(firstSerial) != 0 })

	evs <- types.Event{Type: "sandbox.running", Subject: "sbx-remote0001"}
	if e := r.waitEvent(t, "sandbox.running"); !strings.HasSuffix(e, "node:"+id.NodeID) {
		t.Fatalf("forwarded event actor: %q", e)
	}
	if err := r.ctrl.SetCordoned(context.Background(), id.NodeID, true, true); err != nil {
		t.Fatal(err)
	}
	if n, _ := r.ctrl.NodeView(id.NodeID); n.Node.State != NodeDraining {
		t.Fatalf("state %s", n.Node.State)
	}
	if err := r.ctrl.Command(context.Background(), id.NodeID, "killswitch", "bogus"); err == nil || err.Error() != "bad mode" {
		t.Fatalf("command error not propagated: %v", err)
	}
	res := r.ctrl.Broadcast(context.Background(), "release", "")
	if err, ok := res[id.NodeID]; !ok || err != nil {
		t.Fatalf("broadcast: %v", res)
	}
	mu.Lock()
	got := strings.Join(handled, ",")
	mu.Unlock()
	if !strings.Contains(got, "drain:sleep") || !strings.Contains(got, "release:") {
		t.Fatalf("handled: %s", got)
	}

	// Node loss: stop the worker, the controller marks it down and its sandboxes unknown.
	cancel()
	<-done
	r.waitEvent(t, "node.down "+id.NodeID)
	n, _ := r.ctrl.NodeView(id.NodeID)
	if n.Node.State != NodeDown || n.Sandboxes[0].State != "unknown" {
		t.Fatalf("down view: %+v", n)
	}
	if err := r.ctrl.Command(context.Background(), id.NodeID, "uncordon", ""); !errors.Is(err, ErrNodeUnreachable) {
		t.Fatalf("command to a down node: %v", err)
	}
	// It comes back after a restart (identity reloaded from disk).
	id2, err := LoadIdentity(filepath.Join(dir, "cluster"))
	if err != nil {
		t.Fatal(err)
	}
	w.ID = id2
	removed := make(chan struct{})
	w.OnRemoved = func() { close(removed) }
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	go w.Run(ctx2)
	r.waitEvent(t, "node.up "+id.NodeID)

	// Removal: refused while sandboxes remain, then forced; the worker is told and stops.
	if err := r.ctrl.Remove(context.Background(), id.NodeID, false); err == nil {
		t.Fatal("remove with sandboxes must be refused")
	}
	if err := r.ctrl.Remove(context.Background(), id.NodeID, true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-removed:
	case <-time.After(10 * time.Second):
		t.Fatal("worker not told about removal")
	}
	if _, ok := r.ctrl.NodeView(id.NodeID); ok {
		t.Fatal("node still listed")
	}
}

func TestSessionRequiresClusterCertificate(t *testing.T) {
	r := newRig(t)
	other := newRig(t)
	tok, _ := other.ctrl.CreateJoinToken("x", time.Hour)
	id, err := Join(context.Background(), filepath.Join(t.TempDir(), "c"), JoinOptions{Token: tok.Token})
	if err != nil {
		t.Fatal(err)
	}
	// A node of another cluster points itself at r: TLS pinning fails both ways.
	id.Endpoints = []string{r.addr}
	w := &Worker{ID: id, Log: logging.Discard(), Report: func(context.Context) (*clusterv1.Heartbeat, error) { return &clusterv1.Heartbeat{}, nil }}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := w.session(ctx); err == nil {
		t.Fatal("cross-cluster session must fail")
	}
	if len(r.ctrl.Nodes()) != 0 {
		t.Fatal("no node may be registered")
	}
}
