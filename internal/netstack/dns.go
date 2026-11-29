package netstack

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/miekg/dns"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
)

// nameTable remembers which DNS names the guest resolved to which addresses, so domain
// egress rules can be enforced at connect time (on the IP actually dialed).
type nameTable struct {
	mu sync.Mutex
	m  map[netip.Addr]map[string]time.Time // addr -> name -> expiry
}

func newNameTable() *nameTable { return &nameTable{m: map[netip.Addr]map[string]time.Time{}} }

func (t *nameTable) add(a netip.Addr, name string, ttl time.Duration) {
	if ttl < time.Minute {
		ttl = time.Minute // guests often cache a little longer than the TTL says
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	a = Canonical(a)
	if t.m[a] == nil {
		t.m[a] = map[string]time.Time{}
	}
	t.m[a][strings.ToLower(strings.TrimSuffix(name, "."))] = time.Now().Add(ttl + time.Minute)
	if len(t.m) > 50000 { // bound memory against hostile guests
		for k := range t.m {
			delete(t.m, k)
			break
		}
	}
}

func (t *nameTable) lookup(a netip.Addr) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []string
	now := time.Now()
	for n, exp := range t.m[Canonical(a)] {
		if now.Before(exp) {
			out = append(out, n)
		}
	}
	return out
}

// dnsForwarder answers the guest's queries at the gateway address.
type dnsForwarder struct{ ep *Endpoint }

const maxDNSMsg = 65535

func (d *dnsForwarder) serveUDP(c *gonet.UDPConn) {
	defer c.Close()
	buf := make([]byte, maxDNSMsg)
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, err := c.Read(buf)
	if err != nil {
		return
	}
	resp := d.handle(buf[:n], false)
	if resp != nil {
		_, _ = c.Write(resp)
	}
}

func (d *dnsForwarder) serveTCP(c net.Conn) {
	defer c.Close()
	for {
		_ = c.SetReadDeadline(time.Now().Add(30 * time.Second))
		var l [2]byte
		if _, err := io.ReadFull(c, l[:]); err != nil {
			return
		}
		msg := make([]byte, binary.BigEndian.Uint16(l[:]))
		if _, err := io.ReadFull(c, msg); err != nil {
			return
		}
		resp := d.handle(msg, true)
		if resp == nil {
			return
		}
		out := make([]byte, 2+len(resp))
		binary.BigEndian.PutUint16(out, uint16(len(resp)))
		copy(out[2:], resp)
		if _, err := c.Write(out); err != nil {
			return
		}
	}
}

func reply(req *dns.Msg, rcode int) []byte {
	m := new(dns.Msg)
	m.SetRcode(req, rcode)
	m.RecursionAvailable = true
	b, _ := m.Pack()
	return b
}

// handle forwards one query upstream and filters the answer according to the policy.
func (d *dnsForwarder) handle(raw []byte, tcpTransport bool) []byte {
	req := new(dns.Msg)
	if err := req.Unpack(raw); err != nil || len(req.Question) != 1 {
		return nil
	}
	pol := d.ep.Policy()
	q := req.Question[0]
	if pol.Profile == Isolated || !pol.AllowsDNSName(q.Name) {
		return reply(req, dns.RcodeRefused)
	}
	ctx, cancel := context.WithTimeout(d.ep.ctx, 5*time.Second)
	defer cancel()
	resp, err := d.ep.m.exchange(ctx, req, pol.Profile)
	if err != nil {
		return reply(req, dns.RcodeServerFailure)
	}
	resp.Id = req.Id
	// Filter: internet-only guests never learn private addresses (DNS rebinding defence in
	// depth; connect-time checks are the real control).
	kept := resp.Answer[:0]
	for _, rr := range resp.Answer {
		var ip netip.Addr
		switch v := rr.(type) {
		case *dns.A:
			ip, _ = netip.AddrFromSlice(v.A.To4())
		case *dns.AAAA:
			ip, _ = netip.AddrFromSlice(v.AAAA)
		}
		if ip.IsValid() {
			if pol.Profile == InternetOnly && !IsPublic(ip) {
				continue
			}
			ttl := time.Duration(rr.Header().Ttl) * time.Second
			d.ep.names.add(ip, q.Name, ttl)
			d.ep.names.add(ip, rr.Header().Name, ttl) // CNAME targets
		}
		kept = append(kept, rr)
	}
	resp.Answer = kept
	if !tcpTransport {
		resp.Truncate(dns.MinMsgSize)
		if opt := req.IsEdns0(); opt != nil {
			resp.Truncate(int(opt.UDPSize()))
		}
	}
	b, err := resp.Pack()
	if err != nil {
		return reply(req, dns.RcodeServerFailure)
	}
	return b
}

// exchange sends a query to the upstream resolvers for the profile (UDP, retrying over TCP
// on truncation).
func (m *Manager) exchange(ctx context.Context, req *dns.Msg, profile string) (*dns.Msg, error) {
	ups := m.upstreams(profile)
	var lastErr error
	for _, up := range ups {
		c := &dns.Client{Net: "udp", Timeout: 3 * time.Second, Dialer: nil}
		resp, _, err := c.ExchangeContext(ctx, req.Copy(), up)
		if err == nil && resp.Truncated {
			c.Net = "tcp"
			resp, _, err = c.ExchangeContext(ctx, req.Copy(), up)
		}
		if err == nil {
			return resp, nil
		}
		lastErr = err
	}
	return nil, lastErr
}
