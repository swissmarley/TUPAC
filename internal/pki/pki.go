// Package pki is TUPAC's internal certificate authority (RFC 0001 §8.5, preview.mode =
// "internal-ca"). The root is an ECDSA P-256 CA that is X.509 name-constrained to the
// preview base domain and to loopback/Tailscale address ranges, so installing it on a client
// can never let TUPAC impersonate any other site. It issues one serving certificate for
// "*.<base>", "<base>" and the node's addresses, persisted and rotated automatically.
package pki

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	caValidity   = 10 * 365 * 24 * time.Hour
	leafValidity = 180 * 24 * time.Hour // well under Apple's 398-day limit
	renewBefore  = 30 * 24 * time.Hour
)

// PermittedIPRanges are the only address ranges the CA may certify: loopback and the
// Tailscale CGNAT / ULA ranges.
var PermittedIPRanges = []string{"127.0.0.0/8", "::1/128", "100.64.0.0/10", "fd7a:115c:a1e0::/48"}

// Authority is a loaded (or freshly created) internal CA.
type Authority struct {
	dir  string
	base string

	ca    *x509.Certificate
	caKey *ecdsa.PrivateKey
	caPEM []byte

	mu    sync.Mutex
	ips   []net.IP
	names []string
	leaf  *tls.Certificate
	now   func() time.Time
}

// Open loads the CA from dir, creating it on first use.
func Open(dir, baseDomain string) (*Authority, error) {
	base := strings.ToLower(strings.TrimSuffix(baseDomain, "."))
	if base == "" {
		return nil, errors.New("pki: base domain required")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	a := &Authority{dir: dir, base: base, now: time.Now}
	certPath, keyPath := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if _, err := os.Stat(certPath); errors.Is(err, os.ErrNotExist) {
		if err := a.createCA(certPath, keyPath); err != nil {
			return nil, err
		}
	}
	if err := a.loadCA(certPath, keyPath); err != nil {
		return nil, err
	}
	if !slices.Contains(a.ca.PermittedDNSDomains, base) {
		return nil, fmt.Errorf("pki: CA in %s is constrained to %v, not %q: move it away to create a new one", dir, a.ca.PermittedDNSDomains, base)
	}
	return a, nil
}

func (a *Authority) createCA(certPath, keyPath string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	var ranges []*net.IPNet
	for _, r := range PermittedIPRanges {
		_, n, _ := net.ParseCIDR(r)
		ranges = append(ranges, n)
	}
	now := time.Now()
	host, _ := os.Hostname()
	tpl := &x509.Certificate{
		SerialNumber:                serial(),
		Subject:                     pkix.Name{CommonName: "TUPAC Local CA (" + host + ")", Organization: []string{"TUPAC"}},
		NotBefore:                   now.Add(-time.Hour),
		NotAfter:                    now.Add(caValidity),
		KeyUsage:                    x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid:       true,
		IsCA:                        true,
		MaxPathLenZero:              true,
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{a.base},
		PermittedIPRanges:           ranges,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	if err := writeFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
		return err
	}
	return writeFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644)
}

func (a *Authority) loadCA(certPath, keyPath string) error {
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return fmt.Errorf("pki: load CA: %w", err)
	}
	a.ca, err = x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	k, ok := pair.PrivateKey.(*ecdsa.PrivateKey)
	if !ok {
		return errors.New("pki: CA key is not ECDSA")
	}
	a.caKey = k
	a.caPEM, err = os.ReadFile(certPath)
	return err
}

// BaseDomain returns the constrained domain.
func (a *Authority) BaseDomain() string { return a.base }

// CACertPEM returns the root certificate (what `tupac ca install` trusts).
func (a *Authority) CACertPEM() []byte { return bytes.Clone(a.caPEM) }

// CACert returns the parsed root.
func (a *Authority) CACert() *x509.Certificate { return a.ca }

// Fingerprint is the SHA-256 of the root certificate (hex, colon separated).
func (a *Authority) Fingerprint() string {
	sum := sha256.Sum256(a.ca.Raw)
	h := strings.ToUpper(hex.EncodeToString(sum[:]))
	var parts []string
	for i := 0; i < len(h); i += 2 {
		parts = append(parts, h[i:i+2])
	}
	return strings.Join(parts, ":")
}

// SetAddresses sets the IP addresses and extra names (inside the base domain) the serving
// certificate must cover. Addresses outside the permitted ranges are ignored (a client
// would reject them anyway). A change triggers re-issuance on the next handshake.
func (a *Authority) SetAddresses(ips []net.IP, names []string) {
	var keep []net.IP
	for _, ip := range ips {
		if a.permitsIP(ip) {
			keep = append(keep, ip)
		}
	}
	var keepNames []string
	for _, n := range names {
		n = strings.ToLower(n)
		if n == a.base || strings.HasSuffix(n, "."+a.base) {
			keepNames = append(keepNames, n)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ips, a.names = keep, keepNames
	if a.leaf != nil && !a.covers(a.leaf.Leaf) {
		a.leaf = nil
	}
}

func (a *Authority) permitsIP(ip net.IP) bool {
	for _, n := range a.ca.PermittedIPRanges {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (a *Authority) dnsNames() []string {
	names := append([]string{"*." + a.base, a.base}, a.names...)
	slices.Sort(names)
	return slices.Compact(names)
}

func (a *Authority) covers(c *x509.Certificate) bool {
	if c == nil || a.now().Add(renewBefore).After(c.NotAfter) {
		return false
	}
	for _, n := range a.dnsNames() {
		if !slices.Contains(c.DNSNames, n) {
			return false
		}
	}
	for _, ip := range a.ips {
		if !slices.ContainsFunc(c.IPAddresses, ip.Equal) {
			return false
		}
	}
	return true
}

// Certificate returns the current serving certificate, issuing or renewing it as needed.
func (a *Authority) Certificate() (*tls.Certificate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.leaf != nil && a.covers(a.leaf.Leaf) {
		return a.leaf, nil
	}
	certPath, keyPath := filepath.Join(a.dir, "serving.crt"), filepath.Join(a.dir, "serving.key")
	if pair, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil && pair.Leaf != nil && a.covers(pair.Leaf) {
		if err := pair.Leaf.CheckSignatureFrom(a.ca); err == nil {
			a.leaf = &pair
			return a.leaf, nil
		}
	}
	pair, certPEM, keyPEM, err := a.issue(a.dnsNames(), a.ips, leafValidity)
	if err != nil {
		return nil, err
	}
	_ = writeFile(keyPath, keyPEM, 0o600)
	_ = writeFile(certPath, certPEM, 0o644)
	a.leaf = pair
	return pair, nil
}

// GetCertificate is a tls.Config.GetCertificate callback.
func (a *Authority) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return a.Certificate()
}

// Issue signs a certificate for arbitrary names (used for node certificates and tests).
func (a *Authority) Issue(names []string, ips []net.IP, validity time.Duration) (*tls.Certificate, error) {
	c, _, _, err := a.issue(names, ips, validity)
	return c, err
}

func (a *Authority) issue(names []string, ips []net.IP, validity time.Duration) (*tls.Certificate, []byte, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, nil, err
	}
	now := a.now()
	cn := a.base
	if len(names) > 0 {
		cn = names[0]
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: cn, Organization: []string{"TUPAC"}},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(validity),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     names,
		IPAddresses:  ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, a.ca, &key.PublicKey, a.caKey)
	if err != nil {
		return nil, nil, nil, err
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, nil, err
	}
	certPEM := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), a.caPEM...)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, nil, nil, err
	}
	return &pair, certPEM, keyPEM, nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err)
	}
	return n
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
