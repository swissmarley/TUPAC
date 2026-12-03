package state

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/swissmarley/tupac/internal/sandbox"
)

// APIKey is a stored API key. Only an HMAC of the secret is persisted.
type APIKey struct {
	ID         string            `json:"id"`
	Name       string            `json:"name"`
	Hash       []byte            `json:"-"`
	Scopes     []string          `json:"scopes"`
	Selector   map[string]string `json:"selector,omitempty"`
	CreatedBy  string            `json:"createdBy,omitempty"`
	CreatedAt  time.Time         `json:"createdAt"`
	ExpiresAt  time.Time         `json:"expiresAt,omitempty"`
	LastUsedAt time.Time         `json:"lastUsedAt,omitempty"`
	RevokedAt  time.Time         `json:"revokedAt,omitempty"`
}

// InsertKey stores a new key.
func (s *SQLiteStore) InsertKey(k APIKey) error {
	sel, _ := json.Marshal(k.Selector)
	_, err := s.DB.Exec(`INSERT INTO api_keys(id, name, hash, scopes, selector, created_by, created_at, expires_at) VALUES(?,?,?,?,?,?,?,?)`,
		k.ID, k.Name, k.Hash, strings.Join(k.Scopes, " "), string(sel), k.CreatedBy, ts(k.CreatedAt), ts(k.ExpiresAt))
	return err
}

const keyCols = `id, name, hash, scopes, selector, created_by, created_at, expires_at, last_used_at, revoked_at`

func scanKey(sc interface{ Scan(...any) error }) (APIKey, error) {
	var k APIKey
	var scopes, sel, created, expires, used, revoked string
	if err := sc.Scan(&k.ID, &k.Name, &k.Hash, &scopes, &sel, &k.CreatedBy, &created, &expires, &used, &revoked); err != nil {
		return k, err
	}
	k.Scopes = strings.Fields(scopes)
	if sel != "" && sel != "null" {
		_ = json.Unmarshal([]byte(sel), &k.Selector)
	}
	k.CreatedAt, k.ExpiresAt, k.LastUsedAt, k.RevokedAt = parseTS(created), parseTS(expires), parseTS(used), parseTS(revoked)
	return k, nil
}

// GetKey loads a key by ID.
func (s *SQLiteStore) GetKey(id string) (APIKey, error) {
	k, err := scanKey(s.DB.QueryRow(`SELECT `+keyCols+` FROM api_keys WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return k, fmt.Errorf("%w: key %s", ErrNotFound, id)
	}
	return k, err
}

// ListKeys returns all keys (revoked included), newest first.
func (s *SQLiteStore) ListKeys() ([]APIKey, error) {
	rows, err := s.DB.Query(`SELECT ` + keyCols + ` FROM api_keys ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []APIKey
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeKey marks a key revoked.
func (s *SQLiteStore) RevokeKey(id string, now time.Time) error {
	res, err := s.DB.Exec(`UPDATE api_keys SET revoked_at = ? WHERE id = ? AND revoked_at = ''`, ts(now), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: active key %s", ErrNotFound, id)
	}
	return nil
}

// TouchKey records key usage.
func (s *SQLiteStore) TouchKey(id string, now time.Time) error {
	_, err := s.DB.Exec(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`, ts(now), id)
	return err
}

// Event is one entry of the event/audit log.
type Event struct {
	Seq     int64           `json:"seq"`
	Time    time.Time       `json:"time"`
	Type    string          `json:"type"`
	Subject string          `json:"subject,omitempty"`
	Actor   string          `json:"actor,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// AppendEvent persists an event and returns its sequence number.
func (s *SQLiteStore) AppendEvent(e Event) (int64, error) {
	if len(e.Payload) == 0 {
		e.Payload = json.RawMessage("{}")
	}
	res, err := s.DB.Exec(`INSERT INTO events(ts, type, subject, actor, payload) VALUES(?,?,?,?,?)`, ts(e.Time), e.Type, e.Subject, e.Actor, string(e.Payload))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// EventsSince returns events with seq > after, oldest first.
func (s *SQLiteStore) EventsSince(after int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	rows, err := s.DB.Query(`SELECT seq, ts, type, subject, actor, payload FROM events WHERE seq > ? ORDER BY seq LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var t, p string
		if err := rows.Scan(&e.Seq, &t, &e.Type, &e.Subject, &e.Actor, &p); err != nil {
			return nil, err
		}
		e.Time, e.Payload = parseTS(t), json.RawMessage(p)
		out = append(out, e)
	}
	return out, rows.Err()
}

// PruneEvents deletes events older than before.
func (s *SQLiteStore) PruneEvents(before time.Time) (int64, error) {
	res, err := s.DB.Exec(`DELETE FROM events WHERE ts < ?`, ts(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SaveSnapshot upserts a snapshot record.
func (s *SQLiteStore) SaveSnapshot(sn *sandbox.Snapshot) error {
	doc, err := json.Marshal(sn)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT INTO snapshots(id, sandbox_id, name, created_at, doc) VALUES(?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, doc=excluded.doc`, sn.ID, sn.SandboxID, sn.Name, ts(sn.CreatedAt), string(doc))
	return err
}

// GetSnapshot loads a snapshot by ID.
func (s *SQLiteStore) GetSnapshot(id string) (*sandbox.Snapshot, error) {
	var doc string
	err := s.DB.QueryRow(`SELECT doc FROM snapshots WHERE id = ?`, id).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: snapshot %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var sn sandbox.Snapshot
	return &sn, json.Unmarshal([]byte(doc), &sn)
}

// ListSnapshots lists snapshots, optionally for one sandbox, oldest first.
func (s *SQLiteStore) ListSnapshots(sandboxID string) ([]*sandbox.Snapshot, error) {
	q, args := `SELECT doc FROM snapshots`, []any{}
	if sandboxID != "" {
		q, args = q+` WHERE sandbox_id = ?`, append(args, sandboxID)
	}
	rows, err := s.DB.Query(q+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sandbox.Snapshot
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var sn sandbox.Snapshot
		if err := json.Unmarshal([]byte(doc), &sn); err != nil {
			return nil, err
		}
		out = append(out, &sn)
	}
	return out, rows.Err()
}

// DeleteSnapshot removes a snapshot record.
func (s *SQLiteStore) DeleteSnapshot(id string) error {
	_, err := s.DB.Exec(`DELETE FROM snapshots WHERE id = ?`, id)
	return err
}

// IdemRecord is a stored response for an Idempotency-Key.
type IdemRecord struct {
	RequestHash string
	Status      int
	Body        []byte
	CreatedAt   time.Time
}

// GetIdem returns the stored response for (principal, key).
func (s *SQLiteStore) GetIdem(principal, key string) (IdemRecord, bool, error) {
	var r IdemRecord
	var created string
	err := s.DB.QueryRow(`SELECT request_hash, status, response, created_at FROM idempotency WHERE principal = ? AND key = ?`, principal, key).
		Scan(&r.RequestHash, &r.Status, &r.Body, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return r, false, nil
	}
	r.CreatedAt = parseTS(created)
	return r, err == nil, err
}

// PutIdem stores a response for (principal, key) (first writer wins).
func (s *SQLiteStore) PutIdem(principal, key string, r IdemRecord) error {
	_, err := s.DB.Exec(`INSERT OR IGNORE INTO idempotency(principal, key, request_hash, status, response, created_at) VALUES(?,?,?,?,?,?)`,
		principal, key, r.RequestHash, r.Status, r.Body, ts(r.CreatedAt))
	return err
}

// PurgeIdem deletes idempotency records older than before.
func (s *SQLiteStore) PurgeIdem(before time.Time) error {
	_, err := s.DB.Exec(`DELETE FROM idempotency WHERE created_at < ?`, ts(before))
	return err
}

// ErrConflict is returned when a unique constraint would be violated.
var ErrConflict = errors.New("conflict")

// SavePreview inserts a preview; one preview per (sandbox, port).
func (s *SQLiteStore) SavePreview(p *sandbox.Preview) error {
	doc, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT INTO previews(id, sandbox_id, port, access, created_at, doc) VALUES(?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET access=excluded.access, doc=excluded.doc`, p.ID, p.SandboxID, p.Port, p.Access, ts(p.CreatedAt), string(doc))
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return fmt.Errorf("%w: sandbox %s already has a preview for port %d", ErrConflict, p.SandboxID, p.Port)
	}
	return err
}

// GetPreview loads a preview by ID.
func (s *SQLiteStore) GetPreview(id string) (*sandbox.Preview, error) {
	var doc string
	err := s.DB.QueryRow(`SELECT doc FROM previews WHERE id = ?`, id).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: preview %s", ErrNotFound, id)
	}
	if err != nil {
		return nil, err
	}
	var p sandbox.Preview
	return &p, json.Unmarshal([]byte(doc), &p)
}

// ListPreviews lists previews, optionally for one sandbox, by port.
func (s *SQLiteStore) ListPreviews(sandboxID string) ([]*sandbox.Preview, error) {
	q, args := `SELECT doc FROM previews`, []any{}
	if sandboxID != "" {
		q, args = q+` WHERE sandbox_id = ?`, append(args, sandboxID)
	}
	rows, err := s.DB.Query(q+` ORDER BY sandbox_id, port`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sandbox.Preview
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var p sandbox.Preview
		if err := json.Unmarshal([]byte(doc), &p); err != nil {
			return nil, err
		}
		out = append(out, &p)
	}
	return out, rows.Err()
}

// DeletePreviews removes one preview (id != "") or all previews of a sandbox.
func (s *SQLiteStore) DeletePreviews(sandboxID, id string) error {
	var err error
	if id != "" {
		_, err = s.DB.Exec(`DELETE FROM previews WHERE id = ? AND sandbox_id = ?`, id, sandboxID)
	} else {
		_, err = s.DB.Exec(`DELETE FROM previews WHERE sandbox_id = ?`, sandboxID)
	}
	return err
}

// LastEventSeq returns the newest event sequence number (0 if none).
func (s *SQLiteStore) LastEventSeq() (int64, error) {
	var n sql.NullInt64
	err := s.DB.QueryRow(`SELECT MAX(seq) FROM events`).Scan(&n)
	return n.Int64, err
}
