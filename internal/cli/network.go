package cli

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/pkg/client"
	"github.com/swissmarley/tupac/pkg/types"
)

// parsePreviewFlag parses "3000" or "3000:public".
func parsePreviewFlag(s string) (types.PreviewSpec, error) {
	ps, access, _ := strings.Cut(s, ":")
	port, err := strconv.Atoi(ps)
	if err != nil || port < 1 || port > 65535 {
		return types.PreviewSpec{}, fmt.Errorf("--preview %q: want PORT or PORT:ACCESS", s)
	}
	return types.PreviewSpec{Port: port, Access: access}, nil
}

// openBrowser opens a URL with the platform's default handler.
func openBrowser(u string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, u).Start()
}

func (a *App) sbPortsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ports ID",
		Short: "List TCP ports listening inside a sandbox",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			ports, err := c.ListPorts(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(ports)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "PORT\tADDRESS\tPROCESS\tPREVIEW")
			for _, p := range ports {
				proc := p.Process
				if p.PID > 0 {
					proc += fmt.Sprintf(" (%d)", p.PID)
				}
				pv := p.Preview
				if !p.Reachable {
					pv = "loopback only: bind 0.0.0.0 to preview"
				}
				fmt.Fprintf(tw, "%d\t%s\t%s\t%s\n", p.Port, p.Address, proc, pv)
			}
			return tw.Flush()
		},
	}
}

func (a *App) sbPreviewCmd() *cobra.Command {
	c := &cobra.Command{Use: "preview", Aliases: []string{"previews"}, Short: "HTTPS preview URLs for sandbox ports"}
	var access string
	create := &cobra.Command{
		Use:     "create ID PORT",
		Short:   "Expose a guest port as https://PORT-ID.<base domain>",
		Example: "  tupac sandbox preview create sbx-k7f3x9m2q4 3000\n  tupac sandbox preview create sbx-k7f3x9m2q4 8080 --access tailnet",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			port, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("port: %w", err)
			}
			p, err := c.CreatePreview(cmd.Context(), args[0], types.PreviewSpec{Port: port, Access: access})
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(p)
			}
			fmt.Fprintf(a.Out, "%s  %s (%s)\n", p.ID, p.URL, p.Access)
			if p.Access == "private" {
				fmt.Fprintf(a.Out, "open it with: tupac sandbox preview open %s %d\n", args[0], port)
			}
			return nil
		},
	}
	create.Flags().StringVar(&access, "access", "private", "private (API key / one-time link) | tailnet (any tailnet peer) | public (no auth, admin only)")
	ls := &cobra.Command{
		Use:   "ls ID",
		Short: "List previews",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			ps, err := c.ListPreviews(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(ps)
			}
			tw := tabwriter.NewWriter(a.Out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "ID\tPORT\tACCESS\tURL")
			for _, p := range ps {
				fmt.Fprintf(tw, "%s\t%d\t%s\t%s\n", p.ID, p.Port, p.Access, p.URL)
			}
			return tw.Flush()
		},
	}
	rm := &cobra.Command{
		Use:   "rm ID PREVIEW_ID|PORT",
		Short: "Delete a preview",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			p, err := findPreview(cmd.Context(), c, args[0], args[1])
			if err != nil {
				return err
			}
			return c.DeletePreview(cmd.Context(), args[0], p.ID)
		},
	}
	var printOnly bool
	open := &cobra.Command{
		Use:   "open ID [PORT]",
		Short: "Open a preview in the browser (signs you in with a one-time link)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			sel := ""
			if len(args) == 2 {
				sel = args[1]
			}
			p, err := findPreview(cmd.Context(), c, args[0], sel)
			if err != nil {
				return err
			}
			u := p.URL
			if p.Access != "public" {
				l, err := c.PreviewLink(cmd.Context(), args[0], p.ID)
				if err != nil {
					return err
				}
				u = l.URL
			}
			if printOnly {
				fmt.Fprintln(a.Out, u)
				return nil
			}
			fmt.Fprintln(a.Err, "opening", p.URL)
			return openBrowser(u)
		},
	}
	open.Flags().BoolVar(&printOnly, "print", false, "print the (one-time) URL instead of opening a browser")
	c.AddCommand(create, ls, rm, open)
	return c
}

// findPreview selects a preview by ID, by port, or the only/lowest one when sel is "".
func findPreview(ctx context.Context, c *client.Client, id, sel string) (types.Preview, error) {
	ps, err := c.ListPreviews(ctx, id)
	if err != nil {
		return types.Preview{}, err
	}
	for _, p := range ps {
		if sel == "" || p.ID == sel || strconv.Itoa(p.Port) == sel {
			return p, nil
		}
	}
	if sel == "" {
		return types.Preview{}, fmt.Errorf("%s has no previews: create one with `tupac sandbox preview create %s PORT`", id, id)
	}
	return types.Preview{}, fmt.Errorf("no preview %q on %s", sel, id)
}

func (a *App) sbEgressCmd() *cobra.Command {
	var allow, deny []string
	var logConns, clear bool
	cmd := &cobra.Command{
		Use:   "egress ID",
		Short: "Show or replace a sandbox's egress rules (applied live)",
		Example: `  tupac sandbox egress sbx-k7f3x9m2q4
  tupac sandbox egress sbx-k7f3x9m2q4 --allow pypi.org --allow files.pythonhosted.org:443
  tupac sandbox egress sbx-k7f3x9m2q4 --deny 203.0.113.0/24 --log-connections
  tupac sandbox egress sbx-k7f3x9m2q4 --clear`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			var sb types.Sandbox
			if !clear && len(allow)+len(deny) == 0 && !cmd.Flags().Changed("log-connections") {
				sb, err = c.GetSandbox(cmd.Context(), args[0])
			} else {
				sb, err = c.SetEgress(cmd.Context(), args[0], types.Egress{Allow: allow, Deny: deny, LogConnections: logConns})
			}
			if err != nil {
				return err
			}
			if a.g.jsonOut {
				return a.printJSON(sb.Network)
			}
			fmt.Fprintf(a.Out, "profile: %s\n", sb.Network.Profile)
			if eg := sb.Network.Egress; eg != nil {
				fmt.Fprintf(a.Out, "allow:   %s\ndeny:    %s\nlog:     %v\n", strings.Join(eg.Allow, ", "), strings.Join(eg.Deny, ", "), eg.LogConnections)
			} else {
				fmt.Fprintln(a.Out, "rules:   none (profile defaults)")
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringArrayVar(&allow, "allow", nil, "allow only these destinations: CIDR, IP or domain, optionally :port (repeatable)")
	f.StringArrayVar(&deny, "deny", nil, "deny these destinations (repeatable, wins over --allow)")
	f.BoolVar(&logConns, "log-connections", false, "emit a net.flow event for every outbound flow")
	f.BoolVar(&clear, "clear", false, "remove all rules")
	return cmd
}

func (a *App) sbPortForwardCmd() *cobra.Command {
	var addr string
	cmd := &cobra.Command{
		Use:   "port-forward ID [LOCAL:]REMOTE...",
		Short: "Forward local ports to sandbox ports over the API (no host port is opened on the TUPAC machine)",
		Example: `  tupac sandbox port-forward sbx-k7f3x9m2q4 5432
  tupac sandbox port-forward sbx-k7f3x9m2q4 8000:3000 9229`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			id := args[0]
			var ls []net.Listener
			defer func() {
				for _, l := range ls {
					l.Close()
				}
			}()
			var wg sync.WaitGroup
			for _, spec := range args[1:] {
				lp, rp, ok := strings.Cut(spec, ":")
				if !ok {
					rp = lp
				}
				remote, err := strconv.Atoi(rp)
				if err != nil || remote < 1 || remote > 65535 {
					return fmt.Errorf("bad port spec %q", spec)
				}
				l, err := net.Listen("tcp", net.JoinHostPort(addr, lp))
				if err != nil {
					return err
				}
				ls = append(ls, l)
				fmt.Fprintf(a.Err, "forwarding %s -> %s:%d\n", l.Addr(), id, remote)
				wg.Add(1)
				go func() {
					defer wg.Done()
					a.forward(cmd.Context(), l, func(ctx context.Context) (net.Conn, error) { return c.PortForward(ctx, id, remote) })
				}()
			}
			<-cmd.Context().Done()
			for _, l := range ls {
				l.Close()
			}
			wg.Wait()
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "address", "127.0.0.1", "local address to listen on")
	return cmd
}

// forward accepts local connections and pipes each one to a new tunnel.
func (a *App) forward(ctx context.Context, l net.Listener, dial func(context.Context) (net.Conn, error)) {
	for {
		lc, err := l.Accept()
		if err != nil {
			return
		}
		go func() {
			defer lc.Close()
			rc, err := dial(ctx)
			if err != nil {
				fmt.Fprintln(a.Err, "tunnel:", err)
				return
			}
			defer rc.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(rc, lc); done <- struct{}{} }()
			go func() { _, _ = io.Copy(lc, rc); done <- struct{}{} }()
			<-done
		}()
	}
}

func (a *App) sbVNCCmd() *cobra.Command {
	var port int
	var noOpen bool
	cmd := &cobra.Command{
		Use:   "vnc ID",
		Short: "Open the screen of a macOS sandbox (Screen Sharing over a WebSocket tunnel)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			id := args[0]
			l, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
			if err != nil {
				return err
			}
			defer l.Close()
			u := "vnc://" + l.Addr().String()
			fmt.Fprintf(a.Err, "VNC for %s at %s (Ctrl-C to stop)\n", id, u)
			if !noOpen {
				_ = openBrowser(u) // macOS opens Screen Sharing.app
			}
			go a.forward(cmd.Context(), l, func(ctx context.Context) (net.Conn, error) { return c.VNC(ctx, id) })
			<-cmd.Context().Done()
			return nil
		},
	}
	cmd.Flags().IntVar(&port, "port", 0, "local port (default: random)")
	cmd.Flags().BoolVar(&noOpen, "no-open", false, "do not launch the VNC viewer")
	return cmd
}

func (a *App) caCmd() *cobra.Command {
	c := &cobra.Command{Use: "ca", Short: "Trust TUPAC's internal preview CA on this computer"}
	// fetch downloads the CA. Over HTTPS the server's certificate is (by definition) not
	// trusted yet, so the download is trust-on-first-use, checked against a fingerprint.
	fetch := func(cmd *cobra.Command) ([]byte, string, error) {
		var pemBytes []byte
		ep, err := a.endpoint()
		if err != nil {
			return nil, "", err
		}
		if strings.HasPrefix(ep, "https://") {
			hc := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // verified by fingerprint below
			}}
			resp, err := hc.Get(strings.TrimSuffix(ep, "/") + "/v1/ca.crt")
			if err != nil {
				return nil, "", err
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				return nil, "", fmt.Errorf("GET /v1/ca.crt: %s", resp.Status)
			}
			if pemBytes, err = io.ReadAll(io.LimitReader(resp.Body, 1<<20)); err != nil {
				return nil, "", err
			}
		} else {
			cl, err := a.client(cmd.Context())
			if err != nil {
				return nil, "", err
			}
			if pemBytes, err = cl.CACert(cmd.Context()); err != nil {
				return nil, "", err
			}
		}
		b, _ := pem.Decode(pemBytes)
		if b == nil || b.Type != "CERTIFICATE" {
			return nil, "", errors.New("server returned no certificate")
		}
		sum := sha256.Sum256(b.Bytes)
		return pemBytes, strings.ToUpper(hex.EncodeToString(sum[:])), nil
	}
	show := &cobra.Command{
		Use:   "show",
		Short: "Print the CA certificate and its SHA-256 fingerprint",
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, fp, err := fetch(cmd)
			if err != nil {
				return err
			}
			fmt.Fprintf(a.Err, "SHA-256 fingerprint: %s\n", fp)
			_, err = a.Out.Write(p)
			return err
		},
	}
	var system, yes bool
	var wantFP string
	install := &cobra.Command{
		Use:   "install",
		Short: "Add the CA to this computer's trust store",
		Long: `Adds TUPAC's root CA to the trust store. The CA is X.509 name-constrained to the
preview base domain and to loopback/Tailscale addresses, so it cannot be used to
impersonate any other website. Compare the fingerprint with ` + "`tupac ca show`" + ` on the host.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, fp, err := fetch(cmd)
			if err != nil {
				return err
			}
			norm := func(s string) string { return strings.ToUpper(strings.NewReplacer(":", "", " ", "").Replace(s)) }
			switch {
			case wantFP != "":
				if norm(wantFP) != fp {
					return fmt.Errorf("fingerprint mismatch: server CA is %s, expected %s — not installing", fp, norm(wantFP))
				}
			case !yes:
				fmt.Fprintf(a.Err, "CA SHA-256 fingerprint: %s\nCompare it with `tupac ca show` on the TUPAC host. Trust it? [y/N] ", fp)
				var answer string
				_, _ = fmt.Fscanln(cmd.InOrStdin(), &answer)
				if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
					return errors.New("not installed")
				}
			}
			dir, err := os.UserConfigDir()
			if err != nil {
				return err
			}
			path := filepath.Join(dir, "tupac", "tupac-ca.crt")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(path, p, 0o644); err != nil {
				return err
			}
			fmt.Fprintf(a.Err, "CA saved to %s\nSHA-256 fingerprint: %s\n", path, fp)
			switch runtime.GOOS {
			case "darwin":
				args := []string{"add-trusted-cert", "-r", "trustRoot", "-p", "ssl"}
				if system {
					args = append([]string{"security"}, append(args, "-d", "-k", "/Library/Keychains/System.keychain", path)...)
					fmt.Fprintln(a.Err, "running: sudo", strings.Join(args, " "))
					return run(cmd.Context(), "sudo", args...)
				}
				home, _ := os.UserHomeDir()
				args = append(args, "-k", filepath.Join(home, "Library", "Keychains", "login.keychain-db"), path)
				fmt.Fprintln(a.Err, "running: security", strings.Join(args, " "), "(macOS asks for confirmation)")
				return run(cmd.Context(), "security", args...)
			case "linux":
				fmt.Fprintf(a.Out, "To trust it system-wide run:\n  sudo cp %s /usr/local/share/ca-certificates/tupac-ca.crt && sudo update-ca-certificates\n", path)
				fmt.Fprintln(a.Out, "Firefox and Chrome on Linux use their own stores: import it under Settings → Certificates.")
			default:
				fmt.Fprintf(a.Out, "Import %s into your trust store as a root certificate.\n", path)
			}
			return nil
		},
	}
	install.Flags().BoolVar(&system, "system", false, "macOS: trust for all users (System keychain, needs sudo)")
	install.Flags().StringVar(&wantFP, "fingerprint", "", "expected SHA-256 fingerprint (from `tupac ca show` on the host); skips the prompt")
	install.Flags().BoolVarP(&yes, "yes", "y", false, "trust without asking (only over the local socket or a trusted channel!)")
	c.AddCommand(show, install)
	return c
}

func run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
