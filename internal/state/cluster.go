package state

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Node is a cluster member as persisted by the controller.
type Node struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	APIURL   string    `json:"apiUrl"`
	Version  string    `json:"version,omitempty"`
	Cordoned bool      `json:"cordoned,omitempty"`
	JoinedAt time.Time `json:"joinedAt"`
	LastSeen time.Time `json:"lastSeen,omitempty"`
	Removed  bool      `json:"removed,omitempty"`
}

// SaveNode upserts a node.
func (s *SQLiteStore) SaveNode(n Node) error {
	doc, err := json.Marshal(n)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT INTO nodes(id, name, created_at, doc) VALUES(?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, doc=excluded.doc`, n.ID, n.Name, ts(n.JoinedAt), string(doc))
	return err
}

// GetNode loads a node.
func (s *SQLiteStore) GetNode(id string) (Node, error) {
	var doc string
	var n Node
	err := s.DB.QueryRow(`SELECT doc FROM nodes WHERE id = ?`, id).Scan(&doc)
	if errors.Is(err, sql.ErrNoRows) {
		return n, fmt.Errorf("%w: node %s", ErrNotFound, id)
	}
	if err != nil {
		return n, err
	}
	return n, json.Unmarshal([]byte(doc), &n)
}

// ListNodes lists nodes by join time.
func (s *SQLiteStore) ListNodes() ([]Node, error) {
	rows, err := s.DB.Query(`SELECT doc FROM nodes ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		var n Node
		if err := json.Unmarshal([]byte(doc), &n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DeleteNode removes a node and its sandbox placements.
func (s *SQLiteStore) DeleteNode(id string) error {
	if _, err := s.DB.Exec(`DELETE FROM sandbox_nodes WHERE node_id = ?`, id); err != nil {
		return err
	}
	_, err := s.DB.Exec(`DELETE FROM nodes WHERE id = ?`, id)
	return err
}

// InsertJoinToken stores a hashed one-time join token.
func (s *SQLiteStore) InsertJoinToken(id string, hash []byte, createdBy string, now, expires time.Time) error {
	_, err := s.DB.Exec(`INSERT INTO join_tokens(id, hash, created_by, created_at, expires_at) VALUES(?,?,?,?,?)`,
		id, hash, createdBy, ts(now), ts(expires))
	return err
}

// ErrTokenInvalid is returned for unknown, used, expired or mismatched join tokens.
var ErrTokenInvalid = errors.New("join token invalid, expired or already used")

// RedeemJoinToken atomically marks a token used if hash matches and it is still valid.
func (s *SQLiteStore) RedeemJoinToken(id string, hash []byte, nodeID string, now time.Time) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var stored []byte
	var exp string
	var used sql.NullString
	err = tx.QueryRow(`SELECT hash, expires_at, used_at FROM join_tokens WHERE id = ?`, id).Scan(&stored, &exp, &used)
	if err != nil {
		return ErrTokenInvalid
	}
	expT, _ := time.Parse(time.RFC3339Nano, exp)
	if used.Valid || now.After(expT) || subtle.ConstantTimeCompare(stored, hash) != 1 {
		return ErrTokenInvalid
	}
	if _, err := tx.Exec(`UPDATE join_tokens SET used_at = ?, used_by = ? WHERE id = ?`, ts(now), nodeID, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SetSandboxNode records where a remote sandbox lives ("" removes the mapping).
func (s *SQLiteStore) SetSandboxNode(sandboxID, nodeID string, now time.Time) error {
	if nodeID == "" {
		_, err := s.DB.Exec(`DELETE FROM sandbox_nodes WHERE sandbox_id = ?`, sandboxID)
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO sandbox_nodes(sandbox_id, node_id, updated_at) VALUES(?,?,?)
		ON CONFLICT(sandbox_id) DO UPDATE SET node_id=excluded.node_id, updated_at=excluded.updated_at`, sandboxID, nodeID, ts(now))
	return err
}

// SandboxNodes returns the sandbox -> node map.
func (s *SQLiteStore) SandboxNodes() (map[string]string, error) {
	rows, err := s.DB.Query(`SELECT sandbox_id, node_id FROM sandbox_nodes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		out[a] = b
	}
	return out, rows.Err()
}
