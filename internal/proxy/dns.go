package proxy

import (
	"log/slog"
	"net"
	"net/netip"
	"strings"

	"github.com/miekg/dns"
)

// DNSResponder answers A/AAAA queries for the preview base domain and every name under it
// (RFC 0001 §8.5): configured as Tailscale split DNS for the base domain, or as
// /etc/resolver/<base> on the Mac itself. Names outside the base domain are refused — it
// is not a recursive resolver.
type DNSResponder struct {
	Base string
	// Addrs returns the addresses to answer with for a query received on local; nil means
	// "the local address itself".
	Addrs func(local netip.Addr) []netip.Addr
	Log   *slog.Logger
}

// Serve answers queries on pc until it is closed.
func (d *DNSResponder) Serve(pc net.PacketConn) error {
	srv := &dns.Server{PacketConn: pc, Handler: d}
	return srv.ActivateAndServe()
}

// ServeDNS implements dns.Handler.
func (d *DNSResponder) ServeDNS(w dns.ResponseWriter, req *dns.Msg) {
	m := new(dns.Msg)
	m.SetReply(req)
	m.Authoritative = true
	if len(req.Question) != 1 {
		m.Rcode = dns.RcodeFormatError
		_ = w.WriteMsg(m)
		return
	}
	q := req.Question[0]
	name := strings.ToLower(strings.TrimSuffix(q.Name, "."))
	if name != d.Base && !strings.HasSuffix(name, "."+d.Base) {
		m.Rcode = dns.RcodeRefused
		_ = w.WriteMsg(m)
		return
	}
	var local netip.Addr
	if ap, err := netip.ParseAddrPort(w.LocalAddr().String()); err == nil {
		local = ap.Addr().Unmap()
	}
	addrs := []netip.Addr{local}
	if d.Addrs != nil {
		if a := d.Addrs(local); a != nil {
			addrs = a
		}
	}
	for _, a := range addrs {
		switch {
		case q.Qtype == dns.TypeA && a.Is4():
			m.Answer = append(m.Answer, &dns.A{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: a.AsSlice()})
		case q.Qtype == dns.TypeAAAA && a.Is6():
			m.Answer = append(m.Answer, &dns.AAAA{Hdr: dns.RR_Header{Name: q.Name, Rrtype: dns.TypeAAAA, Class: dns.ClassINET, Ttl: 60}, AAAA: a.AsSlice()})
		}
	}
	_ = w.WriteMsg(m)
}
