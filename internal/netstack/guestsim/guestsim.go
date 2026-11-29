// Package guestsim emulates a sandbox's network side for tests and the fake VMM: a gVisor
// stack with the guest address, exchanging Ethernet frames with the TUPAC netstack over the
// same Unix datagram protocol tupac-vmm uses.
package guestsim

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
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

// Guest is a simulated guest network stack.
type Guest struct {
	Stack  *stack.Stack
	link   *channel.Endpoint
	conn   *net.UnixConn
	peer   *net.UnixAddr
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Start binds selfPath and exchanges frames with the netstack socket at netPath.
func Start(netPath, selfPath string, addr netip.Prefix, gw netip.Addr) (*Guest, error) {
	_ = os.Remove(selfPath)
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: selfPath, Net: "unixgram"})
	if err != nil {
		return nil, err
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	link := channel.New(512, 1500, tcpip.LinkAddress("\x02\x00\x00\x00\x00\x02"))
	if err := s.CreateNIC(1, ethernet.New(link)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("guest nic: %s", err)
	}
	if addr.IsValid() {
		if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber,
			AddressWithPrefix: tcpip.AddressWithPrefix{Address: tcpip.AddrFrom4(addr.Addr().As4()), PrefixLen: addr.Bits()}}, stack.AddressProperties{}); err != nil {
			conn.Close()
			return nil, fmt.Errorf("guest addr: %s", err)
		}
		sub, _ := tcpip.NewSubnet(tcpip.AddrFrom4(addr.Masked().Addr().As4()), tcpip.MaskFromBytes(net.CIDRMask(addr.Bits(), 32)))
		s.SetRouteTable([]tcpip.Route{
			{Destination: sub, NIC: 1},
			{Destination: header.IPv4EmptySubnet, Gateway: tcpip.AddrFrom4(gw.As4()), NIC: 1},
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := &Guest{Stack: s, link: link, conn: conn, peer: &net.UnixAddr{Name: netPath, Net: "unixgram"}, ctx: ctx, cancel: cancel}
	g.wg.Add(2)
	go func() {
		defer g.wg.Done()
		buf := make([]byte, 65536)
		for {
			n, _, err := conn.ReadFromUnix(buf)
			if err != nil {
				return
			}
			pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(append([]byte(nil), buf[:n]...))})
			link.InjectInbound(0, pkt)
			pkt.DecRef()
		}
	}()
	go func() {
		defer g.wg.Done()
		for {
			pkt := link.ReadContext(ctx)
			if pkt == nil {
				return
			}
			var frame []byte
			for _, b := range pkt.AsSlices() {
				frame = append(frame, b...)
			}
			pkt.DecRef()
			_, _ = conn.WriteToUnix(frame, g.peer)
		}
	}()
	return g, nil
}

// Close stops the guest.
func (g *Guest) Close() {
	g.cancel()
	g.conn.Close()
	g.link.Close()
	g.Stack.Close()
	g.wg.Wait()
	_ = os.Remove(g.conn.LocalAddr().String())
}

func full(a netip.AddrPort) tcpip.FullAddress {
	return tcpip.FullAddress{NIC: 1, Addr: tcpip.AddrFrom4(a.Addr().As4()), Port: a.Port()}
}

// DialTCP connects from the guest to dst.
func (g *Guest) DialTCP(ctx context.Context, dst netip.AddrPort) (net.Conn, error) {
	return gonet.DialContextTCP(ctx, g.Stack, full(dst), ipv4.ProtocolNumber)
}

// DialUDP opens a connected UDP socket from the guest to dst.
func (g *Guest) DialUDP(dst netip.AddrPort) (net.Conn, error) {
	r := full(dst)
	return gonet.DialUDP(g.Stack, nil, &r, ipv4.ProtocolNumber)
}

// ListenTCP listens inside the guest.
func (g *Guest) ListenTCP(port uint16) (net.Listener, error) {
	return gonet.ListenTCP(g.Stack, tcpip.FullAddress{NIC: 1, Port: port}, ipv4.ProtocolNumber)
}

// DHCP performs a DISCOVER and returns the server's OFFER.
func (g *Guest) DHCP(timeout time.Duration) (*dhcpv4.DHCPv4, error) {
	var wq waiter.Queue
	ep, terr := g.Stack.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if terr != nil {
		return nil, fmt.Errorf("dhcp endpoint: %s", terr)
	}
	ep.SocketOptions().SetBroadcast(true)
	if terr := ep.Bind(tcpip.FullAddress{NIC: 1, Port: dhcpv4.ClientPort}); terr != nil {
		ep.Close()
		return nil, fmt.Errorf("dhcp bind: %s", terr)
	}
	c := gonet.NewUDPConn(&wq, ep)
	defer c.Close()
	disc, err := dhcpv4.NewDiscovery(net.HardwareAddr{2, 0, 0, 0, 0, 2})
	if err != nil {
		return nil, err
	}
	if _, err := c.WriteTo(disc.ToBytes(), &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ServerPort}); err != nil {
		return nil, err
	}
	_ = c.SetReadDeadline(time.Now().Add(timeout))
	buf := make([]byte, 1500)
	for {
		n, _, err := c.ReadFrom(buf)
		if err != nil {
			return nil, err
		}
		m, err := dhcpv4.FromBytes(buf[:n])
		if err == nil && m.TransactionID == disc.TransactionID {
			return m, nil
		}
	}
}
