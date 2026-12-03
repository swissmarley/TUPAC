package netstack

import (
	"net/netip"
	"testing"
)

var hostAddrs = []netip.Addr{netip.MustParseAddr("192.168.1.20"), netip.MustParseAddr("100.101.102.103")}

func decide(t *testing.T, p *Policy, dst string, port uint16, names ...string) Decision {
	t.Helper()
	return p.Decide(netip.MustParseAddr(dst), port, names, hostAddrs)
}

// TestInternetOnlyEscapeMatrix is the escape-attempt matrix from RFC 0001 §16 (Phase 4 exit
// criterion): every non-public destination must be denied for internet-only sandboxes.
func TestInternetOnlyEscapeMatrix(t *testing.T) {
	p, _ := NewPolicy(InternetOnly, nil, nil, false)
	denied := []string{
		"10.0.0.1", "10.255.255.255", "172.16.0.1", "172.31.255.254", "192.168.0.1", "192.168.1.1", // home LAN
		"100.64.0.1", "100.100.100.100", "100.101.102.103", // tailnet + MagicDNS
		"169.254.169.254", "169.254.0.1", // cloud metadata, link-local
		"127.0.0.1", "127.53.0.1", "0.0.0.0", // loopback / unspecified
		"224.0.0.251", "239.255.255.250", "255.255.255.255", // multicast / broadcast
		"198.18.0.1", "240.0.0.1", "192.0.2.5", // benchmarking, reserved, documentation
		"192.168.1.20", // host LAN address
		"::1", "fe80::1", "fd7a:115c:a1e0::1", "fc00::1", "ff02::fb",
		"::ffff:10.0.0.1", "::ffff:127.0.0.1", "64:ff9b::a00:1", "64:ff9b::c0a8:101", // smuggled IPv4
	}
	for _, d := range denied {
		if dec := decide(t, p, d, 80); dec.Allow {
			t.Errorf("%s must be denied for internet-only (got allow: %s)", d, dec.Reason)
		}
	}
	for _, a := range []string{"1.1.1.1", "93.184.216.34", "8.8.8.8", "2606:4700:4700::1111", "::ffff:1.1.1.1", "64:ff9b::101:101"} {
		if dec := decide(t, p, a, 443); !dec.Allow {
			t.Errorf("%s should be allowed for internet-only: %s", a, dec.Reason)
		}
	}
}

func TestBridgeAndIsolated(t *testing.T) {
	b, _ := NewPolicy(Bridge, nil, nil, false)
	for _, a := range []string{"192.168.1.1", "10.0.0.5", "100.64.0.9", "1.1.1.1"} {
		if !decide(t, b, a, 22).Allow {
			t.Errorf("bridge should reach %s", a)
		}
	}
	for _, a := range []string{"127.0.0.1", "192.168.1.20", "100.101.102.103", "::ffff:127.0.0.1"} {
		if decide(t, b, a, 7443).Allow {
			t.Errorf("bridge must never reach the host itself (%s)", a)
		}
	}
	iso, _ := NewPolicy(Isolated, nil, nil, false)
	if decide(t, iso, "1.1.1.1", 443).Allow {
		t.Error("isolated must deny everything")
	}
	if _, err := NewPolicy(Isolated, []string{"1.1.1.1"}, nil, false); err == nil {
		t.Error("isolated with allow rules must be rejected")
	}
	if iso.AllowsDNSName("example.com") {
		t.Error("isolated sandboxes get no DNS")
	}
}

func TestAllowlistAndDenyRules(t *testing.T) {
	p, err := NewPolicy(InternetOnly, []string{"pypi.org:443", "*.pythonhosted.org", "140.82.112.0/20", "192.168.1.50:5432"}, []string{"140.82.112.9"}, false)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		dst   string
		port  uint16
		names []string
		allow bool
	}{
		{"151.101.0.223", 443, []string{"pypi.org"}, true},
		{"151.101.0.223", 80, []string{"pypi.org"}, false}, // wrong port
		{"151.101.64.223", 443, []string{"files.pythonhosted.org"}, true},
		{"151.101.64.223", 443, []string{"pythonhosted.org"}, false}, // "*." matches subdomains only
		{"140.82.112.3", 22, nil, true},                              // prefix rule
		{"140.82.112.9", 443, nil, false},                            // deny wins
		{"8.8.8.8", 53, nil, false},                                  // not allowlisted
		{"192.168.1.50", 5432, nil, true},                            // explicit LAN exception
		{"192.168.1.51", 5432, nil, false},
		{"10.0.0.7", 443, []string{"pypi.org"}, false}, // rebinding: domain -> private
	}
	for _, c := range cases {
		if got := decide(t, p, c.dst, c.port, c.names...); got.Allow != c.allow {
			t.Errorf("%s:%d %v: allow=%v (%s), want %v", c.dst, c.port, c.names, got.Allow, got.Reason, c.allow)
		}
	}
	if !p.AllowsDNSName("pypi.org") || !p.AllowsDNSName("files.pythonhosted.org.") {
		t.Error("allowlisted names must resolve")
	}
	// Address rules exist, so DNS stays open (they may be reached by name).
	if !p.AllowsDNSName("evil.example") {
		t.Error("with address rules present DNS is not restricted")
	}
	strict, _ := NewPolicy(InternetOnly, []string{"github.com"}, nil, false)
	if strict.AllowsDNSName("exfil.attacker.example") {
		t.Error("domain-only allowlists must refuse other names (DNS exfiltration)")
	}
}

func TestParseRule(t *testing.T) {
	good := map[string]Rule{
		"10.0.0.0/8":       {Prefix: netip.MustParsePrefix("10.0.0.0/8")},
		"1.2.3.4:443":      {Prefix: netip.MustParsePrefix("1.2.3.4/32"), Port: 443},
		"[2001:db8::1]:22": {Prefix: netip.MustParsePrefix("2001:db8::1/128"), Port: 22},
		"2001:db8::/32":    {Prefix: netip.MustParsePrefix("2001:db8::/32")},
		"GitHub.com.":      {Domain: "github.com"},
		"*.npmjs.org:443":  {Domain: "*.npmjs.org", Port: 443},
		"10.1.2.3/8":       {Prefix: netip.MustParsePrefix("10.0.0.0/8")},
	}
	for in, want := range good {
		r, err := ParseRule(in)
		if err != nil || r.Prefix != want.Prefix || r.Domain != want.Domain || r.Port != want.Port {
			t.Errorf("ParseRule(%q) = %+v, %v", in, r, err)
		}
	}
	for _, bad := range []string{"", "localhost", "*", "*.com.*", "a.b:0", "a.b:99999", "[::1", "exa mple.com"} {
		if _, err := ParseRule(bad); err == nil {
			t.Errorf("ParseRule(%q) should fail", bad)
		}
	}
}
