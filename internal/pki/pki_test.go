package pki

import (
	"crypto/x509"
	"net"
	"testing"
	"time"
)

func verify(t *testing.T, a *Authority, name string, ip net.IP, names []string, ips []net.IP) error {
	t.Helper()
	c, err := a.Issue(names, ips, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(a.CACertPEM())
	opts := x509.VerifyOptions{Roots: pool, DNSName: name}
	if ip != nil {
		opts.DNSName = ip.String()
	}
	_, err = c.Leaf.Verify(opts)
	return err
}

func TestNameConstraints(t *testing.T) {
	a, err := Open(t.TempDir(), "tupac.internal")
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(t, a, "3000-sbx-abc.tupac.internal", nil, []string{"*.tupac.internal"}, nil); err != nil {
		t.Fatalf("preview host must verify: %v", err)
	}
	if err := verify(t, a, "100.101.102.103", net.ParseIP("100.101.102.103"), []string{"tupac.internal"}, []net.IP{net.ParseIP("100.101.102.103")}); err != nil {
		t.Fatalf("tailnet IP must verify: %v", err)
	}
	// Even a certificate the CA did sign is rejected outside the constraints.
	if err := verify(t, a, "www.apple.com", nil, []string{"www.apple.com"}, nil); err == nil {
		t.Fatal("CA must not be able to vouch for other domains")
	}
	if err := verify(t, a, "tupac.internal.evil.com", nil, []string{"tupac.internal.evil.com"}, nil); err == nil {
		t.Fatal("suffix trick must fail")
	}
	if err := verify(t, a, "192.168.1.1", net.ParseIP("192.168.1.1"), []string{"tupac.internal"}, []net.IP{net.ParseIP("192.168.1.1")}); err == nil {
		t.Fatal("LAN IPs are outside the permitted ranges")
	}
}

func TestServingCertificateLifecycle(t *testing.T) {
	dir := t.TempDir()
	a, err := Open(dir, "tupac.internal")
	if err != nil {
		t.Fatal(err)
	}
	a.SetAddresses([]net.IP{net.ParseIP("100.64.1.2"), net.ParseIP("192.168.1.5")}, []string{"api.tupac.internal", "example.com"})
	c1, err := a.Certificate()
	if err != nil {
		t.Fatal(err)
	}
	if len(c1.Leaf.IPAddresses) != 1 || len(c1.Leaf.DNSNames) != 3 {
		t.Fatalf("SANs: %v %v", c1.Leaf.DNSNames, c1.Leaf.IPAddresses)
	}
	// Reopen: the persisted certificate is reused.
	b, _ := Open(dir, "tupac.internal")
	b.SetAddresses([]net.IP{net.ParseIP("100.64.1.2")}, []string{"api.tupac.internal"})
	c2, _ := b.Certificate()
	if c2.Leaf.SerialNumber.Cmp(c1.Leaf.SerialNumber) != 0 {
		t.Fatal("persisted serving certificate not reused")
	}
	if b.Fingerprint() != a.Fingerprint() {
		t.Fatal("CA changed on reopen")
	}
	// A new address forces re-issuance.
	b.SetAddresses([]net.IP{net.ParseIP("100.64.9.9")}, nil)
	c3, _ := b.Certificate()
	if c3.Leaf.SerialNumber.Cmp(c1.Leaf.SerialNumber) == 0 {
		t.Fatal("certificate not re-issued for a new address")
	}
	// Close to expiry: renewed.
	b.now = func() time.Time { return time.Now().Add(leafValidity - renewBefore + time.Hour) }
	c4, _ := b.Certificate()
	if c4.Leaf.SerialNumber.Cmp(c3.Leaf.SerialNumber) == 0 {
		t.Fatal("certificate not renewed before expiry")
	}
	// A CA for another base domain is refused.
	if _, err := Open(dir, "other.internal"); err == nil {
		t.Fatal("base domain mismatch must fail")
	}
}
