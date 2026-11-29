package pki

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/caddyserver/certmagic"
	"github.com/libdns/cloudflare"

	"github.com/swissmarley/tupac/internal/config"
)

// ACME obtains and renews a publicly trusted wildcard certificate for the preview base
// domain with the DNS-01 challenge (preview.mode = "acme"). The domain's public A/AAAA
// records point at TUPAC's tailnet addresses, so the certificate is trusted everywhere while
// the service stays unreachable from the internet.
type ACME struct {
	magic *certmagic.Config
	names []string
}

// StartACME begins managing "*.<base>" and "<base>" in the background (certificates are
// cached under dir and renewed automatically).
func StartACME(ctx context.Context, base string, c config.ACME, dir string, log *slog.Logger) (*ACME, error) {
	token := os.Getenv(c.TokenEnv)
	if token == "" {
		return nil, fmt.Errorf("acme: environment variable %s (DNS provider token) is empty", c.TokenEnv)
	}
	if c.Provider != "cloudflare" {
		return nil, fmt.Errorf("acme: unsupported DNS provider %q", c.Provider)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	var magic *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return magic, nil },
	})
	magic = certmagic.New(cache, certmagic.Config{Storage: &certmagic.FileStorage{Path: filepath.Join(dir, "certmagic")}})
	ca := c.Directory
	if ca == "" {
		ca = certmagic.LetsEncryptProductionCA
	}
	issuer := certmagic.NewACMEIssuer(magic, certmagic.ACMEIssuer{
		CA: ca, Email: c.Email, Agreed: true,
		DisableHTTPChallenge: true, DisableTLSALPNChallenge: true,
		DNS01Solver: &certmagic.DNS01Solver{DNSManager: certmagic.DNSManager{DNSProvider: &cloudflare.Provider{APIToken: token}}},
	})
	magic.Issuers = []certmagic.Issuer{issuer}
	names := []string{"*." + base, base}
	if err := magic.ManageAsync(ctx, names); err != nil {
		return nil, err
	}
	log.Info("acme: managing preview certificate", "names", names, "ca", ca)
	return &ACME{magic: magic, names: names}, nil
}

// GetCertificate is a tls.Config.GetCertificate callback.
func (a *ACME) GetCertificate(hi *tls.ClientHelloInfo) (*tls.Certificate, error) {
	return a.magic.GetCertificate(hi)
}
