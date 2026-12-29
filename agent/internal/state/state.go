// Package state persists run history, verification results, the audit log and
// small key/value flags in a local SQLite database.
package state

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, keeps the binary static
)

// DB wraps the state database.
type DB struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  started_at INTEGER NOT NULL,
  finished_at INTEGER NOT NULL,
  trigger TEXT NOT NULL,
  status TEXT NOT NULL,
  snapshot_id TEXT NOT NULL DEFAULT '',
  bytes_added INTEGER NOT NULL DEFAULT 0,
  files_new INTEGER NOT NULL DEFAULT 0,
  files_changed INTEGER NOT NULL DEFAULT 0,
  files_total INTEGER NOT NULL DEFAULT 0,
  bytes_total INTEGER NOT NULL DEFAULT 0,
  snapshot_count INTEGER NOT NULL DEFAULT 0,
  repo_size INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS runs_started ON runs(started_at);
CREATE TABLE IF NOT EXISTS checks (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  kind TEXT NOT NULL,            -- 'check' or 'drill'
  started_at INTEGER NOT NULL,
  finished_at INTEGER NOT NULL,
  ok INTEGER NOT NULL,
  detail TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS checks_kind ON checks(kind, started_at);
CREATE TABLE IF NOT EXISTS audit (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  ts INTEGER NOT NULL,
  source TEXT NOT NULL,          -- 'cli', 'telegram:<chat>', 'daemon'
  action TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS kv (
  k TEXT PRIMARY KEY,
  v TEXT NOT NULL
);
`

// Open opens (creating if needed) the database at path.
func Open(path string) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("state schema: %w", err)
	}
	_ = os.Chmod(path, 0o600)
	return &DB{db: db}, nil
}

// Close closes the database.
func (d *DB) Close() error { return d.db.Close() }

// Run is one backup run record.
type Run struct {
	ID            int64
	StartedAt     time.Time
	FinishedAt    time.Time
	Trigger       string // schedule, cli, telegram
	Status        string // ok, nochange, failed
	SnapshotID    string
	BytesAdded    int64
	FilesNew      int64
	FilesChanged  int64
	FilesTotal    int64
	BytesTotal    int64
	SnapshotCount int
	RepoSize      int64
	Error         string
}

// Duration returns the run's wall time.
func (r *Run) Duration() time.Duration { return r.FinishedAt.Sub(r.StartedAt) }

// InsertRun stores a run and sets r.ID.
func (d *DB) InsertRun(r *Run) error {
	res, err := d.db.Exec(`INSERT INTO runs(started_at,finished_at,trigger,status,snapshot_id,bytes_added,files_new,files_changed,files_total,bytes_total,snapshot_count,repo_size,error)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.StartedAt.Unix(), r.FinishedAt.Unix(), r.Trigger, r.Status, r.SnapshotID, r.BytesAdded,
		r.FilesNew, r.FilesChanged, r.FilesTotal, r.BytesTotal, r.SnapshotCount, r.RepoSize, r.Error)
	if err != nil {
		return err
	}
	r.ID, _ = res.LastInsertId()
	return nil
}

const runCols = `id,started_at,finished_at,trigger,status,snapshot_id,bytes_added,files_new,files_changed,files_total,bytes_total,snapshot_count,repo_size,error`

func scanRun(sc interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	var s, f int64
	if err := sc.Scan(&r.ID, &s, &f, &r.Trigger, &r.Status, &r.SnapshotID, &r.BytesAdded, &r.FilesNew,
		&r.FilesChanged, &r.FilesTotal, &r.BytesTotal, &r.SnapshotCount, &r.RepoSize, &r.Error); err != nil {
		return nil, err
	}
	r.StartedAt, r.FinishedAt = time.Unix(s, 0), time.Unix(f, 0)
	return &r, nil
}

// LastRun returns the most recent run, or nil.
func (d *DB) LastRun() (*Run, error) {
	r, err := scanRun(d.db.QueryRow(`SELECT ` + runCols + ` FROM runs ORDER BY started_at DESC, id DESC LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// LastSuccessfulRun returns the most recent non-failed run, or nil.
func (d *DB) LastSuccessfulRun() (*Run, error) {
	r, err := scanRun(d.db.QueryRow(`SELECT ` + runCols + ` FROM runs WHERE status != 'failed' ORDER BY started_at DESC, id DESC LIMIT 1`))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// RunsSince returns runs started at or after t, oldest first.
func (d *DB) RunsSince(t time.Time) ([]*Run, error) {
	rows, err := d.db.Query(`SELECT `+runCols+` FROM runs WHERE started_at >= ? ORDER BY started_at`, t.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Check is a verification (integrity check or restore drill) record.
type Check struct {
	ID         int64
	Kind       string
	StartedAt  time.Time
	FinishedAt time.Time
	OK         bool
	Detail     string
}

// Check kinds.
const (
	KindCheck = "check"
	KindDrill = "drill"
)

// InsertCheck stores a verification result.
func (d *DB) InsertCheck(c *Check) error {
	res, err := d.db.Exec(`INSERT INTO checks(kind,started_at,finished_at,ok,detail) VALUES(?,?,?,?,?)`,
		c.Kind, c.StartedAt.Unix(), c.FinishedAt.Unix(), boolInt(c.OK), c.Detail)
	if err != nil {
		return err
	}
	c.ID, _ = res.LastInsertId()
	return nil
}

// LastCheck returns the latest verification of the given kind, or nil.
func (d *DB) LastCheck(kind string) (*Check, error) {
	var c Check
	var s, f, ok int64
	err := d.db.QueryRow(`SELECT id,kind,started_at,finished_at,ok,detail FROM checks WHERE kind=? ORDER BY started_at DESC, id DESC LIMIT 1`, kind).
		Scan(&c.ID, &c.Kind, &s, &f, &ok, &c.Detail)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.StartedAt, c.FinishedAt, c.OK = time.Unix(s, 0), time.Unix(f, 0), ok == 1
	return &c, nil
}

// AuditEntry is one audit log line.
type AuditEntry struct {
	TS      time.Time
	Source  string
	Action  string
	Detail  string
	Outcome string
}

// Audit appends to the audit log.
func (d *DB) Audit(source, action, detail, outcome string) error {
	_, err := d.db.Exec(`INSERT INTO audit(ts,source,action,detail,outcome) VALUES(?,?,?,?,?)`,
		time.Now().Unix(), source, action, detail, outcome)
	return err
}

// RecentAudit returns the newest n audit entries, newest first.
func (d *DB) RecentAudit(n int) ([]AuditEntry, error) {
	rows, err := d.db.Query(`SELECT ts,source,action,detail,outcome FROM audit ORDER BY id DESC LIMIT ?`, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var ts int64
		if err := rows.Scan(&ts, &e.Source, &e.Action, &e.Detail, &e.Outcome); err != nil {
			return nil, err
		}
		e.TS = time.Unix(ts, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Get returns a kv value ("" if unset).
func (d *DB) Get(k string) (string, error) {
	var v string
	err := d.db.QueryRow(`SELECT v FROM kv WHERE k=?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// Set stores a kv value.
func (d *DB) Set(k, v string) error {
	_, err := d.db.Exec(`INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}

// Delete removes a kv value.
func (d *DB) Delete(k string) error {
	_, err := d.db.Exec(`DELETE FROM kv WHERE k=?`, k)
	return err
}

// GetTime reads a kv value stored as unix seconds (zero time if unset).
func (d *DB) GetTime(k string) (time.Time, error) {
	v, err := d.Get(k)
	if err != nil || v == "" {
		return time.Time{}, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, nil
	}
	return time.Unix(n, 0), nil
}

// SetTime stores t as unix seconds; a zero t deletes the key.
func (d *DB) SetTime(k string, t time.Time) error {
	if t.IsZero() {
		return d.Delete(k)
	}
	return d.Set(k, strconv.FormatInt(t.Unix(), 10))
}

// Well-known kv keys.
const (
	KeyPausedUntil     = "paused_until"
	KeyMutedUntil      = "muted_until"
	KeyNextRun         = "next_run"
	KeyLastPrune       = "last_prune"
	KeyActiveRun       = "active_run"       // start of the backup in progress, or of one that was cut short
	KeyInterruptedRuns = "interrupted_runs" // how many backups in a row were cut short
	KeyKitAcked        = "kit_acked_at"
	KeyKitLastSent     = "kit_last_sent"
	KeyTelegramOffset  = "telegram_offset"
	KeyDigestLast      = "digest_last"
)

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
