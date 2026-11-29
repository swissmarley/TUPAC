package proxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// signer creates and checks HMAC-signed tokens: one-time login links and session cookies.
type signer struct {
	key  []byte
	used sync.Map // link nonce -> expiry
}

// loadKey reads (or creates) the 32-byte preview signing key.
func loadKey(path string) ([]byte, error) {
	if b, err := os.ReadFile(path); err == nil {
		k, err := hex.DecodeString(strings.TrimSpace(string(b)))
		if err == nil && len(k) == 32 {
			return k, nil
		}
		return nil, errors.New("proxy: corrupt preview key " + path)
	}
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return k, os.WriteFile(path, []byte(hex.EncodeToString(k)), 0o600)
}

func (s *signer) mac(payload string) string {
	h := hmac.New(sha256.New, s.key)
	h.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// sign returns "<b64 payload>.<b64 mac>" for fields joined by "|".
func (s *signer) sign(fields ...string) string {
	p := base64.RawURLEncoding.EncodeToString([]byte(strings.Join(fields, "|")))
	return p + "." + s.mac(p)
}

// open verifies a token and returns its fields if unexpired (fields[1] is the unix expiry).
func (s *signer) open(tok, kind string, now time.Time) ([]string, error) {
	p, m, ok := strings.Cut(tok, ".")
	if !ok || !hmac.Equal([]byte(m), []byte(s.mac(p))) {
		return nil, errors.New("bad signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil {
		return nil, err
	}
	f := strings.Split(string(raw), "|")
	if len(f) < 3 || f[0] != kind {
		return nil, errors.New("wrong token kind")
	}
	exp, err := strconv.ParseInt(f[1], 10, 64)
	if err != nil || now.Unix() > exp {
		return nil, errors.New("expired")
	}
	return f, nil
}

// Token kinds.
const (
	kindLink    = "l1" // l1|exp|sandboxID|port|subject|nonce
	kindSession = "s1" // s1|exp|sandboxID|port|subject
)

func (s *signer) link(sandboxID string, port int, subject string, exp time.Time) string {
	n := make([]byte, 12)
	_, _ = rand.Read(n)
	return s.sign(kindLink, strconv.FormatInt(exp.Unix(), 10), sandboxID, strconv.Itoa(port), subject, hex.EncodeToString(n))
}

// redeem checks a link for (sandbox, port) and burns its nonce.
func (s *signer) redeem(tok, sandboxID string, port int, now time.Time) (subject string, err error) {
	f, err := s.open(tok, kindLink, now)
	if err != nil {
		return "", err
	}
	if len(f) != 6 || f[2] != sandboxID || f[3] != strconv.Itoa(port) {
		return "", errors.New("link is for another preview")
	}
	exp, _ := strconv.ParseInt(f[1], 10, 64)
	if _, dup := s.used.LoadOrStore(f[5], time.Unix(exp, 0)); dup {
		return "", errors.New("link already used")
	}
	s.gc(now)
	return f[4], nil
}

func (s *signer) gc(now time.Time) {
	s.used.Range(func(k, v any) bool {
		if now.After(v.(time.Time)) {
			s.used.Delete(k)
		}
		return true
	})
}

func (s *signer) session(sandboxID string, port int, subject string, exp time.Time) string {
	return s.sign(kindSession, strconv.FormatInt(exp.Unix(), 10), sandboxID, strconv.Itoa(port), subject)
}

func (s *signer) checkSession(tok, sandboxID string, port int, now time.Time) bool {
	f, err := s.open(tok, kindSession, now)
	return err == nil && len(f) == 5 && f[2] == sandboxID && f[3] == strconv.Itoa(port)
}
