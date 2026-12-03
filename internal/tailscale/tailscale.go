// Package tailscale connects tupacd to a tailnet (RFC 0001 §8.6): either as its own node via
// the embedded tsnet library (mode "tsnet") or through the host's Tailscale app (mode
// "host"). It provides tailnet listeners, the node's addresses, WhoIs caller identity and
// Tailscale-issued certificates for the node's MagicDNS name.
package tailscale

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"tailscale.com/client/local"
	"tailscale.com/tsnet"

	"github.com/swissmarley/tupac/internal/config"
)

// Tailnet address ranges.
var (
	CGNAT = netip.MustParsePrefix("100.64.0.0/10")
	ULA   = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

// IsTailnetAddr reports whether a is a Tailscale address.
func IsTailnetAddr(a netip.Addr) bool {
	a = a.Unmap()
	return CGNAT.Contains(a) || ULA.Contains(a)
}

// ErrNotConfigured means tsnet mode has neither a stored node identity nor an auth key.
var ErrNotConfigured = errors.New("tailscale: tsnet node not set up yet: run `tupac init --tailscale-authkey <key>` (or set TS_AUTHKEY)")

// Identity is a tailnet caller.
type Identity struct {
	Login string   `json:"login"`
	Node  string   `json:"node"`
	Tags  []string `json:"tags,omitempty"`
}

// Keys returns the identity's names used for scope mapping: login, then tags.
func (i *Identity) Keys() []string { return append([]string{i.Login}, i.Tags...) }

// Node is a tailnet attachment.
type Node interface {
	Mode() string
	// Ready is closed once the node has tailnet addresses.
	Ready() <-chan struct{}
	Addrs() []netip.Addr
	Listen(port int) (net.Listener, error)
	ListenPacket(port int) (net.PacketConn, error)
	WhoIs(ctx context.Context, remoteAddr string) (*Identity, error)
	// GetCertificate serves Tailscale-issued certificates for the node's MagicDNS name.
	GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
	// DNSName is the node's MagicDNS name ("tupac.example-tailnet.ts.net"), if known.
	DNSName() string
	Close() error
}

// Open attaches to the tailnet per cfg; mode "off" returns (nil, nil). It does not block
// on login: Ready reports when the node is usable.
func Open(cfg config.Tailscale, stateDir string, log *slog.Logger) (Node, error) {
	switch cfg.Mode {
	case "off", "":
		return nil, nil
	case "host":
		return openHost(log)
	case "tsnet":
		return openTSNet(cfg, stateDir, log)
	}
	return nil, fmt.Errorf("tailscale: unknown mode %q", cfg.Mode)
}

func whoIs(ctx context.Context, lc *local.Client, remote string) (*Identity, error) {
	r, err := lc.WhoIs(ctx, remote)
	if err != nil {
		return nil, err
	}
	id := &Identity{Login: r.UserProfile.LoginName, Node: strings.TrimSuffix(r.Node.Name, ".")}
	if r.Node.IsTagged() {
		id.Login = ""
		id.Tags = slices.Clone(r.Node.Tags)
	}
	return id, nil
}

// ---- tsnet mode ----

type tsnetNode struct {
	srv   *tsnet.Server
	lc    *local.Client
	ready chan struct{}
	log   *slog.Logger

	mu      sync.Mutex
	addrs   []netip.Addr
	name    string
	keyFile string
}

func openTSNet(cfg config.Tailscale, stateDir string, log *slog.Logger) (Node, error) {
	dir := cfg.StateDir
	if dir == "" {
		dir = stateDir
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	authKey := os.Getenv("TS_AUTHKEY")
	defaultKey := filepath.Join(dir, "authkey") // written by `tupac init --tailscale-authkey`
	if b, err := os.ReadFile(defaultKey); err == nil && cfg.AuthKeyFile == "" {
		authKey = strings.TrimSpace(string(b))
	}
	if cfg.AuthKeyFile != "" {
		b, err := os.ReadFile(cfg.AuthKeyFile)
		if err != nil {
			return nil, fmt.Errorf("tailscale: auth key: %w", err)
		}
		authKey = strings.TrimSpace(string(b))
	}
	if authKey == "" {
		if _, err := os.Stat(filepath.Join(dir, "tailscaled.state")); err != nil {
			return nil, ErrNotConfigured
		}
	}
	hostname := cfg.Hostname
	if hostname == "" {
		hostname = "tupac"
	}
	n := &tsnetNode{ready: make(chan struct{}), log: log, keyFile: defaultKey}
	n.srv = &tsnet.Server{
		Dir: dir, Hostname: hostname, AuthKey: authKey, ControlURL: cfg.ControlURL,
		UserLogf: func(format string, args ...any) {
			log.Info("tailscale: " + strings.TrimSpace(fmt.Sprintf(format, args...)))
		},
	}
	if err := n.srv.Start(); err != nil {
		return nil, fmt.Errorf("tailscale: start tsnet: %w", err)
	}
	lc, err := n.srv.LocalClient()
	if err != nil {
		n.srv.Close()
		return nil, err
	}
	n.lc = lc
	go n.waitUp()
	return n, nil
}

func (n *tsnetNode) waitUp() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := n.srv.Up(ctx)
	if err != nil {
		n.log.Error("tailscale: tsnet did not come up", "err", err)
		return
	}
	n.mu.Lock()
	n.addrs = slices.Clone(st.TailscaleIPs)
	if st.Self != nil {
		n.name = strings.TrimSuffix(st.Self.DNSName, ".")
	}
	n.mu.Unlock()
	n.log.Info("tailscale: tsnet node up", "name", n.name, "addrs", n.addrs)
	// The node identity is now in the state directory; the one-time auth key is not needed.
	if err := os.Remove(n.keyFile); err == nil {
		n.log.Info("tailscale: removed the stored auth key after login")
	}
	close(n.ready)
}

func (n *tsnetNode) Mode() string           { return "tsnet" }
func (n *tsnetNode) Ready() <-chan struct{} { return n.ready }
func (n *tsnetNode) Addrs() []netip.Addr {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.addrs)
}
func (n *tsnetNode) DNSName() string { n.mu.Lock(); defer n.mu.Unlock(); return n.name }
func (n *tsnetNode) Listen(port int) (net.Listener, error) {
	return n.srv.Listen("tcp", fmt.Sprintf(":%d", port))
}
func (n *tsnetNode) ListenPacket(port int) (net.PacketConn, error) {
	var conns []net.PacketConn
	for _, a := range n.Addrs() {
		c, err := n.srv.ListenPacket("udp", netip.AddrPortFrom(a, uint16(port)).String())
		if err != nil {
			for _, c := range conns {
				c.Close()
			}
			return nil, err
		}
		conns = append(conns, c)
	}
	if len(conns) == 0 {
		return nil, errors.New("tailscale: node has no addresses yet")
	}
	return conns[0], nil // IPv4 first; MagicDNS split DNS uses the 100.x address
}
func (n *tsnetNode) WhoIs(ctx context.Context, remote string) (*Identity, error) {
	return whoIs(ctx, n.lc, remote)
}
func (n *tsnetNode) GetCertificate(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return n.lc.GetCertificate(hi)
}
func (n *tsnetNode) Close() error { return n.srv.Close() }

// ---- host mode ----

type hostNode struct {
	lc    *local.Client
	ready chan struct{}
	addrs []netip.Addr
	name  string
}

func openHost(log *slog.Logger) (Node, error) {
	n := &hostNode{lc: &local.Client{}, ready: make(chan struct{})}
	n.addrs = InterfaceAddrs()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if st, err := n.lc.Status(ctx); err == nil && st.Self != nil {
		n.name = strings.TrimSuffix(st.Self.DNSName, ".")
		if len(n.addrs) == 0 {
			n.addrs = slices.Clone(st.TailscaleIPs)
		}
	} else if err != nil {
		log.Warn("tailscale: host LocalAPI unavailable (WhoIs and certificates disabled)", "err", err)
	}
	if len(n.addrs) == 0 {
		return nil, errors.New("tailscale: host mode, but no Tailscale address found on this Mac (is the Tailscale app connected?)")
	}
	close(n.ready)
	return n, nil
}

// InterfaceAddrs returns the host's Tailscale addresses.
func InterfaceAddrs() []netip.Addr {
	var out []netip.Addr
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		as, _ := ifc.Addrs()
		for _, a := range as {
			if p, err := netip.ParsePrefix(a.String()); err == nil && IsTailnetAddr(p.Addr()) {
				out = append(out, p.Addr().Unmap())
			}
		}
	}
	slices.SortFunc(out, func(a, b netip.Addr) int { return a.Compare(b) })
	return out
}

func (n *hostNode) Mode() string           { return "host" }
func (n *hostNode) Ready() <-chan struct{} { return n.ready }
func (n *hostNode) Addrs() []netip.Addr    { return slices.Clone(n.addrs) }
func (n *hostNode) DNSName() string        { return n.name }
func (n *hostNode) Listen(port int) (net.Listener, error) {
	var ls []net.Listener
	for _, a := range n.addrs {
		l, err := net.Listen("tcp", netip.AddrPortFrom(a, uint16(port)).String())
		if err != nil {
			for _, l := range ls {
				l.Close()
			}
			return nil, err
		}
		ls = append(ls, l)
	}
	return MultiListener(ls...), nil
}
func (n *hostNode) ListenPacket(port int) (net.PacketConn, error) {
	for _, a := range n.addrs {
		if a.Is4() {
			return net.ListenPacket("udp", netip.AddrPortFrom(a, uint16(port)).String())
		}
	}
	return net.ListenPacket("udp", netip.AddrPortFrom(n.addrs[0], uint16(port)).String())
}
func (n *hostNode) WhoIs(ctx context.Context, remote string) (*Identity, error) {
	return whoIs(ctx, n.lc, remote)
}
func (n *hostNode) GetCertificate(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return n.lc.GetCertificate(hi)
}
func (n *hostNode) Close() error { return nil }

// MultiListener merges listeners into one.
func MultiListener(ls ...net.Listener) net.Listener {
	if len(ls) == 1 {
		return ls[0]
	}
	m := &multi{ls: ls, conns: make(chan net.Conn), done: make(chan struct{})}
	for _, l := range ls {
		go func(l net.Listener) {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				select {
				case m.conns <- c:
				case <-m.done:
					c.Close()
					return
				}
			}
		}(l)
	}
	return m
}

type multi struct {
	ls    []net.Listener
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (m *multi) Accept() (net.Conn, error) {
	select {
	case c := <-m.conns:
		return c, nil
	case <-m.done:
		return nil, net.ErrClosed
	}
}
func (m *multi) Close() error {
	m.once.Do(func() {
		close(m.done)
		for _, l := range m.ls {
			l.Close()
		}
	})
	return nil
}
func (m *multi) Addr() net.Addr { return m.ls[0].Addr() }
