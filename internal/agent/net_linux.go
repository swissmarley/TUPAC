//go:build linux

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/insomniacslk/dhcp/dhcpv4"
	"github.com/insomniacslk/dhcp/dhcpv4/nclient4"
	"github.com/vishvananda/netlink"
)

const guestIface = "eth0"

// configureNetwork applies the tupac.net boot parameter.
func configureNetwork(log *slog.Logger, mode string) error {
	if lo, err := netlink.LinkByName("lo"); err == nil {
		_ = netlink.LinkSetUp(lo)
	}
	switch {
	case mode == "none" || mode == "":
		return nil
	case mode == "dhcp":
		return runDHCP(log)
	case strings.HasPrefix(mode, "static:"):
		return applyStatic(strings.TrimPrefix(mode, "static:"))
	default:
		return fmt.Errorf("unknown tupac.net mode %q", mode)
	}
}

func linkUp() (netlink.Link, error) {
	var link netlink.Link
	var err error
	for i := 0; i < 100; i++ {
		if link, err = netlink.LinkByName(guestIface); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		return nil, fmt.Errorf("interface %s: %w", guestIface, err)
	}
	return link, netlink.LinkSetUp(link)
}

// applyStatic parses "<ip/cidr>,<gateway>,<dns>[,<dns>...]".
func applyStatic(spec string) error {
	parts := strings.Split(spec, ",")
	if len(parts) < 2 {
		return fmt.Errorf("static network spec %q needs ip/cidr,gateway[,dns...]", spec)
	}
	link, err := linkUp()
	if err != nil {
		return err
	}
	addr, err := netlink.ParseAddr(parts[0])
	if err != nil {
		return err
	}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return err
	}
	gw := net.ParseIP(parts[1])
	if gw == nil {
		return fmt.Errorf("bad gateway %q", parts[1])
	}
	if err := netlink.RouteReplace(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: gw}); err != nil {
		return err
	}
	return resolvConf(parts[2:])
}

func runDHCP(log *slog.Logger) error {
	link, err := linkUp()
	if err != nil {
		return err
	}
	var lease *nclient4.Lease
	for attempt := 1; ; attempt++ {
		lease, err = dhcpOnce()
		if err == nil {
			break
		}
		if attempt >= 5 {
			return fmt.Errorf("dhcp: %w", err)
		}
		time.Sleep(time.Duration(attempt) * 300 * time.Millisecond)
	}
	if err := applyLease(link, lease); err != nil {
		return err
	}
	log.Info("dhcp lease acquired", "ip", lease.ACK.YourIPAddr.String(), "lease", lease.ACK.IPAddressLeaseTime(time.Hour))

	go func() { // renew at T1 (half the lease time)
		for {
			d := lease.ACK.IPAddressLeaseTime(time.Hour) / 2
			if d < time.Minute {
				d = time.Minute
			}
			time.Sleep(d)
			nl, err := dhcpOnce()
			if err != nil {
				log.Warn("dhcp renew failed", "err", err)
				continue
			}
			lease = nl
			if err := applyLease(link, lease); err != nil {
				log.Warn("dhcp apply failed", "err", err)
			}
		}
	}()
	return nil
}

func dhcpOnce() (*nclient4.Lease, error) {
	c, err := nclient4.New(guestIface, nclient4.WithTimeout(2*time.Second), nclient4.WithRetry(3))
	if err != nil {
		return nil, err
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return c.Request(ctx, dhcpv4.WithOption(dhcpv4.OptHostName("tupac")))
}

func applyLease(link netlink.Link, lease *nclient4.Lease) error {
	ack := lease.ACK
	mask := ack.SubnetMask()
	if mask == nil {
		mask = net.CIDRMask(24, 32)
	}
	addr := &netlink.Addr{IPNet: &net.IPNet{IP: ack.YourIPAddr, Mask: mask}}
	if err := netlink.AddrReplace(link, addr); err != nil {
		return fmt.Errorf("set address: %w", err)
	}
	if routers := ack.Router(); len(routers) > 0 {
		if err := netlink.RouteReplace(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: routers[0]}); err != nil {
			return fmt.Errorf("set default route: %w", err)
		}
	}
	var dns []string
	for _, ip := range ack.DNS() {
		dns = append(dns, ip.String())
	}
	return resolvConf(dns)
}
