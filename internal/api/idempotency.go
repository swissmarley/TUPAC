package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/swissmarley/tupac/internal/auth"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/state"
)

// bufferingWriter captures a response so it can be stored for Idempotency-Key replays.
type bufferingWriter struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (b *bufferingWriter) WriteHeader(code int) {
	if b.status == 0 {
		b.status = code
	}
	b.ResponseWriter.WriteHeader(code)
}

func (b *bufferingWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	if b.buf.Len() < maxJSONBody {
		b.buf.Write(p)
	}
	return b.ResponseWriter.Write(p)
}

// idempotent implements Idempotency-Key (24 h): the first response for (caller, key) is
// stored and replayed for retries with the same body; a different body is rejected.
func (s *Server) idempotent(h handlerFunc) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p *auth.Principal) error {
		key := r.Header.Get("Idempotency-Key")
		if key == "" || s.Idem == nil {
			return h(w, r, p)
		}
		if len(key) > 255 {
			return badRequest("Idempotency-Key is longer than 255 characters")
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBody+1))
		if err != nil {
			return err
		}
		if len(body) > maxJSONBody {
			return badRequest("request body too large")
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		sum := sha256.Sum256(append([]byte(r.Method+" "+r.URL.Path+"\n"), body...))
		hash := hex.EncodeToString(sum[:])

		// Serialize concurrent requests with the same key so only one executes.
		m, _ := s.idemMu.LoadOrStore(p.ID()+"|"+key, &sync.Mutex{})
		mu := m.(*sync.Mutex)
		mu.Lock()
		defer mu.Unlock()

		if rec, ok, err := s.Idem.GetIdem(p.ID(), key); err != nil {
			return err
		} else if ok && time.Since(rec.CreatedAt) < 24*time.Hour {
			if rec.RequestHash != hash {
				return &sandbox.Problem{Type: "idempotency/key-reuse", Title: "Idempotency-Key reused with a different request", Status: 422}
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Idempotent-Replayed", "true")
			w.WriteHeader(rec.Status)
			_, err := w.Write(rec.Body)
			return err
		}
		bw := &bufferingWriter{ResponseWriter: w}
		if err := h(bw, r, p); err != nil {
			return err // errors are not stored: the client may retry
		}
		if bw.status > 0 && bw.status < 500 {
			_ = s.Idem.PutIdem(p.ID(), key, state.IdemRecord{RequestHash: hash, Status: bw.status, Body: bw.buf.Bytes(), CreatedAt: time.Now()})
		}
		return nil
	}
}
