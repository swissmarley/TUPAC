package agentclient_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/swissmarley/tupac/api/gen/agent/v1"
	"github.com/swissmarley/tupac/internal/agent"
	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/logging"
)

// startAgent runs a real agent server on a Unix socket, exactly as tupac-vmm exposes it.
func startAgent(t *testing.T) *agentclient.Client {
	t.Helper()
	sock := filepath.Join(shortTempDir(t), "agent.sock")
	l, err := agent.Listen("unix:" + sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := agent.NewServer(logging.Discard())
	go srv.Serve(l)
	t.Cleanup(func() { l.Close() })
	c, err := agentclient.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.WaitReady(ctx); err != nil {
		t.Fatal(err)
	}
	return c
}

func shortTempDir(t *testing.T) string {
	d, err := os.MkdirTemp("/tmp", "tpc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return c
}

func TestExecBuffered(t *testing.T) {
	c := startAgent(t)
	res, err := c.Run(ctx(t), agentclient.ExecRequest{Argv: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 3 || string(res.Stdout) != "out\n" || string(res.Stderr) != "err\n" {
		t.Fatalf("unexpected result %+v (stdout=%q stderr=%q)", res, res.Stdout, res.Stderr)
	}
}

func TestExecStdinEnvCwdShell(t *testing.T) {
	c := startAgent(t)
	dir, err := filepath.EvalSymlinks(t.TempDir()) // macOS: /var -> /private/var
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Run(ctx(t), agentclient.ExecRequest{
		Argv: []string{"cat; echo $FOO; pwd"}, Shell: true,
		Env: map[string]string{"FOO": "bar"}, Cwd: dir, Stdin: strings.NewReader("in\n"),
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "in\nbar\n" + dir + "\n"
	if string(res.Stdout) != want {
		t.Fatalf("stdout %q, want %q", res.Stdout, want)
	}
}

func TestExecTimeoutKillsProcessGroup(t *testing.T) {
	c := startAgent(t)
	t0 := time.Now()
	res, err := c.Run(ctx(t), agentclient.ExecRequest{Argv: []string{"sh", "-c", "sleep 30 & sleep 30"}, Timeout: 300 * time.Millisecond}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.Signal != 9 {
		t.Fatalf("expected timeout + SIGKILL, got %+v", res)
	}
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("timeout took %v", d)
	}
}

func TestExecOutputTruncation(t *testing.T) {
	c := startAgent(t)
	res, err := c.Run(ctx(t), agentclient.ExecRequest{Argv: []string{"sh", "-c", "head -c 100000 /dev/zero"}}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stdout) != 1000 || !res.Truncated || res.ExitCode != 0 {
		t.Fatalf("len=%d truncated=%v code=%d", len(res.Stdout), res.Truncated, res.ExitCode)
	}
}

func TestExecMissingBinary(t *testing.T) {
	c := startAgent(t)
	_, err := c.Run(ctx(t), agentclient.ExecRequest{Argv: []string{"definitely-not-a-binary-xyz"}}, 0)
	if err == nil {
		t.Fatal("expected start failure")
	}
}

func TestExecTTY(t *testing.T) {
	c := startAgent(t)
	res, err := c.Run(ctx(t), agentclient.ExecRequest{Argv: []string{"sh", "-c", "test -t 1 && echo tty; stty size"}, TTY: true, Rows: 40, Cols: 120}, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := strings.ReplaceAll(string(res.Stdout), "\r", "")
	if !strings.Contains(out, "tty\n") || !strings.Contains(out, "40 120") {
		t.Fatalf("tty output %q", out)
	}
}

func TestFiles(t *testing.T) {
	c := startAgent(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "f.txt")
	payload := bytes.Repeat([]byte("tupac"), 200_000) // 1 MB, multiple chunks
	n, err := c.WriteFile(ctx(t), p, 0o600, true, false, bytes.NewReader(payload))
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("write: %d %v", n, err)
	}
	if _, err := c.WriteFile(ctx(t), p, 0, false, false, strings.NewReader("x")); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists, got %v", err)
	}
	var got bytes.Buffer
	if _, err := c.ReadFile(ctx(t), p, &got); err != nil || !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("read back mismatch: %v", err)
	}
	fi, err := c.API.Stat(ctx(t), &agentv1.PathRequest{Path: p})
	if err != nil || fi.Size != int64(len(payload)) || os.FileMode(fi.Mode).Perm() != 0o600 {
		t.Fatalf("stat %+v %v", fi, err)
	}
	ls, err := c.API.ListDir(ctx(t), &agentv1.PathRequest{Path: filepath.Join(dir, "sub")})
	if err != nil || len(ls.Entries) != 1 || ls.Entries[0].Name != "f.txt" {
		t.Fatalf("list %+v %v", ls, err)
	}
	if _, err := c.API.Rename(ctx(t), &agentv1.RenameRequest{From: p, To: p + ".bak"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.API.Remove(ctx(t), &agentv1.RemoveRequest{Path: filepath.Join(dir, "sub"), Recursive: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.API.Stat(ctx(t), &agentv1.PathRequest{Path: p}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound, got %v", err)
	}
	if _, err := c.API.Stat(ctx(t), &agentv1.PathRequest{Path: "relative"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("relative paths must be rejected, got %v", err)
	}
	if _, err := c.API.Remove(ctx(t), &agentv1.RemoveRequest{Path: "/", Recursive: true}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("removing / must be refused, got %v", err)
	}
}

func TestInfoStatsConfigure(t *testing.T) {
	c := startAgent(t)
	info, err := c.API.Info(ctx(t), &agentv1.InfoRequest{})
	if err != nil || info.Cpus == 0 || info.Os == "" {
		t.Fatalf("info %+v %v", info, err)
	}
	st, err := c.API.Stats(ctx(t), &agentv1.Empty{})
	if err != nil || st.MemTotal == 0 {
		t.Fatalf("stats %+v %v", st, err)
	}
	if _, err := c.API.Configure(ctx(t), &agentv1.ConfigureRequest{Env: map[string]string{"TUPAC_X": "1"}}); err != nil {
		t.Fatal(err)
	}
	res, _ := c.Run(ctx(t), agentclient.ExecRequest{Argv: []string{"sh", "-c", "echo $TUPAC_X"}}, 0)
	if string(res.Stdout) != "1\n" {
		t.Fatalf("default env not applied: %q", res.Stdout)
	}
	if _, err := c.API.Configure(ctx(t), &agentv1.ConfigureRequest{Hostname: "bad_name"}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("invalid hostname must be rejected, got %v", err)
	}
}

func TestParseCmdline(t *testing.T) {
	bp := agent.ParseCmdline("console=hvc0 quiet tupac.id=sbx-1 tupac.net=static:192.168.127.2/24,192.168.127.1,192.168.127.1 tupac.root=/dev/vdb")
	if bp.SandboxID != "sbx-1" || bp.Root != "/dev/vdb" || !strings.HasPrefix(bp.Net, "static:") || bp.Listen != "vsock:1024" {
		t.Fatalf("%+v", bp)
	}
}

// TestWaitReadyFindsLateAgent: an agent that comes up long after the host started waiting
// (a slow macOS boot) is found within about a second, not after gRPC's default reconnect
// backoff, which grows to two minutes.
func TestWaitReadyFindsLateAgent(t *testing.T) {
	if testing.Short() {
		t.Skip("waits 10s")
	}
	sock := filepath.Join(shortTempDir(t), "agent.sock")
	c, err := agentclient.Dial(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	up := make(chan time.Time, 1)
	go func() {
		time.Sleep(10 * time.Second)
		l, err := agent.Listen("unix:" + sock)
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { l.Close() })
		up <- time.Now()
		agent.NewServer(logging.Discard()).Serve(l)
	}()
	wctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := c.WaitReady(wctx); err != nil {
		t.Fatal(err)
	}
	if lag := time.Since(<-up); lag > 2500*time.Millisecond {
		t.Fatalf("agent found %v after it started listening, want under 2.5s", lag.Round(time.Millisecond))
	}
}
