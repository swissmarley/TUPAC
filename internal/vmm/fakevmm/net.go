package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"time"

	"github.com/miekg/dns"

	"github.com/swissmarley/tupac/internal/netstack"
	"github.com/swissmarley/tupac/internal/netstack/guestsim"
	"github.com/swissmarley/tupac/internal/vmm"
)

// startGuestNet simulates the guest's network for "filehandle" NICs: a userspace TCP/IP
// stack exchanging Ethernet frames with the TUPAC netstack, like the real VM NIC would.
// It serves a test HTTP app on guest port 8080:
//
//	GET /                      -> "hello from <sandbox-id>"
//	GET /probe?dst=ip:port     -> dials dst from inside the guest; "ok" or the error
//	GET /dns?name=example.com  -> resolves name via the gateway DNS; answers or rcode
func (f *fake) startGuestNet() (*guestsim.Guest, error) {
	if f.spec.Network.Mode != vmm.NetFileHandle {
		return nil, nil
	}
	addr := netip.PrefixFrom(netstack.GuestIP, netstack.SubnetBits)
	g, err := guestsim.Start(f.spec.Network.SocketPath, f.spec.Network.LocalSocket, addr, netstack.GatewayIP)
	if err != nil {
		return nil, err
	}
	l, err := g.ListenTCP(8080)
	if err != nil {
		g.Close()
		return nil, err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello from %s path=%s\n", f.spec.SandboxID, r.URL.Path)
	})
	mux.HandleFunc("/probe", func(w http.ResponseWriter, r *http.Request) {
		dst, err := netip.ParseAddrPort(r.URL.Query().Get("dst"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		c, err := g.DialTCP(ctx, dst)
		if err != nil {
			fmt.Fprintf(w, "blocked: %v\n", err)
			return
		}
		defer c.Close()
		if q := r.URL.Query().Get("send"); q != "" {
			_, _ = io.WriteString(c, q)
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			b := make([]byte, 512)
			n, _ := c.Read(b)
			fmt.Fprintf(w, "ok %s\n", b[:n])
			return
		}
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/dns", func(w http.ResponseWriter, r *http.Request) {
		c, err := g.DialUDP(netip.AddrPortFrom(netstack.GatewayIP, 53))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer c.Close()
		m := new(dns.Msg)
		m.SetQuestion(dns.Fqdn(r.URL.Query().Get("name")), dns.TypeA)
		dc := &dns.Conn{Conn: c}
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if err := dc.WriteMsg(m); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := dc.ReadMsg()
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		fmt.Fprintln(w, dns.RcodeToString[resp.Rcode])
		for _, a := range resp.Answer {
			if rr, ok := a.(*dns.A); ok {
				fmt.Fprintln(w, rr.A.String())
			}
		}
	})
	go func() { _ = (&http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}).Serve(l) }()
	if f.spec.OS == "macos" { // base images have Remote Login on (image seal)
		if sl, err := g.ListenTCP(22); err == nil {
			go serveFakeSSH(sl)
		}
	}
	return g, nil
}
