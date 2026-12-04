// Command tupac-agent is the in-guest agent. Inside a Linux microVM it is the initramfs's
// /init (PID 1); in macOS guests it runs as a LaunchDaemon:
//
//	tupac-agent serve --listen vsock:1024
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/swissmarley/tupac/internal/agent"
	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/version"
)

func main() {
	log := logging.New(os.Stderr, "json", os.Getenv("TUPAC_LOG_LEVEL")).With("component", "agent")
	slog.SetDefault(log)

	// As PID 1 the kernel starts us with no arguments.
	if os.Getpid() == 1 && (len(os.Args) < 2 || os.Args[1] == "init") {
		if err := agent.RunInit(log); err != nil {
			log.Error("init failed; powering off", "err", err)
			agent.EmergencyPowerOff()
		}
		select {}
	}

	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "serve":
		fs := flag.NewFlagSet("serve", flag.ExitOnError)
		listen := fs.String("listen", "vsock:1024", "listen address: vsock:<port> | unix:<path> | tcp:<host:port>")
		supervised := fs.Bool("supervised", false, "running under the TUPAC init supervisor")
		_ = fs.Parse(os.Args[2:])
		if runtime.GOOS == "darwin" {
			// Record why launchd (or anything else) stopped the agent: the log is the only
			// trace left in a macOS guest.
			sigs := make(chan os.Signal, 1)
			signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
			go func() {
				sig := <-sigs
				log.Info("signal received; exiting", "signal", sig.String())
				os.Exit(0)
			}()
		}
		l, err := agent.Listen(*listen)
		if err != nil {
			log.Error("listen failed", "err", err)
			os.Exit(1)
		}
		srv := agent.NewServer(log)
		srv.Supervised = *supervised
		if err := srv.Serve(l); err != nil {
			log.Error("serve failed", "err", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version.Get().String())
	default:
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: tupac-agent serve [--listen vsock:1024] | version")
}
