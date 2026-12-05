// Package cli implements the `tupac` command line: a client of the tupacd API, plus the
// host commands (init, doctor, service, up/down) that run on the Mac itself.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/version"
	"github.com/swissmarley/tupac/pkg/client"
)

type globals struct {
	configPath string
	logLevel   string
	jsonOut    bool
	verbose    bool
	host       string
	token      string
}

// App holds shared CLI state.
type App struct {
	g   globals
	Out io.Writer
	Err io.Writer
	cfg *config.Config
	api *client.Client
}

// NewRoot builds the command tree.
func NewRoot() *cobra.Command {
	app := &App{Out: os.Stdout, Err: os.Stderr}
	root := &cobra.Command{
		Use:           "tupac",
		Short:         "TUPAC — The Unified Private Apple Cloud",
		Long:          "TUPAC turns an Apple Silicon Mac into a private compute cloud of Linux microVMs and macOS VMs.",
		SilenceUsage:  true,
		SilenceErrors: true,
		Version:       version.Get().String(),
	}
	root.PersistentFlags().StringVar(&app.g.configPath, "config", "", "configuration file (default: $TUPAC_CONFIG, system, then ~/.config/tupac/tupac.toml)")
	root.PersistentFlags().StringVar(&app.g.logLevel, "log-level", "", "log level: debug|info|warn|error (default warn, info with -v)")
	root.PersistentFlags().BoolVar(&app.g.jsonOut, "json", false, "machine-readable JSON output")
	root.PersistentFlags().BoolVarP(&app.g.verbose, "verbose", "v", false, "verbose logging")
	root.PersistentFlags().StringVar(&app.g.host, "host", "", "API endpoint: unix:///path.sock or http(s)://host:port (default: $TUPAC_HOST, then the local daemon socket)")
	root.PersistentFlags().StringVar(&app.g.token, "token", "", "API key (default: $TUPAC_TOKEN, then ~/.config/tupac/credentials)")

	root.AddCommand(
		app.versionCmd(), app.doctorCmd(), app.initCmd(), app.guestCmd(), app.upCmd(), app.downCmd(), app.serviceCmd(), app.uninstallCmd(),
		app.statusCmd(), app.imageCmd(), app.sandboxCmd(), app.snapshotCmd(), app.processCmd(), app.keyCmd(),
		app.eventsCmd(), app.panicCmd(), app.caCmd(), app.nodeCmd(), app.dashboardCmd(),
	)
	return root
}

// Main runs the CLI and returns the process exit code.
func Main() int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	cmd := NewRoot()
	if err := cmd.ExecuteContext(ctx); err != nil {
		var ee exitError
		if errors.As(err, &ee) {
			return ee.code
		}
		printError(os.Stderr, err)
		return 1
	}
	return 0
}

type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func printError(w io.Writer, err error) {
	if p, ok := sandbox.AsProblem(err); ok {
		fmt.Fprintf(w, "error: %s (HTTP %d, %s)\n", p.Error(), p.Status, p.URI())
		return
	}
	var ae *client.Error
	if errors.As(err, &ae) {
		fmt.Fprintln(w, "error:", ae.Error())
		if ae.RetryAfter > 0 && (strings.HasSuffix(ae.Type, "-exhausted") || strings.HasSuffix(ae.Type, "foreign-macos-vm")) {
			fmt.Fprintf(w, "       retry after %s, or create with --queue to wait for capacity\n", ae.RetryAfter)
		}
		if ae.Status == 401 {
			fmt.Fprintln(w, "       pass --token / $TUPAC_TOKEN, or use the local daemon socket as the daemon's user")
		}
		return
	}
	if errors.Is(err, errNoDaemon) {
		fmt.Fprintln(w, "error:", err)
		fmt.Fprintln(w, "       start it with `tupac up` (or `sudo tupac service install`)")
		return
	}
	fmt.Fprintln(w, "error:", err)
}

func (a *App) logger() *slog.Logger {
	level := a.g.logLevel
	if level == "" {
		level = "warn"
		if a.g.verbose {
			level = "info"
		}
	}
	return logging.New(a.Err, "text", level)
}

func (a *App) config() (config.Config, error) {
	if a.cfg != nil {
		return *a.cfg, nil
	}
	c, err := config.Load(a.g.configPath)
	if err != nil {
		return c, err
	}
	a.cfg = &c
	return c, nil
}

func (a *App) printJSON(v any) error {
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (a *App) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if a.g.jsonOut {
				return a.printJSON(version.Get())
			}
			fmt.Fprintln(a.Out, "tupac", version.Get().String())
			return nil
		},
	}
}

func parseEnv(kvs []string) (map[string]string, error) {
	m := map[string]string{}
	for _, kv := range kvs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid --env %q (want KEY=VALUE)", kv)
		}
		m[k] = v
	}
	return m, nil
}
