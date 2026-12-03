// Command tupacd is the TUPAC daemon: REST/WebSocket/SSE API, state, scheduling and the
// compute worker for this Mac.
//
//	tupacd [--config path]
//	tupacd version
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/daemon"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		fmt.Println("tupacd", version.Get().String())
		return
	}
	cfgPath := flag.String("config", "", "configuration file")
	flag.Parse()
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tupacd:", err)
		os.Exit(2)
	}
	log := logging.New(os.Stderr, cfg.Logging.Format, cfg.Logging.Level).With("component", "tupacd")
	log.Info("starting", "version", version.Get().String(), "config", cfg.Source, "storage", cfg.Storage.Root)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	d, err := daemon.New(cfg, log, daemon.Options{})
	if err != nil {
		log.Error("startup failed", "err", err)
		os.Exit(1)
	}
	if err := d.Listen(); err != nil {
		log.Error("listen failed", "err", err)
		os.Exit(1)
	}
	if err := d.Serve(ctx); err != nil {
		log.Error("serve failed", "err", err)
		os.Exit(1)
	}
}
