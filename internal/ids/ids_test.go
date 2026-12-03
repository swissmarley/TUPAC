package ids

import (
	"regexp"
	"testing"
)

var dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func TestNewIsValidAndDNSSafe(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 2000; i++ {
		id := New(Sandbox)
		if !Valid(Sandbox, id) {
			t.Fatalf("invalid id %q", id)
		}
		if !dnsLabel.MatchString(id) || !dnsLabel.MatchString("3000-"+id) {
			t.Fatalf("id %q not DNS-label safe", id)
		}
		if seen[id] {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = true
	}
}

func TestValidRejects(t *testing.T) {
	for _, s := range []string{"", "sbx-", "sbx_abcdefghjk", "snp-abcdefghjk", "sbx-ABCDEFGHJK", "sbx-abcdefghjkl", "sbx-abcdefghil"} {
		if Valid(Sandbox, s) {
			t.Errorf("Valid(%q) = true", s)
		}
	}
}
