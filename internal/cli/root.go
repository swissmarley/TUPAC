// Package cli implements the `tupac` command line. In Phase 2 it drives the engine
// directly on the local host ("local mode"); Phase 3 turns it into an API client.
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
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/version"
)

type globals struct {
	configPath string
	logLevel   string
	jsonOut    bool
	verbose    bool
}

// App holds shared CLI state.
type App struct {
	g      globals
	Out    io.Writer
	Err    io.Writer
	cfg    *config.Config
	engine *engine.Engine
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

	root.AddCommand(
		app.versionCmd(), app.doctorCmd(), app.initCmd(), app.guestCmd(), app.imageCmd(),
		app.sandboxCmd(), app.statusCmd(), app.recoverCmd(), app.gcCmd(),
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
		if p.RetryAfter > 0 {
			fmt.Fprintf(w, "       retry after %s, or create with --queue to wait for capacity\n", p.RetryAfter)
		}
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

// openEngine loads config, opens the engine and reconciles state (cheap and idempotent).
func (a *App) openEngine(ctx context.Context) (*engine.Engine, error) {
	if a.engine != nil {
		return a.engine, nil
	}
	cfg, err := a.config()
	if err != nil {
		return nil, err
	}
	e, err := engine.Open(cfg, a.logger())
	if err != nil {
		return nil, err
	}
	rep, err := e.Recover(ctx)
	if err != nil {
		return nil, fmt.Errorf("recover: %w", err)
	}
	if len(rep.Crashed)+len(rep.StrayKilled)+len(rep.Interrupted) > 0 && !a.g.jsonOut {
		fmt.Fprintf(a.Err, "note: recovered state (crashed: %v, interrupted: %v, stray vmm killed: %v)\n", rep.Crashed, rep.Interrupted, rep.StrayKilled)
	}
	a.engine = e
	return e, nil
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
