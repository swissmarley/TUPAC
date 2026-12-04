package vz

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/internal/vmm"
)

func writeAt(t *testing.T, path, content string, mod time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestPostMortemReport(t *testing.T) {
	since := time.Now().Add(-10 * time.Minute)
	root := t.TempDir()
	logs := filepath.Join(root, "private", "var", "log")
	writeAt(t, filepath.Join(logs, "com.apple.xpc.launchd", "launchd.log"), strings.Join([]string{
		"2026-12-04 15:51:02 (system) <Notice>: Userspace boot started",
		"2026-12-04 15:51:40 (system/dev.tupac.agent) <Notice>: exited due to SIGTERM",
		"2026-12-04 15:52:10 (system/dev.tupac.agent) <Notice>: Service spawned",
		"2026-12-04 15:52:31 (system) <Notice>: Will be calling reboot(2) with flags: 0x0",
		"2026-12-04 15:52:31 (system) <Notice>: unrelated line",
	}, "\n"), time.Now().Add(-2*time.Minute))
	writeAt(t, filepath.Join(logs, "tupac-agent.log"), "agent serving\nsignal received; exiting\n", time.Now().Add(-3*time.Minute))
	reports := filepath.Join(root, "Library", "Logs", "DiagnosticReports")
	writeAt(t, filepath.Join(reports, "old.panic"), "x", since.Add(-time.Hour))
	writeAt(t, filepath.Join(reports, "shutdown_stall_2026-12-04-155231.shutdownStall"), "x", time.Now().Add(-2*time.Minute))

	r := postMortemReport(root, since)
	for _, want := range []string{
		"launchd log: written during this boot", "agent log: written during this boot",
		"Userspace boot started", "Service spawned", "reboot(2)", "signal received; exiting", "shutdown_stall_",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("report lacks %q:\n%s", want, r)
		}
	}
	for _, unwanted := range []string{"exited due to", "unrelated line", "old.panic", "did not get as far"} {
		if strings.Contains(r, unwanted) {
			t.Errorf("report contains %q:\n%s", unwanted, r)
		}
	}

	// Logs untouched since before the boot: the guest never reached its services.
	stale := t.TempDir()
	writeAt(t, filepath.Join(stale, "private", "var", "log", "com.apple.xpc.launchd", "launchd.log"), "old\n", since.Add(-time.Hour))
	if r := postMortemReport(stale, since); !strings.Contains(r, "did not get as far as starting its services") ||
		!strings.Contains(r, "before this boot") || !strings.Contains(r, "agent log: missing") {
		t.Errorf("stale disk report:\n%s", r)
	}
}

func TestParseAttach(t *testing.T) {
	out := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>system-entities</key><array>
<dict><key>content-hint</key><string>GUID_partition_scheme</string><key>dev-entry</key><string>/dev/disk4</string></dict>
<dict><key>content-hint</key><string>Apple_APFS</string><key>dev-entry</key><string>/dev/disk4s2</string></dict>
<dict><key>dev-entry</key><string>/dev/disk5</string></dict>
<dict><key>dev-entry</key><string>/dev/disk5s1</string><key>mount-point</key><string>/tmp/pm/dmg.AbC</string></dict>
<dict><key>dev-entry</key><string>/dev/disk5s2</string><key>mount-point</key><string>/tmp/pm/dmg.XyZ</string></dict>
</array></dict></plist>`)
	devs, mounts := parseAttach(out)
	if strings.Join(devs, ",") != "/dev/disk4,/dev/disk5" {
		t.Errorf("devs = %v", devs)
	}
	if strings.Join(mounts, ",") != "/tmp/pm/dmg.AbC,/tmp/pm/dmg.XyZ" {
		t.Errorf("mounts = %v", mounts)
	}
}

// The guest disk is read only for a macOS sandbox that never ran and was not made from a
// snapshot: any other disk may hold what a workload wrote.
func TestGuestReportOnlyForFreshMacOSSandboxes(t *testing.T) {
	var calls []string
	old := postMortem
	postMortem = func(_ context.Context, disk string, _ time.Time) string {
		calls = append(calls, disk)
		return "POSTMORTEM"
	}
	t.Cleanup(func() { postMortem = old })

	d := &Driver{GuestOS: sandbox.MacOS, RuntimeDir: t.TempDir(), Storage: storage.NewManager(t.TempDir()), BootTimeout: time.Minute}
	rec := vmm.Record{SpawnedAt: time.Now()}
	fresh := &sandbox.Sandbox{ID: "sbx-fresh"}
	if r := d.guestReport(fresh, rec); !strings.Contains(r, "POSTMORTEM") || !strings.Contains(r, "other macOS VMs running: none") {
		t.Fatalf("fresh macOS sandbox: %q", r)
	}
	if len(calls) != 1 || !strings.HasSuffix(calls[0], filepath.Join("sbx-fresh", "disk.img")) {
		t.Fatalf("post-mortem calls: %v", calls)
	}
	ran := &sandbox.Sandbox{ID: "sbx-ran", ObservedGen: 1}
	fromSnap := &sandbox.Sandbox{ID: "sbx-snap", Spec: sandbox.Spec{Source: &sandbox.Source{Snapshot: "snap-1"}}}
	for _, sb := range []*sandbox.Sandbox{ran, fromSnap} {
		if r := d.guestReport(sb, rec); r != "" {
			t.Errorf("%s: report %q, want none", sb.ID, r)
		}
	}
	linux := &Driver{GuestOS: sandbox.Linux, RuntimeDir: d.RuntimeDir, Storage: d.Storage}
	if r := linux.guestReport(fresh, rec); r != "" {
		t.Errorf("linux: report %q, want none", r)
	}
	if len(calls) != 1 {
		t.Fatalf("the disk was attached for a sandbox that must not be: %v", calls)
	}
}
