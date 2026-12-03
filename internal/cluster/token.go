package cluster

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// tokenBody is what a join token carries (base64url JSON after the "tpj1." prefix).
type tokenBody struct {
	ID        string   `json:"i"`
	Secret    string   `json:"s"`
	CA        string   `json:"f"` // cluster CA SHA-256 fingerprint
	Endpoints []string `json:"e"` // controller cluster endpoints (host:port)
}

const tokenPrefix = "tpj1."

func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func hashSecret(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func encodeToken(t tokenBody) string {
	b, _ := json.Marshal(t)
	return tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
}

func decodeToken(s string) (tokenBody, error) {
	var t tokenBody
	raw, ok := strings.CutPrefix(strings.TrimSpace(s), tokenPrefix)
	if !ok {
		return t, errors.New("not a TUPAC join token (want tpj1.…)")
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return t, errors.New("malformed join token")
	}
	if err := json.Unmarshal(b, &t); err != nil || t.ID == "" || t.Secret == "" || len(t.CA) != 64 {
		return t, errors.New("malformed join token")
	}
	return t, nil
}
