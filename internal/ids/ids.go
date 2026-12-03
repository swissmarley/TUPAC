// Package ids generates DNS-label-safe resource identifiers such as "sbx-k7f3x9m2q4".
//
// IDs use lowercase Crockford base32 (no i, l, o, u) so they are safe in hostnames,
// file names and URLs, and are hard to misread.
package ids

import (
	"crypto/rand"
	"fmt"
	"strings"
)

const alphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// Length of the random part. 10 chars = 50 bits of entropy.
const randLen = 10

// Prefixes for resource kinds.
const (
	Sandbox  = "sbx"
	Snapshot = "snp"
	Preview  = "prv"
	Image    = "img"
	Volume   = "vol"
	Node     = "node"
	Lease    = "lse"
	Op       = "op"
)

// New returns a new identifier with the given prefix.
func New(prefix string) string {
	var b [randLen]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("ids: crypto/rand failed: %v", err))
	}
	out := make([]byte, randLen)
	for i, v := range b {
		out[i] = alphabet[int(v)%len(alphabet)] // 256 % 32 == 0, so no modulo bias
	}
	return prefix + "-" + string(out)
}

// Valid reports whether id has the given prefix and a well-formed random part.
func Valid(prefix, id string) bool {
	rest, ok := strings.CutPrefix(id, prefix+"-")
	if !ok || len(rest) != randLen {
		return false
	}
	for _, c := range rest {
		if !strings.ContainsRune(alphabet, c) {
			return false
		}
	}
	return true
}
