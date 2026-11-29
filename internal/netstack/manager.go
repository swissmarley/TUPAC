package netstack

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNotAttached is returned for sandboxes without a network endpoint.
var ErrNotAttached = errors.New("netstack: sandbox has no network endpoint")

// Manager owns the per-sandbox endpoints.
type Manager struct {
	Log    *slog.Logger
	Dialer Dialer
	// Upstreams overrides DNS resolvers ("host:port"); empty = profile defaults.
	Upstreams []string
	// OnFlow receives flow events (denied flows always, allowed ones with LogConnections).
	OnFlow func(FlowEvent)
	// HostAddrsFunc overrides host interface discovery (tests).
	HostAddrsFunc func() []netip.Addr

	cut atomic.Bool
	mu  sync.Mutex
	eps map[string]*Endpoint

	hostMu    sync.Mutex
	hostAddrs []netip.Addr
	hostAt    time.Time

	flowMu   sync.Mutex
	flowLast map[string]time.Time
}

// NewManager returns a Manager dialing with the host network.
func NewManager(log *slog.Logger) *Manager {
	if log == nil {
		log = slog.Default()
	}
	return &Manager{Log: log, Dialer: &net.Dialer{Timeout: dialTimout}, eps: map[string]*Endpoint{}, flowLast: map[string]time.Time{}}
}

// Attach creates (or re-creates after a daemon restart) the endpoint of a sandbox.
// sockPath is the netstack's datagram socket, peerPath tupac-vmm's.
func (m *Manager) Attach(id, sockPath, peerPath string, p *Policy) (*Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.eps[id]; ok {
		old.SetPolicy(p)
		return old, nil
	}
	ep, err := newEndpoint(m, id, sockPath, peerPath, p)
	if err != nil {
		return nil, err
	}
	m.eps[id] = ep
	m.Log.Info("netstack attached", "sandbox", id, "profile", p.Profile, "allow", len(p.Allow), "deny", len(p.Deny))
	return ep, nil
}

// Detach removes a sandbox's endpoint (idempotent).
func (m *Manager) Detach(id string) {
	m.mu.Lock()
	ep, ok := m.eps[id]
	delete(m.eps, id)
	m.mu.Unlock()
	if ok {
		ep.Close()
	}
}

// Get returns a sandbox's endpoint.
func (m *Manager) Get(id string) (*Endpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ep, ok := m.eps[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotAttached, id)
	}
	return ep, nil
}

// DialGuest opens a TCP connection into a sandbox.
func (m *Manager) DialGuest(ctx context.Context, id string, port uint16) (net.Conn, error) {
	ep, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	return ep.DialGuest(ctx, port)
}

// SetPolicy updates a sandbox's egress policy live.
func (m *Manager) SetPolicy(id string, p *Policy) error {
	ep, err := m.Get(id)
	if err != nil {
		return err
	}
	ep.SetPolicy(p)
	return nil
}

// CutEgress engages (true) or releases (false) the global egress kill switch. Engaging also
// closes every established outbound flow immediately.
func (m *Manager) CutEgress(on bool) {
	m.cut.Store(on)
	if !on {
		return
	}
	m.mu.Lock()
	eps := make([]*Endpoint, 0, len(m.eps))
	for _, ep := range m.eps {
		eps = append(eps, ep)
	}
	m.mu.Unlock()
	for _, ep := range eps {
		ep.closeFlows()
	}
	m.Log.Warn("egress cut for all sandboxes")
}

// EgressCut reports the kill switch state.
func (m *Manager) EgressCut() bool { return m.cut.Load() }

// Close detaches everything.
func (m *Manager) Close() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.eps))
	for id := range m.eps {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.Detach(id)
	}
}

// HostAddrs returns the host's own interface addresses (refreshed every 30 s): guests must
// never reach the host itself, whatever its current IPs are.
func (m *Manager) HostAddrs() []netip.Addr {
	if m.HostAddrsFunc != nil {
		return m.HostAddrsFunc()
	}
	m.hostMu.Lock()
	defer m.hostMu.Unlock()
	if time.Since(m.hostAt) < 30*time.Second && m.hostAddrs != nil {
		return m.hostAddrs
	}
	var out []netip.Addr
	if addrs, err := net.InterfaceAddrs(); err == nil {
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(ipn.IP); ok {
					out = append(out, ip.Unmap())
				}
			}
		}
	}
	m.hostAddrs, m.hostAt = out, time.Now()
	return out
}

// upstreams returns DNS resolvers: configured ones, else the host's (bridge) or public
// resolvers (internet-only, so private split-DNS such as MagicDNS never leaks in).
func (m *Manager) upstreams(profile string) []string {
	if len(m.Upstreams) > 0 {
		return m.Upstreams
	}
	if profile == Bridge {
		if sys := systemResolvers(); len(sys) > 0 {
			return sys
		}
	}
	return []string{"1.1.1.1:53", "9.9.9.9:53"}
}

func systemResolvers() []string {
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) >= 2 && fields[0] == "nameserver" {
			if ip, err := netip.ParseAddr(fields[1]); err == nil && !ip.IsLoopback() {
				out = append(out, netip.AddrPortFrom(ip, 53).String())
			}
		}
	}
	return out
}

// emitFlow forwards flow events, rate-limited to one per destination per 10 s.
func (m *Manager) emitFlow(ev FlowEvent) {
	if m.OnFlow == nil {
		return
	}
	key := ev.SandboxID + "|" + ev.Proto + "|" + ev.Dst
	m.flowMu.Lock()
	if t, ok := m.flowLast[key]; ok && time.Since(t) < 10*time.Second {
		m.flowMu.Unlock()
		return
	}
	m.flowLast[key] = time.Now()
	if len(m.flowLast) > 10000 {
		m.flowLast = map[string]time.Time{}
	}
	m.flowMu.Unlock()
	m.OnFlow(ev)
}
