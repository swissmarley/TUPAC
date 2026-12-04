package cli

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/pkg/client"
	"github.com/swissmarley/tupac/pkg/types"
)

func (a *App) sandboxCmd() *cobra.Command {
	c := &cobra.Command{Use: "sandbox", Aliases: []string{"sb", "sandboxes"}, Short: "Create and manage sandboxes"}
	c.AddCommand(a.sbCreateCmd(), a.sbLsCmd(), a.sbGetCmd(), a.sbExecCmd(), a.sbSSHCmd(), a.sbCpCmd(), a.sbLogsCmd(), a.sbStatsCmd(), a.sbLabelCmd(),
		a.sbActionCmd("start", "Start a stopped sandbox"), a.sbActionCmd("stop", "Stop a sandbox (keeps its disk)"),
		a.sbActionCmd("sleep", "Save memory to disk and release CPU/RAM (and the macOS slot)"), a.sbActionCmd("wake", "Resume a sleeping sandbox"),
		a.sbActionCmd("rm", "Destroy a sandbox and reclaim its disk"),
		a.sbPortsCmd(), a.sbPreviewCmd(), a.sbEgressCmd(), a.sbPortForwardCmd(), a.sbVNCCmd())
	return c
}

func printSandboxes(w io.Writer, list []types.Sandbox) {
	if len(list) == 0 {
		fmt.Fprintln(w, "no sandboxes")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	multi := false
	for _, sb := range list {
		if sb.NodeID != "" && sb.NodeID != list[0].NodeID {
			multi = true
		}
	}
	if multi {
		fmt.Fprintln(tw, "ID\tNAME\tOS\tSTATE\tCPU\tMEM\tDISK\tNET\tNODE\tIMAGE\tAGE")
	} else {
		fmt.Fprintln(tw, "ID\tNAME\tOS\tSTATE\tCPU\tMEM\tDISK\tNET\tIMAGE\tAGE")
	}
	for _, sb := range list {
		state := sb.State
		switch {
		case sb.QueuePosition > 0:
			state += fmt.Sprintf(" (#%d)", sb.QueuePosition)
		case sb.Restarts != nil && sb.Restarts.NextAt != nil:
			state += " (restarting)"
		case sb.StateReason != "" && (sb.State == "error" || sb.State == "stopped"):
			r := sb.StateReason
			if len(r) > 40 {
				r = r[:40] + "…"
			}
			state += " (" + r + ")"
		}
		net := sb.Network.Profile
		if multi {
			net += "\t" + sb.NodeID
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%dG\t%s\t%s\t%s\n", sb.ID, sb.Name, sb.OS, state, sb.Resources.CPU,
			config.ByteSize(sb.Resources.MemoryMiB<<20).Human(), sb.Resources.DiskGiB, net, sb.Image, age(sb.CreatedAt))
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

func parseLabels(kvs []string) (map[string]string, error) {
	if len(kvs) == 0 {
		return nil, nil
	}
	return parseEnv(kvs)
}

func (a *App) sbCreateCmd() *cobra.Command {
	var (
		req                               types.CreateSandboxRequest
		memory, disk, network, fromSnap   string
		envs, volumes, toolchains, labels []string
		allow, deny, previews             []string
		queue, noWait, logConns, noWake   bool
		ttl, autoSleep, timeout           time.Duration
	)
	cmd := &cobra.Command{
		Use:   "create --image REF",
		Short: "Create and boot a sandbox",
		Example: `  tupac sandbox create --image ubuntu:24.04 --name agent-1 --memory 2GiB
  tupac sandbox create --image python:3.12 --allow pypi.org --allow files.pythonhosted.org --preview 8000
  tupac sandbox create --image macos-15-tupac --network isolated --queue
  tupac sandbox create --from-snapshot snp-xxxxxxxxxx --name fork-1`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if req.Image == "" && fromSnap == "" {
				return errors.New("--image or --from-snapshot is required")
			}
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			if memory != "" {
				b, err := config.ParseByteSize(memory)
				if err != nil {
					return err
				}
				req.Resources.MemoryMiB = uint64(b) >> 20
			}
			if disk != "" {
				b, err := config.ParseByteSize(disk)
				if err != nil {
					return err
				}
				req.Resources.DiskGiB = uint64(b) >> 30
			}
			if req.Env, err = parseEnv(envs); err != nil {
				return err
			}
			if req.Labels, err = parseLabels(labels); err != nil {
				return err
			}
			for _, v := range volumes {
				m, err := parseVolume(v)
				if err != nil {
					return err
				}
				req.Mounts = append(req.Mounts, m)
			}
			req.Toolchains, req.Network.Profile = toolchains, network
			if len(allow)+len(deny) > 0 || logConns {
				req.Network.Egress = &types.Egress{Allow: allow, Deny: deny, LogConnections: logConns}
			}
			for _, p := range previews {
				ps, err := parsePreviewFlag(p)
				if err != nil {
					return err
				}
				req.Previews = append(req.Previews, ps)
			}
			if noWake {
				f := false
				req.Lifecycle.WakeOnRequest = &f
			}
			if queue {
				req.Scheduling.OnCapacity = "queue"
			}
			if fromSnap != "" {
				req.Source = &types.Source{Snapshot: fromSnap}
			}
			req.Lifecycle.TTL, req.Lifecycle.AutoSleepAfter = types.Duration(ttl), types.Duration(autoSleep)
			if req.Image != "" && fromSnap == "" {
				if _, err := c.GetImage(cmd.Context(), req.Image); client.StatusOf(err) == 404 {
					fmt.Fprintln(a.Err, "image not found locally, pulling", req.Image)
					if _, err := c.PullImage(cmd.Context(), req.Image); err != nil {
						return err
					}
				}
			}
			opts := []client.Option{}
			if !noWait && !queue {
				opts = append(opts, client.Wait("running"), client.WaitTimeout(timeout))
			}
			t0 := time.Now()
			sb, err := c.CreateSandbox(cmd.Context(), req, opts...)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(sb)
			}
			switch sb.State {
			case "queued":
				fmt.Fprintf(a.Out, "%s queued (position %d)\n", sb.ID, sb.QueuePosition)
			case "error":
				return fmt.Errorf("%s failed to start: %s (see `tupac sandbox logs %s`)", sb.ID, sb.StateReason, sb.ID)
			case "running":
				extra := ""
				if sb.GuestIP != "" {
					extra = ", ip " + sb.GuestIP
				}
				fmt.Fprintf(a.Out, "%s running in %s%s\n", sb.ID, time.Since(t0).Round(10*time.Millisecond), extra)
			default:
				if noWait {
					fmt.Fprintf(a.Out, "%s %s\n", sb.ID, sb.State)
					break
				}
				// The wait ended before the sandbox was up: say so rather than look like success.
				fmt.Fprintf(a.Out, "%s still %s after %s; follow with `tupac sandbox get %s`\n",
					sb.ID, sb.State, time.Since(t0).Round(time.Second), sb.ID)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&req.Image, "image", "", "image reference (pulled if missing)")
	f.StringVar(&fromSnap, "from-snapshot", "", "create from a snapshot's disks instead of an image")
	f.StringVar(&req.Name, "name", "", "human-friendly name")
	f.IntVar(&req.Resources.CPU, "cpu", 0, "vCPUs (default from config/image)")
	f.StringVar(&memory, "memory", "", "memory, e.g. 2GiB")
	f.StringVar(&disk, "disk", "", "disk size, e.g. 20GiB")
	f.StringVar(&network, "network", "", "network profile: internet-only (public internet only) | isolated (no egress) | bridge (trusted: LAN too); default from server config")
	f.StringArrayVar(&allow, "allow", nil, "egress allowlist entry: CIDR, IP or domain, optionally :port (repeatable)")
	f.StringArrayVar(&deny, "deny", nil, "egress denylist entry (repeatable, wins over --allow)")
	f.BoolVar(&logConns, "log-connections", false, "emit a net.flow event for every outbound flow")
	f.StringArrayVar(&previews, "preview", nil, "create a preview for PORT[:private|tailnet|public] (repeatable)")
	f.StringVar(&req.Scheduling.Node, "node", "", "cluster: run on this node (ID or name)")
	f.BoolVar(&noWake, "no-wake", false, "do not wake the sandbox when preview traffic arrives while it sleeps")
	f.StringArrayVarP(&envs, "env", "e", nil, "environment variable KEY=VALUE (repeatable)")
	f.StringArrayVarP(&labels, "label", "l", nil, "label KEY=VALUE (repeatable)")
	f.StringArrayVar(&volumes, "volume", nil, "virtio-fs mount NAME:/target or /host/path:/target, :ro appended for read-only (repeatable)")
	f.StringArrayVar(&toolchains, "toolchain", nil, "macOS toolchain disk, e.g. xcode-16.4 (repeatable)")
	f.BoolVar(&req.Rosetta, "rosetta", false, "enable Rosetta for x86_64 Linux binaries")
	f.BoolVar(&queue, "queue", false, "wait in the queue instead of failing when capacity is exhausted")
	f.BoolVar(&noWait, "no-wait", false, "return as soon as the sandbox is admitted")
	f.DurationVar(&timeout, "timeout", 5*time.Minute, "how long to wait for the sandbox to boot")
	f.DurationVar(&ttl, "ttl", 0, "destroy automatically after this duration")
	f.DurationVar(&autoSleep, "auto-sleep", 0, "sleep after this much inactivity")
	f.StringVar(&req.Lifecycle.RestartPolicy, "restart", "", "restart policy: never (default), on-failure or always")
	return cmd
}

func (a *App) sbLsCmd() *cobra.Command {
	var all bool
	var state string
	var labels []string
	cmd := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List sandboxes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			opts := []client.Option{}
			if all {
				opts = append(opts, client.Query("all", "true"))
			}
			if state != "" {
				opts = append(opts, client.Query("state", state))
			}
			for _, l := range labels {
				opts = append(opts, client.Query("label", l))
			}
			list, err := c.ListSandboxes(cmd.Context(), opts...)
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
	cmd.Flags().StringVar(&state, "state", "", "filter by state")
	cmd.Flags().StringArrayVarP(&labels, "label", "l", nil, "filter by label KEY=VALUE")
	return cmd
}

func (a *App) sbGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get ID",
		Short: "Show one sandbox (JSON)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			sb, err := c.GetSandbox(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.printJSON(sb)
		},
	}
}

func (a *App) sbLabelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "label ID KEY=VALUE... (KEY= removes)",
		Short: "Set or remove labels",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			labels, err := parseEnv(args[1:])
			if err != nil {
				return err
			}
			sb, err := c.PatchSandbox(cmd.Context(), args[0], types.PatchSandboxRequest{Labels: labels})
			if err != nil {
				return err
			}
			return a.printJSON(sb.Labels)
		},
	}
}

func (a *App) sbActionCmd(verb, short string) *cobra.Command {
	var force, noWait bool
	cmd := &cobra.Command{
		Use:   verb + " ID...",
		Short: short,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			var firstErr error
			for _, id := range args {
				opts := []client.Option{client.WaitTimeout(10 * time.Minute)}
				if !noWait {
					opts = append(opts, client.Wait("true"))
				}
				if force {
					opts = append(opts, client.Query("force", "true"))
				}
				var sb types.Sandbox
				if verb == "rm" {
					sb, err = c.DeleteSandbox(cmd.Context(), id, opts...)
				} else {
					sb, err = c.Action(cmd.Context(), id, verb, opts...)
				}
				if err != nil {
					printError(a.Err, fmt.Errorf("%s: %w", id, err))
					firstErr = exitError{code: 1}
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
	cmd.Flags().BoolVar(&noWait, "no-wait", false, "return immediately")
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
		Example: `  tupac sandbox exec agent-1 -- uname -a
  tupac sandbox exec agent-1 --shell -- 'apt-get update && apt-get install -y git'
  echo hello | tupac sandbox exec agent-1 -i -- cat`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			argv := args[1:]
			var command string
			if shell {
				command, argv = strings.Join(argv, " "), nil
			}
			return a.runExec(cmd, args[0], argv, command, f)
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
			command := "if command -v bash >/dev/null; then exec bash -l; else exec sh -l; fi"
			var argv []string
			if len(args) > 1 {
				argv, command = args[1:], ""
			}
			return a.runExec(cmd, args[0], argv, command, f)
		},
	}
	cmd.Flags().StringVarP(&f.user, "user", "u", "", "guest user")
	cmd.Flags().StringVarP(&f.cwd, "workdir", "w", "", "working directory")
	return cmd
}

func exitFrom(code, sig int) error {
	switch {
	case sig != 0:
		return exitError{code: 128 + sig}
	case code != 0:
		return exitError{code: code}
	}
	return nil
}

func (a *App) runExec(cmd *cobra.Command, id string, argv []string, command string, f execFlags) error {
	c, err := a.client(cmd.Context())
	if err != nil {
		return err
	}
	env, err := parseEnv(f.envs)
	if err != nil {
		return err
	}
	if !f.tty && !f.stdin {
		// Non-interactive: HTTP NDJSON stream.
		fr, err := c.ExecStream(cmd.Context(), id, types.ExecRequest{Cmd: argv, Command: command, Env: env, Cwd: f.cwd, User: f.user, Timeout: types.Duration(f.timeout)}, os.Stdout, os.Stderr)
		if err != nil {
			return err
		}
		if fr.TimedOut {
			fmt.Fprintln(a.Err, "command timed out")
		}
		return exitFrom(fr.ExitCode, fr.Signal)
	}
	// Interactive: WebSocket session.
	o := client.SessionOptions{Cmd: argv, Command: command, TTY: f.tty, Cwd: f.cwd, User: f.user, Env: env}
	fd := int(os.Stdin.Fd())
	isTerm := f.tty && term.IsTerminal(fd)
	if isTerm {
		if w, h, err := term.GetSize(fd); err == nil {
			o.Cols, o.Rows = uint32(w), uint32(h)
		}
	}
	s, err := c.ExecInteractive(cmd.Context(), id, o, os.Stdout, os.Stderr)
	if err != nil {
		return err
	}
	if isTerm {
		old, err := term.MakeRaw(fd)
		if err != nil {
			return err
		}
		defer term.Restore(fd, old)
		winch := make(chan os.Signal, 1)
		signal.Notify(winch, syscall.SIGWINCH)
		defer signal.Stop(winch)
		go func() {
			for range winch {
				if w, h, err := term.GetSize(fd); err == nil {
					_ = s.Resize(uint32(h), uint32(w))
				}
			}
		}()
	}
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				if _, werr := s.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				_ = s.CloseStdin()
				return
			}
		}
	}()
	m, err := s.Wait()
	if err != nil {
		return err
	}
	return exitFrom(m.ExitCode, m.Signal)
}

func (a *App) sbStatsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stats ID",
		Short: "Show guest load, memory and disk",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			st, err := c.Stats(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(st)
			}
			fmt.Fprintf(a.Out, "load %.2f %.2f %.2f, memory %s free of %s, disk %s free of %s, %d processes, up %s\n",
				st.Load1, st.Load5, st.Load15, config.ByteSize(st.MemAvailable).Human(), config.ByteSize(st.MemTotal).Human(),
				config.ByteSize(st.DiskFree).Human(), config.ByteSize(st.DiskTotal).Human(), st.Processes, time.Duration(st.UptimeSec)*time.Second)
			return nil
		},
	}
}

func (a *App) sbLogsCmd() *cobra.Command {
	var vmmLog, follow bool
	cmd := &cobra.Command{
		Use:   "logs ID",
		Short: "Print the guest serial console (or --vmm for the VM process log)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			src := ""
			if vmmLog {
				src = "vmm"
			}
			return c.Logs(cmd.Context(), args[0], src, follow, a.Out)
		},
	}
	cmd.Flags().BoolVar(&vmmLog, "vmm", false, "show the tupac-vmm process log instead of the guest console")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep streaming")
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

func (a *App) sbCpCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cp SRC DST",
		Short: "Copy files or directories between the host and a sandbox (ID:/path for the sandbox side)",
		Example: `  tupac sandbox cp ./main.py agent-1:/workspace/main.py
  tupac sandbox cp ./project agent-1:/workspace/project
  tupac sandbox cp agent-1:/workspace/out ./out`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			srcID, srcPath, srcRemote := splitRemote(args[0])
			dstID, dstPath, dstRemote := splitRemote(args[1])
			ctx := cmd.Context()
			switch {
			case srcRemote == dstRemote:
				return errors.New("exactly one of SRC and DST must be a sandbox path (ID:/path)")
			case dstRemote:
				fi, err := os.Stat(srcPath)
				if err != nil {
					return err
				}
				if fi.IsDir() {
					pr, pw := io.Pipe()
					go func() { pw.CloseWithError(writeTar(pw, srcPath)) }()
					if err := c.UploadTar(ctx, dstID, dstPath, pr); err != nil {
						return err
					}
					fmt.Fprintf(a.Out, "%s/ -> %s:%s/\n", srcPath, dstID, dstPath)
					return nil
				}
				in, err := os.Open(srcPath)
				if err != nil {
					return err
				}
				defer in.Close()
				info, err := c.Upload(ctx, dstID, dstPath, in, uint32(fi.Mode().Perm()))
				if err != nil {
					return err
				}
				fmt.Fprintf(a.Out, "%s -> %s:%s (%s)\n", srcPath, dstID, dstPath, config.ByteSize(info.Size).Human())
			default:
				st, err := c.Stat(ctx, srcID, srcPath)
				if err != nil {
					return err
				}
				if st.IsDir {
					pr, pw := io.Pipe()
					go func() {
						_, err := c.DownloadTar(ctx, srcID, srcPath, pw)
						pw.CloseWithError(err)
					}()
					if err := extractTar(pr, dstPath); err != nil {
						return err
					}
					fmt.Fprintf(a.Out, "%s:%s/ -> %s/\n", srcID, srcPath, dstPath)
					return nil
				}
				if fi, err := os.Stat(dstPath); err == nil && fi.IsDir() {
					dstPath = filepath.Join(dstPath, filepath.Base(srcPath))
				}
				tmp := dstPath + ".tupac-partial"
				out, err := os.Create(tmp)
				if err != nil {
					return err
				}
				n, err := c.Download(ctx, srcID, srcPath, out)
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
	return cmd
}

// writeTar archives dir (regular files, directories and symlinks).
func writeTar(w io.Writer, dir string) error {
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&os.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		} else if !info.Mode().IsRegular() && !info.IsDir() {
			return nil // skip sockets, devices, fifos
		}
		h, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		h.Uid, h.Gid, h.Uname, h.Gname = 0, 0, "", ""
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// extractTar unpacks a guest archive into dst, refusing entries that escape dst (the guest
// is untrusted: no absolute paths, no "..", no links pointing outside).
func extractTar(r io.Reader, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	root, err := filepath.Abs(dst)
	if err != nil {
		return err
	}
	inside := func(p string) bool {
		rel, err := filepath.Rel(root, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		target := filepath.Join(root, filepath.FromSlash(h.Name))
		if !inside(target) {
			return fmt.Errorf("refusing archive entry outside the destination: %q", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode).Perm()&0o777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			linkTarget := h.Linkname
			resolved := linkTarget
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(filepath.Dir(target), resolved)
			}
			if filepath.IsAbs(linkTarget) || !inside(resolved) {
				return fmt.Errorf("refusing symlink %q -> %q outside the destination", h.Name, linkTarget)
			}
			_ = os.Remove(target)
			if err := os.Symlink(linkTarget, target); err != nil {
				return err
			}
		default:
			// Hard links, devices and fifos from the guest are skipped.
		}
	}
}

// parseVolume parses a --volume value: NAME:/target or /host/path:/target, optionally
// followed by :ro (read-only) or :rw.
func parseVolume(v string) (types.Mount, error) {
	parts := strings.Split(v, ":")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return types.Mount{}, fmt.Errorf("--volume %q: want NAME:/target or /host/path:/target, optionally with :ro", v)
	}
	m := types.Mount{Target: parts[1]}
	if strings.HasPrefix(parts[0], "/") {
		m.HostPath = parts[0]
	} else {
		m.Volume = parts[0]
	}
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			m.ReadOnly = true
		case "rw":
		default:
			return types.Mount{}, fmt.Errorf("--volume %q: unknown option %q (want ro or rw)", v, parts[2])
		}
	}
	return m, nil
}
