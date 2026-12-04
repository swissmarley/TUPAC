package daemon_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/daemon"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/scheduler"
	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/internal/vmm"
	"github.com/swissmarley/tupac/pkg/client"
	"github.com/swissmarley/tupac/pkg/types"
)

var fakeVMM string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tupac-fakevmm")
	if err != nil {
		panic(err)
	}
	fakeVMM = filepath.Join(dir, "tupac-vmm")
	if out, err := exec.Command("go", "build", "-o", fakeVMM, "github.com/swissmarley/tupac/internal/vmm/fakevmm").CombinedOutput(); err != nil {
		panic(string(out))
	}
	os.Setenv("TUPAC_ALLOW_NON_DARWIN", "1")
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type env struct {
	t        *testing.T
	cfg      config.Config
	d        *daemon.Daemon
	cancel   context.CancelFunc
	done     chan error
	local    *client.Client // Unix socket, local admin
	tcpURL   string
	linuxRef string
	macRef   string
}

func newConfig(t *testing.T) config.Config {
	rt, err := os.MkdirTemp("/tmp", "tpcd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		entries, _ := os.ReadDir(rt)
		for _, e := range entries {
			var rec vmm.Record
			if vmm.ReadJSON(filepath.Join(rt, e.Name(), "record.json"), &rec) == nil {
				_ = vmm.Terminate(rec, 2*time.Second)
			}
		}
		os.RemoveAll(rt)
	})
	cfg := config.DefaultUser()
	cfg.Storage.Root = t.TempDir()
	cfg.Storage.AllowCopyFallback = true
	cfg.Storage.MinFree = 0
	cfg.Server.RuntimeDir = rt
	cfg.Server.Listen = []string{"unix://" + filepath.Join(rt, "tupacd.sock"), "127.0.0.1:0"}
	cfg.Server.RateLimit = 0
	cfg.VMM.Path = fakeVMM
	cfg.Compute.Linux.DefaultDisk = config.GiB
	cfg.Tailscale.Mode = "off"
	cfg.Preview.Listen = []string{"127.0.0.1:0"}
	cfg.Preview.DNSListen = []string{"127.0.0.1:0"}
	cfg.Preview.URLPort = 443
	return cfg
}

func fakeHost(e *engine.Engine) {
	e.Host = func() (scheduler.HostCapacity, error) {
		return scheduler.HostCapacity{CPUs: 8, MemoryBytes: 16 << 30, DiskAvail: 200 << 30, Pressure: platform.PressureNormal}, nil
	}
}

// start boots a daemon on cfg (reusing state across restarts).
func (e *env) start() {
	t := e.t
	log := logging.Discard()
	if os.Getenv("TUPAC_TEST_LOG") != "" {
		log = logging.New(os.Stderr, "text", "debug")
	}
	d, err := daemon.New(e.cfg, log, daemon.Options{Configure: fakeHost})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.d, e.cancel, e.done = d, cancel, make(chan error, 1)
	go func() { e.done <- d.Serve(ctx) }()
	for _, a := range d.Addrs {
		if strings.HasPrefix(a, "tcp://") {
			e.tcpURL = "http://" + strings.TrimPrefix(a, "tcp://")
		}
	}
	e.local, err = client.New(e.cfg.Server.Listen[0], "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if e.local.Health(context.Background()) == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("daemon did not become healthy")
}

func (e *env) stop() {
	e.cancel()
	select {
	case err := <-e.done:
		if err != nil {
			e.t.Fatalf("serve: %v", err)
		}
	case <-time.After(60 * time.Second):
		e.t.Fatal("daemon did not stop")
	}
}

func newEnv(t *testing.T) *env {
	e := &env{t: t, cfg: newConfig(t)}
	e.installImages()
	e.start()
	t.Cleanup(func() {
		select {
		case <-e.done:
		default:
			e.stop()
		}
	})
	// Linux image pulled through the API (async operation, waited).
	op, err := e.local.PullImage(ctx(t), e.linuxRef)
	if err != nil || op.Status != "succeeded" {
		t.Fatalf("pull via API: %+v %v", op, err)
	}
	return e
}

func (e *env) installImages() {
	t := e.t
	l := storage.NewLayout(e.cfg.Storage.Root)
	l.Ensure()
	v := filepath.Join(l.GuestAssets(), "v1")
	os.MkdirAll(v, 0o750)
	os.WriteFile(filepath.Join(v, "vmlinux"), []byte("k"), 0o640)
	os.WriteFile(filepath.Join(v, "initramfs.cpio.gz"), []byte("i"), 0o640)
	os.Symlink("v1", filepath.Join(l.GuestAssets(), "current"))

	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	img, _ := random.Image(512, 1)
	cf, _ := img.ConfigFile()
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", "arm64"
	img, _ = mutate.ConfigFile(img, cf)
	ref, _ := name.ParseReference(u.Host + "/t/linux:1")
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}
	e.linuxRef = ref.String()

	md := filepath.Join(l.MacOSImages(), "abc123")
	os.MkdirAll(md, 0o750)
	f, _ := os.Create(filepath.Join(md, "disk.img"))
	f.Truncate(32 << 20)
	f.Close()
	os.WriteFile(filepath.Join(md, "aux.img"), []byte("nvram"), 0o640)
	os.WriteFile(filepath.Join(md, "hw-model.bin"), []byte("hw"), 0o640)
	st := image.NewStore(l, logging.Discard())
	if err := st.Register("macos-15-tupac", image.Image{Digest: "sha256:abc123", OS: image.MacOS, Arch: "arm64", Dir: md,
		MacOS: &image.MacOSMeta{DiskBytes: 32 << 20, CPUMin: 2, MemoryMin: 4 << 30}}); err != nil {
		t.Fatal(err)
	}
	e.macRef = "macos-15-tupac"
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func (e *env) linux(t *testing.T, c *client.Client, extra func(*types.CreateSandboxRequest)) types.Sandbox {
	req := types.CreateSandboxRequest{Image: e.linuxRef, Network: types.Network{Profile: "bridge"}, Env: map[string]string{"SECRET_TOKEN": "s3cr3t"}}
	if extra != nil {
		extra(&req)
	}
	sb, err := c.CreateSandbox(ctx(t), req, client.Wait("running"))
	if err != nil {
		t.Fatal(err)
	}
	if sb.State != "running" {
		t.Fatalf("sandbox not running: %+v", sb)
	}
	return sb
}

func TestSandboxLifecycleExecFilesOverAPI(t *testing.T) {
	e := newEnv(t)
	c := e.local
	info, err := c.Info(ctx(t))
	if err != nil || !strings.HasPrefix(info.Caller, "local:uid:") {
		t.Fatalf("info %+v %v", info, err)
	}

	// Collect events from the beginning.
	evCtx, evCancel := context.WithCancel(context.Background())
	defer evCancel()
	var mu sync.Mutex
	seen := map[string]bool{}
	go c.Events(evCtx, 0, "", func(ev types.Event) error {
		mu.Lock()
		seen[ev.Type] = true
		mu.Unlock()
		return nil
	})
	time.Sleep(100 * time.Millisecond)

	sb := e.linux(t, c, func(r *types.CreateSandboxRequest) { r.Name = "web" })
	if len(sb.EnvKeys) != 1 || sb.EnvKeys[0] != "SECRET_TOKEN" {
		t.Fatalf("env keys %v", sb.EnvKeys)
	}
	raw, _ := http.NewRequest("GET", "http://unix/v1/sandboxes/web", nil)
	resp, err := c.HTTP.Do(raw)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if bytes.Contains(body, []byte("s3cr3t")) {
		t.Fatal("environment values must never be returned by the API")
	}

	// Sync exec with stdin and exit code.
	res, err := c.Exec(ctx(t), "web", types.ExecRequest{Command: "cat; echo $SECRET_TOKEN >&2; exit 5", Stdin: "in"})
	if err != nil || res.ExitCode != 5 || res.Stdout != "in" || strings.TrimSpace(res.Stderr) != "s3cr3t" {
		t.Fatalf("exec %+v %v", res, err)
	}
	// NDJSON streaming exec.
	var so, se bytes.Buffer
	fr, err := c.ExecStream(ctx(t), sb.ID, types.ExecRequest{Cmd: []string{"sh", "-c", "echo a; echo b >&2; exit 2"}}, &so, &se)
	if err != nil || fr.ExitCode != 2 || so.String() != "a\n" || se.String() != "b\n" {
		t.Fatalf("stream %+v %q %q %v", fr, so.String(), se.String(), err)
	}
	// Interactive WebSocket exec (stdin + EOF), then a TTY session with resize.
	var wo bytes.Buffer
	s, err := c.ExecInteractive(ctx(t), sb.ID, client.SessionOptions{Cmd: []string{"cat"}}, &wo, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s.Write([]byte("over websocket\n"))
	s.CloseStdin()
	if m, err := s.Wait(); err != nil || m.ExitCode != 0 || wo.String() != "over websocket\n" {
		t.Fatalf("ws exec %+v %q %v", m, wo.String(), err)
	}
	var to bytes.Buffer
	s, err = c.ExecInteractive(ctx(t), sb.ID, client.SessionOptions{Command: "sleep 0.5; stty size", TTY: true, Rows: 10, Cols: 20}, &to, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	s.Resize(33, 77)
	if m, err := s.Wait(); err != nil || m.ExitCode != 0 || !strings.Contains(to.String(), "33 77") {
		t.Fatalf("tty ws %+v %q %v", m, to.String(), err)
	}
	// A command that cannot start reports why, not just that the connection closed.
	s, err = c.ExecInteractive(ctx(t), sb.ID, client.SessionOptions{Command: "true", User: "no-such-user-tupac"}, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Wait(); err == nil || !strings.Contains(err.Error(), `user "no-such-user-tupac"`) {
		t.Fatalf("ws exec as an unknown user: %v, want the agent's reason", err)
	}

	// Files.
	dir := t.TempDir()
	guest := filepath.Join(dir, "g")
	if _, err := c.Upload(ctx(t), sb.ID, guest+"/a.txt", strings.NewReader("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	var dl bytes.Buffer
	if _, err := c.Download(ctx(t), sb.ID, guest+"/a.txt", &dl); err != nil || dl.String() != "hello" {
		t.Fatalf("download %q %v", dl.String(), err)
	}
	if st, err := c.Stat(ctx(t), sb.ID, guest+"/a.txt"); err != nil || st.Mode != "0600" || st.Size != 5 {
		t.Fatalf("stat %+v %v", st, err)
	}
	if st, err := c.Stat(ctx(t), sb.ID, guest); err != nil || !st.IsDir {
		t.Fatalf("stat of a directory must report isDir: %+v %v", st, err)
	}
	if err := c.Mkdir(ctx(t), sb.ID, types.MkdirRequest{Path: guest + "/sub/deep", Parents: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.Move(ctx(t), sb.ID, types.MoveRequest{From: guest + "/a.txt", To: guest + "/sub/b.txt"}); err != nil {
		t.Fatal(err)
	}
	var tb bytes.Buffer
	tw := tar.NewWriter(&tb)
	tw.WriteHeader(&tar.Header{Name: "t1.txt", Mode: 0o644, Size: 3, Typeflag: tar.TypeReg})
	tw.Write([]byte("one"))
	tw.Close()
	if err := c.UploadTar(ctx(t), sb.ID, guest+"/fromtar", &tb); err != nil {
		t.Fatal(err)
	}
	ls, err := c.List(ctx(t), sb.ID, guest)
	if err != nil || len(ls.Entries) != 2 {
		t.Fatalf("list %+v %v", ls, err)
	}
	var out bytes.Buffer
	if _, err := c.DownloadTar(ctx(t), sb.ID, guest, &out); err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	tr := tar.NewReader(&out)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names[strings.TrimPrefix(h.Name, "./")] = true
	}
	if !names["sub/b.txt"] || !names["fromtar/t1.txt"] {
		t.Fatalf("tar download entries %v", names)
	}
	if err := c.Remove(ctx(t), sb.ID, guest+"/sub", true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Stat(ctx(t), sb.ID, guest+"/sub"); client.StatusOf(err) != 404 {
		t.Fatalf("stat after remove: %v", err)
	}

	// Background processes.
	pr, err := c.StartProcess(ctx(t), sb.ID, types.StartProcessRequest{Command: "echo started; sleep 30"})
	if err != nil || pr.PID == 0 {
		t.Fatalf("start process %+v %v", pr, err)
	}
	time.Sleep(200 * time.Millisecond)
	if got, err := c.GetProcess(ctx(t), sb.ID, pr.ID); err != nil || !got.Running {
		t.Fatalf("process status %+v %v", got, err)
	}
	if err := c.KillProcess(ctx(t), sb.ID, pr.ID, 0); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, func() bool { p, err := c.GetProcess(ctx(t), sb.ID, pr.ID); return err == nil && !p.Running })
	quick, _ := c.StartProcess(ctx(t), sb.ID, types.StartProcessRequest{Command: "echo out; exit 4"})
	waitUntil(t, func() bool { p, _ := c.GetProcess(ctx(t), sb.ID, quick.ID); return p.ExitCode != nil })
	if p, _ := c.GetProcess(ctx(t), sb.ID, quick.ID); *p.ExitCode != 4 {
		t.Fatalf("exit code %+v", p)
	}
	var plog bytes.Buffer
	if err := c.ProcessLogs(ctx(t), sb.ID, quick.ID, true, &plog); err != nil || plog.String() != "out\n" {
		t.Fatalf("process logs %q %v", plog.String(), err)
	}
	if list, _ := c.ListProcesses(ctx(t), sb.ID); len(list) < 2 {
		t.Fatalf("process list %+v", list)
	}

	// Lifecycle actions.
	if got, err := c.Action(ctx(t), sb.ID, "stop", client.Wait("true")); err != nil || got.State != "stopped" {
		t.Fatalf("stop %+v %v", got, err)
	}
	if _, err := c.Exec(ctx(t), sb.ID, types.ExecRequest{Command: "true"}); client.StatusOf(err) != 409 {
		t.Fatalf("exec on stopped must be 409, got %v", err)
	}
	if got, err := c.Action(ctx(t), sb.ID, "start", client.Wait("true")); err != nil || got.State != "running" {
		t.Fatalf("start %+v %v", got, err)
	}
	if got, err := c.Action(ctx(t), sb.ID, "sleep", client.Wait("true")); err != nil || got.State != "sleeping" {
		t.Fatalf("sleep %+v %v", got, err)
	}
	if got, err := c.Action(ctx(t), sb.ID, "wake", client.Wait("true")); err != nil || got.State != "running" {
		t.Fatalf("wake %+v %v", got, err)
	}
	if st, err := c.Stats(ctx(t), sb.ID); err != nil || st.MemTotal == 0 {
		t.Fatalf("stats %+v %v", st, err)
	}
	ttl := types.Duration(time.Hour)
	patched, err := c.PatchSandbox(ctx(t), sb.ID, types.PatchSandboxRequest{Labels: map[string]string{"team": "core"},
		Lifecycle: &types.LifecyclePatch{TTL: &ttl}})
	if err != nil || patched.Labels["team"] != "core" || patched.ExpiresAt == nil {
		t.Fatalf("patch %+v %v", patched, err)
	}
	if list, _ := c.ListSandboxes(ctx(t), client.Query("label", "team=core")); len(list) != 1 {
		t.Fatalf("label filter: %d", len(list))
	}
	if got, err := c.DeleteSandbox(ctx(t), sb.ID, client.Wait("true")); err != nil || got.State != "destroyed" {
		t.Fatalf("delete %+v %v", got, err)
	}
	// Events reach the SSE subscriber asynchronously: the last ones may still be in flight
	// when DELETE ?wait returns, so wait for them (bounded) before asserting.
	wantEvents := []string{"sandbox.provisioning", "sandbox.running", "sandbox.stopped", "sandbox.sleeping", "sandbox.destroyed", "exec.started"}
	allSeen := func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, w := range wantEvents {
			if !seen[w] {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(10 * time.Second); !allSeen() && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, want := range wantEvents {
		if !seen[want] {
			t.Errorf("event %s not observed (seen %v)", want, seen)
		}
	}
	// Replay from the start of the log (Last-Event-ID semantics) includes the earlier pull.
	rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer rcancel()
	errFound := io.EOF
	err = c.Events(rctx, 1, "image.", func(ev types.Event) error {
		if ev.Type == "image.pull.succeeded" {
			return errFound
		}
		return nil
	})
	if err != errFound {
		t.Errorf("replay did not deliver image.pull.succeeded: %v", err)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func TestSnapshotsRestoreAndClone(t *testing.T) {
	e := newEnv(t)
	c := e.local
	sb := e.linux(t, c, nil)
	disk := filepath.Join(storage.NewLayout(e.cfg.Storage.Root).Sandbox(sb.ID), "disk.img")
	orig := fileHash(t, disk)

	snap, err := c.Snapshot(ctx(t), sb.ID, types.SnapshotRequest{Name: "clean"})
	if err != nil || snap.HasMemory {
		t.Fatalf("snapshot %+v %v", snap, err)
	}
	if got, _ := c.GetSandbox(ctx(t), sb.ID); got.State != "running" {
		t.Fatalf("sandbox must be running again after a live snapshot, got %s", got.State)
	}
	// Mutate the disk after the snapshot, then restore.
	f, _ := os.OpenFile(disk, os.O_WRONLY, 0)
	f.WriteAt([]byte("DIRTY"), 0)
	f.Close()
	restored, err := c.Restore(ctx(t), sb.ID, types.RestoreRequest{SnapshotID: snap.ID})
	if err != nil || restored.State != "stopped" {
		t.Fatalf("restore %+v %v", restored, err)
	}
	if now := fileHash(t, disk); now != orig {
		t.Fatal("restore did not bring back the snapshot disk")
	}

	// Memory snapshot: restore resumes from saved state (the fake VMM verifies the file).
	if _, err := c.Action(ctx(t), sb.ID, "start", client.Wait("true")); err != nil {
		t.Fatal(err)
	}
	msnap, err := c.Snapshot(ctx(t), sb.ID, types.SnapshotRequest{IncludeMemory: true})
	if err != nil || !msnap.HasMemory {
		t.Fatalf("memory snapshot %+v %v", msnap, err)
	}
	r2, err := c.Restore(ctx(t), sb.ID, types.RestoreRequest{SnapshotID: msnap.ID, Start: true})
	if err != nil || r2.State != "running" {
		t.Fatalf("restore with memory %+v %v", r2, err)
	}

	// New sandbox cloned from the disk snapshot.
	clone, err := c.CreateSandbox(ctx(t), types.CreateSandboxRequest{Source: &types.Source{Snapshot: snap.ID}, Network: types.Network{Profile: "isolated"}}, client.Wait("running"))
	if err != nil || clone.State != "running" || clone.Image != sb.Image {
		t.Fatalf("clone %+v %v", clone, err)
	}
	if cloneDisk := fileHash(t, filepath.Join(storage.NewLayout(e.cfg.Storage.Root).Sandbox(clone.ID), "disk.img")); cloneDisk != orig {
		t.Fatal("clone disk differs from snapshot")
	}
	if list, _ := c.ListSnapshots(ctx(t), sb.ID); len(list) != 2 {
		t.Fatalf("snapshots %d", len(list))
	}
	if _, err := c.Restore(ctx(t), clone.ID, types.RestoreRequest{SnapshotID: snap.ID}); client.StatusOf(err) != 422 {
		t.Fatalf("restoring another sandbox's snapshot must be 422, got %v", err)
	}
	if err := c.DeleteSnapshot(ctx(t), snap.ID); err != nil {
		t.Fatal(err)
	}
}

func TestAuthScopesSelectorsAndTCP(t *testing.T) {
	e := newEnv(t)
	admin := e.local
	anon, _ := client.New(e.tcpURL, "")
	if err := anon.Health(ctx(t)); err != nil {
		t.Fatal("health must not need auth")
	}
	if _, err := anon.Info(ctx(t)); client.StatusOf(err) != 401 {
		t.Fatalf("anonymous TCP must be 401, got %v", err)
	}
	bad, _ := client.New(e.tcpURL, "tpc_nope_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx")
	if _, err := bad.Info(ctx(t)); client.StatusOf(err) != 401 {
		t.Fatalf("bad token must be 401, got %v", err)
	}
	ro, err := admin.CreateKey(ctx(t), types.CreateKeyRequest{Name: "ro", Scopes: []string{"sandbox:read"}})
	if err != nil || !strings.HasPrefix(ro.Token, "tpc_") {
		t.Fatalf("create key %+v %v", ro, err)
	}
	roc, _ := client.New(e.tcpURL, ro.Token)
	if _, err := roc.ListSandboxes(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := roc.CreateSandbox(ctx(t), types.CreateSandboxRequest{Image: e.linuxRef}); client.StatusOf(err) != 403 {
		t.Fatalf("read-only key must not create: %v", err)
	}

	// Admin-owned sandbox, invisible to a restricted key.
	adminSb := e.linux(t, admin, nil)
	agent, err := admin.CreateKey(ctx(t), types.CreateKeyRequest{Name: "agent-7", Scopes: []string{"sandbox:read", "sandbox:write", "sandbox:exec", "key:admin"},
		Selector: map[string]string{"owner": "agent-7"}})
	if err != nil {
		t.Fatal(err)
	}
	ac, _ := client.New(e.tcpURL, agent.Token)
	mine := e.linux(t, ac, nil)
	if mine.Labels["owner"] != "agent-7" {
		t.Fatalf("selector label not enforced: %v", mine.Labels)
	}
	if _, err := ac.GetSandbox(ctx(t), adminSb.ID); client.StatusOf(err) != 404 {
		t.Fatalf("restricted key must not see other sandboxes: %v", err)
	}
	if _, err := ac.Exec(ctx(t), adminSb.ID, types.ExecRequest{Command: "id"}); client.StatusOf(err) != 404 {
		t.Fatalf("restricted key must not exec elsewhere: %v", err)
	}
	if list, _ := ac.ListSandboxes(ctx(t)); len(list) != 1 || list[0].ID != mine.ID {
		t.Fatalf("restricted list %+v", list)
	}
	if _, err := ac.CreateSandbox(ctx(t), types.CreateSandboxRequest{Image: e.linuxRef, Labels: map[string]string{"owner": "someone-else"}}); client.StatusOf(err) != 403 {
		t.Fatalf("foreign owner label must be refused: %v", err)
	}
	if _, err := ac.CreateKey(ctx(t), types.CreateKeyRequest{Scopes: []string{"admin"}}); client.StatusOf(err) != 403 {
		t.Fatalf("escalation must be refused: %v", err)
	}
	if _, err := ac.CreateKey(ctx(t), types.CreateKeyRequest{Scopes: []string{"sandbox:read"}}); client.StatusOf(err) != 403 {
		t.Fatalf("dropping the selector must be refused: %v", err)
	}
	if err := admin.RevokeKey(ctx(t), agent.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ac.ListSandboxes(ctx(t)); client.StatusOf(err) != 401 {
		t.Fatalf("revoked key must be 401: %v", err)
	}
	if _, err := roc.Capacity(ctx(t)); client.StatusOf(err) != 403 {
		t.Fatalf("capacity needs node:read: %v", err)
	}
}

func TestMacOSCapacityQueueIdempotencyKillSwitch(t *testing.T) {
	e := newEnv(t)
	c := e.local
	mac := types.CreateSandboxRequest{Image: e.macRef, Network: types.Network{Profile: "isolated"}}
	for i := 0; i < 2; i++ {
		if _, err := c.CreateSandbox(ctx(t), mac, client.Wait("running")); err != nil {
			t.Fatal(err)
		}
	}
	_, err := c.CreateSandbox(ctx(t), mac)
	var apiErr *client.Error
	if !client.IsType(err, "capacity/macos-slots-exhausted") || client.StatusOf(err) != 429 {
		t.Fatalf("third macOS VM: %v", err)
	}
	if ok := asErr(err, &apiErr); !ok || apiErr.RetryAfter == 0 || apiErr.Slots == nil || apiErr.Slots.Used != 2 {
		t.Fatalf("problem payload %+v", apiErr)
	}
	q := mac
	q.Scheduling.OnCapacity = "queue"
	queued, err := c.CreateSandbox(ctx(t), q)
	if err != nil || queued.State != "queued" || queued.QueuePosition != 1 {
		t.Fatalf("queued %+v %v", queued, err)
	}
	if capy, _ := c.Capacity(ctx(t)); capy.MacOSSlots.Used != 2 || capy.MacOSSlots.Queued != 1 {
		t.Fatalf("capacity %+v", capy.MacOSSlots)
	}

	// Idempotency: same key + body -> same sandbox; same key + other body -> 422.
	lin := types.CreateSandboxRequest{Image: e.linuxRef, Network: types.Network{Profile: "isolated"}}
	a, err := c.CreateSandbox(ctx(t), lin, client.IdempotencyKey("req-1"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := c.CreateSandbox(ctx(t), lin, client.IdempotencyKey("req-1"))
	if err != nil || b.ID != a.ID {
		t.Fatalf("idempotent replay returned %s vs %s (%v)", b.ID, a.ID, err)
	}
	lin.Name = "different"
	if _, err := c.CreateSandbox(ctx(t), lin, client.IdempotencyKey("req-1")); client.StatusOf(err) != 422 {
		t.Fatalf("key reuse with another body must be 422: %v", err)
	}

	// Kill switch: freeze stops admissions; release re-arms.
	ks, err := c.EngageKillSwitch(ctx(t), "freeze")
	if err != nil || !ks.Engaged || len(ks.Affected) < 2 {
		t.Fatalf("engage %+v %v", ks, err)
	}
	if _, err := c.CreateSandbox(ctx(t), types.CreateSandboxRequest{Image: e.linuxRef, Network: types.Network{Profile: "isolated"}}); client.StatusOf(err) != 503 {
		t.Fatalf("frozen create must be 503: %v", err)
	}
	if err := c.ReleaseKillSwitch(ctx(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateSandbox(ctx(t), types.CreateSandboxRequest{Image: e.linuxRef, Network: types.Network{Profile: "isolated"}}, client.Wait("running")); err != nil {
		t.Fatal(err)
	}
}

func asErr(err error, target **client.Error) bool {
	e, ok := err.(*client.Error)
	if ok {
		*target = e
	}
	return ok
}

func TestDaemonRestartReadoptsAndListenerSafety(t *testing.T) {
	e := newEnv(t)
	sb := e.linux(t, e.local, nil)
	e.stop()
	// A second daemon on the same state must refuse while the first runs; now it is stopped.
	e.start()
	got, err := e.local.GetSandbox(ctx(t), sb.ID)
	if err != nil || got.State != "running" {
		t.Fatalf("after restart: %+v %v", got, err)
	}
	if res, err := e.local.Exec(ctx(t), sb.ID, types.ExecRequest{Cmd: []string{"echo", "adopted"}}); err != nil || res.Stdout != "adopted\n" {
		t.Fatalf("exec after restart %+v %v", res, err)
	}
	if _, err := daemon.New(e.cfg, logging.Discard(), daemon.Options{}); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Fatalf("second daemon must be refused: %v", err)
	}

	for _, bad := range []string{"0.0.0.0:7443", ":7443", "192.0.2.1:7443"} {
		cfg := newConfig(t)
		cfg.Server.Listen = []string{bad}
		d, err := daemon.New(cfg, logging.Discard(), daemon.Options{Configure: fakeHost})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.Listen(); err == nil {
			t.Errorf("listener %s must be refused", bad)
		}
		d.Close()
	}
}

// fileHash streams a (large, sparse) disk image through SHA-256 instead of loading it.
func fileHash(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}
