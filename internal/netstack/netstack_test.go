package netstack_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/miekg/dns"

	"github.com/swissmarley/tupac/internal/logging"
	"github.com/swissmarley/tupac/internal/netstack"
	"github.com/swissmarley/tupac/internal/netstack/guestsim"
)

// redirectDialer sends every allowed flow to local test servers, recording what the guest
// asked for, so policy decisions are tested without real internet access.
type redirectDialer struct {
	tcp, udp string
	mu       sync.Mutex
	dialed   []string
}

func (d *redirectDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.dialed = append(d.dialed, network+" "+address)
	d.mu.Unlock()
	var nd net.Dialer
	if network == "udp" {
		return nd.DialContext(ctx, "udp", d.udp)
	}
	return nd.DialContext(ctx, "tcp", d.tcp)
}

func echoTCP(t testing.TB) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	return l.Addr().String()
}

func echoUDP(t testing.TB) string {
	c, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	go func() {
		buf := make([]byte, 2048)
		for {
			n, a, err := c.ReadFrom(buf)
			if err != nil {
				return
			}
			c.WriteTo(append([]byte("echo:"), buf[:n]...), a)
		}
	}()
	return c.LocalAddr().String()
}

// fakeDNS answers A queries from a fixed table.
func fakeDNS(t testing.TB, table map[string]string) string {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &dns.Server{PacketConn: pc, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, r *dns.Msg) {
		m := new(dns.Msg)
		m.SetReply(r)
		q := r.Question[0]
		if ip, ok := table[strings.TrimSuffix(q.Name, ".")]; ok && q.Qtype == dns.TypeA {
			rr, _ := dns.NewRR(q.Name + " 60 IN A " + ip)
			m.Answer = append(m.Answer, rr)
		}
		w.WriteMsg(m)
	})}
	go srv.ActivateAndServe()
	t.Cleanup(func() { srv.Shutdown() })
	return pc.LocalAddr().String()
}

type env struct {
	m      *netstack.Manager
	ep     *netstack.Endpoint
	guest  *guestsim.Guest
	dialer *redirectDialer
	flows  chan netstack.FlowEvent
}

func setup(t testing.TB, pol *netstack.Policy) *env {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "tpcns")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	d := &redirectDialer{tcp: echoTCP(t), udp: echoUDP(t)}
	m := netstack.NewManager(logging.Discard())
	m.Dialer = d
	m.Upstreams = []string{fakeDNS(t, map[string]string{"public.example": "93.184.216.34", "evil.example": "10.0.0.5", "pkg.example": "151.101.0.1"})}
	m.HostAddrsFunc = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("192.168.1.20")} }
	flows := make(chan netstack.FlowEvent, 100)
	m.OnFlow = func(ev netstack.FlowEvent) { flows <- ev }
	netSock, vmmSock := filepath.Join(dir, "net.sock"), filepath.Join(dir, "vmm.sock")
	ep, err := m.Attach("sbx-test000000", netSock, vmmSock, pol)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	g, err := guestsim.Start(netSock, vmmSock, netip.PrefixFrom(netstack.GuestIP, netstack.SubnetBits), netstack.GatewayIP)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	return &env{m: m, ep: ep, guest: g, dialer: d, flows: flows}
}

func ctx(t testing.TB) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return c
}

// dialEcho dials dst from the guest and checks the echo round trip.
func (e *env) dialEcho(t *testing.T, dst string) error {
	t.Helper()
	c, err := e.guest.DialTCP(ctx(t), netip.MustParseAddrPort(dst))
	if err != nil {
		return err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write([]byte("ping\n")); err != nil {
		return err
	}
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		return err
	}
	if line != "ping\n" {
		return errors.New("bad echo " + line)
	}
	return nil
}

func mustPolicy(t *testing.T, profile string, allow, deny []string) *netstack.Policy {
	p, err := netstack.NewPolicy(profile, allow, deny, false)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInternetOnlyThroughRealStack(t *testing.T) {
	e := setup(t, mustPolicy(t, netstack.InternetOnly, nil, nil))
	if err := e.dialEcho(t, "93.184.216.34:80"); err != nil {
		t.Fatalf("public destination must work: %v", err)
	}
	for _, dst := range []string{"10.0.0.5:80", "192.168.1.1:80", "192.168.1.20:7443", "100.100.100.100:53", "169.254.169.254:80", "172.16.0.1:22"} {
		t0 := time.Now()
		err := e.dialEcho(t, dst)
		if err == nil {
			t.Errorf("%s must be unreachable from internet-only", dst)
		}
		if time.Since(t0) > 3*time.Second {
			t.Errorf("%s: denial must be a fast RST, took %v", dst, time.Since(t0))
		}
	}
	// The gateway exposes nothing but DNS.
	if err := e.dialEcho(t, "192.168.127.1:22"); err == nil {
		t.Error("gateway ports other than DNS must be closed")
	}
	e.dialer.mu.Lock()
	defer e.dialer.mu.Unlock()
	for _, d := range e.dialer.dialed {
		if !strings.Contains(d, "93.184.216.34") {
			t.Errorf("host dialed a denied destination: %s", d)
		}
	}
	select {
	case ev := <-e.flows:
		if ev.Allowed || ev.SandboxID != "sbx-test000000" {
			t.Errorf("unexpected flow event %+v", ev)
		}
	default:
		t.Error("denied flows must emit events")
	}
}

func queryA(t *testing.T, g *guestsim.Guest, name string) (*dns.Msg, error) {
	c, err := g.DialUDP(netip.AddrPortFrom(netstack.GatewayIP, 53))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	q := new(dns.Msg)
	q.SetQuestion(dns.Fqdn(name), dns.TypeA)
	b, _ := q.Pack()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Write(b); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := c.Read(buf)
	if err != nil {
		return nil, err
	}
	r := new(dns.Msg)
	return r, r.Unpack(buf[:n])
}

func TestDNSFilteringAndDomainAllowlist(t *testing.T) {
	e := setup(t, mustPolicy(t, netstack.InternetOnly, []string{"pkg.example:443"}, nil))
	r, err := queryA(t, e.guest, "pkg.example")
	if err != nil || r.Rcode != dns.RcodeSuccess || len(r.Answer) != 1 {
		t.Fatalf("allowlisted name: %v %v", r, err)
	}
	if err := e.dialEcho(t, "151.101.0.1:443"); err != nil {
		t.Fatalf("resolved allowlisted host must be reachable: %v", err)
	}
	if err := e.dialEcho(t, "151.101.0.1:80"); err == nil {
		t.Error("wrong port must be denied")
	}
	if err := e.dialEcho(t, "93.184.216.34:443"); err == nil {
		t.Error("non-allowlisted address must be denied")
	}
	if r, err := queryA(t, e.guest, "exfil-data.attacker.example"); err != nil || r.Rcode != dns.RcodeRefused {
		t.Fatalf("non-allowlisted names must be refused (DNS exfiltration): %v %v", r, err)
	}

	// Without an allowlist: private answers are stripped (rebinding defence).
	e2 := setup(t, mustPolicy(t, netstack.InternetOnly, nil, nil))
	if r, err := queryA(t, e2.guest, "evil.example"); err != nil || len(r.Answer) != 0 {
		t.Fatalf("private answer must be filtered: %v %v", r, err)
	}
	if r, err := queryA(t, e2.guest, "public.example"); err != nil || len(r.Answer) != 1 {
		t.Fatalf("public answer: %v %v", r, err)
	}
}

func TestIsolatedAndBridge(t *testing.T) {
	iso := setup(t, mustPolicy(t, netstack.Isolated, nil, nil))
	if err := iso.dialEcho(t, "93.184.216.34:80"); err == nil {
		t.Error("isolated must have no egress")
	}
	if r, err := queryA(t, iso.guest, "public.example"); err != nil || r.Rcode != dns.RcodeRefused {
		t.Errorf("isolated must get no DNS: %v %v", r, err)
	}
	br := setup(t, mustPolicy(t, netstack.Bridge, nil, nil))
	if err := br.dialEcho(t, "192.168.1.1:80"); err != nil {
		t.Errorf("bridge reaches the LAN: %v", err)
	}
	if err := br.dialEcho(t, "192.168.1.20:7443"); err == nil {
		t.Error("bridge must never reach the host's own address")
	}
}

func TestUDPForwarding(t *testing.T) {
	e := setup(t, mustPolicy(t, netstack.InternetOnly, nil, nil))
	c, err := e.guest.DialUDP(netip.MustParseAddrPort("93.184.216.34:9999"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	c.Write([]byte("hello"))
	buf := make([]byte, 100)
	n, err := c.Read(buf)
	if err != nil || string(buf[:n]) != "echo:hello" {
		t.Fatalf("udp relay: %q %v", buf[:n], err)
	}
	blocked, _ := e.guest.DialUDP(netip.MustParseAddrPort("10.0.0.1:9999"))
	defer blocked.Close()
	blocked.SetDeadline(time.Now().Add(500 * time.Millisecond))
	blocked.Write([]byte("x"))
	if _, err := blocked.Read(buf); err == nil {
		t.Fatal("udp to a private address must be dropped")
	}
}

func TestDialGuestDHCPPolicyUpdateAndKillSwitch(t *testing.T) {
	e := setup(t, mustPolicy(t, netstack.InternetOnly, nil, nil))

	// Inbound (previews): the gateway dials a server listening inside the guest.
	l, err := e.guest.ListenTCP(8080)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		c, err := l.Accept()
		if err == nil {
			c.Write([]byte("hello from guest"))
			c.Close()
		}
	}()
	c, err := e.m.DialGuest(ctx(t), "sbx-test000000", 8080)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(c)
	if string(b) != "hello from guest" {
		t.Fatalf("dial guest: %q", b)
	}

	// DHCP for guests that configure themselves (macOS).
	offer, err := e.guest.DHCP(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if !offer.YourIPAddr.Equal(net.IP(netstack.GuestIP.AsSlice())) || offer.MessageType() != dhcpv4.MessageTypeOffer ||
		len(offer.Router()) != 1 || !offer.Router()[0].Equal(net.IP(netstack.GatewayIP.AsSlice())) {
		t.Fatalf("bad offer %s", offer.Summary())
	}

	// Live policy update.
	e.m.SetPolicy("sbx-test000000", mustPolicy(t, netstack.InternetOnly, nil, []string{"93.184.216.34"}))
	if err := e.dialEcho(t, "93.184.216.34:80"); err == nil {
		t.Error("updated deny rule must apply to new flows")
	}
	e.m.SetPolicy("sbx-test000000", mustPolicy(t, netstack.InternetOnly, nil, nil))

	// Kill switch: an established flow is closed and new ones are refused.
	flow, err := e.guest.DialTCP(ctx(t), netip.MustParseAddrPort("93.184.216.34:80"))
	if err != nil {
		t.Fatal(err)
	}
	defer flow.Close()
	flow.Write([]byte("x"))
	one := make([]byte, 1)
	flow.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(flow, one); err != nil { // flow is fully established and relayed
		t.Fatal(err)
	}
	e.m.CutEgress(true)
	if _, err := io.ReadAll(flow); err != nil && strings.Contains(err.Error(), "timeout") {
		t.Fatal("established flow must be torn down by the kill switch")
	}
	if err := e.dialEcho(t, "93.184.216.34:80"); err == nil {
		t.Error("new flows must be refused while egress is cut")
	}
	e.m.CutEgress(false)
	if err := e.dialEcho(t, "93.184.216.34:80"); err != nil {
		t.Errorf("egress must work again after release: %v", err)
	}
	if e.ep.Stats.FramesIn.Load() == 0 || e.ep.Stats.Denied.Load() == 0 {
		t.Error("stats not recorded")
	}
}

// BenchmarkGuestEgressThroughput measures bulk TCP from a (simulated) guest through the
// netstack, the policy engine and the host dialer to a local echo server and back
// (RFC 0001 exit criterion: netstack >= 1 Gbps). b.SetBytes counts one direction.
func BenchmarkGuestEgressThroughput(b *testing.B) {
	e := setup(b, func() *netstack.Policy { p, _ := netstack.NewPolicy(netstack.InternetOnly, nil, nil, false); return p }())
	c, err := e.guest.DialTCP(ctx(b), netip.MustParseAddrPort("93.184.216.34:80"))
	if err != nil {
		b.Fatal(err)
	}
	defer c.Close()
	chunk := make([]byte, 64<<10)
	done := make(chan int64)
	go func() {
		n, _ := io.CopyN(io.Discard, c, int64(b.N)*int64(len(chunk)))
		done <- n
	}()
	b.SetBytes(int64(len(chunk)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Write(chunk); err != nil {
			b.Fatal(err)
		}
	}
	if n := <-done; n != int64(b.N)*int64(len(chunk)) {
		b.Fatalf("echoed %d bytes", n)
	}
}

func arpRequest(senderMAC net.HardwareAddr, senderIP, targetIP netip.Addr) []byte {
	f := make([]byte, 42)
	copy(f[0:6], []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff})
	copy(f[6:12], senderMAC)
	f[12], f[13] = 0x08, 0x06
	a := f[14:]
	a[0], a[1] = 0, 1       // ethernet
	a[2], a[3] = 0x08, 0x00 // IPv4
	a[4], a[5] = 6, 4
	a[6], a[7] = 0, 1 // request
	copy(a[8:14], senderMAC)
	sip, tip := senderIP.As4(), targetIP.As4()
	copy(a[14:18], sip[:])
	copy(a[24:28], tip[:])
	return f
}

// TestARPOnlyForGateway reproduces macOS's duplicate-address probe after DHCP: an ARP
// request for the guest's own address (sender 0.0.0.0) must stay unanswered, or macOS
// declares a conflict and leaves the interface unconfigured. The gateway must answer.
func TestARPOnlyForGateway(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "tpcarp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	m := netstack.NewManager(logging.Discard())
	defer m.Close()
	netSock, vmmSock := filepath.Join(dir, "net.sock"), filepath.Join(dir, "vmm.sock")
	ep, err := m.Attach("sbx-arptest000", netSock, vmmSock, mustPolicy(t, netstack.Isolated, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	guest, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: vmmSock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	to := &net.UnixAddr{Name: netSock, Net: "unixgram"}
	mac := net.HardwareAddr{0x7a, 0x32, 0x37, 0x74, 0x6b, 0x67}
	zero := netip.MustParseAddr("0.0.0.0")

	readARPReply := func(wait time.Duration) []byte {
		buf := make([]byte, 2048)
		deadline := time.Now().Add(wait)
		for time.Now().Before(deadline) {
			guest.SetReadDeadline(deadline)
			n, _, err := guest.ReadFromUnix(buf)
			if err != nil {
				return nil
			}
			if n >= 42 && buf[12] == 0x08 && buf[13] == 0x06 && buf[21] == 2 {
				return append([]byte(nil), buf[:n]...)
			}
		}
		return nil
	}
	// Duplicate-address probe for the leased address: no reply.
	if _, err := guest.WriteToUnix(arpRequest(mac, zero, netstack.GuestIP), to); err != nil {
		t.Fatal(err)
	}
	if r := readARPReply(500 * time.Millisecond); r != nil {
		t.Fatalf("netstack answered the guest's own-address probe: % x", r[:42])
	}
	// Any other foreign address: no reply either.
	guest.WriteToUnix(arpRequest(mac, netstack.GuestIP, netip.MustParseAddr("192.168.127.77")), to)
	if r := readARPReply(300 * time.Millisecond); r != nil {
		t.Fatal("netstack answered ARP for an address it does not own")
	}
	// The gateway answers.
	guest.WriteToUnix(arpRequest(mac, netstack.GuestIP, netstack.GatewayIP), to)
	r := readARPReply(2 * time.Second)
	if r == nil {
		t.Fatal("gateway did not answer ARP")
	}
	gw := netstack.GatewayIP.As4()
	if !bytes.Equal(r[28:32], gw[:]) {
		t.Fatalf("ARP reply from % x, want gateway", r[28:32])
	}
	if got := ep.Stats.ARPFiltered.Load(); got != 2 {
		t.Fatalf("ARPFiltered = %d, want 2 (%s)", got, ep.Summary())
	}
}
