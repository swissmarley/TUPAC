package cli

import (
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/image"
)

func (a *App) imageCmd() *cobra.Command {
	c := &cobra.Command{Use: "image", Aliases: []string{"images", "img"}, Short: "Manage base images"}
	c.AddCommand(a.imagePullCmd(), a.imageLsCmd(), a.imageRmCmd(), a.imageSealCmd())
	return c
}

func progressPrinter(a *App, label string) image.Progress {
	last := time.Time{}
	return func(done, total int64) {
		if a.g.jsonOut || time.Since(last) < 500*time.Millisecond {
			return
		}
		last = time.Now()
		if total > 0 {
			fmt.Fprintf(a.Err, "\r%s: %s / %s (%.0f%%)   ", label, config.ByteSize(done).Human(), config.ByteSize(total).Human(), 100*float64(done)/float64(total))
		} else {
			fmt.Fprintf(a.Err, "\r%s: %s   ", label, config.ByteSize(done).Human())
		}
	}
}

func (a *App) imagePullCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pull REF",
		Short: "Pull a linux/arm64 OCI image or a Tart-format macOS image",
		Example: `  tupac image pull ubuntu:24.04
  tupac image pull ghcr.io/cirruslabs/macos-sequoia-base:latest`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			img, err := e.Images.Pull(cmd.Context(), args[0], image.PullOptions{Progress: progressPrinter(a, "pull")})
			if !a.g.jsonOut {
				fmt.Fprintln(a.Err)
			}
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(img)
			}
			fmt.Fprintf(a.Out, "%s  %s  %s  %s\n", img.Ref, img.OS, img.ShortDigest(), config.ByteSize(img.SizeBytes).Human())
			if img.OS == image.MacOS {
				fmt.Fprintf(a.Out, "next: tupac image seal %s --as %s-tupac   # installs tupac-agent for exec/files\n", img.Ref, img.Ref)
			}
			return nil
		},
	}
}

func (a *App) imageLsCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "ls",
		Aliases: []string{"list"},
		Short:   "List local images",
		RunE: func(cmd *cobra.Command, _ []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			imgs, err := e.Images.List()
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(imgs)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "REF\tOS\tDIGEST\tSIZE\tPULLED")
			for _, i := range imgs {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", i.Ref, i.OS, i.ShortDigest(), config.ByteSize(i.SizeBytes).Human(), i.PulledAt.Local().Format("2006-01-02 15:04"))
			}
			return tw.Flush()
		},
	}
}

func (a *App) imageRmCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rm REF",
		Short: "Remove a local image reference (content is trashed when unreferenced)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			list, err := e.List(false)
			if err != nil {
				return err
			}
			img, err := e.Images.Get(args[0])
			if err != nil {
				return err
			}
			for _, sb := range list {
				if sb.Spec.Image == img.Ref {
					return fmt.Errorf("image %s is used by sandbox %s", img.Ref, sb.ID)
				}
			}
			return e.Images.Remove(img.Ref, e.Storage)
		},
	}
}

func (a *App) imageSealCmd() *cobra.Command {
	var opt engine.SealOptions
	var as string
	cmd := &cobra.Command{
		Use:   "seal REF --as NEWREF",
		Short: "Install tupac-agent into an imported macOS image (boots it once over NAT + SSH)",
		Long: `Boots the macOS image once with NAT networking, waits for its DHCP lease, logs in over SSH
(Tart images default to admin/admin), installs tupac-agent as a LaunchDaemon on vsock port 1024,
shuts down and registers the result as NEWREF. Sandboxes from NEWREF need no SSH or network for
exec and file transfer. Uses one macOS VM slot while it runs.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if as == "" {
				return fmt.Errorf("--as is required")
			}
			if opt.AgentBinary == "" {
				opt.AgentBinary = defaultAgentPath("darwin")
			}
			e, err := a.openEngine(cmd.Context())
			if err != nil {
				return err
			}
			opt.Progress = func(s string) {
				if !a.g.jsonOut {
					fmt.Fprintln(a.Err, "→", s)
				}
			}
			img, err := e.SealMacOS(cmd.Context(), args[0], as, opt)
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(img)
			}
			fmt.Fprintf(a.Out, "sealed %s -> %s (%s)\n", args[0], as, img.ShortDigest())
			return nil
		},
	}
	cmd.Flags().StringVar(&as, "as", "", "reference for the sealed image (required)")
	cmd.Flags().StringVar(&opt.AgentBinary, "agent", "", "darwin/arm64 tupac-agent (default: next to tupac as tupac-agent-darwin-arm64)")
	cmd.Flags().StringVar(&opt.SSHUser, "ssh-user", "admin", "SSH user of the base image")
	cmd.Flags().StringVar(&opt.SSHPassword, "ssh-password", "admin", "SSH password of the base image")
	return cmd
}
