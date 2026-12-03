package state

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite driver (no cgo)

	"github.com/swissmarley/tupac/internal/ids"
	"github.com/swissmarley/tupac/internal/sandbox"
	"github.com/swissmarley/tupac/internal/scheduler"
	"github.com/swissmarley/tupac/internal/vmm"
)

//go:embed migrations/*.sql
var migrations embed.FS

// SQLiteStore is the daemon's state store (RFC 0001 §9.4): WAL mode, one connection
// (the daemon is the only writer), embedded migrations.
type SQLiteStore struct {
	DB   *sql.DB
	Path string
	mu   sync.Mutex // engine-level lock (see Store.Lock)
}

const tsLayout = time.RFC3339Nano

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(tsLayout)
}

func parseTS(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(tsLayout, s)
	return t
}

// OpenSQLite opens (creating if needed) the database at path and applies migrations.
func OpenSQLite(path string) (*SQLiteStore, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// A single connection serializes all access: simple, and plenty for one host.
	db.SetMaxOpenConns(1)
	s := &SQLiteStore{DB: db, Path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return s, nil
}

// Close closes the database.
func (s *SQLiteStore) Close() error { return s.DB.Close() }

func (s *SQLiteStore) migrate() error {
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return err
	}
	entries, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		v, err := strconv.Atoi(strings.SplitN(e.Name(), "_", 2)[0])
		if err != nil {
			return fmt.Errorf("state: bad migration name %s", e.Name())
		}
		var n int
		if err := s.DB.QueryRow(`SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, v).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			continue
		}
		body, err := migrations.ReadFile("migrations/" + e.Name())
		if err != nil {
			return err
		}
		tx, err := s.DB.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("state: migration %s: %w", e.Name(), err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations(version, applied_at) VALUES(?, ?)`, v, ts(time.Now())); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// SchemaVersion returns the highest applied migration.
func (s *SQLiteStore) SchemaVersion() (int, error) {
	var v sql.NullInt64
	err := s.DB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&v)
	return int(v.Int64), err
}

// Lock implements Store. The daemon is the only process using the database, so an
// in-process mutex is sufficient; a pid-file flock guarantees a single daemon.
func (s *SQLiteStore) Lock() (func(), error) {
	s.mu.Lock()
	return s.mu.Unlock, nil
}

// SaveSandbox implements Store.
func (s *SQLiteStore) SaveSandbox(sb *sandbox.Sandbox) error {
	if !ids.Valid(ids.Sandbox, sb.ID) {
		return fmt.Errorf("state: invalid sandbox id %q", sb.ID)
	}
	doc, err := json.Marshal(sb)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`INSERT INTO sandboxes(id, name, os, state, desired_state, node_id, created_at, updated_at, doc)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, os=excluded.os, state=excluded.state,
		desired_state=excluded.desired_state, node_id=excluded.node_id, updated_at=excluded.updated_at, doc=excluded.doc`,
		sb.ID, sb.Spec.Name, string(sb.Spec.OS), string(sb.State), string(sb.DesiredState), sb.NodeID, ts(sb.CreatedAt), ts(sb.UpdatedAt), string(doc))
	return err
}

func scanSandbox(doc string) (*sandbox.Sandbox, error) {
	var sb sandbox.Sandbox
	if err := json.Unmarshal([]byte(doc), &sb); err != nil {
		return nil, err
	}
	return &sb, nil
}

// GetSandbox implements Store (by ID, unique name, or ID prefix of at least 6 chars).
func (s *SQLiteStore) GetSandbox(idOrName string) (*sandbox.Sandbox, error) {
	var doc string
	err := s.DB.QueryRow(`SELECT doc FROM sandboxes WHERE id = ?`, idOrName).Scan(&doc)
	if err == nil {
		return scanSandbox(doc)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	q := `SELECT doc FROM sandboxes WHERE state != 'destroyed' AND (name = ?`
	args := []any{idOrName}
	if len(idOrName) >= 6 {
		q += ` OR id LIKE ? ESCAPE '\'`
		args = append(args, strings.NewReplacer(`%`, `\%`, `_`, `\_`).Replace(idOrName)+"%")
	}
	rows, err := s.DB.Query(q+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var match []*sandbox.Sandbox
	for rows.Next() {
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		sb, err := scanSandbox(doc)
		if err != nil {
			return nil, err
		}
		match = append(match, sb)
	}
	switch len(match) {
	case 0:
		return nil, fmt.Errorf("%w: sandbox %s", ErrNotFound, idOrName)
	case 1:
		return match[0], nil
	default:
		return nil, fmt.Errorf("state: %q matches %d sandboxes", idOrName, len(match))
	}
}

// ListSandboxes implements Store, ordered by creation time.
func (s *SQLiteStore) ListSandboxes(includeDestroyed bool) ([]*sandbox.Sandbox, error) {
	q := `SELECT doc FROM sandboxes`
	if !includeDestroyed {
		q += ` WHERE state != 'destroyed'`
	}
	rows, err := s.DB.Query(q + ` ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sandbox.Sandbox
	for rows.Next() {
		var doc string
		if err := rows.Scan(&doc); err != nil {
			return nil, err
		}
		sb, err := scanSandbox(doc)
		if err != nil {
			return nil, err
		}
		out = append(out, sb)
	}
	return out, rows.Err()
}

// PruneTombstones implements Store.
func (s *SQLiteStore) PruneTombstones(age time.Duration, now time.Time) (int, error) {
	res, err := s.DB.Exec(`DELETE FROM sandboxes WHERE state = 'destroyed' AND updated_at < ?`, ts(now.Add(-age)))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// LeaseStore implements Store.
func (s *SQLiteStore) LeaseStore() scheduler.LeaseStore { return sqliteLeases{s} }

type sqliteLeases struct{ s *SQLiteStore }

// Acquire runs in one transaction; UNIQUE(node_id, slot_index) is the backstop that makes a
// third lease impossible even if two callers raced.
func (l sqliteLeases) Acquire(ctx context.Context, nodeID, sandboxID string, total int, now time.Time) (scheduler.Lease, error) {
	tx, err := l.s.DB.BeginTx(ctx, nil)
	if err != nil {
		return scheduler.Lease{}, err
	}
	defer tx.Rollback()
	var out scheduler.Lease
	var acquired string
	err = tx.QueryRow(`SELECT id, node_id, slot_index, sandbox_id, epoch, acquired_at FROM slot_leases WHERE sandbox_id = ?`, sandboxID).
		Scan(&out.ID, &out.NodeID, &out.Slot, &out.SandboxID, &out.Epoch, &acquired)
	if err == nil {
		out.AcquiredAt = parseTS(acquired)
		return out, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return out, err
	}
	rows, err := tx.Query(`SELECT slot_index FROM slot_leases WHERE node_id = ?`, nodeID)
	if err != nil {
		return out, err
	}
	taken := map[int]bool{}
	for rows.Next() {
		var i int
		if err := rows.Scan(&i); err != nil {
			rows.Close()
			return out, err
		}
		taken[i] = true
	}
	rows.Close()
	slot := -1
	for i := 0; i < total; i++ {
		if !taken[i] {
			slot = i
			break
		}
	}
	if slot < 0 {
		return out, scheduler.ErrNoSlot
	}
	epoch, err := kvIncr(tx, "lease_epoch")
	if err != nil {
		return out, err
	}
	out = scheduler.Lease{ID: ids.New(ids.Lease), NodeID: nodeID, Slot: slot, SandboxID: sandboxID, Epoch: epoch, AcquiredAt: now.UTC()}
	if _, err := tx.Exec(`INSERT INTO slot_leases(id, node_id, slot_index, sandbox_id, epoch, acquired_at) VALUES(?,?,?,?,?,?)`,
		out.ID, out.NodeID, out.Slot, out.SandboxID, out.Epoch, ts(out.AcquiredAt)); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return scheduler.Lease{}, scheduler.ErrNoSlot
		}
		return scheduler.Lease{}, err
	}
	return out, tx.Commit()
}

func kvIncr(tx *sql.Tx, key string) (int64, error) {
	var v sql.NullString
	err := tx.QueryRow(`SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	n, _ := strconv.ParseInt(v.String, 10, 64)
	n++
	_, err = tx.Exec(`INSERT INTO kv(key, value, updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, strconv.FormatInt(n, 10), ts(time.Now()))
	return n, err
}

func (l sqliteLeases) Release(ctx context.Context, leaseID string) error {
	_, err := l.s.DB.ExecContext(ctx, `DELETE FROM slot_leases WHERE id = ?`, leaseID)
	return err
}

func (l sqliteLeases) List(ctx context.Context, nodeID string) ([]scheduler.Lease, error) {
	rows, err := l.s.DB.QueryContext(ctx, `SELECT id, node_id, slot_index, sandbox_id, epoch, acquired_at FROM slot_leases WHERE node_id = ? ORDER BY slot_index`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scheduler.Lease
	for rows.Next() {
		var x scheduler.Lease
		var acquired string
		if err := rows.Scan(&x.ID, &x.NodeID, &x.Slot, &x.SandboxID, &x.Epoch, &acquired); err != nil {
			return nil, err
		}
		x.AcquiredAt = parseTS(acquired)
		out = append(out, x)
	}
	return out, rows.Err()
}

func (l sqliteLeases) ForSandbox(ctx context.Context, sandboxID string) (scheduler.Lease, bool, error) {
	var x scheduler.Lease
	var acquired string
	err := l.s.DB.QueryRowContext(ctx, `SELECT id, node_id, slot_index, sandbox_id, epoch, acquired_at FROM slot_leases WHERE sandbox_id = ?`, sandboxID).
		Scan(&x.ID, &x.NodeID, &x.Slot, &x.SandboxID, &x.Epoch, &acquired)
	if errors.Is(err, sql.ErrNoRows) {
		return x, false, nil
	}
	x.AcquiredAt = parseTS(acquired)
	return x, err == nil, err
}

// GetKV reads a value from the key-value table.
func (s *SQLiteStore) GetKV(key string) (string, time.Time, bool) {
	var v, u string
	if err := s.DB.QueryRow(`SELECT value, updated_at FROM kv WHERE key = ?`, key).Scan(&v, &u); err != nil {
		return "", time.Time{}, false
	}
	return v, parseTS(u), true
}

// SetKV writes a value ("" deletes it).
func (s *SQLiteStore) SetKV(key, value string) error {
	if value == "" {
		_, err := s.DB.Exec(`DELETE FROM kv WHERE key = ?`, key)
		return err
	}
	_, err := s.DB.Exec(`INSERT INTO kv(key, value, updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`,
		key, value, ts(time.Now()))
	return err
}

// Foreign implements Store.
func (s *SQLiteStore) Foreign(now time.Time) int {
	v, at, ok := s.GetKV("foreign_macos_vms")
	if !ok || now.Sub(at) > ForeignTTL {
		return 0
	}
	n, _ := strconv.Atoi(v)
	return n
}

// SetForeign implements Store.
func (s *SQLiteStore) SetForeign(n int, _ time.Time) error {
	if n <= 0 {
		return s.SetKV("foreign_macos_vms", "")
	}
	return s.SetKV("foreign_macos_vms", strconv.Itoa(n))
}

// ImportFileStore migrates Phase 2 JSON state (sandboxes + leases) into an empty database
// and renames the old directory. It returns the number of sandboxes imported.
func (s *SQLiteStore) ImportFileStore(dir string) (int, error) {
	sbDir := filepath.Join(dir, "sandboxes")
	if _, err := os.Stat(sbDir); err != nil {
		return 0, nil
	}
	var existing int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM sandboxes`).Scan(&existing); err != nil || existing > 0 {
		return 0, err
	}
	fsStore := &FileStore{Dir: dir}
	all, err := fsStore.ListSandboxes(true)
	if err != nil {
		return 0, err
	}
	for _, sb := range all {
		if err := s.SaveSandbox(sb); err != nil {
			return 0, err
		}
	}
	var lf leaseFile
	if err := vmm.ReadJSON(filepath.Join(dir, "leases.json"), &lf); err == nil {
		for _, l := range lf.Leases {
			if _, err := s.DB.Exec(`INSERT OR IGNORE INTO slot_leases(id, node_id, slot_index, sandbox_id, epoch, acquired_at) VALUES(?,?,?,?,?,?)`,
				l.ID, l.NodeID, l.Slot, l.SandboxID, l.Epoch, ts(l.AcquiredAt)); err != nil {
				return 0, err
			}
		}
		_ = os.Rename(filepath.Join(dir, "leases.json"), filepath.Join(dir, "leases.json.imported"))
	}
	if err := os.Rename(sbDir, sbDir+".imported"); err != nil {
		return 0, err
	}
	return len(all), nil
}

// Backup writes a consistent online copy of the database (VACUUM INTO).
func (s *SQLiteStore) Backup(path string) error {
	_ = os.Remove(path)
	_, err := s.DB.Exec(`VACUUM INTO ?`, path)
	return err
}

var _ Store = (*SQLiteStore)(nil)
