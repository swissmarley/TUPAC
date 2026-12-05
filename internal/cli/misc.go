package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/pkg/types"
	"golang.org/x/term"
)

func (a *App) statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show host capacity, macOS slots and sandboxes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			capy, err := c.Capacity(cmd.Context())
			if err != nil {
				return err
			}
			list, err := c.ListSandboxes(cmd.Context())
			if err != nil {
				return err
			}
			info, _ := c.Info(cmd.Context())
			if a.g.jsonOut {
				return a.printJSON(map[string]any{"info": info, "capacity": capy, "sandboxes": list})
			}
			fmt.Fprintf(a.Out, "daemon:      %s, up %s, caller %s\n", info.Version, info.Uptime.D(), info.Caller)
			fmt.Fprintf(a.Out, "host:        %d cores, %s RAM (%s schedulable), memory pressure %s, %s disk free\n",
				capy.CPUs, config.ByteSize(capy.MemoryBytes).Human(), config.ByteSize(capy.MemoryBudget).Human(), capy.MemoryPressure, config.ByteSize(capy.DiskAvail).Human())
			fmt.Fprintf(a.Out, "in use:      %d vCPU, %s RAM\n", capy.UsedVCPUs, config.ByteSize(capy.UsedMemory).Human())
			s := capy.MacOSSlots
			slots := ""
			for i := 0; i < s.Total; i++ {
				switch {
				case i < s.Used:
					slots += "■"
				case i < s.Used+s.Foreign:
					slots += "▣"
				default:
					slots += "□"
				}
			}
			fmt.Fprintf(a.Out, "macOS slots: %s  %d/%d used (%d by other tools), %d queued\n", slots, s.Used, s.Total, s.Foreign, s.Queued)
			for _, d := range capy.Drivers {
				st := "available"
				if !d.Available {
					st = "unavailable: " + d.Reason
				}
				fmt.Fprintf(a.Out, "driver:      %-9s %s\n", d.Name, st)
			}
			for _, p := range capy.WarmPools {
				fmt.Fprintf(a.Out, "warm pool:   %s, %d vCPU, %s: %d/%d ready\n",
					p.Image, p.CPU, config.ByteSize(p.MemoryMiB<<20).Human(), p.Ready, p.Size)
			}
			if capy.Frozen {
				fmt.Fprintln(a.Out, "KILL SWITCH ENGAGED: admissions are frozen (tupac panic --release)")
			}
			fmt.Fprintln(a.Out)
			printSandboxes(a.Out, list)
			return nil
		},
	}
}

func (a *App) imageCmd() *cobra.Command {
	c := &cobra.Command{Use: "image", Aliases: []string{"images", "img"}, Short: "Manage base images"}
	pull := &cobra.Command{
		Use:   "pull REF",
		Short: "Pull a linux/arm64 OCI image or a Tart-format macOS image",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			ref := args[0]
			fmt.Fprintln(a.Err, "pulling", ref, "(the daemon downloads and unpacks it; macOS images are tens of GB)…")
			op, err := cl.StartPullImage(cmd.Context(), ref)
			if err != nil {
				return err
			}
			op, err = cl.WaitOperation(cmd.Context(), op, a.progressPrinter())
			if errors.Is(err, context.Canceled) {
				fmt.Fprintf(a.Err, "\nstopped following; the pull continues in the daemon. Run `tupac image pull %s` again to follow it, or `tupac image ls`.\n", ref)
				return nil
			}
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(op)
			}
			if img, err := cl.GetImage(cmd.Context(), ref); err == nil {
				fmt.Fprintf(a.Out, "pulled %s (%s, %s) in %s\n", img.Ref, img.OS, config.ByteSize(img.SizeBytes).Human(), time.Since(op.StartedAt).Round(time.Second))
			} else {
				fmt.Fprintf(a.Out, "pulled %s\n", ref)
			}
			return nil
		},
	}
	ls := &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List local images",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			imgs, err := cl.ListImages(cmd.Context())
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(imgs)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "REF\tOS\tDIGEST\tSIZE\tPULLED")
			for _, i := range imgs {
				d := strings.TrimPrefix(i.Digest, "sha256:")
				if len(d) > 12 {
					d = d[:12]
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", i.Ref, i.OS, d, config.ByteSize(i.SizeBytes).Human(), i.PulledAt.Local().Format("2006-01-02 15:04"))
			}
			return tw.Flush()
		},
	}
	rm := &cobra.Command{
		Use:   "rm REF",
		Short: "Remove a local image",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			return cl.DeleteImage(cmd.Context(), args[0])
		},
	}
	prune := &cobra.Command{
		Use:   "prune",
		Short: "Remove the images no sandbox, snapshot or warm pool uses (sealed images stay)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			res, err := cl.PruneImages(cmd.Context())
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(res)
			}
			for _, i := range res.Removed {
				name := strings.Join(i.Refs, ", ")
				if name == "" {
					name = i.Digest
				}
				fmt.Fprintf(a.Out, "removed %s (%s)\n", name, config.ByteSize(i.Bytes).Human())
			}
			fmt.Fprintf(a.Out, "%d images removed, %s freed\n", len(res.Removed), config.ByteSize(res.FreedBytes).Human())
			return nil
		},
	}
	var seal types.SealImageRequest
	sealCmd := &cobra.Command{
		Use:   "seal REF --as NEWREF",
		Short: "Install tupac-agent into an imported macOS image (boots it once over NAT + SSH)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if seal.As == "" {
				return fmt.Errorf("--as is required")
			}
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Fprintln(a.Err, "sealing (boots macOS once; this takes a few minutes)…")
			op, err := cl.SealImage(cmd.Context(), args[0], seal)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(op)
			}
			fmt.Fprintf(a.Out, "sealed %s as %s\n", args[0], seal.As)
			return nil
		},
	}
	sealCmd.Flags().StringVar(&seal.As, "as", "", "reference for the sealed image (required)")
	sealCmd.Flags().StringVar(&seal.SSHUser, "ssh-user", "admin", "SSH user of the base image")
	sealCmd.Flags().StringVar(&seal.SSHPassword, "ssh-password", "admin", "SSH password of the base image")
	c.AddCommand(pull, ls, rm, prune, sealCmd)
	return c
}

func (a *App) snapshotCmd() *cobra.Command {
	c := &cobra.Command{Use: "snapshot", Aliases: []string{"snap"}, Short: "Snapshot, restore and fork sandboxes"}
	var req types.SnapshotRequest
	create := &cobra.Command{
		Use:   "create SANDBOX",
		Short: "Snapshot a sandbox's disks (and memory with --memory)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			s, err := cl.Snapshot(cmd.Context(), args[0], req)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(s)
			}
			fmt.Fprintf(a.Out, "%s (memory: %v, %s)\n", s.ID, s.HasMemory, config.ByteSize(s.SizeBytes).Human())
			return nil
		},
	}
	create.Flags().StringVar(&req.Name, "name", "", "snapshot name")
	create.Flags().BoolVar(&req.IncludeMemory, "memory", false, "also save memory (restore in place resumes where it was)")
	ls := &cobra.Command{
		Use:   "ls [SANDBOX]",
		Short: "List snapshots",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			id := ""
			if len(args) == 1 {
				sb, err := cl.GetSandbox(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				id = sb.ID
			}
			list, err := cl.ListSnapshots(cmd.Context(), id)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(list)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tSANDBOX\tOS\tMEMORY\tSIZE\tAGE")
			for _, s := range list {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%v\t%s\t%s\n", s.ID, s.Name, s.SandboxID, s.OS, s.HasMemory, config.ByteSize(s.SizeBytes).Human(), age(s.CreatedAt))
			}
			return tw.Flush()
		},
	}
	var start bool
	restore := &cobra.Command{
		Use:   "restore SANDBOX SNAPSHOT",
		Short: "Restore a sandbox to one of its snapshots (stops it first)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			sb, err := cl.Restore(cmd.Context(), args[0], types.RestoreRequest{SnapshotID: args[1], Start: start})
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "%s %s\n", sb.ID, sb.State)
			return nil
		},
	}
	restore.Flags().BoolVar(&start, "start", false, "start the sandbox after restoring")
	rm := &cobra.Command{
		Use:   "rm SNAPSHOT...",
		Short: "Delete snapshots",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			for _, id := range args {
				if err := cl.DeleteSnapshot(cmd.Context(), id); err != nil {
					return err
				}
			}
			return nil
		},
	}
	c.AddCommand(create, ls, restore, rm)
	return c
}

func (a *App) processCmd() *cobra.Command {
	c := &cobra.Command{Use: "process", Aliases: []string{"ps"}, Short: "Background processes in a sandbox"}
	var req types.StartProcessRequest
	start := &cobra.Command{
		Use:   "start SANDBOX -- COMMAND...",
		Short: "Start a background process (survives the CLI and API restarts)",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			req.Command = strings.Join(args[1:], " ")
			p, err := cl.StartProcess(cmd.Context(), args[0], req)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "%s pid %d\n", p.ID, p.PID)
			return nil
		},
	}
	start.Flags().StringVarP(&req.Cwd, "workdir", "w", "", "working directory")
	start.Flags().StringVarP(&req.User, "user", "u", "", "guest user")
	ls := &cobra.Command{
		Use:   "ls SANDBOX",
		Short: "List background processes",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			list, err := cl.ListProcesses(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(list)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tPID\tSTATUS")
			for _, p := range list {
				st := "running"
				if !p.Running {
					st = "exited"
					if p.ExitCode != nil {
						st += " " + strconv.Itoa(*p.ExitCode)
					}
				}
				fmt.Fprintf(tw, "%s\t%d\t%s\n", p.ID, p.PID, st)
			}
			return tw.Flush()
		},
	}
	var sig int
	kill := &cobra.Command{
		Use:   "kill SANDBOX PROCESS",
		Short: "Signal a background process group (default SIGTERM)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			return cl.KillProcess(cmd.Context(), args[0], args[1], sig)
		},
	}
	kill.Flags().IntVarP(&sig, "signal", "s", 0, "signal number")
	var follow bool
	logs := &cobra.Command{
		Use:   "logs SANDBOX PROCESS",
		Short: "Print a background process's output",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			return cl.ProcessLogs(cmd.Context(), args[0], args[1], follow, a.Out)
		},
	}
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "stream until the process exits")
	c.AddCommand(start, ls, kill, logs)
	return c
}

func (a *App) keyCmd() *cobra.Command {
	c := &cobra.Command{Use: "key", Aliases: []string{"keys"}, Short: "Manage API keys"}
	var req types.CreateKeyRequest
	var scopes, selector []string
	var ttl time.Duration
	var save bool
	create := &cobra.Command{
		Use:   "create --name NAME --scope SCOPE...",
		Short: "Create an API key (the token is shown once)",
		Example: `  sudo tupac key create --name me --scope admin --save     # bootstrap your own admin key
  tupac key create --name agent-7 --scope sandbox:write --scope sandbox:exec --selector owner=agent-7`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			req.Scopes, req.TTL = scopes, types.Duration(ttl)
			if req.Selector, err = parseLabels(selector); err != nil {
				return err
			}
			k, err := cl.CreateKey(cmd.Context(), req)
			if err != nil {
				return err
			}
			if save {
				p, err := saveCredentials(k.Token)
				if err != nil {
					return err
				}
				fmt.Fprintf(a.Err, "saved to %s\n", p)
			}
			if a.g.jsonOut {
				return a.printJSON(k)
			}
			fmt.Fprintf(a.Out, "%s\n", k.Token)
			fmt.Fprintf(a.Err, "key %s (%s), scopes %s — store the token now, it is not shown again\n", k.ID, k.Name, strings.Join(k.Scopes, ","))
			return nil
		},
	}
	create.Flags().StringVar(&req.Name, "name", "", "key name")
	create.Flags().StringArrayVar(&scopes, "scope", nil, "scope (repeatable): sandbox:read sandbox:write sandbox:exec files:read files:write snapshot:write image:read image:write node:read node:admin key:admin admin")
	create.Flags().StringArrayVar(&selector, "selector", nil, "restrict to sandboxes with label KEY=VALUE (repeatable)")
	create.Flags().DurationVar(&ttl, "ttl", 0, "expire after this duration")
	create.Flags().BoolVar(&save, "save", false, "write the token to ~/.config/tupac/credentials (of $SUDO_USER under sudo)")
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List API keys",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			keys, err := cl.ListKeys(cmd.Context())
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(keys)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tSCOPES\tSELECTOR\tSTATUS\tCREATED")
			for _, k := range keys {
				st := "active"
				if k.RevokedAt != nil {
					st = "revoked"
				} else if k.ExpiresAt != nil && time.Now().After(*k.ExpiresAt) {
					st = "expired"
				}
				var sel []string
				for kk, v := range k.Selector {
					sel = append(sel, kk+"="+v)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Name, strings.Join(k.Scopes, ","), strings.Join(sel, ","), st, age(k.CreatedAt))
			}
			return tw.Flush()
		},
	}
	revoke := &cobra.Command{
		Use:   "revoke ID...",
		Short: "Revoke API keys",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			for _, id := range args {
				if err := cl.RevokeKey(cmd.Context(), id); err != nil {
					return err
				}
			}
			return nil
		},
	}
	c.AddCommand(create, ls, revoke)
	return c
}

// saveCredentials writes the token for the invoking user (the sudo user under sudo).
func saveCredentials(token string) (string, error) {
	home, _ := os.UserHomeDir()
	uid, gid := -1, -1
	if su := os.Getenv("SUDO_USER"); su != "" && os.Geteuid() == 0 {
		if u, err := user.Lookup(su); err == nil {
			home = u.HomeDir
			uid, _ = strconv.Atoi(u.Uid)
			gid, _ = strconv.Atoi(u.Gid)
		}
	}
	dir := filepath.Join(home, ".config", "tupac")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(dir, "credentials")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	if uid >= 0 {
		_ = os.Chown(dir, uid, gid)
		_ = os.Chown(p, uid, gid)
	}
	return p, nil
}

func (a *App) eventsCmd() *cobra.Command {
	var since int64
	var typ string
	cmd := &cobra.Command{
		Use:   "events",
		Short: "Stream events (sandbox state changes, snapshots, images, audit)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			err = cl.Events(cmd.Context(), since, typ, func(e types.Event) error {
				if a.g.jsonOut {
					return a.printJSON(e)
				}
				fmt.Fprintf(a.Out, "%s  %-6d %-28s %-16s %s\n", e.Time.Local().Format("15:04:05"), e.Seq, e.Type, e.Subject, string(e.Payload))
				return nil
			})
			if err == context.Canceled {
				return nil
			}
			return err
		},
	}
	cmd.Flags().Int64Var(&since, "since", 0, "replay events after this sequence number")
	cmd.Flags().StringVar(&typ, "type", "", "event type prefix, e.g. sandbox.")
	return cmd
}

func (a *App) panicCmd() *cobra.Command {
	var mode string
	var release bool
	cmd := &cobra.Command{
		Use:   "panic",
		Short: "Kill switch: freeze admissions and pause (or stop/kill) every VM",
		Long: `Engages the kill switch: no new sandboxes start, and every running VM is
paused (--mode freeze, default, resumable), shut down (--mode stop) or powered off
(--mode kill). Release with --release.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			if release {
				if err := cl.ReleaseKillSwitch(cmd.Context()); err != nil {
					return err
				}
				fmt.Fprintln(a.Out, "kill switch released")
				return nil
			}
			ks, err := cl.EngageKillSwitch(cmd.Context(), mode)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "kill switch engaged (%s): %d sandboxes affected\n", ks.Mode, len(ks.Affected))
			return nil
		},
	}
	cmd.Flags().StringVar(&mode, "mode", "freeze", "freeze | stop | kill")
	cmd.Flags().BoolVar(&release, "release", false, "release (re-arm) the kill switch")
	return cmd
}

// progressPrinter renders a running operation's progress on stderr: a live line on a
// terminal, a line every 30 s otherwise (logs, CI).
func (a *App) progressPrinter() func(types.Operation) {
	tty := false
	if f, ok := a.Err.(*os.File); ok {
		tty = term.IsTerminal(int(f.Fd()))
	}
	var last time.Time
	var lastDone int64
	var lastAt time.Time
	return func(op types.Operation) {
		now := time.Now()
		if op.Status != "running" {
			if tty {
				fmt.Fprint(a.Err, "\r\033[K")
			}
			return
		}
		if !tty && now.Sub(last) < 30*time.Second {
			return
		}
		last = now
		line := "waiting for the registry…"
		if p := op.Progress; p != nil {
			line = config.ByteSize(p.DoneBytes).Human()
			if p.TotalBytes > 0 {
				line += fmt.Sprintf(" / %s (%d%%)", config.ByteSize(p.TotalBytes).Human(), 100*p.DoneBytes/p.TotalBytes)
			}
			if !lastAt.IsZero() && now.After(lastAt) && p.DoneBytes >= lastDone {
				rate := float64(p.DoneBytes-lastDone) / now.Sub(lastAt).Seconds()
				line += fmt.Sprintf(" · %s/s", config.ByteSize(int64(rate)).Human())
			}
			lastDone, lastAt = p.DoneBytes, now
		}
		if !op.StartedAt.IsZero() {
			line += " · " + time.Since(op.StartedAt).Round(time.Second).String()
		}
		if tty {
			fmt.Fprintf(a.Err, "\r\033[K  %s", line)
		} else {
			fmt.Fprintln(a.Err, " ", line)
		}
	}
}
