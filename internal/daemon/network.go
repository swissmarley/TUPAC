package daemon

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/swissmarley/tupac/internal/api"
	"github.com/swissmarley/tupac/internal/engine"
	"github.com/swissmarley/tupac/internal/netstack"
	"github.com/swissmarley/tupac/internal/pki"
	"github.com/swissmarley/tupac/internal/proxy"
	"github.com/swissmarley/tupac/internal/tailscale"
)

// pendingListener is a tailnet listener bound once Tailscale is up.
type pendingListener struct {
	kind string // api | preview | dns
	port int
}

// setupNetwork builds the netstack, PKI, Tailscale node and preview proxy (RFC 0001 §8).
func (d *Daemon) setupNetwork() error {
	cfg, log := d.Cfg, d.Log
	state := d.Engine.Storage.Layout.State()
	if cfg.Network.Mode != "nat" {
		d.Net = netstack.NewManager(log)
		d.Net.Upstreams = cfg.Network.DNSUpstreams
		d.Net.OnFlow = func(ev netstack.FlowEvent) { d.Bus.Publish("net.flow", ev.SandboxID, "", ev) }
		d.Engine.Network = &engine.NetstackNetwork{M: d.Net, RuntimeDir: cfg.Server.RuntimeDir}
	}
	var err error
	d.TS, err = tailscale.Open(cfg.Tailscale, filepath.Join(state, "tsnet"), log)
	if err != nil {
		// Tailscale is optional at runtime: local listeners keep working; doctor reports it.
		log.Warn("tailscale unavailable", "mode", cfg.Tailscale.Mode, "err", err)
		d.TS = nil
	}
	switch cfg.Preview.Mode {
	case "internal-ca":
		if d.PKI, err = pki.Open(filepath.Join(state, "pki"), cfg.Preview.BaseDomain); err != nil {
			return err
		}
		d.refreshCertAddrs()
	case "acme":
		if d.ACME, err = pki.StartACME(context.Background(), cfg.Preview.BaseDomain, cfg.Preview.ACME, filepath.Join(state, "acme"), log); err != nil {
			log.Error("acme certificate management failed to start (previews fall back to no TLS cert)", "err", err)
		}
	}
	if cfg.Preview.CertFile != "" {
		c, err := tls.LoadX509KeyPair(cfg.Preview.CertFile, cfg.Preview.KeyFile)
		if err != nil {
			return fmt.Errorf("preview certificate: %w", err)
		}
		d.staticCert = &c
	}
	if d.Proxy, err = proxy.New(d.Engine, filepath.Join(state, "preview.key"), log); err != nil {
		return err
	}
	d.Proxy.Configure(cfg.Preview.Mode, cfg.Preview.BaseDomain, cfg.Preview.SessionTTL.D())
	d.Proxy.Verify = d.Auth.Verify
	d.Proxy.Identities = cfg.Tailscale.Identities
	if d.TS != nil {
		d.Proxy.WhoIs = d.TS.WhoIs
		go func() {
			<-d.TS.Ready()
			d.refreshCertAddrs()
			if cfg.Preview.Mode == "tailnet-path" && d.TS.DNSName() != "" {
				d.Engine.SetPreviewBase(d.TS.DNSName())
				d.Proxy.Configure("tailnet-path", d.TS.DNSName(), 0)
			}
		}()
	}
	return nil
}

// wireAPI hands network features to the API server.
func (d *Daemon) wireAPI(s *api.Server) {
	s.Previews = d.Proxy
	if d.PKI != nil {
		s.CACert = d.PKI.CACertPEM
	}
	if d.TS != nil {
		s.WhoIs = d.TS.WhoIs
	}
}

// refreshCertAddrs puts loopback and the tailnet addresses into the internal-CA certificate.
func (d *Daemon) refreshCertAddrs() {
	if d.PKI == nil {
		return
	}
	ips := []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback}
	if d.TS != nil {
		for _, a := range d.TS.Addrs() {
			ips = append(ips, a.AsSlice())
		}
	}
	d.PKI.SetAddresses(ips, []string{"api." + d.PKI.BaseDomain()})
}

// getCertificate picks the certificate for a TLS handshake on the preview or tailnet API
// listeners: operator certificate > ACME/internal CA for the base domain > Tailscale's
// certificate for the node's MagicDNS name > internal CA (IP access).
func (d *Daemon) getCertificate(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if d.staticCert != nil {
		return d.staticCert, nil
	}
	name := strings.ToLower(hi.ServerName)
	base := d.Cfg.Preview.BaseDomain
	inBase := name == base || strings.HasSuffix(name, "."+base)
	switch {
	case inBase && d.ACME != nil:
		return d.ACME.GetCertificate(hi)
	case inBase && d.PKI != nil:
		return d.PKI.Certificate()
	case d.TS != nil && name != "" && strings.HasSuffix(name, ".ts.net"):
		return d.TS.GetCertificate(hi)
	case d.PKI != nil:
		return d.PKI.Certificate()
	}
	return nil, errors.New("no certificate for " + name)
}

func (d *Daemon) tlsConfig() *tls.Config {
	return &tls.Config{GetCertificate: d.getCertificate, MinVersion: tls.VersionTLS12, NextProtos: []string{"h2", "http/1.1"}}
}

func tailnetPort(spec string) (int, bool) {
	ps, ok := strings.CutPrefix(spec, "tailscale:")
	if !ok {
		return 0, false
	}
	p, err := strconv.Atoi(ps)
	return p, err == nil && p > 0 && p < 65536
}

// listenNetwork binds the preview proxy and DNS listeners (local ones now, tailnet ones
// once Tailscale is up).
func (d *Daemon) listenNetwork() error {
	if d.Proxy == nil {
		return nil
	}
	for _, spec := range d.Cfg.Preview.Listen {
		if port, ok := tailnetPort(spec); ok {
			d.pending = append(d.pending, pendingListener{"preview", port})
			continue
		}
		host, _, err := net.SplitHostPort(spec)
		if err != nil {
			return fmt.Errorf("preview.listen %q: %w", spec, err)
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			return fmt.Errorf("preview.listen %q binds all interfaces; bind 127.0.0.1 or use tailscale:<port>", spec)
		}
		l, err := net.Listen("tcp", spec)
		if err != nil {
			return fmt.Errorf("preview listener: %w", err)
		}
		d.previewLs = append(d.previewLs, tls.NewListener(l, d.tlsConfig()))
		d.PreviewAddrs = append(d.PreviewAddrs, l.Addr().String())
	}
	if d.Cfg.Preview.Mode == "tailnet-path" {
		return nil // MagicDNS resolves the node name; no DNS responder needed
	}
	for _, spec := range d.Cfg.Preview.DNSListen {
		if port, ok := tailnetPort(spec); ok {
			d.pending = append(d.pending, pendingListener{"dns", port})
			continue
		}
		pc, err := net.ListenPacket("udp", spec)
		if err != nil {
			// Not fatal: previews still work by IP/hosts entries, only local name resolution
			// of *.<base_domain> is missing. (5353, an old default, is mDNS on macOS.)
			d.Log.Error("preview DNS listener unavailable: set [preview] dns_listen to a free port (e.g. \"127.0.0.1:53535\") and re-run `sudo tupac init --system --force` to update /etc/resolver",
				"addr", spec, "err", err)
			continue
		}
		d.dnsConns = append(d.dnsConns, pc)
		d.DNSAddrs = append(d.DNSAddrs, pc.LocalAddr().String())
	}
	return nil
}

func (d *Daemon) dnsResponder() *proxy.DNSResponder {
	return &proxy.DNSResponder{Base: d.Cfg.Preview.BaseDomain, Log: d.Log, Addrs: func(local netip.Addr) []netip.Addr {
		if local.IsLoopback() {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.IPv6Loopback()}
		}
		if d.TS != nil && tailscale.IsTailnetAddr(local) {
			return d.TS.Addrs()
		}
		return nil
	}}
}

// serveNetwork starts the preview/DNS servers and, once Tailscale is ready, the tailnet
// listeners. track registers servers for graceful shutdown.
func (d *Daemon) serveNetwork(ctx context.Context, apiHandler http.Handler, track func(*http.Server, net.Listener)) {
	newSrv := func(h http.Handler) *http.Server {
		return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	}
	for _, l := range d.previewLs {
		track(newSrv(d.Proxy), l)
	}
	resp := d.dnsResponder()
	for _, pc := range d.dnsConns {
		go func(pc net.PacketConn) { _ = resp.Serve(pc) }(pc)
	}
	if len(d.pending) == 0 {
		return
	}
	if d.TS == nil {
		d.Log.Warn("tailnet listeners configured but Tailscale is not available; serving locally only", "count", len(d.pending))
		return
	}
	go func() {
		select {
		case <-ctx.Done():
			return
		case <-d.TS.Ready():
		}
		for _, p := range d.pending {
			if d.bindTailnetCluster(ctx, p, apiHandler, track) {
				continue
			}
			switch p.kind {
			case "dns":
				pc, err := d.TS.ListenPacket(p.port)
				if err != nil {
					d.Log.Error("tailnet DNS listener", "port", p.port, "err", err)
					continue
				}
				d.mu.Lock()
				d.dnsConns = append(d.dnsConns, pc)
				d.mu.Unlock()
				go func() { _ = resp.Serve(pc) }()
				d.Log.Info("listening", "addr", "tailnet udp :"+strconv.Itoa(p.port), "role", "preview-dns")
			default:
				l, err := d.TS.Listen(p.port)
				if err != nil {
					d.Log.Error("tailnet listener", "kind", p.kind, "port", p.port, "err", err)
					continue
				}
				h := http.Handler(d.Proxy)
				if p.kind == "api" {
					h = apiHandler
				}
				track(newSrv(h), tls.NewListener(l, d.tlsConfig()))
				d.Log.Info("listening", "addr", "tailnet tcp :"+strconv.Itoa(p.port), "role", p.kind)
			}
		}
	}()
}

func tlsListener(l net.Listener, c *tls.Config) net.Listener { return tls.NewListener(l, c) }

func (d *Daemon) closeNetwork() {
	d.mu.Lock()
	for _, pc := range d.dnsConns {
		pc.Close()
	}
	d.dnsConns = nil
	d.mu.Unlock()
	if d.Net != nil {
		d.Net.Close()
	}
	if d.TS != nil {
		_ = d.TS.Close()
	}
}
