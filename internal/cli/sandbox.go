package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/swissmarley/tupac/internal/agentclient"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/image"
	"github.com/swissmarley/tupac/internal/sandbox"
)

func (a *App) sandboxCmd() *cobra.Command {
	c := &cobra.Command{Use: "sandbox", Aliases: []string{"sb", "sandboxes"}, Short: "Create and manage sandboxes"}
	c.AddCommand(a.sbCreateCmd(), a.sbLsCmd(), a.sbGetCmd(), a.sbExecCmd(), a.sbSSHCmd(), a.sbCpCmd(), a.sbLogsCmd(),
		a.sbLifecycleCmd("start", "Start (or wake) a sandbox"), a.sbLifecycleCmd("stop", "Stop a sandbox (keeps its disk)"),
		a.sbLifecycleCmd("sleep", "Save memory to disk and release CPU/RAM (and the macOS slot)"), a.sbLifecycleCmd("rm", "Destroy a sandbox and reclaim its disk"))
	return c
}

func printSandboxes(w io.Writer, list []*sandbox.Sandbox) {
	if len(list) == 0 {
		fmt.Fprintln(w, "no sandboxes")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tOS\tSTATE\tCPU\tMEM\tDISK\tNET\tIMAGE\tAGE")
	for _, sb := range list {
		state := string(sb.State)
		if sb.StateReason != "" && (sb.State == sandbox.Error || sb.State == sandbox.Queued) {
			r := sb.StateReason
			if len(r) > 40 {
				r = r[:40] + "…"
			}
			state += " (" + r + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%dG\t%s\t%s\t%s\n", sb.ID, sb.Spec.Name, sb.Spec.OS, state, sb.Spec.Resources.CPU,
			config.ByteSize(sb.Spec.Resources.MemoryBytes()).Human(), sb.Spec.Resources.DiskGiB, sb.Spec.Network.Profile, sb.Spec.Image, age(sb.CreatedAt))
	}
	tw.Flush()
}

func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

func (a *App) sbCreateCmd() *cobra.Command {
	var (
		spec                      sandbox.Spec
		memory, disk              string
		envs, volumes, toolchains []string
		network                   string
		queue, noPull             bool
		ttl, autoSleep            time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create --image REF",
		Short: "Create and boot a sandbox",
		Example: `  tupac sandbox create --image ubuntu:24.04 --name agent-1 --memory 2GiB --network bridge
  tupac sandbox create --image macos-15-tupac --network isolated --queue`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if spec.Image == "" {
				return errors.New("--image is required")
			}
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			if _, err := e.Images.Get(spec.Image); errors.Is(err, image.ErrNotFound) && !noPull {
				fmt.Fprintln(a.Err, "image not found locally, pulling", spec.Image)
				if _, err := e.Images.Pull(cmd.Context(), spec.Image, image.PullOptions{Progress: progressPrinter(a, "pull")}); err != nil {
					return err
				}
				fmt.Fprintln(a.Err)
			}
			if memory != "" {
				b, err := config.ParseByteSize(memory)
				if err != nil {
					return err
				}
				spec.Resources.MemoryMiB = uint64(b) >> 20
			}
			if disk != "" {
				b, err := config.ParseByteSize(disk)
				if err != nil {
					return err
				}
				spec.Resources.DiskGiB = uint64(b) >> 30
			}
			if spec.Env, err = parseEnv(envs); err != nil {
				return err
			}
			for _, v := range volumes {
				src, dst, ok := strings.Cut(v, ":")
				if !ok {
					return fmt.Errorf("--volume %q: want NAME:/target or /host/path:/target", v)
				}
				m := sandbox.Mount{Target: dst}
				if strings.HasPrefix(src, "/") {
					m.HostPath = src
				} else {
					m.Volume = src
				}
				spec.Mounts = append(spec.Mounts, m)
			}
			spec.Toolchains = toolchains
			spec.Network.Profile = sandbox.NetworkProfile(network)
			if queue {
				spec.Scheduling.OnCapacity = "queue"
			}
			spec.Lifecycle.TTL, spec.Lifecycle.AutoSleepAfter = ttl, autoSleep
			t0 := time.Now()
			sb, err := e.Create(cmd.Context(), spec)
			if err != nil {
				if sb != nil {
					fmt.Fprintf(a.Err, "sandbox %s failed to start; inspect with `tupac sandbox logs %s`\n", sb.ID, sb.ID)
				}
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(sb)
			}
			switch sb.State {
			case sandbox.Queued:
				fmt.Fprintf(a.Out, "%s queued: %s\n", sb.ID, sb.StateReason)
			default:
				extra := ""
				if sb.GuestIP != "" {
					extra = ", ip " + sb.GuestIP
				}
				fmt.Fprintf(a.Out, "%s %s in %s%s\n", sb.ID, sb.State, time.Since(t0).Round(10*time.Millisecond), extra)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&spec.Image, "image", "", "image reference (pulled if missing)")
	f.StringVar(&spec.Name, "name", "", "human-friendly name")
	f.IntVar(&spec.Resources.CPU, "cpu", 0, "vCPUs (default from config/image)")
	f.StringVar(&memory, "memory", "", "memory, e.g. 2GiB")
	f.StringVar(&disk, "disk", "", "disk size, e.g. 20GiB")
	f.StringVar(&network, "network", "bridge", "network profile: bridge (trusted NAT) | isolated | internet-only (Phase 4)")
	f.StringArrayVarP(&envs, "env", "e", nil, "environment variable KEY=VALUE (repeatable)")
	f.StringArrayVar(&volumes, "volume", nil, "virtio-fs mount NAME:/target or /host/path:/target (repeatable)")
	f.StringArrayVar(&toolchains, "toolchain", nil, "macOS toolchain disk to attach, e.g. xcode-16.4 (repeatable)")
	f.BoolVar(&spec.Rosetta, "rosetta", false, "enable Rosetta for x86_64 Linux binaries")
	f.BoolVar(&queue, "queue", false, "wait in the queue instead of failing when capacity is exhausted")
	f.BoolVar(&noPull, "no-pull", false, "fail instead of pulling a missing image")
	f.DurationVar(&ttl, "ttl", 0, "destroy automatically after this duration (enforced by `tupac gc`)")
	f.DurationVar(&autoSleep, "auto-sleep", 0, "sleep after this much inactivity (enforced by `tupac gc`)")
	return cmd
}

func (a *App) sbLsCmd() *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List sandboxes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			list, err := e.List(all)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(list)
			}
			printSandboxes(a.Out, list)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&all, "all", "a", false, "include destroyed sandboxes")
	return cmd
}

func (a *App) sbGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get ID",
		Short: "Show one sandbox (JSON)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			sb, err := e.Get(args[0])
			if err != nil {
				return err
			}
			return a.printJSON(sb)
		},
	}
}

func (a *App) sbLifecycleCmd(verb, short string) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   verb + " ID...",
		Short: short,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			var firstErr error
			for _, id := range args {
				var sb *sandbox.Sandbox
				switch verb {
				case "start":
					sb, err = e.Start(cmd.Context(), id)
				case "stop":
					sb, err = e.Stop(cmd.Context(), id, force)
				case "sleep":
					sb, err = e.Sleep(cmd.Context(), id)
				case "rm":
					sb, err = e.Destroy(cmd.Context(), id)
				}
				if err != nil {
					printError(a.Err, fmt.Errorf("%s: %w", id, err))
					if firstErr == nil {
						firstErr = exitError{code: 1}
					}
					continue
				}
				if a.g.jsonOut {
					_ = a.printJSON(sb)
				} else {
					fmt.Fprintf(a.Out, "%s %s\n", sb.ID, sb.State)
				}
			}
			return firstErr
		},
	}
	if verb == "stop" {
		cmd.Flags().BoolVarP(&force, "force", "f", false, "power off immediately without a guest shutdown")
	}
	return cmd
}

type execFlags struct {
	envs    []string
	cwd     string
	user    string
	timeout time.Duration
	tty     bool
	stdin   bool
}

func (a *App) sbExecCmd() *cobra.Command {
	var f execFlags
	var shell bool
	cmd := &cobra.Command{
		Use:   "exec ID -- COMMAND [ARGS...]",
		Short: "Run a command in a sandbox, streaming its output",
		Example: `  tupac sandbox exec sbx-k7f3x9m2q4 -- uname -a
  tupac sandbox exec agent-1 --shell -- 'apt-get update && apt-get install -y git'
  echo hello | tupac sandbox exec agent-1 -i -- cat`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			argv := args[1:]
			if shell {
				argv = []string{strings.Join(argv, " ")}
			}
			return a.runExec(cmd, args[0], argv, shell, f)
		},
	}
	fl := cmd.Flags()
	fl.StringArrayVarP(&f.envs, "env", "e", nil, "environment variable KEY=VALUE (repeatable)")
	fl.StringVarP(&f.cwd, "workdir", "w", "", "working directory in the guest")
	fl.StringVarP(&f.user, "user", "u", "", "guest user to run as")
	fl.DurationVar(&f.timeout, "timeout", 0, "kill the command after this duration")
	fl.BoolVarP(&f.tty, "tty", "t", false, "allocate a pseudo-terminal")
	fl.BoolVarP(&f.stdin, "interactive", "i", false, "forward stdin")
	fl.BoolVar(&shell, "shell", false, "run the command through /bin/sh -lc")
	return cmd
}

func (a *App) sbSSHCmd() *cobra.Command {
	var f execFlags
	cmd := &cobra.Command{
		Use:   "ssh ID [COMMAND...]",
		Short: "Open an interactive shell in a sandbox (over vsock; no sshd needed)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f.tty, f.stdin = term.IsTerminal(int(os.Stdin.Fd())), true
			argv := []string{"/bin/sh", "-c", "if command -v bash >/dev/null; then exec bash -l; else exec sh -l; fi"}
			if len(args) > 1 {
				argv = args[1:]
			}
			return a.runExec(cmd, args[0], argv, false, f)
		},
	}
	cmd.Flags().StringVarP(&f.user, "user", "u", "", "guest user")
	cmd.Flags().StringVarP(&f.cwd, "workdir", "w", "", "working directory")
	return cmd
}

func (a *App) runExec(cmd *cobra.Command, id string, argv []string, shell bool, f execFlags) error {
	e, err := a.openEngine(cmd.Context())
	if err != nil {
		return err
	}
	env, err := parseEnv(f.envs)
	if err != nil {
		return err
	}
	_, ac, err := e.Agent(id)
	if err != nil {
		return err
	}
	defer ac.Close()
	req := agentclient.ExecRequest{Argv: argv, Shell: shell, Env: env, Cwd: f.cwd, User: f.user, Timeout: f.timeout, TTY: f.tty}
	if f.stdin {
		req.Stdin = os.Stdin
	}
	fd := int(os.Stdin.Fd())
	if f.tty && term.IsTerminal(fd) {
		if w, h, err := term.GetSize(fd); err == nil {
			req.Cols, req.Rows = uint32(w), uint32(h)
		}
		old, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer term.Restore(fd, old)
		resize := make(chan [2]uint32, 1)
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if w, h, err := term.GetSize(fd); err == nil {
					select {
					case resize <- [2]uint32{uint32(h), uint32(w)}:
					default:
					}
				}
			}
		}()
		req.Resize = resize
	}
	es, err := ac.Stream(cmd.Context(), req, os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	if es.TimedOut {
		fmt.Fprintln(a.Err, "\r\ncommand timed out")
	}
	switch {
	case es.Signal != 0:
		return exitError{code: 128 + int(es.Signal)}
	case es.Code != 0:
		return exitError{code: int(es.Code)}
	}
	return nil
}

func (a *App) sbCpCmd() *cobra.Command {
	var mode uint32
	cmd := &cobra.Command{
		Use:   "cp SRC DST",
		Short: "Copy a file between the host and a sandbox (use ID:/path for the sandbox side)",
		Example: `  tupac sandbox cp ./main.py agent-1:/workspace/main.py
  tupac sandbox cp agent-1:/workspace/out.json ./out.json`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			srcID, srcPath, srcRemote := splitRemote(args[0])
			dstID, dstPath, dstRemote := splitRemote(args[1])
			switch {
			case srcRemote == dstRemote:
				return errors.New("exactly one of SRC and DST must be a sandbox path (ID:/path)")
			case dstRemote:
				_, ac, err := e.Agent(dstID)
				if err != nil {
					return err
				}
				defer ac.Close()
				in, err := os.Open(srcPath)
				if err != nil {
					return err
				}
				defer in.Close()
				if mode == 0 {
					if fi, err := in.Stat(); err == nil {
						mode = uint32(fi.Mode().Perm())
					}
				}
				n, err := ac.WriteFile(cmd.Context(), dstPath, mode, true, true, in)
				if err != nil {
					return err
				}
				fmt.Fprintf(a.Out, "%s -> %s:%s (%s)\n", srcPath, dstID, dstPath, config.ByteSize(n).Human())
			default:
				_, ac, err := e.Agent(srcID)
				if err != nil {
					return err
				}
				defer ac.Close()
				if fi, err := os.Stat(dstPath); err == nil && fi.IsDir() {
					dstPath = filepath.Join(dstPath, filepath.Base(srcPath))
				}
				tmp := dstPath + ".tupac-partial"
				out, err := os.Create(tmp)
				if err != nil {
					return err
				}
				n, err := ac.ReadFile(cmd.Context(), srcPath, out)
				if cerr := out.Close(); err == nil {
					err = cerr
				}
				if err != nil {
					os.Remove(tmp)
					return err
				}
				if err := os.Rename(tmp, dstPath); err != nil {
					return err
				}
				fmt.Fprintf(a.Out, "%s:%s -> %s (%s)\n", srcID, srcPath, dstPath, config.ByteSize(n).Human())
			}
			return nil
		},
	}
	cmd.Flags().Uint32Var(&mode, "mode", 0, "file mode for uploads (default: source mode)")
	return cmd
}

// splitRemote parses "ID:/path". Host paths never contain ":/" after a bare identifier.
func splitRemote(s string) (id, path string, remote bool) {
	i := strings.Index(s, ":/")
	if i <= 0 || strings.ContainsAny(s[:i], "/\\") {
		return "", s, false
	}
	return s[:i], s[i+1:], true
}

func (a *App) sbLogsCmd() *cobra.Command {
	var vmmLog bool
	cmd := &cobra.Command{
		Use:   "logs ID",
		Short: "Print the guest serial console (or --vmm for the VM process log)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			sb, err := e.Get(args[0])
			if err != nil {
				return err
			}
			p := filepath.Join(e.Storage.Layout.Sandbox(sb.ID), "console.log")
			if vmmLog {
				p = filepath.Join(e.Cfg.Server.RuntimeDir, sb.ID, "vmm.log")
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(a.Out, f)
			return err
		},
	}
	cmd.Flags().BoolVar(&vmmLog, "vmm", false, "show the tupac-vmm process log instead of the guest console")
	return cmd
}
