package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func (a *App) dashboardCmd() *cobra.Command {
	var printOnly bool
	cmd := &cobra.Command{
		Use:   "dashboard",
		Short: "Open the web dashboard (signs the browser in with a one-time link)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client(cmd.Context())
			if err != nil {
				return err
			}
			base, err := a.webBase()
			if err != nil {
				return err
			}
			s, err := c.UISession(cmd.Context())
			if err != nil {
				return err
			}
			u := strings.TrimSuffix(base, "/") + s.Path
			if printOnly {
				fmt.Fprintln(a.Out, u)
				return nil
			}
			fmt.Fprintln(a.Err, "opening the dashboard at", base)
			return openBrowser(u)
		},
	}
	cmd.Flags().BoolVar(&printOnly, "print", false, "print the one-time URL (valid 2 minutes) instead of opening a browser")
	return cmd
}

// webBase is the browser-reachable API base URL: the --host/TUPAC_HOST endpoint if it is
// HTTP(S), else the first TCP listener of the local configuration.
func (a *App) webBase() (string, error) {
	ep, err := a.endpoint()
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(ep, "http://") || strings.HasPrefix(ep, "https://") {
		return ep, nil
	}
	cfg, err := a.config()
	if err != nil {
		return "", err
	}
	for _, l := range cfg.Server.Listen {
		if strings.HasPrefix(l, "unix://") || strings.HasPrefix(l, "tailscale:") {
			continue
		}
		scheme := "http://"
		if cfg.Server.TLSCert != "" {
			scheme = "https://"
		}
		return scheme + strings.TrimPrefix(l, "tcp://"), nil
	}
	return "", errors.New("no TCP API listener for the browser: add 127.0.0.1:7443 to server.listen")
}
