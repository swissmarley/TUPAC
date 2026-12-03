package doctor

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/execx"
	"github.com/swissmarley/tupac/internal/platform"
)

const pmsetDefaults = `System-wide power settings:
Currently in use:
AC Power:
 Sleep On Power Button 1
 autorestart          0
 powernap             1
 networkoversleep     0
 disksleep            10
 sleep                1 (sleep prevented by sharingd)
 displaysleep         10
 womp                 1
`

const diskutilInternal = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>BusProtocol</key><string>Apple Fabric</string>
<key>Internal</key><true/>
<key>DeviceLocation</key><string>Internal</string>
</dict></plist>`

const diskutilExternal = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>BusProtocol</key><string>USB</string>
<key>Internal</key><false/>
</dict></plist>`

func macDoctor(t *testing.T, fake *execx.Fake, root string) *Doctor {
	cfg := config.Default()
	cfg.Storage.Root = root
	cfg.Storage.MinFree = 25 * config.GiB
	vmmPath := filepath.Join(t.TempDir(), "tupac-vmm")
	os.WriteFile(vmmPath, []byte("#!/bin/sh\n"), 0o755)
	return &Doctor{
		Cfg: cfg, Run: fake, Goos: "darwin", VMMPath: vmmPath,
		Host: func() (platform.HostInfo, error) {
			return platform.HostInfo{OS: "darwin", OSVersion: "15.5", Arch: "arm64", AppleSilicon: true, Model: "Macmini9,1",
				CPUBrand: "Apple M1", CPUs: 8, PerfCores: 4, EffCores: 4, MemoryBytes: 16 << 30}, nil
		},
		StatFS: func(string) (platform.FSInfo, error) {
			return platform.FSInfo{Type: "apfs", MountPoint: "/Volumes/TupacData", Total: 2000e9, Avail: 1500e9}, nil
		},
		Probe:       func(string) error { return nil },
		Getenv:      func(string) string { return "" },
		GuestAssets: func() error { return nil },
	}
}

func byID(rep Report) map[string]Result {
	m := map[string]Result{}
	for _, r := range rep.Results {
		m[r.ID] = r
	}
	return m
}

func TestDoctorReferenceHostNeedsTuning(t *testing.T) {
	fake := execx.NewFake()
	vmmProbe := `{"vzSupported": true, "maxCPU": 8, "maxMemory": 17179869184, "rosetta": "installed"}`
	d := macDoctor(t, fake, t.TempDir())
	fake.Set(d.VMMPath+" probe", vmmProbe)
	fake.SetResult("codesign -d --entitlements - --xml "+d.VMMPath, execx.Result{Stdout: "<plist><dict><key>com.apple.security.virtualization</key><true/></dict></plist>"})
	fake.Set("pgrep -f com.apple.Virtualization.VirtualMachine", "")
	fake.Set("pmset -g custom", pmsetDefaults)
	fake.Set("fdesetup status", "FileVault is On.\n")
	fake.Set("diskutil info -plist /Volumes/TupacData", diskutilInternal)
	fake.Set("mdutil -s /Volumes/TupacData", "/Volumes/TupacData:\n\tIndexing enabled. \n")
	fake.Set("tmutil isexcluded "+filepath.Join(d.Cfg.Storage.Root, "tupac"), "[Included]    /x\n")
	fake.Set("stat -f %Su /dev/console", "admin\n")
	fake.Set("defaults read /Users/admin/Library/Preferences/MobileMeAccounts.plist Accounts", "(\n {\n AccountID = \"me@icloud.com\";\n }\n)\n")
	fake.SetResult("defaults read /Library/Preferences/com.apple.SoftwareUpdate AutomaticallyInstallMacOSUpdates", execx.Result{Stdout: "1\n"})

	rep := d.Check(context.Background())
	m := byID(rep)
	expect := map[string]Status{
		"hardware.arch": OK, "hardware.memory": OK, "hardware.nested": OK, "os.version": OK, "os.autoupdate": Warn,
		"vz.probe": OK, "vz.signature": OK, "vz.foreign": OK, "storage.root": OK, "storage.clone": OK, "storage.free": OK,
		"storage.external": Warn, "storage.spotlight": Warn, "storage.timemachine": Warn, "power.pmset": Warn,
		"availability.filevault": Warn, "accounts.icloud": Warn, "network.tailscale": Warn, "config.listen": OK, "guest.assets": OK,
	}
	for id, want := range expect {
		if got := m[id].Status; got != want {
			t.Errorf("%s: status %s, want %s (%s)", id, got, want, m[id].Detail)
		}
	}
	pm := m["power.pmset"]
	fix := strings.Join(pm.Fix, " ")
	for _, part := range []string{"sleep 0", "disksleep 0", "autorestart 1", "powernap 0"} {
		if !strings.Contains(fix, part) {
			t.Errorf("pmset fix %q lacks %q", fix, part)
		}
	}
	if strings.Contains(fix, "womp") {
		t.Errorf("womp is already 1 and must not be in the fix: %q", fix)
	}
	if !pm.Sudo {
		t.Error("pmset fix requires sudo")
	}
	if len(rep.Fixable()) != 3 { // pmset, mdutil, tmutil
		t.Errorf("fixable = %d", len(rep.Fixable()))
	}
	if rep.Failed() {
		t.Error("no check should fail on a healthy (untuned) host")
	}
	var buf bytes.Buffer
	Print(&buf, rep)
	if !strings.Contains(buf.String(), "fix: sudo pmset -a") || !strings.Contains(buf.String(), "warnings") {
		t.Errorf("printed report:\n%s", buf.String())
	}
}

func TestDoctorFailures(t *testing.T) {
	fake := execx.NewFake()
	d := macDoctor(t, fake, t.TempDir())
	d.Host = func() (platform.HostInfo, error) {
		return platform.HostInfo{OSVersion: "14.6", Arch: "arm64", AppleSilicon: true, InVM: true, MemoryBytes: 8 << 30}, nil
	}
	d.StatFS = func(string) (platform.FSInfo, error) {
		return platform.FSInfo{Type: "hfs", MountPoint: "/Volumes/Old", Total: 100e9, Avail: 10e9}, nil
	}
	d.Cfg.Server.Listen = []string{"0.0.0.0:7443"}
	os.Remove(d.VMMPath)
	m := byID(d.Check(context.Background()))
	for _, id := range []string{"hardware.nested", "os.version", "vz.probe", "storage.root", "storage.free", "config.listen"} {
		if m[id].Status != Fail {
			t.Errorf("%s: want fail, got %s (%s)", id, m[id].Status, m[id].Detail)
		}
	}
	if m["hardware.memory"].Status != Warn {
		t.Errorf("8 GiB host should warn")
	}
	if m["vz.signature"].Status != Skip {
		t.Errorf("signature check should be skipped without tupac-vmm")
	}
}

func TestDoctorExternalAndMissingRoot(t *testing.T) {
	fake := execx.NewFake()
	d := macDoctor(t, fake, t.TempDir())
	fake.Set("diskutil info -plist /Volumes/TupacData", diskutilExternal)
	if r := byID(d.Check(context.Background()))["storage.external"]; r.Status != OK || !strings.Contains(r.Detail, "USB") {
		t.Errorf("external: %+v", r)
	}
	d.Cfg.Storage.Root = "/nonexistent/tupac-root"
	if r := byID(d.Check(context.Background()))["storage.root"]; r.Status != Fail {
		t.Errorf("missing root: %+v", r)
	}
}

func TestParsePmset(t *testing.T) {
	v := parsePmset("Battery Power:\n sleep 1\nAC Power:\n sleep 0\n womp 1\n")
	if v["sleep"] != "0" || v["womp"] != "1" {
		t.Fatalf("%v", v)
	}
}

func TestNetworkChecksFollowModes(t *testing.T) {
	root := t.TempDir()
	d := macDoctor(t, execx.NewFake(), root)
	res := byID(Report{Results: d.checkNetwork(context.Background())})
	if r := res["network.tailscale"]; r.Status != Warn || !strings.Contains(r.Hint, "--tailscale-authkey") {
		t.Fatalf("tsnet without state: %+v", r)
	}
	if r := res["network.egress"]; r.Status != OK {
		t.Fatalf("netstack egress: %+v", r)
	}
	stateDir := filepath.Join(root, "tupac", "state", "tsnet")
	os.MkdirAll(stateDir, 0o700)
	os.WriteFile(filepath.Join(stateDir, "tailscaled.state"), []byte("{}"), 0o600)
	d.Cfg.Network.Mode = "nat"
	d.Cfg.Preview.Mode = "acme"
	res = byID(Report{Results: d.checkNetwork(context.Background())})
	if res["network.tailscale"].Status != OK || res["network.egress"].Status != Warn || res["network.preview"].Status != Fail {
		t.Fatalf("modes: %+v", res)
	}
	d.Getenv = func(k string) string {
		if k == "CLOUDFLARE_API_TOKEN" {
			return "x"
		}
		return ""
	}
	d.Cfg.Tailscale.Mode = "off"
	d.Cfg.Preview.Mode = "tailnet-path"
	res = byID(Report{Results: d.checkNetwork(context.Background())})
	if res["network.preview"].Status != Fail || res["network.tailscale"].Status != Info {
		t.Fatalf("tailnet-path without tailscale: %+v", res)
	}
}
