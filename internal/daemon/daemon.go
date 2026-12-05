// Package daemon wires tupacd: SQLite state, engine, event bus, auth, API server,
// listeners and background maintenance loops.
package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/swissmarley/tupac/internal/platform"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/swissmarley/tupac/internal/api"
	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/cluster"
	"github.com/swissmarley/tupac/internal/config"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/events"
	"github.com/swissmarley/tupac/internal/netstack"
	"github.com/swissmarley/tupac/internal/pki"
	"github.com/swissmarley/tupac/internal/proxy"
	"github.com/swissmarley/tupac/internal/state"
	"github.com/swissmarley/tupac/internal/storage"
	"github.com/swissmarley/tupac/internal/tailscale"
	"google.golang.org/grpc"
)

// Daemon is a running tupacd.
type Daemon struct {
	Cfg    config.Config
	Log    *slog.Logger
	Store  *state.SQLiteStore
	Engine *engine.Engine
	Bus    *events.Bus
	Auth   *auth.Service
	API    *api.Server

	// Networking: per-sandbox netstacks, preview CA and certificates, Tailscale, preview proxy.
	Net        *netstack.Manager
	PKI        *pki.Authority
	ACME       *pki.ACME
	TS         tailscale.Node
	Proxy      *proxy.Server
	staticCert *tls.Certificate

	// Cluster: controller side (Ctrl, DP) or worker side (Identity, Worker).
	Ctrl          *cluster.Controller
	DP            *cluster.DataPlane
	Identity      *cluster.Identity
	Worker        *cluster.Worker
	grpc          *grpc.Server
	clusterLs     []net.Listener
	workerLs      []net.Listener
	workerStarted bool
	// ClusterAddrs are the controller's bound cluster endpoints (put into join tokens).
	ClusterAddrs []string

	mu        sync.Mutex
	servers   []*http.Server
	listeners []net.Listener
	previewLs []net.Listener
	dnsConns  []net.PacketConn
	pending   []pendingListener
	unlock    func()
	// Addrs are the bound API listener addresses (useful with port 0 in tests).
	Addrs []string
	// PreviewAddrs and DNSAddrs are the local preview proxy and DNS listener addresses.
	PreviewAddrs []string
	DNSAddrs     []string
}

// Options customize New (tests).
type Options struct {
	// Configure runs after the engine is built, before recovery (e.g. to fake host capacity).
	Configure func(*engine.Engine)
}

// New opens state, builds every component and runs crash recovery. It does not listen yet.
func New(cfg config.Config, log *slog.Logger, opt Options) (*Daemon, error) {
	if err := storage.CheckRoot(cfg.Storage.Root); err != nil {
		return nil, err
	}
	l := storage.NewLayout(cfg.Storage.Root)
	if err := l.Ensure(); err != nil {
		return nil, err
	}
	unlock, err := singleInstance(filepath.Join(l.State(), "tupacd.lock"))
	if err != nil {
		return nil, err
	}
	if err := writePIDFile(cfg.DaemonPIDFile()); err != nil {
		log.Warn("cannot write the PID file", "path", cfg.DaemonPIDFile(), "err", err)
	}
	d := &Daemon{Cfg: cfg, Log: log, unlock: unlock}
	ok := false
	defer func() {
		if !ok {
			d.close()
		}
	}()
	if d.Store, err = state.OpenSQLite(filepath.Join(l.State(), "tupac.db")); err != nil {
		return nil, err
	}
	if n, err := d.Store.ImportFileStore(l.State()); err != nil {
		return nil, fmt.Errorf("import legacy JSON state: %w", err)
	} else if n > 0 {
		log.Info("imported legacy JSON state into SQLite", "sandboxes", n)
	}
	if d.Engine, err = engine.OpenWithStore(cfg, log, d.Store); err != nil {
		return nil, err
	}
	d.Bus = events.New(d.Store, log)
	d.Engine.Events = d.Bus
	if d.Auth, err = auth.NewService(d.Store, filepath.Join(l.State(), "pepper")); err != nil {
		return nil, err
	}
	if err := d.setupNetwork(); err != nil {
		return nil, err
	}
	if opt.Configure != nil {
		opt.Configure(d.Engine)
	}
	if cfg.Guest.DarwinAgent == "" {
		cfg.Guest.DarwinAgent = siblingBinary("tupac-agent-darwin-arm64")
	}
	d.Cfg = cfg
	d.API = api.New(d.Engine, d.Auth, d.Bus, d.Store, cfg, log)
	d.wireAPI(d.API)
	if d.API.Sessions, err = auth.NewSessions(d.Auth, filepath.Join(l.State(), "ui.key")); err != nil {
		return nil, err
	}
	if err := d.setupCluster(); err != nil {
		return nil, fmt.Errorf("cluster: %w", err)
	}
	d.Engine.RestoreKillSwitch()
	rep, err := d.Engine.Recover(context.Background())
	if err != nil {
		return nil, fmt.Errorf("recover: %w", err)
	}
	log.Info("recovered state", "adopted", len(rep.Adopted), "crashed", len(rep.Crashed), "strayKilled", len(rep.StrayKilled), "orphanDirs", len(rep.OrphanDirs))
	d.Bus.Publish("daemon.started", "", "", map[string]any{"adopted": rep.Adopted, "crashed": rep.Crashed})
	ok = true
	return d, nil
}

func siblingBinary(name string) string {
	if p := platform.FindSibling(name); p != "" {
		return p
	}
	return name
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// singleInstance takes an exclusive lock so two daemons never share one state directory.
func singleInstance(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another tupacd is already running for this storage root (%s)", path)
	}
	_ = f.Truncate(0)
	_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// writePIDFile records this process in the runtime directory (see config.DaemonPIDFile).
func writePIDFile(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
}

// removePIDFile removes the PID file if it still names this process.
func removePIDFile(path string) {
	if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) == fmt.Sprint(os.Getpid()) {
		_ = os.Remove(path)
	}
}

// isLoopback reports whether a host:port binds only to loopback.
func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Listen binds every configured listener. Non-loopback TCP requires TLS; 0.0.0.0/:: is
// refused outright (RFC 0001 §4: never expose an API on all interfaces by default).
func (d *Daemon) Listen() error {
	var tlsCfg *tls.Config
	if d.Cfg.Server.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(d.Cfg.Server.TLSCert, d.Cfg.Server.TLSKey)
		if err != nil {
			return fmt.Errorf("tls: %w", err)
		}
		tlsCfg = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	}
	for _, spec := range d.Cfg.Server.Listen {
		var l net.Listener
		var err error
		if port, ok := tailnetPort(spec); ok {
			d.pending = append(d.pending, pendingListener{"api", port})
			continue
		}
		switch {
		case strings.HasPrefix(spec, "unix://"):
			path := strings.TrimPrefix(spec, "unix://")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return err
			}
			_ = os.Remove(path)
			if l, err = net.Listen("unix", path); err != nil {
				return err
			}
			// Owner (and group, for an admin group) only; peers are additionally checked by uid.
			if err := os.Chmod(path, 0o660); err != nil {
				l.Close()
				return err
			}
		default:
			addr := strings.TrimPrefix(spec, "tcp://")
			host, _, _ := net.SplitHostPort(addr)
			if host == "" || host == "0.0.0.0" || host == "::" {
				return fmt.Errorf("listener %q binds all interfaces; bind 127.0.0.1 or a Tailscale address", spec)
			}
			if !isLoopback(addr) && tlsCfg == nil {
				return fmt.Errorf("listener %q is not loopback: configure server.tls_cert/tls_key", spec)
			}
			if l, err = net.Listen("tcp", addr); err != nil {
				return err
			}
			if tlsCfg != nil {
				l = tls.NewListener(l, tlsCfg)
			}
		}
		d.listeners = append(d.listeners, l)
		d.Addrs = append(d.Addrs, l.Addr().Network()+"://"+l.Addr().String())
	}
	if err := d.listenNetwork(); err != nil {
		return err
	}
	return d.listenCluster()
}

// Serve serves all listeners and runs maintenance loops until ctx is cancelled, then shuts
// down gracefully. Running VMs are left running for the next start to re-adopt.
func (d *Daemon) Serve(ctx context.Context) error {
	if len(d.listeners) == 0 {
		if err := d.Listen(); err != nil {
			return err
		}
	}
	h := d.API.Handler()
	errc := make(chan error, len(d.listeners)+len(d.previewLs)+8)
	track := func(srv *http.Server, l net.Listener) {
		d.mu.Lock()
		d.servers = append(d.servers, srv)
		d.mu.Unlock()
		go func() {
			if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				errc <- err
			}
		}()
	}
	for _, l := range d.listeners {
		track(&http.Server{Handler: h, ConnContext: api.ConnContext, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}, l)
		d.Log.Info("listening", "addr", l.Addr().Network()+"://"+l.Addr().String())
	}
	var wg sync.WaitGroup
	loopCtx, stopLoops := context.WithCancel(ctx)
	defer stopLoops()
	d.serveNetwork(loopCtx, h, track)
	d.serveCluster(loopCtx, h, track)
	for _, a := range d.PreviewAddrs {
		d.Log.Info("listening", "addr", "tcp://"+a, "role", "preview")
	}
	d.startLoops(loopCtx, &wg)

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	d.Log.Info("shutting down")
	stopLoops()
	shutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d.mu.Lock()
	servers := append([]*http.Server(nil), d.servers...)
	d.mu.Unlock()
	for _, s := range servers {
		_ = s.Shutdown(shutCtx)
	}
	if d.grpc != nil {
		d.grpc.Stop()
	}
	wg.Wait()
	d.Engine.Shutdown(20 * time.Second)
	d.Bus.Publish("daemon.stopped", "", "", nil)
	d.close()
	return err
}

// Close releases resources of a daemon that was created but never served.
func (d *Daemon) Close() {
	for _, l := range d.listeners {
		l.Close()
	}
	for _, l := range append(append(d.previewLs, d.clusterLs...), d.workerLs...) {
		l.Close()
	}
	d.close()
}

func (d *Daemon) close() {
	d.closeNetwork()
	if d.Store != nil {
		d.Store.Close()
	}
	if d.unlock != nil {
		d.unlock()
		removePIDFile(d.Cfg.DaemonPIDFile())
	}
	for _, spec := range d.Cfg.Server.Listen {
		if p, ok := strings.CutPrefix(spec, "unix://"); ok {
			_ = os.Remove(p)
		}
	}
}

func every(ctx context.Context, wg *sync.WaitGroup, interval time.Duration, fn func(context.Context)) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				fn(ctx)
			}
		}
	}()
}

// startLoops runs periodic maintenance (RFC 0001 §9.5).
func (d *Daemon) startLoops(ctx context.Context, wg *sync.WaitGroup) {
	e := d.Engine
	// Warm pools fill in the background: a member takes a pull, a boot and a sleep.
	fillPools := func() { e.Go(e.FillPools) }
	fillPools()
	// VMs that end on their own are noticed within seconds, so restart policies act promptly.
	every(ctx, wg, 5*time.Second, func(ctx context.Context) {
		e.CheckExits(ctx)
		e.RestartDue(ctx)
	})
	every(ctx, wg, 30*time.Second, func(ctx context.Context) {
		destroyed, slept := e.ReapExpired(ctx)
		if len(destroyed)+len(slept) > 0 {
			d.Log.Info("lifecycle reaper", "destroyed", destroyed, "slept", slept)
		}
		e.DispatchQueue(ctx)
		fillPools()
	})
	every(ctx, wg, 2*time.Minute, func(ctx context.Context) {
		if _, err := e.Recover(ctx); err != nil {
			d.Log.Error("periodic recover", "err", err)
		}
	})
	enforceImageCache := func() {
		if _, err := e.EnforceImageCache(); err != nil {
			d.Log.Error("image cache policy", "err", err)
		}
	}
	e.Go(func(context.Context) { enforceImageCache() })
	every(ctx, wg, time.Hour, func(ctx context.Context) {
		enforceImageCache()
		_, _ = e.Storage.EmptyTrash(d.Cfg.Storage.TrashGrace.D())
		_, _ = d.Store.PruneTombstones(7*24*time.Hour, time.Now())
		_, _ = d.Store.PruneEvents(time.Now().Add(-30 * 24 * time.Hour))
		_ = d.Store.PurgeIdem(time.Now().Add(-24 * time.Hour))
		backup := filepath.Join(e.Storage.Layout.State(), "backups", "tupac-"+time.Now().UTC().Format("2006010215")+".db")
		_ = os.MkdirAll(filepath.Dir(backup), 0o700)
		if err := d.Store.Backup(backup); err != nil {
			d.Log.Error("state backup", "err", err)
		}
		pruneBackups(filepath.Dir(backup), 24)
	})
}

// pruneBackups keeps the newest n backups.
func pruneBackups(dir string, n int) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) <= n {
		return
	}
	for _, e := range entries[:len(entries)-n] { // ReadDir sorts by name = by time
		_ = os.Remove(filepath.Join(dir, e.Name()))
	}
}
