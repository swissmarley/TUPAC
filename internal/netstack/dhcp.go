package netstack

import (
	"net"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// startDHCP serves a single-lease DHCP server on the gateway (macOS guests and any image
// that configures itself by DHCP). Linux microVMs get static config from the kernel
// command line instead, which is faster.
func (e *Endpoint) startDHCP() error {
	var wq waiter.Queue
	ep, err := e.stack.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		return errFromTCPIP("dhcp endpoint", err)
	}
	ep.SocketOptions().SetBroadcast(true)
	if err := ep.Bind(tcpip.FullAddress{NIC: nicID, Port: dhcpv4.ServerPort}); err != nil {
		ep.Close()
		return errFromTCPIP("dhcp bind", err)
	}
	conn := gonet.NewUDPConn(&wq, ep)
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer conn.Close()
		go func() { <-e.ctx.Done(); conn.Close() }()
		buf := make([]byte, 1500)
		for {
			n, _, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			req, err := dhcpv4.FromBytes(buf[:n])
			if err != nil || req.OpCode != dhcpv4.OpcodeBootRequest {
				continue
			}
			switch req.MessageType() {
			case dhcpv4.MessageTypeDiscover:
				e.Stats.DHCPDiscover.Add(1)
			case dhcpv4.MessageTypeRequest:
				e.Stats.DHCPRequest.Add(1)
			}
			resp := dhcpReply(req)
			if resp == nil {
				continue
			}
			dst := &net.UDPAddr{IP: net.IPv4bcast, Port: dhcpv4.ClientPort}
			if _, err := conn.WriteTo(resp.ToBytes(), dst); err == nil {
				if resp.MessageType() == dhcpv4.MessageTypeOffer {
					e.Stats.DHCPOffer.Add(1)
				} else {
					e.Stats.DHCPAck.Add(1)
				}
			} else {
				e.log.Warn("dhcp reply", "err", err)
			}
		}
	}()
	return nil
}

func dhcpReply(req *dhcpv4.DHCPv4) *dhcpv4.DHCPv4 {
	var typ dhcpv4.MessageType
	switch req.MessageType() {
	case dhcpv4.MessageTypeDiscover:
		typ = dhcpv4.MessageTypeOffer
	case dhcpv4.MessageTypeRequest:
		typ = dhcpv4.MessageTypeAck
	default:
		return nil
	}
	gw := net.IP(GatewayIP.AsSlice())
	resp, err := dhcpv4.NewReplyFromRequest(req,
		dhcpv4.WithMessageType(typ),
		dhcpv4.WithYourIP(net.IP(GuestIP.AsSlice())),
		dhcpv4.WithServerIP(gw),
		dhcpv4.WithOption(dhcpv4.OptServerIdentifier(gw)),
		dhcpv4.WithNetmask(net.CIDRMask(SubnetBits, 32)),
		dhcpv4.WithRouter(gw),
		dhcpv4.WithDNS(gw),
		dhcpv4.WithLeaseTime(uint32((24 * time.Hour).Seconds())),
		dhcpv4.WithOption(dhcpv4.OptGeneric(dhcpv4.OptionInterfaceMTU, []byte{byte(mtu >> 8), byte(mtu & 0xff)})),
	)
	if err != nil {
		return nil
	}
	return resp
}

type tcpipErr struct {
	op  string
	err tcpip.Error
}

func (e tcpipErr) Error() string { return "netstack: " + e.op + ": " + e.err.String() }

func errFromTCPIP(op string, err tcpip.Error) error { return tcpipErr{op, err} }
