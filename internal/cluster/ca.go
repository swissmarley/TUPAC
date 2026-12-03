// Package cluster implements multi-node TUPAC (RFC 0001 §12): a cluster CA issuing short-lived
// SPIFFE-style node certificates, one-time join tokens, the worker-initiated gRPC Session
// stream (registration, heartbeats with telemetry, commands, certificate renewal, event
// forwarding), placement, and the mTLS data plane through which the controller reaches
// workers' APIs.
package cluster

import (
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
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// NodeCertValidity is the lifetime of node certificates (renewed over the Session).
	NodeCertValidity = 24 * time.Hour
	// RenewBefore triggers renewal when less than this remains.
	RenewBefore = 12 * time.Hour
	// ControllerURI identifies the controller.
	ControllerURI = "spiffe://tupac/controller"
	nodeURIPrefix = "spiffe://tupac/node/"
)

// NodeURI returns the SPIFFE ID of a node.
func NodeURI(id string) string { return nodeURIPrefix + id }

// CA is the cluster certificate authority (controller side). It is unrelated to the preview
// CA and never trusted by browsers: only TUPAC processes pin it.
type CA struct {
	dir   string
	cert  *x509.Certificate
	key   *ecdsa.PrivateKey
	pem   []byte
	mu    sync.Mutex
	ctrl  *tls.Certificate
	ips   []net.IP
	nowFn func() time.Time
	// validity of issued node certificates (NodeCertValidity; shorter in tests).
	validity time.Duration
}

// OpenCA loads or creates the CA in dir.
func OpenCA(dir string) (*CA, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	c := &CA{dir: dir, nowFn: time.Now, validity: NodeCertValidity}
	cp, kp := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "ca.key")
	if _, err := os.Stat(cp); errors.Is(err, os.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		tpl := &x509.Certificate{
			SerialNumber: serial(), Subject: pkix.Name{CommonName: "TUPAC Cluster CA", Organization: []string{"TUPAC"}},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour),
			KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign, BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
		if err != nil {
			return nil, err
		}
		kb, _ := x509.MarshalECPrivateKey(key)
		if err := writeFile(kp, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600); err != nil {
			return nil, err
		}
		if err := writeFile(cp, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
			return nil, err
		}
	}
	pair, err := tls.LoadX509KeyPair(cp, kp)
	if err != nil {
		return nil, fmt.Errorf("cluster CA: %w", err)
	}
	c.cert, err = x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, err
	}
	var ok bool
	if c.key, ok = pair.PrivateKey.(*ecdsa.PrivateKey); !ok {
		return nil, errors.New("cluster CA key is not ECDSA")
	}
	c.pem, err = os.ReadFile(cp)
	return c, err
}

// PEM returns the CA certificate.
func (c *CA) PEM() []byte { return c.pem }

// Fingerprint returns the CA's SHA-256 fingerprint (hex).
func (c *CA) Fingerprint() string { return Fingerprint(c.cert.Raw) }

// Fingerprint hashes a DER certificate.
func Fingerprint(der []byte) string {
	s := sha256.Sum256(der)
	return hex.EncodeToString(s[:])
}

// Pool returns a pool holding only the cluster CA.
func (c *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(c.cert)
	return p
}

// SetControllerIPs sets the addresses placed in the controller certificate.
func (c *CA) SetControllerIPs(ips []net.IP) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ips = ips
	c.ctrl = nil
}

// ControllerCertificate returns the controller's certificate (server for gRPC, client for
// the data plane), re-issued daily.
func (c *CA) ControllerCertificate() (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctrl != nil && c.nowFn().Add(RenewBefore).Before(c.ctrl.Leaf.NotAfter) {
		return c.ctrl, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := c.sign(&key.PublicKey, ControllerURI, "tupac-controller", c.ips, NodeCertValidity)
	if err != nil {
		return nil, err
	}
	cert, err := pairFrom(der, key)
	if err != nil {
		return nil, err
	}
	// Send the CA too: joining workers pin it by fingerprint (they have no copy yet).
	cert.Certificate = append(cert.Certificate, c.cert.Raw)
	c.ctrl = cert
	return cert, nil
}

// SignCSR issues a node certificate for nodeID from a PKCS#10 request.
func (c *CA) SignCSR(csrDER []byte, nodeID string) ([]byte, error) {
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, fmt.Errorf("csr: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("csr signature: %w", err)
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, errors.New("csr: key must be ECDSA P-256")
	}
	der, err := c.sign(pub, NodeURI(nodeID), nodeID, csr.IPAddresses, c.validity)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func (c *CA) sign(pub *ecdsa.PublicKey, uri, cn string, ips []net.IP, validity time.Duration) ([]byte, error) {
	u, err := url.Parse(uri)
	if err != nil {
		return nil, err
	}
	now := c.nowFn()
	tpl := &x509.Certificate{
		SerialNumber: serial(), Subject: pkix.Name{CommonName: cn, Organization: []string{"TUPAC"}},
		NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(validity),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		URIs:        []*url.URL{u}, IPAddresses: ips,
	}
	return x509.CreateCertificate(rand.Reader, tpl, c.cert, pub, c.key)
}

// PeerID verifies a TLS peer chain against pool and returns its SPIFFE URI.
func PeerID(rawCerts [][]byte, pool *x509.CertPool) (string, error) {
	if len(rawCerts) == 0 {
		return "", errors.New("no peer certificate")
	}
	leaf, err := x509.ParseCertificate(rawCerts[0])
	if err != nil {
		return "", err
	}
	inter := x509.NewCertPool()
	for _, r := range rawCerts[1:] {
		if c, err := x509.ParseCertificate(r); err == nil {
			inter.AddCert(c)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return "", err
	}
	if len(leaf.URIs) != 1 {
		return "", errors.New("peer certificate has no single SPIFFE ID")
	}
	return leaf.URIs[0].String(), nil
}

// NodeIDFromURI extracts the node ID from a SPIFFE URI ("" if it is not a node).
func NodeIDFromURI(u string) string {
	id, ok := strings.CutPrefix(u, nodeURIPrefix)
	if !ok {
		return ""
	}
	return id
}

// ClientTLS returns a TLS config that presents cert and accepts only a peer whose SPIFFE ID
// is want (hostnames are not used: identities are).
func ClientTLS(cert func() (*tls.Certificate, error), pool *x509.CertPool, want string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, // replaced by VerifyPeerCertificate (identity-based)
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			if cert == nil {
				return &tls.Certificate{}, nil
			}
			return cert()
		},
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			id, err := PeerID(raw, pool)
			if err != nil {
				return err
			}
			if want != "" && id != want {
				return fmt.Errorf("peer is %s, want %s", id, want)
			}
			return nil
		},
	}
}

// NewKeyAndCSR creates a node key and a CSR carrying ips.
func NewKeyAndCSR(ips []net.IP) (*ecdsa.PrivateKey, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "tupac-node"}, IPAddresses: ips}, key)
	return key, csr, err
}

func pairFrom(der []byte, key *ecdsa.PrivateKey) (*tls.Certificate, error) {
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	p, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))
	return &p, err
}

func serial() *big.Int {
	n, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	return n
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
