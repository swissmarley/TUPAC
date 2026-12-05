package cli

import (
	"bufio"
	"fmt"
	"github.com/swissmarley/tupac/internal/platform"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/doctor"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/initsetup"
	"github.com/swissmarley/tupac/internal/storage"
)

func (a *App) doctorCmd() *cobra.Command {
	var fix, yes bool
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check that this Mac is ready to run TUPAC 24/7",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			imgs := image.NewStore(storage.NewLayout(cfg.Storage.Root), a.logger())
			d := doctor.New(cfg, vz.ResolveVMMPath(cfg.VMM.Path), func() error { _, err := imgs.CurrentGuestAssets(); return err })
			rep := d.Check(cmd.Context())
			if a.g.jsonOut {
				if err := a.printJSON(rep); err != nil {
					return err
				}
			} else {
				doctor.Print(a.Out, rep)
			}
			if fix {
				fixes := rep.Fixable()
				if len(fixes) == 0 {
					fmt.Fprintln(a.Out, "nothing to fix automatically")
				}
				for _, r := range fixes {
					cmdline := strings.Join(r.Fix, " ")
					if r.Sudo {
						cmdline = "sudo " + cmdline
					}
					if !yes && !confirm(fmt.Sprintf("apply fix for %q: %s ?", r.Title, cmdline)) {
						continue
					}
					res, err := d.ApplyFix(cmd.Context(), r)
					if err != nil || res.ExitCode != 0 {
						fmt.Fprintf(a.Err, "  fix failed: %v %s\n", err, strings.TrimSpace(res.Stderr))
						continue
					}
					fmt.Fprintf(a.Out, "  fixed: %s\n", r.Title)
				}
			}
			if rep.Failed() {
				return exitError{code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&fix, "fix", false, "apply safe automatic fixes (pmset, Spotlight, Time Machine, codesign)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask for confirmation before each fix")
	return cmd
}

func confirm(q string) bool {
	fmt.Fprint(os.Stderr, q+" [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
}

func (a *App) initCmd() *cobra.Command {
	var opt initsetup.Options
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Initialize storage, configuration and (optionally) the service account",
		Example: `  tupac init --storage-root /Volumes/TupacData          # per-user (development) setup
  sudo tupac init --system --service-account --storage-root /Volumes/TupacData`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opt.Out = a.Out
			if opt.TailscaleAuthKey == "-" { // keep the key out of shell history and ps
				b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 4096))
				if err != nil {
					return err
				}
				opt.TailscaleAuthKey = strings.TrimSpace(string(b))
			}
			res, err := initsetup.Run(cmd.Context(), opt)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(res)
			}
			fmt.Fprintf(a.Out, "configuration: %s\nstorage root:  %s\nruntime dir:   %s\n", res.ConfigPath, res.Config.Storage.Root, res.Config.Server.RuntimeDir)
			fmt.Fprintln(a.Out, "\nnext steps:")
			fmt.Fprintln(a.Out, "  tupac doctor --fix                         # tune power/Spotlight/Time Machine settings")
			fmt.Fprintln(a.Out, "  tupac guest install                        # Linux microVM kernel (from source: --kernel <Image>)")
			fmt.Fprintln(a.Out, "  tupac image pull ubuntu:24.04              # a linux/arm64 OCI image")
			fmt.Fprintln(a.Out, "  tupac sandbox create --image ubuntu:24.04")
			a.cfg = nil
			return nil
		},
	}
	cmd.Flags().StringVar(&opt.StorageRoot, "storage-root", "", "APFS volume/directory for images and sandboxes (e.g. /Volumes/TupacData)")
	cmd.Flags().BoolVar(&opt.System, "system", false, "write the system (daemon) configuration; requires root")
	cmd.Flags().BoolVar(&opt.ServiceAccount, "service-account", false, "create the hidden _tupac service account (macOS, root)")
	cmd.Flags().BoolVar(&opt.Force, "force", false, "overwrite an existing configuration file")
	cmd.Flags().StringVar(&opt.TailscaleAuthKey, "tailscale-authkey", "", "Tailscale auth key (tagged tag:tupac) for the embedded tsnet node's first login; \"-\" reads it from stdin")
	return cmd
}

func (a *App) guestCmd() *cobra.Command {
	g := &cobra.Command{Use: "guest", Short: "Manage Linux guest assets (kernel, initramfs)"}
	var kernel, agentPath string
	install := &cobra.Command{
		Use:   "install",
		Short: "Install a Linux kernel and build the TUPAC initramfs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			if agentPath == "" {
				agentPath = defaultAgentPath("linux")
			}
			if kernel == "" {
				// Releases ship the kernel in share/tupac/guest next to bin/.
				if kernel = platform.FindShared("guest/Image"); kernel == "" {
					return fmt.Errorf("--kernel is required: no kernel ships with this tupac binary (build one with guest/kernel/build.sh, or use a release)")
				}
			}
			l := storage.NewLayout(cfg.Storage.Root)
			if err := l.Ensure(); err != nil {
				return err
			}
			ga, err := image.NewStore(l, a.logger()).InstallGuestAssets(kernel, agentPath)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(ga)
			}
			fmt.Fprintf(a.Out, "installed guest assets %s\n  kernel:    %s\n  initramfs: %s\n", ga.Version, ga.Kernel, ga.Initramfs)
			return nil
		},
	}
	install.Flags().StringVar(&kernel, "kernel", "", "uncompressed arm64 Linux kernel Image (default: the kernel a release ships in share/tupac/guest)")
	install.Flags().StringVar(&agentPath, "agent", "", "linux/arm64 tupac-agent binary (default: next to tupac as tupac-agent-linux-arm64)")
	g.AddCommand(install)
	return g
}

// defaultAgentPath finds a prebuilt agent shipped next to the tupac binary.
func defaultAgentPath(goos string) string {
	name := "tupac-agent-" + goos + "-arm64"
	if p := platform.FindSibling(name); p != "" {
		return p
	}
	return name
}
