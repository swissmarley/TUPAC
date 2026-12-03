package netstack

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// Addressing is identical for every sandbox: each one is its own L2 island, so there is no
// path between sandboxes and no address planning.
var (
	GatewayIP  = netip.MustParseAddr("192.168.127.1")
	GuestIP    = netip.MustParseAddr("192.168.127.2")
	SubnetBits = 24
	gatewayMAC = tcpip.LinkAddress("\x02\x74\x75\x70\x61\x63") // 02:74:75:70:61:63 ("tupac")
)

const (
	mtu        = 1500
	nicID      = tcpip.NICID(1)
	dialTimout = 10 * time.Second
	udpIdle    = 2 * time.Minute
)

// GuestCmdline returns the tupac.net kernel argument for Linux guests on the netstack.
func GuestCmdline() string {
	return fmt.Sprintf("static:%s/%d,%s,%s", GuestIP, SubnetBits, GatewayIP, GatewayIP)
}

// Dialer opens host-side connections for allowed guest flows.
type Dialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}

// FlowEvent describes an outbound flow decision (emitted for denied flows and, with
// LogConnections, for allowed ones).
type FlowEvent struct {
	SandboxID string   `json:"sandboxId"`
	Proto     string   `json:"proto"`
	Dst       string   `json:"dst"`
	Names     []string `json:"names,omitempty"`
	Allowed   bool     `json:"allowed"`
	Reason    string   `json:"reason"`
}

// Endpoint is one sandbox's network: a gVisor stack whose single NIC exchanges Ethernet
// frames with tupac-vmm over a Unix datagram socket.
type Endpoint struct {
	ID string

	policy atomic.Pointer[Policy]
	cut    *atomic.Bool // global egress kill switch (owned by the Manager)
	stack  *stack.Stack
	link   *channel.Endpoint
	conn   *net.UnixConn
	peer   *net.UnixAddr
	names  *nameTable
	dns    *dnsForwarder
	m      *Manager
	log    *slog.Logger
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	flowsMu sync.Mutex
	flows   map[io.Closer]struct{}

	Stats struct {
		FramesIn, FramesOut, Allowed, Denied atomic.Uint64
		// ARPFiltered counts guest ARP requests for addresses other than the gateway, which
		// the netstack must not answer (see isForeignARP).
		ARPFiltered atomic.Uint64
		// DHCP exchange with the guest (macOS guests configure themselves by DHCP).
		DHCPDiscover, DHCPRequest, DHCPOffer, DHCPAck atomic.Uint64
	}
}

// Summary describes the link and DHCP activity (for diagnostics when a guest is unreachable).
func (e *Endpoint) Summary() string {
	s := &e.Stats
	return fmt.Sprintf("frames from guest %d, to guest %d; DHCP discover %d / offer %d / request %d / ack %d; ARP probes ignored %d",
		s.FramesIn.Load(), s.FramesOut.Load(), s.DHCPDiscover.Load(), s.DHCPOffer.Load(), s.DHCPRequest.Load(), s.DHCPAck.Load(), s.ARPFiltered.Load())
}

// isForeignARP reports an ARP request for any address but the gateway. The stack runs in
// promiscuous + spoofing mode (it terminates guest flows to arbitrary destinations), and in
// that mode gVisor answers ARP for every address — including the guest's own address during
// its duplicate-address probe after DHCP, which makes macOS see a conflict and leave the
// interface unconfigured. The guest only ever needs the gateway's MAC.
func isForeignARP(f []byte) bool {
	const ethHdr, arpLen = 14, 28
	if len(f) < ethHdr+arpLen || f[12] != 0x08 || f[13] != 0x06 {
		return false
	}
	arp := f[ethHdr:]
	if arp[6] != 0 || arp[7] != 1 { // operation: request
		return false
	}
	gw := GatewayIP.As4()
	return !bytes.Equal(arp[24:28], gw[:])
}

func newEndpoint(m *Manager, id, sockPath, peerPath string, pol *Policy) (*Endpoint, error) {
	_ = os.Remove(sockPath)
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sockPath, Net: "unixgram"})
	if err != nil {
		return nil, fmt.Errorf("netstack: listen %s: %w", sockPath, err)
	}
	_ = os.Chmod(sockPath, 0o600)
	// macOS defaults AF_UNIX datagram buffers to a few KB: bursts of frames would be dropped.
	_ = conn.SetReadBuffer(4 << 20)
	_ = conn.SetWriteBuffer(1 << 20)
	_ = conn.SetReadBuffer(4 << 20)
	_ = conn.SetWriteBuffer(1 << 20)

	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	link := channel.New(512, mtu, gatewayMAC)
	if err := s.CreateNIC(nicID, ethernet.New(link)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("netstack: create NIC: %s", err)
	}
	gw := tcpip.AddrFrom4(GatewayIP.As4())
	if err := s.AddProtocolAddress(nicID, tcpip.ProtocolAddress{
		Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{Address: gw, PrefixLen: SubnetBits},
	}, stack.AddressProperties{}); err != nil {
		conn.Close()
		return nil, fmt.Errorf("netstack: address: %s", err)
	}
	// Promiscuous + spoofing: accept flows to any destination and answer as that destination.
	s.SetPromiscuousMode(nicID, true)
	s.SetSpoofing(nicID, true)
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})

	ctx, cancel := context.WithCancel(context.Background())
	e := &Endpoint{
		ID: id, cut: &m.cut, stack: s, link: link, conn: conn, peer: &net.UnixAddr{Name: peerPath, Net: "unixgram"},
		names: newNameTable(), m: m, log: m.Log.With("sandbox", id), ctx: ctx, cancel: cancel, flows: map[io.Closer]struct{}{},
	}
	e.policy.Store(pol)
	e.dns = &dnsForwarder{ep: e}

	tcpFwd := tcp.NewForwarder(s, 0, 1024, e.handleTCP)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, tcpFwd.HandlePacket)
	udpFwd := udp.NewForwarder(s, e.handleUDP)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udpFwd.HandlePacket)

	if err := e.startDHCP(); err != nil {
		e.Close()
		return nil, err
	}
	e.wg.Add(2)
	go e.readFrames()
	go e.writeFrames()
	return e, nil
}

// SetPolicy replaces the egress policy (existing flows are not re-evaluated).
func (e *Endpoint) SetPolicy(p *Policy) { e.policy.Store(p) }

// Policy returns the current policy.
func (e *Endpoint) Policy() *Policy { return e.policy.Load() }

// Close tears the stack down and closes every flow.
func (e *Endpoint) Close() {
	e.cancel()
	e.conn.Close()
	e.closeFlows()
	e.link.Close()
	e.stack.Close()
	e.wg.Wait()
	_ = os.Remove(e.conn.LocalAddr().String())
}

// readFrames moves Ethernet frames from tupac-vmm into the stack.
func (e *Endpoint) readFrames() {
	defer e.wg.Done()
	buf := make([]byte, 65536)
	for {
		n, _, err := e.conn.ReadFromUnix(buf)
		if err != nil {
			if e.ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				e.log.Warn("netstack read", "err", err)
			}
			return
		}
		if n < header.EthernetMinimumSize {
			continue
		}
		e.Stats.FramesIn.Add(1)
		if isForeignARP(buf[:n]) {
			e.Stats.ARPFiltered.Add(1)
			continue
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), buf[:n]...))})
		e.link.InjectInbound(0, pkt)
		pkt.DecRef()
	}
}

// writeFrames moves frames produced by the stack to tupac-vmm. Send errors while the VM is
// not (yet) bound are expected and dropped, like a cable that is not plugged in.
func (e *Endpoint) writeFrames() {
	defer e.wg.Done()
	for {
		pkt := e.link.ReadContext(e.ctx)
		if pkt == nil {
			return
		}
		var frame []byte
		for _, s := range pkt.AsSlices() {
			frame = append(frame, s...)
		}
		pkt.DecRef()
		if _, err := e.conn.WriteToUnix(frame, e.peer); err == nil {
			e.Stats.FramesOut.Add(1)
		}
	}
}

func toAddr(a tcpip.Address) netip.Addr {
	if a.Len() == 4 {
		return netip.AddrFrom4(a.As4())
	}
	if a.Len() == 16 {
		return netip.AddrFrom16(a.As16())
	}
	return netip.Addr{}
}

func (e *Endpoint) decide(proto string, dst netip.Addr, port uint16) Decision {
	if e.cut.Load() {
		return Decision{false, "kill switch engaged: all egress is cut"}
	}
	names := e.names.lookup(dst)
	d := e.Policy().Decide(dst, port, names, e.m.HostAddrs())
	p := e.Policy()
	if d.Allow {
		e.Stats.Allowed.Add(1)
	} else {
		e.Stats.Denied.Add(1)
	}
	if !d.Allow || p.LogConnections {
		e.m.emitFlow(FlowEvent{SandboxID: e.ID, Proto: proto, Dst: netip.AddrPortFrom(dst, port).String(), Names: names, Allowed: d.Allow, Reason: d.Reason})
	}
	return d
}

func (e *Endpoint) track(c io.Closer) func() {
	e.flowsMu.Lock()
	e.flows[c] = struct{}{}
	e.flowsMu.Unlock()
	return func() {
		e.flowsMu.Lock()
		delete(e.flows, c)
		e.flowsMu.Unlock()
		c.Close()
	}
}

func (e *Endpoint) closeFlows() {
	e.flowsMu.Lock()
	defer e.flowsMu.Unlock()
	for c := range e.flows {
		c.Close()
	}
	e.flows = map[io.Closer]struct{}{}
}

func (e *Endpoint) handleTCP(r *tcp.ForwarderRequest) {
	id := r.ID()
	dst, port := toAddr(id.LocalAddress), id.LocalPort
	if dst == GatewayIP {
		// The gateway offers DNS only; nothing on the host is reachable through it.
		if port != 53 || e.Policy().Profile == Isolated {
			r.Complete(true)
			return
		}
		var wq waiter.Queue
		ep, err := r.CreateEndpoint(&wq)
		if err != nil {
			r.Complete(true)
			return
		}
		r.Complete(false)
		c := gonet.NewTCPConn(&wq, ep)
		go e.dns.serveTCP(c)
		return
	}
	if !e.decide("tcp", dst, port).Allow {
		r.Complete(true) // RST: fail fast instead of a timeout
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, dialTimout)
		host, err := e.m.Dialer.DialContext(ctx, "tcp", netip.AddrPortFrom(dst, port).String())
		cancel()
		if err != nil {
			r.Complete(true)
			return
		}
		var wq waiter.Queue
		ep, terr := r.CreateEndpoint(&wq)
		if terr != nil {
			host.Close()
			r.Complete(true)
			return
		}
		r.Complete(false)
		guest := gonet.NewTCPConn(&wq, ep)
		e.pipe(guest, host)
	}()
}

// pipe copies both directions and closes both ends when either finishes.
func (e *Endpoint) pipe(a, b net.Conn) {
	untrackA := e.track(a)
	untrackB := e.track(b)
	defer untrackA()
	defer untrackB()
	if e.cut.Load() { // the kill switch fired between the policy check and tracking
		return
	}
	done := make(chan struct{}, 2)
	cp := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}
	go cp(a, b)
	go cp(b, a)
	select {
	case <-done:
		// Give the other direction a moment to drain after a half-close.
		select {
		case <-done:
		case <-time.After(30 * time.Second):
		case <-e.ctx.Done():
		}
	case <-e.ctx.Done():
	}
}

func (e *Endpoint) handleUDP(r *udp.ForwarderRequest) bool {
	id := r.ID()
	dst, port := toAddr(id.LocalAddress), id.LocalPort
	if dst == GatewayIP && port == 53 {
		var wq waiter.Queue
		ep, err := r.CreateEndpoint(&wq)
		if err != nil {
			return true
		}
		go e.dns.serveUDP(gonet.NewUDPConn(&wq, ep))
		return true
	}
	if dst == GatewayIP || dst.Is4() && dst.As4() == [4]byte{255, 255, 255, 255} {
		return true // drop: DHCP is served by a bound listener; nothing else lives here
	}
	if !e.decide("udp", dst, port).Allow {
		return true // drop silently
	}
	var wq waiter.Queue
	ep, terr := r.CreateEndpoint(&wq)
	if terr != nil {
		return true
	}
	guest := gonet.NewUDPConn(&wq, ep)
	go func() {
		ctx, cancel := context.WithTimeout(e.ctx, dialTimout)
		host, err := e.m.Dialer.DialContext(ctx, "udp", netip.AddrPortFrom(dst, port).String())
		cancel()
		if err != nil {
			guest.Close()
			return
		}
		e.relayUDP(guest, host)
	}()
	return true
}

// relayUDP shuttles datagrams for one guest 4-tuple until it is idle for udpIdle.
func (e *Endpoint) relayUDP(guest *gonet.UDPConn, host net.Conn) {
	untrackG := e.track(guest)
	untrackH := e.track(host)
	defer untrackG()
	defer untrackH()
	if e.cut.Load() {
		return
	}
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	cp := func(dst, src net.Conn) {
		buf := make([]byte, 65536)
		for {
			_ = src.SetReadDeadline(time.Now().Add(udpIdle))
			n, err := src.Read(buf)
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() && time.Since(time.Unix(0, last.Load())) < udpIdle {
					continue
				}
				dst.Close()
				src.Close()
				return
			}
			last.Store(time.Now().UnixNano())
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go cp(host, guest)
	cp(guest, host)
}

// DialGuest opens a TCP connection from the gateway to a port inside the guest (previews,
// port-forwarding, VNC). No host port is ever opened.
func (e *Endpoint) DialGuest(ctx context.Context, port uint16) (net.Conn, error) {
	return gonet.DialContextTCP(ctx, e.stack, tcpip.FullAddress{NIC: nicID, Addr: tcpip.AddrFrom4(GuestIP.As4()), Port: port}, ipv4.ProtocolNumber)
}
