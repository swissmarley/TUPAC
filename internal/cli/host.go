package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/doctor"
	"github.com/swissmarley/tupac/internal/driver/vz"
	"github.com/swissmarley/tupac/internal/engine"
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
			fmt.Fprintln(a.Out, "  tupac guest install --kernel <Image>       # Linux microVM kernel (guest/kernel/README.md)")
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
	install.Flags().StringVar(&kernel, "kernel", "", "uncompressed arm64 Linux kernel Image (required)")
	install.Flags().StringVar(&agentPath, "agent", "", "linux/arm64 tupac-agent binary (default: next to tupac as tupac-agent-linux-arm64)")
	_ = install.MarkFlagRequired("kernel")
	g.AddCommand(install)
	return g
}

// defaultAgentPath finds a prebuilt agent shipped next to the tupac binary.
func defaultAgentPath(goos string) string {
	name := "tupac-agent-" + goos + "-arm64"
	if exe, err := os.Executable(); err == nil {
		for _, dir := range []string{filepath.Dir(exe), filepath.Join(filepath.Dir(exe), "..", "libexec", "tupac")} {
			p := filepath.Join(dir, name)
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return name
}

func (a *App) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show host capacity, macOS slots and sandboxes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			c, err := e.Capacity(cmd.Context())
			if err != nil {
				return err
			}
			list, err := e.List(false)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(map[string]any{"capacity": c, "sandboxes": list})
			}
			fmt.Fprintf(a.Out, "host:        %d cores, %s RAM (%s schedulable), memory pressure %s, %s disk free\n",
				c.Host.CPUs, config.ByteSize(c.Host.MemoryBytes).Human(), config.ByteSize(c.MemoryBudget).Human(), c.Host.Pressure, config.ByteSize(c.Host.DiskAvail).Human())
			fmt.Fprintf(a.Out, "in use:      %d vCPU, %s RAM\n", c.Used.VCPUs, config.ByteSize(c.Used.MemoryBytes).Human())
			slots := ""
			for i := 0; i < c.Slots.Total; i++ {
				switch {
				case i < c.Slots.Used:
					slots += "■"
				case i < c.Slots.Used+c.Slots.Foreign:
					slots += "▣"
				default:
					slots += "□"
				}
			}
			fmt.Fprintf(a.Out, "macOS slots: %s  %d/%d used (%d by other tools), %d queued\n", slots, c.Slots.Used, c.Slots.Total, c.Slots.Foreign, c.Slots.Queued)
			for _, d := range c.Drivers {
				st := "available"
				if !d.Available {
					st = "unavailable: " + d.Reason
				}
				fmt.Fprintf(a.Out, "driver:      %-9s %s\n", d.Name, st)
			}
			fmt.Fprintln(a.Out)
			printSandboxes(a.Out, list)
			return nil
		},
	}
}

func (a *App) recoverCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "recover",
		Short: "Reconcile state with running VMs (adopt, detect crashes, kill strays)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			e, err := engine.Open(cfg, a.logger())
			if err != nil {
				return err
			}
			rep, err := e.Recover(cmd.Context())
			if err != nil {
				return err
			}
			return a.printJSON(rep)
		},
	}
}

func (a *App) gcCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "gc",
		Short: "Destroy expired sandboxes, auto-sleep idle ones and empty the trash",
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			destroyed, slept := e.ReapExpired(cmd.Context())
			trashed, _ := e.Storage.EmptyTrash(e.Cfg.Storage.TrashGrace.D())
			pruned, _ := e.Store.PruneTombstones(7*24*3600*1e9, e.Now())
			return a.printJSON(map[string]any{"destroyed": destroyed, "slept": slept, "trashDeleted": trashed, "tombstonesPruned": pruned})
		},
	}
}
