package cli

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/cluster"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/internal/tailscale"
	"github.com/swissmarley/tupac/pkg/types"
)

func (a *App) nodeCmd() *cobra.Command {
	c := &cobra.Command{Use: "node", Aliases: []string{"nodes"}, Short: "Cluster nodes: list, join, drain, remove"}

	ls := &cobra.Command{
		Use:   "ls",
		Short: "List cluster nodes",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			nodes, err := cl.ListNodes(cmd.Context())
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(nodes)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tNAME\tSTATE\tMACOS SLOTS\tMEMORY\tSANDBOXES\tLAST SEEN")
			for _, n := range nodes {
				slots, mem := "-", "-"
				if cp := n.Capacity; cp != nil {
					slots = fmt.Sprintf("%d/%d", cp.MacOSSlots.Used+cp.MacOSSlots.Foreign, cp.MacOSSlots.Total)
					mem = config.ByteSize(cp.UsedMemory).Human() + "/" + config.ByteSize(cp.MemoryBudget).Human()
				}
				seen := "-"
				if n.LastSeen != nil {
					seen = age(*n.LastSeen) + " ago"
				}
				name := n.Name
				if n.Local {
					name += " (this)"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", n.ID, name, n.State, slots, mem, n.Sandboxes, seen)
			}
			return tw.Flush()
		},
	}

	var ttl time.Duration
	token := &cobra.Command{
		Use:   "token",
		Short: "Create a one-time join token (run on the controller)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			t, err := cl.CreateJoinToken(cmd.Context(), types.Duration(ttl))
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(t)
			}
			fmt.Fprintf(a.Err, "valid until %s, single use. On the new Mac run:\n", t.ExpiresAt.Local().Format(time.RFC1123))
			fmt.Fprintln(a.Out, t.Command)
			return nil
		},
	}
	token.Flags().DurationVar(&ttl, "ttl", time.Hour, "token lifetime (max 168h)")

	var name, endpoint string
	join := &cobra.Command{
		Use:   "join --token TOKEN",
		Short: "Join this Mac to a cluster as a worker (then restart tupacd)",
		Long: `Exchanges a one-time join token for this node's cluster certificate. The token pins the
controller's cluster CA, so the exchange cannot be intercepted. The identity is stored in
<storage>/tupac/state/cluster; restart tupacd afterwards to start serving as a worker.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			tok, _ := cmd.Flags().GetString("token")
			if tok == "-" {
				b := make([]byte, 4096)
				n, _ := cmd.InOrStdin().Read(b)
				tok = strings.TrimSpace(string(b[:n]))
			}
			if tok == "" {
				return errors.New("--token is required (from `tupac node token` on the controller)")
			}
			cfg, err := a.config()
			if err != nil {
				return err
			}
			if name == "" {
				h, _ := os.Hostname()
				name = strings.TrimSuffix(h, ".local")
			}
			var ips []net.IP
			for _, ad := range tailscale.InterfaceAddrs() {
				ips = append(ips, ad.AsSlice())
			}
			dir := cluster.IdentityDir(storage.NewLayout(cfg.Storage.Root).State())
			id, err := cluster.Join(cmd.Context(), dir, cluster.JoinOptions{Token: tok, Name: name, APIURL: cfg.Cluster.Advertise, IPs: ips, Endpoint: endpoint})
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "joined as %s (%s); restart tupacd to start the worker: tupac down && tupac up (or sudo launchctl kickstart -k system/dev.tupac.tupacd)\n", id.NodeID, name)
			if len(cfg.Cluster.WorkerListen) == 1 && strings.HasPrefix(cfg.Cluster.WorkerListen[0], "tailscale:") && cfg.Tailscale.Mode == "off" {
				fmt.Fprintln(a.Err, "warning: cluster.worker_listen is on the tailnet but tailscale.mode = off: the controller cannot reach this worker")
			}
			return nil
		},
	}
	join.Flags().String("token", "", "join token (\"-\" reads it from stdin)")
	join.Flags().StringVar(&name, "name", "", "node name (default: hostname)")
	join.Flags().StringVar(&endpoint, "controller", "", "override the controller endpoint host:port from the token")

	leave := &cobra.Command{
		Use:   "leave",
		Short: "Forget this Mac's cluster identity (remove it on the controller with `tupac node rm`)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := a.config()
			if err != nil {
				return err
			}
			id, err := cluster.LoadIdentity(cluster.IdentityDir(storage.NewLayout(cfg.Storage.Root).State()))
			if err != nil {
				return errors.New("this host is not part of a cluster")
			}
			if err := id.Leave(); err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "left the cluster (was %s); restart tupacd\n", id.NodeID)
			return nil
		},
	}

	var sleep, force bool
	drain := &cobra.Command{
		Use:   "drain NODE",
		Short: "Stop placing sandboxes on a node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			n, err := cl.DrainNode(cmd.Context(), args[0], sleep)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "%s %s\n", n.ID, n.State)
			return nil
		},
	}
	drain.Flags().BoolVar(&sleep, "sleep", false, "also put its running sandboxes to sleep")
	uncordon := &cobra.Command{
		Use:   "uncordon NODE",
		Short: "Make a drained node schedulable again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			n, err := cl.UncordonNode(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Out, "%s %s\n", n.ID, n.State)
			return nil
		},
	}
	rm := &cobra.Command{
		Use:   "rm NODE",
		Short: "Remove a drained, empty node from the cluster",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			return cl.RemoveNode(cmd.Context(), args[0], force)
		},
	}
	rm.Flags().BoolVar(&force, "force", false, "remove even if not drained or not empty (its sandboxes become unreachable)")

	c.AddCommand(ls, token, join, leave, drain, uncordon, rm)
	return c
}
