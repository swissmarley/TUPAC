// Package netstack is TUPAC's per-sandbox user-space network (RFC 0001 §8). Every sandbox NIC
// is a Virtualization.framework file-handle attachment whose Ethernet frames are relayed to a
// gVisor TCP/IP stack inside tupacd. Guest flows terminate there and are re-originated on the
// host only after an egress policy decision, so LAN isolation needs neither root nor pf.
package netstack

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// Profiles.
const (
	Isolated     = "isolated"
	InternetOnly = "internet-only"
	Bridge       = "bridge"
)

// nonPublic are destinations an internet-only sandbox may never reach (IPv4 and IPv6).
var nonPublic = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
	"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
	"::/128", "::1/128", "100::/64", "2001:db8::/32", "fc00::/7", "fe80::/10", "ff00::/8", "64:ff9b:1::/48",
)

// alwaysDenied are blocked in every profile: the host itself must stay unreachable (the TUPAC
// API listens on loopback), as must unspecified and multicast addresses.
var alwaysDenied = mustPrefixes("0.0.0.0/8", "127.0.0.0/8", "224.0.0.0/4", "255.255.255.255/32", "::/128", "::1/128", "ff00::/8")

var nat64 = netip.MustParsePrefix("64:ff9b::/96")

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

func inAny(a netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// Canonical unwraps IPv4-mapped (::ffff:a.b.c.d) and NAT64 (64:ff9b::a.b.c.d) addresses so
// an IPv4 destination cannot be smuggled past the rules inside IPv6.
func Canonical(a netip.Addr) netip.Addr {
	a = a.Unmap()
	if a.Is6() && nat64.Contains(a) {
		b := a.As16()
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	return a
}

// IsPublic reports whether a is a globally routable destination.
func IsPublic(a netip.Addr) bool { return !inAny(Canonical(a), nonPublic) }

// Rule matches destinations by prefix or domain, optionally restricted to one port.
//
//	"10.0.0.0/8"  "1.2.3.4"  "1.2.3.4:443"  "[2001:db8::1]:22"
//	"github.com"  "*.github.com"  "pypi.org:443"
type Rule struct {
	Prefix netip.Prefix
	Domain string // lowercase; "*.example.com" matches subdomains only
	Port   uint16
	raw    string
}

func (r Rule) String() string { return r.raw }

// ParseRule parses a rule string.
func ParseRule(s string) (Rule, error) {
	raw := strings.TrimSpace(s)
	r := Rule{raw: raw}
	host := raw
	if strings.HasPrefix(host, "[") { // [v6]:port or [v6/len]:port
		end := strings.Index(host, "]")
		if end < 0 {
			return r, fmt.Errorf("rule %q: missing ]", s)
		}
		if rest := host[end+1:]; rest != "" {
			p, err := parsePort(strings.TrimPrefix(rest, ":"))
			if err != nil {
				return r, fmt.Errorf("rule %q: %w", s, err)
			}
			r.Port = p
		}
		host = host[1:end]
	} else if i := strings.LastIndex(host, ":"); i > 0 && strings.Count(host, ":") == 1 {
		p, err := parsePort(host[i+1:])
		if err != nil {
			return r, fmt.Errorf("rule %q: %w", s, err)
		}
		r.Port, host = p, host[:i]
	}
	if host == "" {
		return r, fmt.Errorf("rule %q: empty host", s)
	}
	if pfx, err := netip.ParsePrefix(host); err == nil {
		r.Prefix = pfx.Masked()
		return r, nil
	}
	if a, err := netip.ParseAddr(host); err == nil {
		a = Canonical(a)
		r.Prefix = netip.PrefixFrom(a, a.BitLen())
		return r, nil
	}
	d := strings.ToLower(strings.TrimSuffix(host, "."))
	label := strings.TrimPrefix(d, "*.")
	if label == "" || strings.ContainsAny(label, "*/ ") || !strings.Contains(label, ".") {
		return r, fmt.Errorf("rule %q: not an address, prefix or domain", s)
	}
	r.Domain = d
	return r, nil
}

func parsePort(s string) (uint16, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return uint16(n), nil
}

// matchDomain reports whether name matches the rule domain.
func matchDomain(rule, name string) bool {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	if sfx, ok := strings.CutPrefix(rule, "*."); ok {
		return strings.HasSuffix(name, "."+sfx)
	}
	return name == rule
}

func (r Rule) matches(dst netip.Addr, port uint16, names []string) bool {
	if r.Port != 0 && r.Port != port {
		return false
	}
	if r.Domain != "" {
		for _, n := range names {
			if matchDomain(r.Domain, n) {
				return true
			}
		}
		return false
	}
	return r.Prefix.Contains(dst)
}

// matchesName reports whether a DNS name is covered by the rule (for DNS filtering).
func (r Rule) matchesName(name string) bool { return r.Domain != "" && matchDomain(r.Domain, name) }

// Policy is a sandbox's egress policy.
type Policy struct {
	Profile string
	Allow   []Rule
	Deny    []Rule
	// LogConnections emits an event for every outbound flow (denied flows are always logged).
	LogConnections bool
}

// NewPolicy builds a policy from string rules.
func NewPolicy(profile string, allow, deny []string, logConns bool) (*Policy, error) {
	switch profile {
	case Isolated, InternetOnly, Bridge:
	default:
		return nil, fmt.Errorf("unknown network profile %q", profile)
	}
	p := &Policy{Profile: profile, LogConnections: logConns}
	for _, s := range allow {
		r, err := ParseRule(s)
		if err != nil {
			return nil, err
		}
		p.Allow = append(p.Allow, r)
	}
	for _, s := range deny {
		r, err := ParseRule(s)
		if err != nil {
			return nil, err
		}
		p.Deny = append(p.Deny, r)
	}
	if profile == Isolated && len(p.Allow) > 0 {
		return nil, fmt.Errorf("isolated sandboxes cannot have egress allow rules")
	}
	return p, nil
}

// Decision is the outcome of an egress check.
type Decision struct {
	Allow  bool
	Reason string
}

// Decide evaluates an outbound flow to dst:port. names are the DNS names the guest resolved
// to dst (for domain rules); hostAddrs are the host's own interface addresses.
//
// Order: never-reachable (host itself, loopback, multicast) → deny rules → allowlist (if any
// allow rule exists, everything else is denied) → profile default. An explicit address/prefix
// allow rule may open a private destination in internet-only mode (operator intent); a domain
// rule never can, because a domain can be pointed at a private address (DNS rebinding).
func (p *Policy) Decide(dst netip.Addr, port uint16, names []string, hostAddrs []netip.Addr) Decision {
	dst = Canonical(dst)
	if !dst.IsValid() {
		return Decision{false, "invalid destination"}
	}
	if inAny(dst, alwaysDenied) {
		return Decision{false, "loopback/unspecified/multicast destinations are never reachable"}
	}
	for _, h := range hostAddrs {
		if Canonical(h) == dst {
			return Decision{false, "the host's own addresses are never reachable"}
		}
	}
	if p.Profile == Isolated {
		return Decision{false, "isolated sandbox"}
	}
	for _, r := range p.Deny {
		if r.matches(dst, port, names) {
			return Decision{false, "denied by rule " + r.raw}
		}
	}
	public := IsPublic(dst)
	if len(p.Allow) > 0 {
		for _, r := range p.Allow {
			if !r.matches(dst, port, names) {
				continue
			}
			if r.Domain != "" && !public && p.Profile == InternetOnly {
				return Decision{false, "domain " + r.raw + " resolved to a non-public address"}
			}
			return Decision{true, "allowed by rule " + r.raw}
		}
		return Decision{false, "not in the egress allowlist"}
	}
	if p.Profile == InternetOnly && !public {
		return Decision{false, "internet-only sandboxes cannot reach private, link-local or tailnet addresses"}
	}
	return Decision{true, p.Profile}
}

// AllowsDNSName reports whether the policy permits resolving name. In allowlist mode with
// domain rules only, other names are refused, which also stops DNS-based exfiltration.
func (p *Policy) AllowsDNSName(name string) bool {
	if p.Profile == Isolated {
		return false
	}
	if len(p.Allow) == 0 {
		return true
	}
	hasAddrRule := false
	for _, r := range p.Allow {
		if r.Domain == "" {
			hasAddrRule = true
		}
		if r.matchesName(name) {
			return true
		}
	}
	return hasAddrRule
}
