// Package auth implements API keys (RFC 0001 §9.3): 256-bit secrets stored as
// HMAC-SHA256(pepper, secret), scopes, label-selector restrictions, and local Unix-socket
// peer-credential authentication.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/state"
)

// Scopes.
const (
	ScopeSandboxRead   = "sandbox:read"
	ScopeSandboxWrite  = "sandbox:write"
	ScopeSandboxExec   = "sandbox:exec"
	ScopeFilesRead     = "files:read"
	ScopeFilesWrite    = "files:write"
	ScopeSnapshotWrite = "snapshot:write"
	ScopePreviewWrite  = "preview:write"
	ScopeImageRead     = "image:read"
	ScopeImageWrite    = "image:write"
	ScopeNodeRead      = "node:read"
	ScopeNodeAdmin     = "node:admin"
	ScopeKeyAdmin      = "key:admin"
	ScopeAdmin         = "admin"
)

// AllScopes lists every valid scope.
var AllScopes = []string{ScopeSandboxRead, ScopeSandboxWrite, ScopeSandboxExec, ScopeFilesRead, ScopeFilesWrite,
	ScopeSnapshotWrite, ScopePreviewWrite, ScopeImageRead, ScopeImageWrite, ScopeNodeRead, ScopeNodeAdmin, ScopeKeyAdmin, ScopeAdmin}

// Principal is an authenticated caller.
type Principal struct {
	KeyID    string            `json:"keyId,omitempty"`
	Name     string            `json:"name"`
	Scopes   []string          `json:"scopes"`
	Selector map[string]string `json:"selector,omitempty"`
	// Local is set for Unix-socket callers authenticated by peer credentials.
	Local bool `json:"local,omitempty"`
}

// ID identifies the principal for idempotency and audit.
func (p *Principal) ID() string {
	if p.KeyID != "" {
		return p.KeyID
	}
	return "local:" + p.Name
}

// Has reports whether the principal holds scope (admin implies everything).
func (p *Principal) Has(scope string) bool {
	for _, s := range p.Scopes {
		if s == scope || s == ScopeAdmin {
			return true
		}
	}
	return false
}

// CanAccess reports whether labels satisfy the principal's selector (all pairs must match).
func (p *Principal) CanAccess(labels map[string]string) bool {
	for k, v := range p.Selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// Covers reports whether p may grant every scope in want (no privilege escalation).
func (p *Principal) Covers(want []string, selector map[string]string) bool {
	for _, s := range want {
		if !p.Has(s) {
			return false
		}
	}
	// A restricted principal can only mint keys at least as restricted.
	for k, v := range p.Selector {
		if selector[k] != v {
			return false
		}
	}
	return true
}

type ctxKey struct{}

// WithPrincipal stores p in ctx.
func WithPrincipal(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// FromContext returns the principal stored in ctx.
func FromContext(ctx context.Context) *Principal {
	p, _ := ctx.Value(ctxKey{}).(*Principal)
	return p
}

// KeyStore persists keys (implemented by state.SQLiteStore).
type KeyStore interface {
	InsertKey(state.APIKey) error
	GetKey(id string) (state.APIKey, error)
	ListKeys() ([]state.APIKey, error)
	RevokeKey(id string, now time.Time) error
	TouchKey(id string, now time.Time) error
}

// Service issues and verifies keys.
type Service struct {
	Store  KeyStore
	pepper []byte
	Now    func() time.Time
}

// ErrInvalidToken is returned for malformed, unknown, revoked or expired tokens.
var ErrInvalidToken = errors.New("auth: invalid or expired API key")

// NewService loads (or creates) the pepper at pepperPath (0600).
func NewService(store KeyStore, pepperPath string) (*Service, error) {
	pepper, err := os.ReadFile(pepperPath)
	if errors.Is(err, os.ErrNotExist) {
		pepper = make([]byte, 32)
		if _, err := rand.Read(pepper); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(pepperPath), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(pepperPath, pepper, 0o600); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if len(pepper) < 32 {
		return nil, fmt.Errorf("auth: pepper %s is too short", pepperPath)
	}
	return &Service{Store: store, pepper: pepper, Now: time.Now}, nil
}

func (s *Service) hash(secret string) []byte {
	m := hmac.New(sha256.New, s.pepper)
	m.Write([]byte(secret))
	return m.Sum(nil)
}

// CreateRequest describes a new key.
type CreateRequest struct {
	Name     string            `json:"name"`
	Scopes   []string          `json:"scopes"`
	Selector map[string]string `json:"selector,omitempty"`
	TTL      time.Duration     `json:"-"`
}

// ValidateScopes rejects unknown scopes and returns them sorted and de-duplicated.
func ValidateScopes(in []string) ([]string, error) {
	valid := map[string]bool{}
	for _, s := range AllScopes {
		valid[s] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if !valid[s] {
			return nil, fmt.Errorf("auth: unknown scope %q", s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("auth: at least one scope is required")
	}
	sort.Strings(out)
	return out, nil
}

// Create mints a key and returns the full token (shown once) and its record.
func (s *Service) Create(req CreateRequest, createdBy string) (string, state.APIKey, error) {
	scopes, err := ValidateScopes(req.Scopes)
	if err != nil {
		return "", state.APIKey{}, err
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", state.APIKey{}, err
	}
	secret := base64.RawURLEncoding.EncodeToString(raw[:])
	id := strings.TrimPrefix(ids.New("k"), "k-")
	now := s.Now().UTC()
	k := state.APIKey{ID: id, Name: req.Name, Hash: s.hash(secret), Scopes: scopes, Selector: req.Selector, CreatedBy: createdBy, CreatedAt: now}
	if req.TTL > 0 {
		k.ExpiresAt = now.Add(req.TTL)
	}
	if err := s.Store.InsertKey(k); err != nil {
		return "", state.APIKey{}, err
	}
	return "tpc_" + id + "_" + secret, k, nil
}

// Verify checks a bearer token and returns its principal.
func (s *Service) Verify(token string) (*Principal, error) {
	rest, ok := strings.CutPrefix(token, "tpc_")
	if !ok {
		return nil, ErrInvalidToken
	}
	id, secret, ok := strings.Cut(rest, "_")
	if !ok || id == "" || len(secret) < 32 {
		return nil, ErrInvalidToken
	}
	k, err := s.Store.GetKey(id)
	if err != nil {
		// Spend similar time on unknown IDs to avoid an ID-existence oracle.
		hmac.Equal(s.hash(secret), make([]byte, sha256.Size))
		return nil, ErrInvalidToken
	}
	if !hmac.Equal(s.hash(secret), k.Hash) {
		return nil, ErrInvalidToken
	}
	now := s.Now()
	if !k.RevokedAt.IsZero() || (!k.ExpiresAt.IsZero() && now.After(k.ExpiresAt)) {
		return nil, ErrInvalidToken
	}
	// Coarse last-used tracking (one write per minute per key at most).
	if now.Sub(k.LastUsedAt) > time.Minute {
		_ = s.Store.TouchKey(id, now)
	}
	return &Principal{KeyID: k.ID, Name: k.Name, Scopes: k.Scopes, Selector: k.Selector}, nil
}

// LocalPrincipal is the identity of a trusted Unix-socket peer (same uid as the daemon or
// root): full admin, like having shell access to the daemon's files.
func LocalPrincipal(uid int) *Principal {
	return &Principal{Name: fmt.Sprintf("uid:%d", uid), Scopes: []string{ScopeAdmin}, Local: true}
}
