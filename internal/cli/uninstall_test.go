package cli

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/execx"
)

// testHost is a fake Mac under a temporary directory: a per-user TUPAC setup with a running
// tupacd (pid 111) and one VM (pid 222).
type testHost struct {
	dir                                   string
	cfg                                   config.Config
	u                                     *uninstaller
	out                                   *bytes.Buffer
	run                                   *execx.Fake
	stopped                               []int
	userDir, runtimeDir, dataDir, sysConf string
}

func newTestHost(t *testing.T, opt uninstallOptions) *testHost {
	t.Helper()
	h := &testHost{dir: t.TempDir(), out: &bytes.Buffer{}, run: execx.NewFake()}
	p := func(parts ...string) string { return filepath.Join(append([]string{h.dir}, parts...)...) }
	h.cfg = config.DefaultUser()
	h.cfg.Storage.Root = p("storage")
	h.cfg.Server.RuntimeDir = p("tupac-501")
	h.userDir, h.runtimeDir, h.dataDir = p("home", ".config", "tupac"), h.cfg.Server.RuntimeDir, p("storage", "tupac")
	h.sysConf = p("Library", "Application Support", "TUPAC", "tupac.toml")
	h.cfg.Source = filepath.Join(h.userDir, "tupac.toml")
	for _, f := range []string{
		filepath.Join(h.userDir, "tupac.toml"), filepath.Join(h.userDir, "credentials"),
		filepath.Join(h.runtimeDir, "tupacd.sock"), filepath.Join(h.runtimeDir, "sbx-1", "record.json"),
		filepath.Join(h.dataDir, "state", "tupac.db"),
	} {
		writeFile(t, f, "x")
	}
	h.u = &uninstaller{
		cfg: h.cfg, opt: opt, out: h.out, run: h.run,
		goos: "linux", home: p("home"), userConfigDir: p("home", ".config"), systemConfig: h.sysConf,
		plist: p("LaunchDaemons", "dev.tupac.tupacd.plist"), resolverDir: p("resolver"), appsDir: p("Applications"),
		daemons:    func() []int { return []int{111} },
		stopDaemon: func(pid int) error { h.stopped = append(h.stopped, pid); return nil },
		vms: func() ([]vmProcess, error) {
			if slices.Contains(h.stopped, 222) {
				return nil, nil
			}
			return []vmProcess{{ID: "sbx-1", PID: 222}}, nil
		},
		stopVM: func(v vmProcess) error { h.stopped = append(h.stopped, v.PID); return nil },
	}
	return h
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func exists(p string) bool { _, err := os.Lstat(p); return err == nil }

func TestUninstallStopsEverythingAndKeepsTheData(t *testing.T) {
	h := newTestHost(t, uninstallOptions{yes: true})
	h.u.goos = "darwin"
	h.run.SetResult("security find-generic-password -s dev.tupac.bar -a api-key", execx.Result{})
	h.run.SetResult("security delete-generic-password -s dev.tupac.bar -a api-key", execx.Result{})
	h.run.SetResult("defaults read dev.tupac.bar", execx.Result{ExitCode: 1})
	writeFile(t, filepath.Join(h.dir, "Applications", "TupacBar.app", "Contents", "Info.plist"), "x")

	if err := h.u.Run(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.out)
	}
	if !slices.Equal(h.stopped, []int{111, 222}) {
		t.Errorf("stopped %v, want tupacd 111 then the VM 222", h.stopped)
	}
	for _, gone := range []string{h.userDir, h.runtimeDir} {
		if exists(gone) {
			t.Errorf("%s was not removed", gone)
		}
	}
	if !exists(filepath.Join(h.dataDir, "state", "tupac.db")) {
		t.Error("the data was deleted without --data")
	}
	if !slices.Contains(h.run.Calls, "security delete-generic-password -s dev.tupac.bar -a api-key") {
		t.Errorf("TupacBar's key was not removed: %v", h.run.Calls)
	}
	if slices.Contains(h.run.Calls, "defaults delete dev.tupac.bar") {
		t.Error("deleted TupacBar's settings although it had none")
	}
	out := h.out.String()
	for _, want := range []string{
		"stop tupacd (pid 111)", "stop 1 running VM(s): sbx-1", "the data in " + h.dataDir,
		"`tupac init --storage-root " + h.cfg.Storage.Root + "` uses it again", "rm -rf " + filepath.Join(h.dir, "Applications", "TupacBar.app"),
		"sudo pmset restoredefaults",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Tailscale admin console") {
		t.Error("asked to remove the tailnet machine although its state is kept")
	}
}

func TestUninstallDataDeletesTheStorageAfterConfirmation(t *testing.T) {
	h := newTestHost(t, uninstallOptions{data: true})
	h.u.goos = "darwin"
	h.run.Set("tmutil isexcluded "+h.dataDir, "[Excluded]    "+h.dataDir)
	var asked string
	h.u.confirm = func(q string) bool { asked = q; return true }

	if err := h.u.Run(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.out)
	}
	if !strings.Contains(asked, "cannot be recovered") {
		t.Errorf("question %q does not warn about the data", asked)
	}
	if exists(h.dataDir) {
		t.Error("--data left the data")
	}
	if !exists(h.cfg.Storage.Root) {
		t.Error("--data removed the storage root itself")
	}
	out := h.out.String()
	for _, want := range []string{"delete " + h.dataDir, "sudo tmutil removeexclusion -p " + h.dataDir, `the tailnet machine "tupac"`} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestUninstallChangesNothingWhenNotConfirmedOrDryRun(t *testing.T) {
	for name, opt := range map[string]uninstallOptions{"declined": {data: true}, "dry-run": {data: true, dryRun: true}} {
		h := newTestHost(t, opt)
		h.u.confirm = func(string) bool { return false }
		err := h.u.Run(context.Background())
		if name == "declined" && (err == nil || !strings.Contains(err.Error(), "nothing was changed")) {
			t.Errorf("%s: err = %v", name, err)
		}
		if name == "dry-run" && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(h.stopped) > 0 || !exists(h.userDir) || !exists(h.runtimeDir) || !exists(h.dataDir) {
			t.Errorf("%s changed something: stopped %v\n%s", name, h.stopped, h.out)
		}
		if !strings.Contains(h.out.String(), "delete "+h.dataDir) {
			t.Errorf("%s: the plan does not show the deletion:\n%s", name, h.out)
		}
	}
}

func TestUninstallSystemServiceNeedsRoot(t *testing.T) {
	h := newTestHost(t, uninstallOptions{yes: true})
	writeFile(t, h.u.plist, "<plist/>")
	writeFile(t, h.sysConf, "x")
	tupacResolver := filepath.Join(h.dir, "resolver", "tupac.internal")
	otherResolver := filepath.Join(h.dir, "resolver", "corp.example")
	writeFile(t, tupacResolver, "# written by tupac init: preview URLs resolve via tupacd\nnameserver 127.0.0.1\n")
	writeFile(t, otherResolver, "nameserver 10.0.0.1\n")
	h.cfg.Source = h.sysConf
	h.u.cfg = h.cfg

	if err := h.u.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "sudo tupac uninstall") {
		t.Fatalf("without root: err = %v", err)
	}
	if len(h.stopped) > 0 || !exists(h.u.plist) {
		t.Fatal("changed something without root")
	}

	h.u.root = true
	h.run.SetResult("launchctl bootout system/dev.tupac.tupacd", execx.Result{})
	if err := h.u.Run(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.out)
	}
	if !slices.Contains(h.run.Calls, "launchctl bootout system/dev.tupac.tupacd") {
		t.Errorf("the LaunchDaemon was not booted out: %v", h.run.Calls)
	}
	for _, gone := range []string{h.u.plist, filepath.Dir(h.sysConf), tupacResolver} {
		if exists(gone) {
			t.Errorf("%s was not removed", gone)
		}
	}
	if !exists(otherResolver) {
		t.Error("removed a resolver file that tupac did not write")
	}
}

func TestUninstallWithTheStorageVolumeGone(t *testing.T) {
	h := newTestHost(t, uninstallOptions{data: true, yes: true})
	h.cfg.Storage.Root = "/Volumes/TupacUninstallTestMissing"
	h.u.cfg = h.cfg
	if err := h.u.Run(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, h.out)
	}
	out := h.out.String()
	if !strings.Contains(out, "is not mounted") || !strings.Contains(out, "nothing to delete there") {
		t.Errorf("output does not explain the missing volume:\n%s", out)
	}
	if !slices.Equal(h.stopped, []int{111, 222}) || exists(h.userDir) {
		t.Errorf("did not stop and clean up without the volume: stopped %v\n%s", h.stopped, out)
	}
}

func TestRemoveRuntimeDirKeepsForeignFiles(t *testing.T) {
	shared := filepath.Join(t.TempDir(), "run")
	for _, f := range []string{"tupacd.sock", "tupacd.pid", "sbx-1/spec.json", "sbx-2/record.json", "other.sock", "otherdir/file"} {
		writeFile(t, filepath.Join(shared, f), "x")
	}
	if err := removeRuntimeDir(shared); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"tupacd.sock", "tupacd.pid", "sbx-1", "sbx-2"} {
		if exists(filepath.Join(shared, f)) {
			t.Errorf("%s was kept", f)
		}
	}
	for _, f := range []string{"other.sock", "otherdir/file"} {
		if !exists(filepath.Join(shared, f)) {
			t.Errorf("%s (not TUPAC's) was removed", f)
		}
	}

	own := filepath.Join(t.TempDir(), "tupac-501")
	writeFile(t, filepath.Join(own, "anything"), "x")
	if err := removeRuntimeDir(own); err != nil || exists(own) {
		t.Errorf("tupac-named runtime dir: err %v, exists %v", err, exists(own))
	}
}

func TestDaemonPIDsFindsTupacdWithoutTheStorageVolume(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultUser()
	cfg.Server.RuntimeDir = filepath.Join(dir, "run")
	cfg.Storage.Root = filepath.Join(dir, "gone")

	// A stale PID file naming another program is ignored.
	writeFile(t, cfg.DaemonPIDFile(), "1\n")
	if pids := daemonPIDs(cfg); len(pids) != 0 {
		t.Fatalf("daemonPIDs = %v with no tupacd running", pids)
	}

	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep binary")
	}
	b, err := os.ReadFile(sleep)
	if err != nil {
		t.Skip(err)
	}
	fake := filepath.Join(dir, "tupacd")
	if err := os.WriteFile(fake, b, 0o755); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(fake, "60")
	if err := c.Start(); err != nil {
		t.Skip("cannot run a copy of sleep:", err)
	}
	done := make(chan struct{})
	go func() { _ = c.Wait(); close(done) }()
	t.Cleanup(func() { _ = c.Process.Kill(); <-done })
	pid := c.Process.Pid

	for deadline := time.Now().Add(5 * time.Second); !isDaemon(pid); time.Sleep(20 * time.Millisecond) {
		select {
		case <-done:
			t.Skip("a copy of sleep named tupacd does not run here")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the fake tupacd does not show up as tupacd")
		}
	}
	// Found by the process list when no file names it (an older tupacd, the volume erased).
	if pids := daemonPIDs(cfg); !slices.Contains(pids, pid) {
		t.Fatalf("daemonPIDs = %v, want %d from the process list", pids, pid)
	}
	writeFile(t, cfg.DaemonPIDFile(), strconv.Itoa(pid)+"\n")
	if pids := daemonPIDs(cfg); len(pids) == 0 || pids[0] != pid {
		t.Fatalf("daemonPIDs = %v, want %d from the PID file first", pids, pid)
	}
	if err := stopDaemon(pid, 5*time.Second, true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the fake tupacd is still running")
	}
}
