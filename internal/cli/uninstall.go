package cli

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/execx"
	"github.com/swissmarley/tupac/internal/initsetup"
	"github.com/swissmarley/tupac/internal/platform"
	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/internal/vmm"
)

func (a *App) uninstallCmd() *cobra.Command {
	var opt uninstallOptions
	cmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop tupacd and every VM and remove TUPAC's configuration from this Mac (--data: also its data)",
		Long: `Stops tupacd and every VM and removes what TUPAC set up on this Mac: the LaunchDaemon, the
configuration and API key, the runtime directory, the preview resolver and TupacBar's saved key.
The data on the storage volume (sandboxes, images, snapshots, the state database) stays unless
--data is given. Afterwards ` + "`tupac init`" + ` starts from scratch. What it leaves (the binaries,
TupacBar.app, power settings) is listed at the end with the command that removes it.`,
		Example: `  tupac uninstall --dry-run        # show what it would do
  tupac uninstall                  # keep the data on the storage volume
  tupac uninstall --data           # also delete every sandbox, image and snapshot
  sudo tupac uninstall             # system service setup (tupac service install)`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, cfgErr := a.config()
			if cfgErr != nil {
				if opt.data {
					return fmt.Errorf("%w: --data needs the configuration to find the storage root; fix it or pass --config", cfgErr)
				}
				fmt.Fprintf(a.Err, "warning: %v; using the default per-user paths\n", cfgErr)
				cfg = config.DefaultUser()
			}
			u := newUninstaller(cfg, opt, a.Out)
			in := bufio.NewReader(cmd.InOrStdin())
			u.confirm = func(q string) bool {
				fmt.Fprint(a.Out, q+" [y/N] ")
				line, err := in.ReadString('\n')
				if err != nil {
					fmt.Fprintln(a.Out)
				}
				line = strings.ToLower(strings.TrimSpace(line))
				return line == "y" || line == "yes"
			}
			return u.Run(cmd.Context())
		},
	}
	cmd.Flags().BoolVar(&opt.data, "data", false, "also delete <storage root>/tupac: every sandbox, image, snapshot and the state database")
	cmd.Flags().BoolVarP(&opt.yes, "yes", "y", false, "do not ask for confirmation")
	cmd.Flags().BoolVar(&opt.dryRun, "dry-run", false, "only print what would be done")
	return cmd
}

type uninstallOptions struct {
	data, yes, dryRun bool
}

// uninstaller plans and performs `tupac uninstall`. Its paths and process hooks are fields so
// that tests run it against a temporary directory.
type uninstaller struct {
	cfg     config.Config
	opt     uninstallOptions
	out     io.Writer
	run     execx.Runner
	confirm func(question string) bool

	goos          string
	root          bool   // running as root
	sudoUser      string // $SUDO_USER, when run with sudo
	home          string
	userConfigDir string // os.UserConfigDir(): where `tupac ca trust` keeps the CA
	systemConfig  string // config.SystemConfigPath
	plist         string
	resolverDir   string
	appsDir       string
	exe           string

	daemons    func() []int
	stopDaemon func(pid int) error
	vms        func() ([]vmProcess, error)
	stopVM     func(vmProcess) error
}

// vmProcess is a running tupac-vmm: from its runtime record, or a stray one found by its
// --spec argument.
type vmProcess struct {
	ID  string
	PID int
	rec *vmm.Record
}

type uninstallStep struct {
	desc string
	do   func() error
}

func newUninstaller(cfg config.Config, opt uninstallOptions, out io.Writer) *uninstaller {
	home, _ := os.UserHomeDir()
	ucd, _ := os.UserConfigDir()
	exe, _ := os.Executable()
	return &uninstaller{
		cfg: cfg, opt: opt, out: out, run: execx.OS{},
		goos: runtime.GOOS, root: os.Geteuid() == 0, sudoUser: os.Getenv("SUDO_USER"),
		home: home, userConfigDir: ucd, systemConfig: config.SystemConfigPath,
		plist: launchdPlist, resolverDir: "/etc/resolver", appsDir: "/Applications", exe: exe,
		daemons:    func() []int { return daemonPIDs(cfg) },
		stopDaemon: func(pid int) error { return stopDaemon(pid, 30*time.Second, true) },
		vms:        func() ([]vmProcess, error) { return runningVMs(cfg.Server.RuntimeDir) },
		stopVM:     stopVMProcess,
	}
}

// Run plans the uninstall, prints it, asks for confirmation and carries it out.
func (u *uninstaller) Run(ctx context.Context) error {
	if fileExists(u.plist) && !u.root {
		return fmt.Errorf("the tupacd LaunchDaemon is installed (%s): run `sudo tupac uninstall`", u.plist)
	}
	steps, left := u.plan(ctx)
	if len(steps) == 0 {
		fmt.Fprintln(u.out, "nothing to uninstall: tupacd and its VMs are not running and no configuration was found")
	} else {
		fmt.Fprintln(u.out, "tupac uninstall will:")
		for _, s := range steps {
			fmt.Fprintln(u.out, "  -", s.desc)
		}
	}
	if u.opt.dryRun || len(steps) == 0 {
		u.printLeft(left)
		return nil
	}
	q := "Proceed?"
	if u.opt.data {
		q = "Proceed? The data cannot be recovered."
	}
	if !u.opt.yes && (u.confirm == nil || !u.confirm(q)) {
		return errors.New("aborted: nothing was changed (pass --yes to skip the question)")
	}
	failed := 0
	for _, s := range steps {
		if err := s.do(); err != nil {
			failed++
			fmt.Fprintf(u.out, "  failed: %s: %v\n", s.desc, err)
			continue
		}
		fmt.Fprintf(u.out, "  done: %s\n", s.desc)
	}
	u.printLeft(left)
	if failed > 0 {
		hint := ""
		if !u.root {
			hint = " (files owned by another user need sudo: sudo tupac uninstall)"
		}
		return fmt.Errorf("%d of %d steps failed%s", failed, len(steps), hint)
	}
	return nil
}

func (u *uninstaller) printLeft(left []string) {
	if len(left) == 0 {
		return
	}
	fmt.Fprintln(u.out, "\nleft in place:")
	for _, l := range left {
		fmt.Fprintln(u.out, "  -", l)
	}
}

func (u *uninstaller) sudo() string {
	if u.root {
		return ""
	}
	return "sudo "
}

// plan lists the steps to take, in order, and what stays (each with how to remove it).
func (u *uninstaller) plan(ctx context.Context) (steps []uninstallStep, left []string) {
	add := func(desc string, do func() error) { steps = append(steps, uninstallStep{desc, do}) }
	darwin := u.goos == "darwin"

	// 1. Stop everything that runs: the LaunchDaemon (it restarts tupacd), tupacd, the VMs.
	if fileExists(u.plist) {
		add("remove the LaunchDaemon "+u.plist+" (stops tupacd)", func() error {
			_, _ = u.run.Run(ctx, "launchctl", "bootout", "system/"+launchdLabel)
			return removeIfExists(u.plist)
		})
	}
	for _, pid := range u.daemons() {
		add(fmt.Sprintf("stop tupacd (pid %d)", pid), func() error { return u.stopDaemon(pid) })
	}
	if vms, err := u.vms(); err != nil {
		left = append(left, fmt.Sprintf("VMs: listing tupac-vmm processes failed (%v): stop them with `pkill -x tupac-vmm`", err))
	} else if len(vms) > 0 {
		ids := make([]string, len(vms))
		for i, v := range vms {
			ids[i] = v.ID
		}
		// The list is taken again once tupacd is down: it may have started another VM.
		add(fmt.Sprintf("stop %d running VM(s): %s", len(vms), strings.Join(ids, ", ")), func() error {
			now, err := u.vms()
			if err != nil {
				return err
			}
			var errs []error
			for _, v := range now {
				if err := u.stopVM(v); err != nil {
					errs = append(errs, fmt.Errorf("%s (pid %d): %w", v.ID, v.PID, err))
				}
			}
			return errors.Join(errs...)
		})
	}

	// 2. The data, only when asked.
	root := u.cfg.Storage.Root
	dataDir := storage.NewLayout(root).Root
	rootErr := storage.CheckRoot(root)
	dataGone := rootErr != nil
	switch {
	case rootErr != nil:
		left = append(left, fmt.Sprintf("the data: %v; there is nothing to delete there", rootErr))
	case !dirExists(dataDir):
		dataGone = true
	case u.opt.data:
		dataGone = true
		excluded := false
		if darwin {
			r, err := u.run.Run(ctx, "tmutil", "isexcluded", dataDir)
			excluded = err == nil && strings.Contains(r.Stdout, "[Excluded]")
		}
		add("delete "+dataDir+": every sandbox, image and snapshot, and the state database", func() error {
			return os.RemoveAll(dataDir)
		})
		if excluded && u.root {
			add("remove the Time Machine exclusion of "+dataDir, func() error {
				return u.runOK(ctx, "tmutil", "removeexclusion", "-p", dataDir)
			})
		} else if excluded {
			left = append(left, "the Time Machine exclusion of the deleted folder: sudo tmutil removeexclusion -p "+shellQuote(dataDir))
		}
	default:
		left = append(left, fmt.Sprintf("the data in %s (sandboxes, images, snapshots): `tupac init --storage-root %s` uses it again, `tupac uninstall --data` deletes it", dataDir, shellQuote(root)))
	}

	// 3. Files TUPAC wrote outside the storage volume.
	if rd := u.cfg.Server.RuntimeDir; dirExists(rd) {
		add("remove the runtime directory "+rd, func() error { return removeRuntimeDir(rd) })
	}
	userDir := ""
	if u.home != "" {
		userDir = filepath.Join(u.home, ".config", "tupac")
		if dirExists(userDir) {
			add("remove "+userDir+" (configuration and API key)", func() error { return os.RemoveAll(userDir) })
		}
	}
	if u.userConfigDir != "" {
		if caDir := filepath.Join(u.userConfigDir, "tupac"); caDir != userDir && dirExists(caDir) {
			add("remove "+caDir+" (the CA saved by `tupac ca trust`)", func() error { return os.RemoveAll(caDir) })
		}
		if fp := certSHA1(filepath.Join(u.userConfigDir, "tupac", "tupac-ca.crt")); fp != "" && darwin {
			left = append(left, "the TUPAC CA that `tupac ca trust` added to a keychain: security delete-certificate -Z "+fp+" -t (login keychain), or sudo security delete-certificate -Z "+fp+" /Library/Keychains/System.keychain (--system)")
		}
	}
	if sysDir := filepath.Dir(u.systemConfig); dirExists(sysDir) {
		if u.root {
			add("remove "+sysDir+" (system configuration)", func() error { return os.RemoveAll(sysDir) })
		} else {
			left = append(left, "the system configuration: sudo rm -rf "+shellQuote(sysDir))
		}
	}
	if src := u.cfg.Source; src != "" && fileExists(src) && !within(src, userDir) && !within(src, filepath.Dir(u.systemConfig)) {
		left = append(left, "the configuration file "+src+" (given with --config or $TUPAC_CONFIG)")
	}
	if rf := filepath.Join(u.resolverDir, u.cfg.Preview.BaseDomain); u.cfg.Preview.BaseDomain != "" && writtenByInit(rf) {
		if u.root {
			add("remove the preview resolver "+rf, func() error { return removeIfExists(rf) })
		} else {
			left = append(left, "the preview resolver: sudo rm "+shellQuote(rf))
		}
	}

	// 4. TupacBar's saved key and endpoint (the user's login Keychain and defaults).
	if darwin && !u.root {
		if r, err := u.run.Run(ctx, "security", "find-generic-password", "-s", "dev.tupac.bar", "-a", "api-key"); err == nil && r.ExitCode == 0 {
			add("remove TupacBar's API key from the login Keychain", func() error {
				return u.runOK(ctx, "security", "delete-generic-password", "-s", "dev.tupac.bar", "-a", "api-key")
			})
		}
		if r, err := u.run.Run(ctx, "defaults", "read", "dev.tupac.bar"); err == nil && r.ExitCode == 0 {
			add("remove TupacBar's settings (defaults dev.tupac.bar)", func() error {
				return u.runOK(ctx, "defaults", "delete", "dev.tupac.bar")
			})
		}
	} else if darwin && u.sudoUser != "" && u.sudoUser != "root" {
		left = append(left, "the configuration of "+u.sudoUser+" (~/.config/tupac, TupacBar's saved key): run `tupac uninstall` without sudo as "+u.sudoUser)
	}

	// 5. What stays: say how to remove it.
	if darwin {
		if app := filepath.Join(u.appsDir, "TupacBar.app"); dirExists(app) {
			left = append(left, "TupacBar.app: quit it, then rm -rf "+shellQuote(app))
		}
		if r, err := u.run.Run(ctx, "dscl", ".", "-read", "/Users/"+initsetup.ServiceUser, "UniqueID"); err == nil && r.ExitCode == 0 {
			left = append(left, fmt.Sprintf("the service account %[2]s: %[1]sdscl . -delete /Users/%[2]s && %[1]sdscl . -delete /Groups/%[2]s", u.sudo(), initsetup.ServiceUser))
		}
		if vol := storage.VolumeOf(root); vol != "" && rootErr == nil {
			if r, err := u.run.Run(ctx, "mdutil", "-s", vol); err == nil && strings.Contains(r.Stdout, "disabled") {
				left = append(left, "Spotlight indexing, off on "+vol+" since `tupac doctor --fix`: "+u.sudo()+"mdutil -i on "+shellQuote(vol))
			}
		}
		left = append(left, "the power settings, if `tupac doctor --fix` changed them (no sleep, restart after a power failure): "+u.sudo()+"pmset restoredefaults (resets every power setting to the macOS defaults)")
	}
	if u.cfg.Tailscale.Mode == "tsnet" && dataGone {
		left = append(left, fmt.Sprintf("the tailnet machine %q, if tupacd joined your tailnet: remove it in the Tailscale admin console", u.cfg.Tailscale.Hostname))
	}
	if l := u.binariesLeft(); l != "" {
		left = append(left, l)
	}
	return steps, left
}

// binariesLeft describes the installed binaries and how to remove them.
func (u *uninstaller) binariesLeft() string {
	if u.exe == "" {
		return ""
	}
	exe := u.exe
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	bin := filepath.Dir(exe)
	if filepath.Base(bin) != "bin" {
		return "the binaries in " + bin
	}
	prefix := filepath.Dir(bin)
	switch {
	case fileExists(filepath.Join(prefix, "go.mod")):
		return "the source checkout " + prefix + ": delete the folder when you no longer need it"
	case dirExists(filepath.Join(prefix, "share", "tupac")) || dirExists(filepath.Join(prefix, "libexec", "tupac")):
		s := u.sudo()
		q := func(p ...string) string { return shellQuote(filepath.Join(append([]string{prefix}, p...)...)) }
		return fmt.Sprintf("the binaries: %srm -f %s %s %s && %srm -rf %s %s", s,
			q("bin", "tupac"), q("bin", "tupacd"), q("bin", "tupac-vmm"), s, q("libexec", "tupac"), q("share", "tupac"))
	default:
		return "the binaries in " + bin
	}
}

func (u *uninstaller) runOK(ctx context.Context, name string, args ...string) error {
	r, err := u.run.Run(ctx, name, args...)
	if err != nil {
		return err
	}
	if r.ExitCode != 0 {
		return fmt.Errorf("%s exited with %d: %s", name, r.ExitCode, strings.TrimSpace(r.Stderr))
	}
	return nil
}

// runningVMs lists the live tupac-vmm processes of runtimeDir: those with a runtime record,
// and strays started with a --spec under it.
func runningVMs(runtimeDir string) ([]vmProcess, error) {
	live, err := vz.LiveRecords(runtimeDir)
	if err != nil {
		return nil, err
	}
	var out []vmProcess
	known := map[int]bool{}
	for id, rec := range live {
		rec := rec
		out = append(out, vmProcess{ID: id, PID: rec.PID, rec: &rec})
		known[rec.PID] = true
	}
	stray, err := vmm.FindStray(known, runtimeDir)
	if err != nil {
		return nil, err
	}
	for _, p := range stray {
		out = append(out, vmProcess{ID: fmt.Sprintf("unrecorded tupac-vmm %d", p.PID), PID: p.PID})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func stopVMProcess(v vmProcess) error {
	if v.rec != nil {
		return vmm.Terminate(*v.rec, 10*time.Second)
	}
	isVMM := func() bool {
		p, err := platform.ProcessInfo(v.PID)
		return err == nil && p.Comm == vmm.ProcessName
	}
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		if !isVMM() {
			return nil
		}
		_ = syscall.Kill(v.PID, sig)
		for i := 0; i < 50 && isVMM(); i++ {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if isVMM() {
		return errors.New("still running after SIGKILL")
	}
	return nil
}

// removeRuntimeDir removes the runtime directory. A directory not named after TUPAC (a
// custom server.runtime_dir such as /tmp) loses only what TUPAC put there: the VM
// directories and tupacd's socket and PID file.
func removeRuntimeDir(dir string) error {
	clean := filepath.Clean(dir)
	parent := filepath.Dir(clean)
	if strings.Contains(strings.ToLower(filepath.Base(clean)), "tupac") {
		return os.RemoveAll(clean)
	}
	if filepath.Base(parent) == "tupac" && filepath.Dir(parent) != "/" { // /var/tupac/run
		if err := os.RemoveAll(clean); err != nil {
			return err
		}
		_ = os.Remove(parent) // only if now empty
		return nil
	}
	entries, err := os.ReadDir(clean)
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		p := filepath.Join(clean, e.Name())
		switch {
		case e.IsDir() && (fileExists(filepath.Join(p, "spec.json")) || fileExists(filepath.Join(p, "record.json"))):
			errs = append(errs, os.RemoveAll(p))
		case strings.HasPrefix(e.Name(), "tupacd."):
			errs = append(errs, os.Remove(p))
		}
	}
	return errors.Join(errs...)
}

func removeIfExists(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func dirExists(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }

// within reports whether p is dir or inside it.
func within(p, dir string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// writtenByInit reports whether path is a resolver file that `tupac init --system` wrote.
func writtenByInit(path string) bool {
	b, err := os.ReadFile(path)
	return err == nil && strings.HasPrefix(string(b), "# written by tupac init")
}

// certSHA1 returns the SHA-1 fingerprint (as `security` prints it) of a PEM certificate file.
func certSHA1(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	blk, _ := pem.Decode(b)
	if blk == nil {
		return ""
	}
	sum := sha1.Sum(blk.Bytes)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// shellQuote quotes p for a POSIX shell when it needs it.
func shellQuote(p string) string {
	if p != "" && strings.IndexFunc(p, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+:@%", r))
	}) < 0 {
		return p
	}
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}
