package engine

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/agentclient"
)

// The seal's guest scripts are wrapped in sh -c '…' over SSH: they must parse and must not
// contain single quotes.
func TestSealScriptsParse(t *testing.T) {
	for name, s := range map[string]string{"diagnostics": sealDiagScript(), "prepare": sealPrepareScript()} {
		if strings.Contains(s, "'") {
			t.Fatalf("%s script contains a single quote: %s", name, s)
		}
		if out, err := exec.Command("sh", "-n", "-c", s).CombinedOutput(); err != nil {
			t.Fatalf("%s: sh -n: %v: %s", name, err, out)
		}
	}
	if !strings.Contains(sealPrepareScript(), "launchctl enable system/com.apple.screensharing") {
		t.Fatal("the prepare script does not turn Screen Sharing on (tupac sandbox vnc needs it)")
	}
}

// bootAgent answers Info with a boot time the test can change, or not at all.
type bootAgent struct {
	agentv1.UnimplementedAgentServer
	boot atomic.Int64
	down atomic.Bool
}

func (a *bootAgent) Info(context.Context, *agentv1.InfoRequest) (*agentv1.InfoResponse, error) {
	if a.down.Load() {
		time.Sleep(5 * time.Second) // a guest going away: the call times out
	}
	return &agentv1.InfoResponse{BootTimeUnix: a.boot.Load()}, nil
}

func startBootAgent(t *testing.T) (*bootAgent, *agentclient.Client) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "seal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "a.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	a := &bootAgent{}
	a.boot.Store(1000)
	gs := grpc.NewServer()
	agentv1.RegisterAgentServer(gs, a)
	go gs.Serve(l)
	t.Cleanup(gs.Stop)
	c, err := agentclient.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return a, c
}

func TestSealWatchStable(t *testing.T) {
	ctx := context.Background()

	_, c := startBootAgent(t)
	if err := sealWatchStable(ctx, c, 1000, 400*time.Millisecond); err != nil {
		t.Fatalf("stable guest: %v", err)
	}

	a, c := startBootAgent(t)
	go func() { time.Sleep(150 * time.Millisecond); a.boot.Store(2000) }()
	if err := sealWatchStable(ctx, c, 1000, 2*time.Second); err == nil || !strings.Contains(err.Error(), "restarted by itself") {
		t.Fatalf("restarted guest: %v", err)
	}

	a, c = startBootAgent(t)
	a.down.Store(true)
	if err := sealWatchStable(ctx, c, 1000, 20*time.Second); err == nil || !strings.Contains(err.Error(), "stopped answering") {
		t.Fatalf("guest going away: %v", err)
	}
}
