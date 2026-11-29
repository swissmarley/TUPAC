package engine

import (
	"strings"
	"testing"
)

const leases = `{
	name=Mac
	ip_address=192.168.64.3
	hw_address=1,2:aa:b:c:d:e
	identifier=1,2:aa:b:c:d:e
	lease=0x67a1b2c3
}
{
	name=tupac
	ip_address=192.168.64.7
	hw_address=1,6:73:62:78:2d:6b
	identifier=1,6:73:62:78:2d:6b
	lease=0x67a1b2c4
}
`

func TestFindLease(t *testing.T) {
	if ip := findLease(strings.NewReader(leases), "06:73:62:78:2d:6b"); ip != "192.168.64.7" {
		t.Fatalf("got %q", ip)
	}
	if ip := findLease(strings.NewReader(leases), "02:aa:0b:0c:0d:0e"); ip != "192.168.64.3" {
		t.Fatalf("got %q", ip)
	}
	if ip := findLease(strings.NewReader(leases), "02:00:00:00:00:01"); ip != "" {
		t.Fatalf("unexpected %q", ip)
	}
}

func TestNormalizeMAC(t *testing.T) {
	if got := normalizeMAC("0A:00:FF:01:10:00"); got != "a:0:ff:1:10:0" {
		t.Fatal(got)
	}
}
