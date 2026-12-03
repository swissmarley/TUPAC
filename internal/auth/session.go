package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Sessions issues browser sessions for the dashboard: a one-time login token (handed to
// the browser in a URL fragment) is exchanged for an HttpOnly cookie. Both are HMAC-signed
// snapshots of the issuing principal; sessions of key-based principals die with the key.
type Sessions struct {
	key  []byte
	svc  *Service
	used sync.Map // login nonce -> expiry
	Now  func() time.Time
}

// Session lifetimes.
const (
	LoginTokenTTL = 2 * time.Minute
	SessionTTL    = 12 * time.Hour
)

type sessionClaims struct {
	Kind     string            `json:"k"` // "login" | "session"
	Exp      int64             `json:"e"`
	Nonce    string            `json:"n,omitempty"`
	KeyID    string            `json:"i,omitempty"`
	Name     string            `json:"m"`
	Scopes   []string          `json:"s"`
	Selector map[string]string `json:"l,omitempty"`
	Local    bool              `json:"o,omitempty"`
}

// NewSessions loads (or creates) the signing key at path.
func NewSessions(svc *Service, path string) (*Sessions, error) {
	var key []byte
	if b, err := os.ReadFile(path); err == nil {
		key, err = hex.DecodeString(strings.TrimSpace(string(b)))
		if err != nil || len(key) != 32 {
			return nil, errors.New("auth: corrupt session key " + path)
		}
	} else {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(path, []byte(hex.EncodeToString(key)), 0o600); err != nil {
			return nil, err
		}
	}
	return &Sessions{key: key, svc: svc, Now: time.Now}, nil
}

func (s *Sessions) sign(c sessionClaims) string {
	b, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(b)
	h := hmac.New(sha256.New, s.key)
	h.Write([]byte(p))
	return p + "." + base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

func (s *Sessions) open(tok, kind string) (sessionClaims, error) {
	var c sessionClaims
	p, m, ok := strings.Cut(tok, ".")
	if !ok {
		return c, ErrInvalidToken
	}
	h := hmac.New(sha256.New, s.key)
	h.Write([]byte(p))
	if !hmac.Equal([]byte(m), []byte(base64.RawURLEncoding.EncodeToString(h.Sum(nil)))) {
		return c, ErrInvalidToken
	}
	b, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil || json.Unmarshal(b, &c) != nil || c.Kind != kind || s.Now().Unix() > c.Exp {
		return c, ErrInvalidToken
	}
	return c, nil
}

func claimsFor(p *Principal, kind string, exp time.Time) sessionClaims {
	return sessionClaims{Kind: kind, Exp: exp.Unix(), KeyID: p.KeyID, Name: p.Name, Scopes: p.Scopes, Selector: p.Selector, Local: p.Local}
}

// LoginToken returns a single-use token (valid LoginTokenTTL) that opens a session as p.
func (s *Sessions) LoginToken(p *Principal) (string, time.Time) {
	exp := s.Now().Add(LoginTokenTTL)
	c := claimsFor(p, "login", exp)
	n := make([]byte, 12)
	_, _ = rand.Read(n)
	c.Nonce = hex.EncodeToString(n)
	return s.sign(c), exp
}

// Redeem burns a login token and returns a session cookie value for its principal.
func (s *Sessions) Redeem(tok string) (string, *Principal, time.Time, error) {
	c, err := s.open(tok, "login")
	if err != nil {
		return "", nil, time.Time{}, err
	}
	if _, dup := s.used.LoadOrStore(c.Nonce, time.Unix(c.Exp, 0)); dup {
		return "", nil, time.Time{}, errors.New("auth: login link already used")
	}
	s.used.Range(func(k, v any) bool {
		if s.Now().After(v.(time.Time)) {
			s.used.Delete(k)
		}
		return true
	})
	p, err := s.principal(c)
	if err != nil {
		return "", nil, time.Time{}, err
	}
	exp := s.Now().Add(SessionTTL)
	return s.sign(claimsFor(p, "session", exp)), p, exp, nil
}

// SessionFor issues a session directly (login with an API key in the browser).
func (s *Sessions) SessionFor(p *Principal) (string, time.Time) {
	exp := s.Now().Add(SessionTTL)
	return s.sign(claimsFor(p, "session", exp)), exp
}

// Check validates a session cookie value.
func (s *Sessions) Check(tok string) (*Principal, error) {
	c, err := s.open(tok, "session")
	if err != nil {
		return nil, err
	}
	return s.principal(c)
}

func (s *Sessions) principal(c sessionClaims) (*Principal, error) {
	if c.KeyID != "" { // the key must still be valid
		k, err := s.svc.Store.GetKey(c.KeyID)
		if err != nil || !k.RevokedAt.IsZero() || (!k.ExpiresAt.IsZero() && s.Now().After(k.ExpiresAt)) {
			return nil, ErrInvalidToken
		}
		return &Principal{KeyID: k.ID, Name: k.Name, Scopes: k.Scopes, Selector: k.Selector}, nil
	}
	return &Principal{Name: c.Name, Scopes: c.Scopes, Selector: c.Selector, Local: c.Local}, nil
}
