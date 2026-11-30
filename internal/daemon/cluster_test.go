package daemon_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/cluster"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/pkg/client"
	"github.com/swissmarley/tupac/pkg/types"
)

func waitFor(t *testing.T, what string, timeout time.Duration, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if f() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func nodeByName(t *testing.T, c *client.Client, name string) types.Node {
	t.Helper()
	nodes, err := c.ListNodes(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if n.Name == name {
			return n
		}
	}
	return types.Node{}
}

// TestTwoNodeCluster is the Phase 5 exit criterion run with fake VMMs: two Macs, four macOS
// VMs (two per node), routing of exec/preview/port-forward to the worker through the
// controller, drain, cluster-wide kill switch, and node loss and recovery.
func TestTwoNodeCluster(t *testing.T) {
	fast := func(cfg *config.Config) {
		cfg.Cluster.Heartbeat = config.Duration(200 * time.Millisecond)
		cfg.Cluster.DownAfter = config.Duration(1500 * time.Millisecond)
	}
	// Controller (role all: it runs sandboxes too).
	ctl := &env{t: t, cfg: newConfig(t)}
	ctl.cfg.Cluster.Listen = []string{"127.0.0.1:0"}
	fast(&ctl.cfg)
	ctl.installImages()
	ctl.start()
	t.Cleanup(func() {
		select {
		case <-ctl.done:
		default:
			ctl.stop()
		}
	})
	c := ctl.local
	if op, err := c.PullImage(ctx(t), ctl.linuxRef); err != nil || op.Status != "succeeded" {
		t.Fatalf("pull: %v", err)
	}

	// Worker joins with a one-time token, then starts.
	tok, err := c.CreateJoinToken(ctx(t), types.Duration(time.Hour))
	if err != nil || !strings.HasPrefix(tok.Token, "tpj1.") {
		t.Fatalf("token: %+v %v", tok, err)
	}
	wk := &env{t: t, cfg: newConfig(t)}
	wk.cfg.Cluster.Listen = nil
	wk.cfg.Cluster.WorkerListen = []string{"127.0.0.1:0"}
	fast(&wk.cfg)
	wk.installImages()
	l := storage.NewLayout(wk.cfg.Storage.Root)
	if _, err := cluster.Join(ctx(t), cluster.IdentityDir(l.State()), cluster.JoinOptions{Token: tok.Token, Name: "mini-2"}); err != nil {
		t.Fatal(err)
	}
	wk.start()
	t.Cleanup(func() {
		select {
		case <-wk.done:
		default:
			wk.stop()
		}
	})
	if op, err := wk.local.PullImage(ctx(t), wk.linuxRef); err != nil || op.Status != "succeeded" {
		t.Fatalf("worker pull: %v", err)
	}
	waitFor(t, "worker ready", 15*time.Second, func() bool {
		n := nodeByName(t, c, "mini-2")
		return n.State == "ready" && n.Capacity != nil
	})
	if _, err := c.CreateJoinToken(ctx(t), types.Duration(30*24*time.Hour)); client.StatusOf(err) != 422 {
		t.Fatalf("ttl over 7 days: %v", err)
	}
	worker := nodeByName(t, c, "mini-2")

	// Four macOS VMs across two Macs (2 per node); the fifth is refused cluster-wide.
	mac := types.CreateSandboxRequest{Image: ctl.macRef, Network: types.Network{Profile: "isolated"}}
	perNode := map[string]int{}
	for i := 0; i < 4; i++ {
		sb, err := c.CreateSandbox(ctx(t), mac, client.Wait("running"))
		if err != nil {
			t.Fatalf("macOS #%d: %v", i+1, err)
		}
		if sb.State != "running" {
			t.Fatalf("macOS #%d: %+v", i+1, sb)
		}
		node := sb.NodeID
		perNode[node]++
		// Wait for the controller to see remote placements before the next decision.
		waitFor(t, "placement visible", 10*time.Second, func() bool {
			_, err := c.GetSandbox(ctx(t), sb.ID)
			return err == nil
		})
		time.Sleep(400 * time.Millisecond) // one heartbeat with the new slot usage
	}
	if len(perNode) != 2 || perNode[worker.ID] != 2 {
		t.Fatalf("placement: %v (worker %s)", perNode, worker.ID)
	}
	if _, err := c.CreateSandbox(ctx(t), mac); !client.IsType(err, "capacity/cluster-exhausted") || client.StatusOf(err) != 429 {
		t.Fatalf("fifth macOS VM: %v", err)
	}
	list, err := c.ListSandboxes(ctx(t))
	if err != nil || len(list) != 4 {
		nodes, _ := c.ListNodes(ctx(t))
		for _, n := range nodes {
			t.Logf("node %s %s sandboxes=%d", n.ID, n.State, n.Sandboxes)
		}
		for _, sb := range list {
			t.Logf("listed %s %s %s", sb.ID, sb.NodeID, sb.State)
		}
		t.Fatalf("cluster-wide list: %d %v", len(list), err)
	}
	if remote, _ := c.ListSandboxes(ctx(t), client.Query("node", worker.ID)); len(remote) != 2 {
		t.Fatalf("node filter: %d", len(remote))
	}

	// A Linux sandbox pinned to the worker by name, with a preview; driven via the controller.
	lin, err := c.CreateSandbox(ctx(t), types.CreateSandboxRequest{Image: ctl.linuxRef, Name: "far-away", Network: types.Network{Profile: "bridge"},
		Scheduling: types.Scheduling{Node: "mini-2"}, Previews: []types.PreviewSpec{{Port: 8080}}}, client.Wait("running"))
	if err != nil {
		t.Fatal(err)
	}
	if lin.NodeID != worker.ID {
		t.Fatalf("pinned sandbox on %q", lin.NodeID)
	}
	res, err := c.Exec(ctx(t), "far-away", types.ExecRequest{Cmd: []string{"echo", "from-the-worker"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "from-the-worker" {
		t.Fatalf("remote exec by name: %+v %v", res, err)
	}
	if got, err := c.GetSandbox(ctx(t), lin.ID); err != nil || got.NodeID != worker.ID {
		t.Fatalf("remote get: %+v %v", got, err)
	}

	// Port-forward through controller -> worker -> guest.
	conn, err := c.PortForward(ctx(t), lin.ID, 8080)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprintf(conn, "GET /cluster HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	conn.Close()
	if !strings.Contains(string(body), "hello from "+lin.ID) {
		t.Fatalf("remote port-forward: %s", body)
	}

	// Preview of a remote sandbox, served by the controller's proxy and CA.
	waitFor(t, "remote preview visible", 10*time.Second, func() bool {
		pv, err := c.ListPreviews(ctx(t), lin.ID)
		return err == nil && len(pv) == 1
	})
	pvs, _ := c.ListPreviews(ctx(t), lin.ID)
	ca, _ := c.CACert(ctx(t))
	link, err := c.PreviewLink(ctx(t), lin.ID, pvs[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	hc := previewClient(t, ctl, ca)
	if code, b := get(t, hc, link.URL); code != 200 || !strings.Contains(b, "hello from "+lin.ID) {
		t.Fatalf("remote preview: %d %s", code, b)
	}

	// Events from the worker reach the controller's stream.
	if evs, err := ctlEvents(t, c, "sandbox.", "node:"+worker.ID); err != nil || !strings.Contains(evs, "node:"+worker.ID) {
		t.Fatalf("no forwarded worker events: %v %s", err, evs)
	}

	// Drain: the worker stops taking sandboxes; uncordon restores it.
	if n, err := c.DrainNode(ctx(t), worker.ID, false); err != nil || n.State != "draining" {
		t.Fatalf("drain: %+v %v", n, err)
	}
	waitFor(t, "worker frozen", 10*time.Second, func() bool { return nodeByName(t, c, "mini-2").Frozen })
	if _, err := c.CreateSandbox(ctx(t), types.CreateSandboxRequest{Image: ctl.linuxRef, Scheduling: types.Scheduling{Node: "mini-2"}}); client.StatusOf(err) != 422 {
		t.Fatalf("pinning to a drained node: %v", err)
	}
	if _, err := c.UncordonNode(ctx(t), worker.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "worker unfrozen", 10*time.Second, func() bool { n := nodeByName(t, c, "mini-2"); return !n.Frozen && n.State == "ready" })

	// Cluster-wide kill switch.
	if _, err := c.EngageKillSwitch(ctx(t), "freeze"); err != nil {
		t.Fatal(err)
	}
	if ks, err := wk.local.KillSwitch(ctx(t)); err != nil || !ks.Engaged {
		t.Fatalf("kill switch not relayed to the worker: %+v %v", ks, err)
	}
	if err := c.ReleaseKillSwitch(ctx(t)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "kill switch released on worker", 10*time.Second, func() bool {
		ks, err := wk.local.KillSwitch(ctx(t))
		return err == nil && !ks.Engaged
	})

	// Node loss: the worker daemon goes away (its VMs keep running).
	wk.stop()
	waitFor(t, "worker down", 15*time.Second, func() bool { return nodeByName(t, c, "mini-2").State == "down" })
	if got, err := c.GetSandbox(ctx(t), lin.ID); err == nil {
		t.Fatalf("a sandbox on a down node is unreachable, got %+v", got)
	} else if s := client.StatusOf(err); s != 502 && s != 503 {
		t.Fatalf("down node error: %v", err)
	}
	all, _ := c.ListSandboxes(ctx(t))
	unknown := 0
	for _, sb := range all {
		if sb.State == "unknown" {
			unknown++
		}
	}
	if unknown != 3 {
		t.Fatalf("sandboxes of a down node are reported unknown: %d", unknown)
	}

	// Recovery: the worker restarts, re-adopts its VMs and reconnects.
	wk.start()
	waitFor(t, "worker back", 15*time.Second, func() bool { return nodeByName(t, c, "mini-2").State == "ready" })
	res, err = c.Exec(ctx(t), lin.ID, types.ExecRequest{Cmd: []string{"echo", "still-here"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "still-here" {
		t.Fatalf("exec after worker restart: %+v %v", res, err)
	}

	// Removal requires an empty, drained node.
	if err := c.RemoveNode(ctx(t), worker.ID, false); client.StatusOf(err) != 409 {
		t.Fatalf("remove busy node: %v", err)
	}
}

func ctlEvents(t *testing.T, c *client.Client, prefix, want string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var sb strings.Builder
	err := c.Events(ctx, 0, prefix, func(e types.Event) error {
		sb.WriteString(e.Type + " " + e.Subject + " " + e.Actor + "\n")
		if strings.Contains(e.Actor, want) {
			cancel()
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		return "", err
	}
	return sb.String(), nil
}
