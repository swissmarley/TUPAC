// Package doctor implements `tupac doctor`: host readiness diagnostics for running TUPAC
// 24/7 on an Apple Silicon Mac (RFC 0001 §11.1), with optional safe fixers.
package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"

	"howett.net/plist"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/execx"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/storage"
)

// Status of a check.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn"
	Fail Status = "fail"
	Info Status = "info"
	Skip Status = "skip"
)

// Result is the outcome of one check.
type Result struct {
	ID     string   `json:"id"`
	Area   string   `json:"area"`
	Title  string   `json:"title"`
	Status Status   `json:"status"`
	Detail string   `json:"detail,omitempty"`
	Hint   string   `json:"hint,omitempty"`
	Fix    []string `json:"fix,omitempty"` // command that fixes the issue (run by --fix)
	Sudo   bool     `json:"sudo,omitempty"`
}

// Report is the full diagnostic output.
type Report struct {
	Host    platform.HostInfo `json:"host"`
	Results []Result          `json:"results"`
}

// Failed reports whether any check failed.
func (r Report) Failed() bool {
	for _, x := range r.Results {
		if x.Status == Fail {
			return true
		}
	}
	return false
}

// Counts returns the number of results per status.
func (r Report) Counts() map[Status]int {
	m := map[Status]int{}
	for _, x := range r.Results {
		m[x.Status]++
	}
	return m
}

// Doctor runs checks. All host interaction goes through injectable fields for testing.
type Doctor struct {
	Cfg     config.Config
	Run     execx.Runner
	Host    func() (platform.HostInfo, error)
	StatFS  func(string) (platform.FSInfo, error)
	Probe   func(dir string) error // CoW clone probe
	VMMPath string
	Goos    string
	Getenv  func(string) string
	// GuestAssets reports whether Linux guest assets are installed.
	GuestAssets func() error
}

// New returns a Doctor wired to the real host.
func New(cfg config.Config, vmmPath string, guestAssets func() error) *Doctor {
	return &Doctor{
		Cfg: cfg, Run: execx.OS{}, Host: platform.Host, StatFS: platform.StatFS, Probe: storage.ProbeClone,
		VMMPath: vmmPath, Goos: currentGOOS, Getenv: os.Getenv, GuestAssets: guestAssets,
	}
}

func (d *Doctor) run(ctx context.Context, name string, args ...string) (execx.Result, bool) {
	r, err := d.Run.Run(ctx, name, args...)
	return r, err == nil
}

// Check runs every check.
func (d *Doctor) Check(ctx context.Context) Report {
	h, _ := d.Host()
	rep := Report{Host: h}
	add := func(rs ...Result) { rep.Results = append(rep.Results, rs...) }
	add(d.checkHardware(h)...)
	if d.Goos != "darwin" {
		add(Result{ID: "os.platform", Area: "os", Title: "Operating system", Status: Fail,
			Detail: d.Goos + ": TUPAC hosts must run macOS on Apple Silicon", Hint: "development on Linux is supported with the fake VMM only"})
		add(d.checkStorage(ctx)...)
		add(d.checkConfig()...)
		return rep
	}
	add(d.checkOS(ctx, h)...)
	add(d.checkVirtualization(ctx)...)
	add(d.checkStorage(ctx)...)
	add(d.checkPower(ctx)...)
	add(d.checkAvailability(ctx)...)
	add(d.checkService(ctx)...)
	add(d.checkNetwork(ctx)...)
	add(d.checkAccounts(ctx)...)
	add(d.checkConfig()...)
	add(d.checkGuest()...)
	return rep
}

func (d *Doctor) checkHardware(h platform.HostInfo) []Result {
	var out []Result
	arch := Result{ID: "hardware.arch", Area: "hardware", Title: "Apple Silicon"}
	switch {
	case h.AppleSilicon:
		arch.Status, arch.Detail = OK, fmt.Sprintf("%s (%s), %d cores (%dP+%dE)", h.CPUBrand, h.Model, h.CPUs, h.PerfCores, h.EffCores)
	default:
		arch.Status, arch.Detail = Fail, "not an Apple Silicon Mac ("+h.Arch+")"
	}
	out = append(out, arch)

	mem := Result{ID: "hardware.memory", Area: "hardware", Title: "Unified memory"}
	gib := float64(h.MemoryBytes) / (1 << 30)
	reserve := d.Cfg.EffectiveMemoryReserve(h.MemoryBytes)
	budget := float64(h.MemoryBytes-reserve) / (1 << 30)
	mem.Detail = fmt.Sprintf("%.0f GiB total, %.1f GiB schedulable for guests (reserve %.1f GiB)", gib, budget, float64(reserve)/(1<<30))
	switch {
	case h.MemoryBytes == 0:
		mem.Status = Warn
	case gib < 16:
		mem.Status, mem.Hint = Warn, "under 16 GiB only one macOS VM or a few Linux microVMs fit comfortably"
	default:
		mem.Status = OK
	}
	out = append(out, mem)

	nested := Result{ID: "hardware.nested", Area: "hardware", Title: "Bare metal (not nested)", Status: OK, Detail: "running on bare metal"}
	if h.InVM {
		nested.Status, nested.Detail = Fail, "this host is itself a virtual machine"
		nested.Hint = "macOS guests cannot run nested; Linux guests need M3+ with nested virtualization"
	}
	out = append(out, nested)
	return out
}

func (d *Doctor) checkOS(ctx context.Context, h platform.HostInfo) []Result {
	r := Result{ID: "os.version", Area: "os", Title: "macOS version"}
	major, _ := strconv.Atoi(strings.SplitN(h.OSVersion, ".", 2)[0])
	switch {
	case major >= 26:
		r.Status, r.Detail = OK, "macOS "+h.OSVersion+" (macOS 26 features available: apple/container, ASIF)"
	case major >= 15:
		r.Status, r.Detail = OK, "macOS "+h.OSVersion
	default:
		r.Status, r.Detail, r.Hint = Fail, "macOS "+h.OSVersion, "TUPAC requires macOS 15 or later"
	}
	out := []Result{r}

	au := Result{ID: "os.autoupdate", Area: "os", Title: "Automatic macOS update installs"}
	if res, ok := d.run(ctx, "defaults", "read", "/Library/Preferences/com.apple.SoftwareUpdate", "AutomaticallyInstallMacOSUpdates"); ok && strings.TrimSpace(res.Stdout) == "1" && res.ExitCode == 0 {
		au.Status, au.Detail = Warn, "enabled: macOS may reboot unattended and interrupt sandboxes"
		au.Hint = "System Settings > General > Software Update > Automatic Updates: disable \"Install macOS updates\""
	} else {
		au.Status, au.Detail = OK, "macOS updates are not installed automatically"
	}
	return append(out, au)
}

func (d *Doctor) checkVirtualization(ctx context.Context) []Result {
	var out []Result
	probe := Result{ID: "vz.probe", Area: "virtualization", Title: "Virtualization.framework"}
	sig := Result{ID: "vz.signature", Area: "virtualization", Title: "tupac-vmm entitlement"}
	if _, err := os.Stat(d.VMMPath); err != nil {
		probe.Status, probe.Detail = Fail, "tupac-vmm not found at "+d.VMMPath
		probe.Hint = "build it with `make vmm` (swift build) and install next to the tupac binary"
		sig.Status, sig.Detail = Skip, "tupac-vmm missing"
		return append(out, probe, sig)
	}
	res, ok := d.run(ctx, d.VMMPath, "probe")
	var p struct {
		VZSupported bool   `json:"vzSupported"`
		MaxCPU      int    `json:"maxCPU"`
		MaxMemory   uint64 `json:"maxMemory"`
		Rosetta     string `json:"rosetta"`
	}
	switch {
	case !ok:
		probe.Status, probe.Detail = Fail, "tupac-vmm probe could not run"
	case json.Unmarshal([]byte(res.Stdout), &p) != nil:
		probe.Status, probe.Detail = Fail, "unexpected probe output: "+strings.TrimSpace(res.Stdout+res.Stderr)
	case !p.VZSupported:
		probe.Status, probe.Detail = Fail, "Virtualization.framework reports VMs are not supported on this host"
	default:
		probe.Status = OK
		probe.Detail = fmt.Sprintf("supported (max %d vCPU, %.0f GiB per VM; Rosetta for Linux: %s)", p.MaxCPU, float64(p.MaxMemory)/(1<<30), p.Rosetta)
	}
	out = append(out, probe)

	if res, ok := d.run(ctx, "codesign", "-d", "--entitlements", "-", "--xml", d.VMMPath); ok && res.ExitCode == 0 &&
		strings.Contains(res.Stdout+res.Stderr, "com.apple.security.virtualization") {
		sig.Status, sig.Detail = OK, "signed with com.apple.security.virtualization"
	} else {
		sig.Status, sig.Detail = Fail, "missing com.apple.security.virtualization entitlement"
		sig.Fix = []string{"codesign", "--sign", "-", "--force", "--entitlements", "swift/Entitlements/tupac-vmm.entitlements", d.VMMPath}
	}
	out = append(out, sig)

	fv := Result{ID: "vz.foreign", Area: "virtualization", Title: "Other VMs on this host"}
	if res, ok := d.run(ctx, "pgrep", "-f", "com.apple.Virtualization.VirtualMachine"); ok {
		n := 0
		for _, l := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
			if strings.TrimSpace(l) != "" {
				n++
			}
		}
		if n == 0 {
			fv.Status, fv.Detail = OK, "no Virtualization.framework VMs running"
		} else {
			fv.Status = Info
			fv.Detail = fmt.Sprintf("%d Virtualization.framework VM process(es) running (TUPAC's own included)", n)
			fv.Hint = "macOS VMs started by Tart, UTM, etc. count against Apple's limit of 2 per host"
		}
	} else {
		fv.Status, fv.Detail = Skip, "pgrep unavailable"
	}
	return append(out, fv)
}

func (d *Doctor) checkStorage(ctx context.Context) []Result {
	root := d.Cfg.Storage.Root
	r := Result{ID: "storage.root", Area: "storage", Title: "Storage root"}
	fi, err := os.Stat(root)
	if err != nil {
		r.Status, r.Detail = Fail, root+" does not exist"
		r.Hint = "attach the external volume or run `tupac init --storage-root <path>`"
		return []Result{r}
	}
	if !fi.IsDir() {
		r.Status, r.Detail = Fail, root+" is not a directory"
		return []Result{r}
	}
	fs, err := d.StatFS(root)
	if err != nil {
		r.Status, r.Detail = Fail, err.Error()
		return []Result{r}
	}
	out := []Result{}
	if fs.Type == "apfs" {
		r.Status, r.Detail = OK, fmt.Sprintf("%s on APFS volume %s", root, fs.MountPoint)
	} else if d.Goos != "darwin" {
		r.Status, r.Detail = Warn, fmt.Sprintf("%s is on %s (development host)", root, fs.Type)
	} else {
		r.Status, r.Detail, r.Hint = Fail, fmt.Sprintf("%s is on %s, not APFS", root, fs.Type), "copy-on-write clones require an APFS volume"
	}
	out = append(out, r)

	clone := Result{ID: "storage.clone", Area: "storage", Title: "Copy-on-write clones"}
	if err := d.Probe(root); err != nil {
		clone.Status, clone.Detail = Fail, "clone probe failed: "+err.Error()
		if d.Goos != "darwin" {
			clone.Status = Warn
			clone.Hint = "set storage.allow_copy_fallback = true for development"
		}
	} else {
		clone.Status, clone.Detail = OK, "clonefile works on "+root
	}
	out = append(out, clone)

	free := Result{ID: "storage.free", Area: "storage", Title: "Free space"}
	min := uint64(d.Cfg.Storage.MinFree)
	free.Detail = fmt.Sprintf("%s free of %s (safety floor %s)", config.ByteSize(fs.Avail).Human(), config.ByteSize(fs.Total).Human(), config.ByteSize(min).Human())
	switch {
	case fs.Avail < min:
		free.Status, free.Hint = Fail, "below storage.min_free: new sandboxes will be refused (HTTP 507)"
	case fs.Avail < min+80*uint64(config.GiB):
		free.Status, free.Hint = Warn, "room for little more than one macOS base image (~25-30 GB) plus Xcode (~40-60 GB)"
	default:
		free.Status = OK
	}
	out = append(out, free)
	if d.Goos != "darwin" {
		return out
	}

	mount := fs.MountPoint
	ext := Result{ID: "storage.external", Area: "storage", Title: "External SSD"}
	if res, ok := d.run(ctx, "diskutil", "info", "-plist", mount); ok && res.ExitCode == 0 {
		var info struct {
			Internal       bool   `plist:"Internal"`
			BusProtocol    string `plist:"BusProtocol"`
			DeviceLocation string `plist:"DeviceLocation"`
		}
		if _, err := plist.Unmarshal([]byte(res.Stdout), &info); err == nil {
			if info.Internal {
				ext.Status, ext.Detail = Warn, "storage root is on the internal SSD"
				ext.Hint = "an external Thunderbolt/USB4 NVMe saves internal SSD wear and capacity (RFC 0001 §2.1)"
			} else {
				ext.Status, ext.Detail = OK, "external volume via "+info.BusProtocol
			}
		}
	}
	if ext.Status == "" {
		ext.Status, ext.Detail = Skip, "diskutil info unavailable"
	}
	out = append(out, ext)

	sp := Result{ID: "storage.spotlight", Area: "storage", Title: "Spotlight indexing"}
	if res, ok := d.run(ctx, "mdutil", "-s", mount); ok {
		if strings.Contains(res.Stdout, "Indexing enabled") {
			sp.Status, sp.Detail = Warn, "Spotlight indexes "+mount+" (wastes I/O on VM images)"
			sp.Fix, sp.Sudo = []string{"mdutil", "-i", "off", mount}, true
		} else {
			sp.Status, sp.Detail = OK, "indexing disabled"
		}
	} else {
		sp.Status, sp.Detail = Skip, "mdutil unavailable"
	}
	out = append(out, sp)

	tm := Result{ID: "storage.timemachine", Area: "storage", Title: "Time Machine exclusion"}
	tupacDir := filepath.Join(root, "tupac")
	if res, ok := d.run(ctx, "tmutil", "isexcluded", tupacDir); ok {
		if strings.Contains(res.Stdout, "[Excluded]") {
			tm.Status, tm.Detail = OK, tupacDir+" is excluded from backups"
		} else {
			tm.Status, tm.Detail = Warn, "VM disks under "+tupacDir+" would be backed up"
			tm.Fix, tm.Sudo = []string{"tmutil", "addexclusion", "-p", tupacDir}, true
		}
	} else {
		tm.Status, tm.Detail = Skip, "tmutil unavailable"
	}
	return append(out, tm)
}

// pmsetWant are the 24/7 power settings for a headless host.
var pmsetWant = []struct {
	key, want, why string
}{
	{"sleep", "0", "system sleep stops all VMs"},
	{"disksleep", "0", "disk sleep stalls VM I/O"},
	{"autorestart", "1", "restart automatically after a power failure"},
	{"womp", "1", "wake for network access"},
	{"powernap", "0", "Power Nap causes dark wakes"},
}

// parsePmset extracts "key value" pairs from the AC Power section of `pmset -g custom`
// (falling back to the whole output on desktops that only report one section).
func parsePmset(out string) map[string]string {
	vals := map[string]string{}
	section := ""
	for _, line := range strings.Split(out, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasSuffix(t, ":") {
			section = t
			continue
		}
		if section != "" && section != "AC Power:" {
			continue
		}
		f := strings.Fields(t)
		if len(f) >= 2 {
			vals[f[0]] = f[1]
		}
	}
	return vals
}

func (d *Doctor) checkPower(ctx context.Context) []Result {
	r := Result{ID: "power.pmset", Area: "power", Title: "Headless power settings"}
	res, ok := d.run(ctx, "pmset", "-g", "custom")
	if !ok {
		r.Status, r.Detail = Skip, "pmset unavailable"
		return []Result{r}
	}
	vals := parsePmset(res.Stdout)
	var bad []string
	fix := []string{"pmset", "-a"}
	for _, w := range pmsetWant {
		if v, ok := vals[w.key]; ok && v != w.want {
			bad = append(bad, fmt.Sprintf("%s=%s (want %s: %s)", w.key, v, w.want, w.why))
			fix = append(fix, w.key, w.want)
		}
	}
	if len(bad) == 0 {
		r.Status, r.Detail = OK, "no sleep, auto-restart after power loss, wake on network"
	} else {
		r.Status, r.Detail = Warn, strings.Join(bad, "; ")
		r.Fix, r.Sudo = fix, true
	}
	return []Result{r}
}

func (d *Doctor) checkAvailability(ctx context.Context) []Result {
	r := Result{ID: "availability.filevault", Area: "availability", Title: "Unattended reboot"}
	res, ok := d.run(ctx, "fdesetup", "status")
	switch {
	case !ok:
		r.Status, r.Detail = Skip, "fdesetup unavailable"
	case strings.Contains(res.Stdout, "FileVault is On"):
		r.Status = Warn
		r.Detail = "FileVault is on: after a power loss the Mac waits at the unlock screen and TUPAC stays down"
		r.Hint = "trade-off: keep FileVault (security) or turn it off for unattended recovery; planned restarts can use `fdesetup authrestart`"
	default:
		r.Status, r.Detail = OK, "FileVault off: the host boots unattended"
	}
	return []Result{r}
}

func (d *Doctor) checkService(ctx context.Context) []Result {
	acct := Result{ID: "service.account", Area: "service", Title: "Service account _tupac"}
	if res, ok := d.run(ctx, "dscl", ".", "-read", "/Users/_tupac", "UniqueID"); ok && res.ExitCode == 0 {
		acct.Status, acct.Detail = OK, strings.TrimSpace(res.Stdout)
	} else {
		acct.Status, acct.Detail, acct.Hint = Warn, "not created", "`sudo tupac init --service-account` creates it (the LaunchDaemon runs as this account)"
	}
	ld := Result{ID: "service.launchd", Area: "service", Title: "LaunchDaemon dev.tupac.tupacd"}
	if res, ok := d.run(ctx, "launchctl", "print", "system/dev.tupac.tupacd"); ok && res.ExitCode == 0 {
		ld.Status, ld.Detail = OK, "loaded"
	} else {
		ld.Status, ld.Detail, ld.Hint = Info, "not installed", "`sudo tupac service install` runs tupacd at boot (or `tupac up` for a session)"
	}
	return []Result{acct, ld}
}

func (d *Doctor) tailscaleBinary() string {
	for _, p := range []string{"tailscale", "/Applications/Tailscale.app/Contents/MacOS/Tailscale"} {
		if path, err := d.Run.LookPath(p); err == nil {
			return path
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func (d *Doctor) checkNetwork(ctx context.Context) []Result {
	ts := Result{ID: "network.tailscale", Area: "network", Title: "Tailscale (" + d.Cfg.Tailscale.Mode + " mode)"}
	switch d.Cfg.Tailscale.Mode {
	case "off":
		ts.Status, ts.Detail = Info, "disabled: TUPAC is reachable on this Mac only"
		ts.Hint = "set tailscale.mode = \"tsnet\" for zero-trust remote access"
	case "tsnet":
		dir := d.Cfg.Tailscale.StateDir
		if dir == "" {
			dir = filepath.Join(d.Cfg.Storage.Root, "tupac", "state", "tsnet")
		}
		_, stErr := os.Stat(filepath.Join(dir, "tailscaled.state"))
		switch {
		case stErr == nil:
			ts.Status, ts.Detail = OK, "embedded node set up ("+dir+")"
		case d.Cfg.Tailscale.AuthKeyFile != "" || d.Getenv("TS_AUTHKEY") != "":
			ts.Status, ts.Detail = Info, "auth key configured: the node joins the tailnet on first daemon start"
		default:
			ts.Status, ts.Detail = Warn, "embedded node not set up yet: TUPAC is only reachable locally"
			ts.Hint = "create a tagged auth key (tag:tupac) in the Tailscale admin console, then `tupac init --tailscale-authkey <key>`"
		}
	default: // host
		if bin := d.tailscaleBinary(); bin == "" {
			ts.Status, ts.Detail = Fail, "Tailscale not installed"
			ts.Hint = "install the Tailscale app, or use tailscale.mode = \"tsnet\""
		} else if res, ok := d.run(ctx, bin, "status", "--json"); ok && res.ExitCode == 0 {
			var st struct {
				BackendState string `json:"BackendState"`
				Self         struct {
					DNSName string `json:"DNSName"`
				} `json:"Self"`
			}
			if json.Unmarshal([]byte(res.Stdout), &st) == nil && st.BackendState == "Running" {
				ts.Status, ts.Detail = OK, "connected as "+strings.TrimSuffix(st.Self.DNSName, ".")
			} else {
				ts.Status, ts.Detail = Warn, "installed but not connected (state "+st.BackendState+")"
			}
		} else {
			ts.Status, ts.Detail = Warn, "tailscale status failed"
		}
	}
	out := []Result{ts}

	egress := Result{ID: "network.egress", Area: "network", Title: "Egress enforcement"}
	if d.Cfg.Network.Mode == "nat" {
		egress.Status, egress.Detail = Warn, "network.mode = nat: guests use Apple NAT, egress rules and internet-only are not enforced"
		egress.Hint = "use network.mode = \"netstack\" (default)"
		if d.Cfg.Network.AllowUnenforced {
			egress.Detail += "; allow_unenforced lets internet-only sandboxes reach the LAN"
		}
	} else {
		egress.Status, egress.Detail = OK, "user-space netstack per sandbox (default profile "+d.Cfg.Network.DefaultProfile+")"
	}
	out = append(out, egress)

	pv := Result{ID: "network.preview", Area: "network", Title: "Preview URLs (" + d.Cfg.Preview.Mode + ")"}
	switch d.Cfg.Preview.Mode {
	case "internal-ca":
		pv.Status, pv.Detail = OK, "https://<port>-<id>."+d.Cfg.Preview.BaseDomain+" signed by the name-constrained TUPAC CA"
		if d.Goos == "darwin" {
			if _, err := os.Stat("/etc/resolver/" + d.Cfg.Preview.BaseDomain); err != nil {
				pv.Status = Warn
				pv.Detail += "; this Mac does not resolve *." + d.Cfg.Preview.BaseDomain
				pv.Hint = "sudo tupac init (writes /etc/resolver/" + d.Cfg.Preview.BaseDomain + "), add a Tailscale split-DNS entry for remote clients, and run `tupac ca install` on each client"
			}
		}
	case "acme":
		if d.Getenv(d.Cfg.Preview.ACME.TokenEnv) == "" {
			pv.Status, pv.Detail = Fail, "DNS provider token "+d.Cfg.Preview.ACME.TokenEnv+" is not set"
			pv.Hint = "export it in the daemon's environment (launchd plist EnvironmentVariables)"
		} else {
			pv.Status, pv.Detail = OK, "Let's Encrypt wildcard for *."+d.Cfg.Preview.BaseDomain+" via DNS-01 ("+d.Cfg.Preview.ACME.Provider+")"
		}
	case "tailnet-path":
		pv.Status, pv.Detail = Info, "https://<node>.ts.net/preview/<id>/<port>/ (apps that assume / may break)"
		if d.Cfg.Tailscale.Mode == "off" {
			pv.Status, pv.Hint = Fail, "tailnet-path needs Tailscale"
		}
	}
	out = append(out, pv)

	cl := Result{ID: "network.cluster", Area: "network", Title: "Cluster role", Status: Info}
	nodeFile := filepath.Join(d.Cfg.Storage.Root, "tupac", "state", "cluster", "node.json")
	if b, err := os.ReadFile(nodeFile); err == nil {
		var id struct {
			NodeID    string   `json:"nodeId"`
			Endpoints []string `json:"endpoints"`
		}
		_ = json.Unmarshal(b, &id)
		cl.Detail = "worker " + id.NodeID + " of the controller at " + strings.Join(id.Endpoints, ", ")
		if len(d.Cfg.Cluster.WorkerListen) == 0 {
			cl.Status, cl.Hint = Fail, "cluster.worker_listen is empty: the controller cannot reach this worker"
		}
	} else if d.Cfg.Server.Role == "worker" {
		cl.Status, cl.Detail, cl.Hint = Warn, "server.role = worker but this Mac has not joined a cluster", "tupac node join --token … (from `tupac node token` on the controller)"
	} else if len(d.Cfg.Cluster.Listen) > 0 {
		cl.Detail = "controller: workers can join on " + strings.Join(d.Cfg.Cluster.Listen, ", ")
	} else {
		cl.Detail = "single node (cluster.listen is empty)"
	}
	out = append(out, cl)

	fw := Result{ID: "network.firewall", Area: "network", Title: "Application firewall"}
	if res, ok := d.run(ctx, "/usr/libexec/ApplicationFirewall/socketfilterfw", "--getglobalstate"); ok {
		fw.Status, fw.Detail = Info, strings.TrimSpace(res.Stdout)
	} else {
		fw.Status, fw.Detail = Skip, "socketfilterfw unavailable"
	}
	return append(out, fw)
}

func (d *Doctor) checkAccounts(ctx context.Context) []Result {
	r := Result{ID: "accounts.icloud", Area: "accounts", Title: "iCloud on the host"}
	res, ok := d.run(ctx, "stat", "-f", "%Su", "/dev/console")
	user := strings.TrimSpace(res.Stdout)
	if !ok || user == "" || user == "root" {
		r.Status, r.Detail = Skip, "no console user"
		return []Result{r}
	}
	prefs := filepath.Join("/Users", user, "Library", "Preferences", "MobileMeAccounts.plist")
	res, ok = d.run(ctx, "defaults", "read", prefs, "Accounts")
	switch {
	case !ok || res.ExitCode != 0:
		r.Status, r.Detail = OK, user+" is not signed in to iCloud"
	case strings.Contains(res.Stdout, "AccountID"):
		r.Status = Warn
		r.Detail = user + " is signed in to a personal iCloud account"
		r.Hint = "run the 24/7 host under a dedicated account without iCloud (syncing, Find My and personal data on a server)"
	default:
		r.Status, r.Detail = OK, user+" has no iCloud account"
	}
	return []Result{r}
}

func (d *Doctor) checkConfig() []Result {
	r := Result{ID: "config.listen", Area: "network", Title: "API listeners", Status: OK}
	var unsafe []string
	for _, l := range d.Cfg.Server.Listen {
		if strings.Contains(l, "0.0.0.0") || strings.HasPrefix(l, ":") || strings.Contains(l, "[::]") {
			unsafe = append(unsafe, l)
		}
	}
	if len(unsafe) > 0 {
		r.Status, r.Detail = Fail, "binding all interfaces: "+strings.Join(unsafe, ", ")
		r.Hint = "bind to 127.0.0.1, a Unix socket or the Tailscale interface only"
	} else {
		r.Detail = strings.Join(d.Cfg.Server.Listen, ", ")
	}
	src := Result{ID: "config.file", Area: "config", Title: "Configuration", Status: OK}
	if d.Cfg.Source == "" {
		src.Status, src.Detail, src.Hint = Info, "using built-in defaults", "`tupac init` writes a configuration file"
	} else {
		src.Detail = d.Cfg.Source
	}
	out := []Result{src, r}
	if d.Cfg.Network.AllowUnenforced {
		out = append(out, Result{ID: "config.network", Area: "network", Title: "Egress enforcement", Status: Warn,
			Detail: "network.allow_unenforced = true: internet-only sandboxes can reach your LAN"})
	}
	return out
}

func (d *Doctor) checkGuest() []Result {
	r := Result{ID: "guest.assets", Area: "guest", Title: "Linux guest kernel + initramfs"}
	if d.GuestAssets == nil {
		r.Status = Skip
	} else if err := d.GuestAssets(); err != nil {
		r.Status, r.Detail, r.Hint = Warn, "not installed", "`tupac guest install` (from source: `--kernel <Image>`, see guest/kernel/README.md)"
	} else {
		r.Status, r.Detail = OK, "installed"
	}
	return []Result{r}
}

var statusSymbol = map[Status]string{OK: "✔", Warn: "⚠", Fail: "✖", Info: "ℹ", Skip: "·"}

// Print renders the report as a table.
func Print(w io.Writer, rep Report) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	area := ""
	for _, r := range rep.Results {
		if r.Area != area {
			area = r.Area
			fmt.Fprintf(tw, "\n%s\t\t\n", strings.ToUpper(area))
		}
		fmt.Fprintf(tw, "  %s %s\t%s\n", statusSymbol[r.Status], r.Title, r.Detail)
		if r.Hint != "" && (r.Status == Warn || r.Status == Fail || r.Status == Info) {
			fmt.Fprintf(tw, "    \t→ %s\n", r.Hint)
		}
		if len(r.Fix) > 0 && r.Status != OK {
			cmd := strings.Join(r.Fix, " ")
			if r.Sudo {
				cmd = "sudo " + cmd
			}
			fmt.Fprintf(tw, "    \t→ fix: %s\n", cmd)
		}
	}
	tw.Flush()
	c := rep.Counts()
	fmt.Fprintf(w, "\n%d ok, %d warnings, %d failed, %d info, %d skipped\n", c[OK], c[Warn], c[Fail], c[Info], c[Skip])
}

// Fixable returns the results that have an automatic fix and are not OK.
func (r Report) Fixable() []Result {
	var out []Result
	for _, x := range r.Results {
		if len(x.Fix) > 0 && (x.Status == Warn || x.Status == Fail) {
			out = append(out, x)
		}
	}
	return out
}

// ApplyFix runs a result's fix command (with sudo when required).
func (d *Doctor) ApplyFix(ctx context.Context, r Result) (execx.Result, error) {
	args := r.Fix
	if r.Sudo && os.Geteuid() != 0 {
		args = append([]string{"sudo"}, args...)
	}
	return d.Run.Run(ctx, args[0], args[1:]...)
}
