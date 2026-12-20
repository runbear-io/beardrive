package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/runbear-io/beardrive/internal/journal"
	_ "modernc.org/sqlite"
)

const currentSchemaVersion = 4

type dbHolder struct {
	mu     sync.Mutex
	w, r   *sql.DB
	dbDir  string
	closed bool
}

func (h *dbHolder) close() error {
	return h.closeMode(true)
}

// closeQuiet closes both pools without running SQL or touching the directory.
// Used by GC cleanups so a collected Store never dials a new writer connection
// into a directory that is already being removed.
func (h *dbHolder) closeQuiet() error {
	return h.closeMode(false)
}

func (h *dbHolder) closeMode(checkpoint bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	var firstErr error
	if h.w != nil {
		if checkpoint && h.w.Stats().OpenConnections > 0 {
			_, _ = h.w.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
			chmodDBSidecars(h.dbDir)
		}
		if err := h.w.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if h.r != nil {
		if err := h.r.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if checkpoint {
		chmodDBSidecars(h.dbDir)
	}
	return firstErr
}

func (s *Store) dbDir() string  { return filepath.Join(s.dir, "db") }
func (s *Store) dbPath() string { return filepath.Join(s.dir, "db", "volume.db") }

func sqliteDSN(dbPath, rawQuery string) string {
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(dbPath),
		RawQuery: rawQuery,
	}
	return u.String()
}

func openDBPools(dbDir, dbPath string) (*dbHolder, error) {
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(dbDir); err == nil && fi.IsDir() && fi.Mode().Perm() != 0o700 {
		if err := os.Chmod(dbDir, 0o700); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(dbPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	chmodDBSidecars(dbDir)

	wDSN := sqliteDSN(dbPath, "_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-16384)&_pragma=mmap_size(0)&_pragma=temp_store(FILE)&_pragma=wal_autocheckpoint(1000)&_txlock=immediate")
	rDSN := sqliteDSN(dbPath, "_pragma=query_only(1)&_pragma=busy_timeout(30000)&_pragma=cache_size(-2048)&_pragma=mmap_size(0)&_pragma=temp_store(FILE)")

	w, err := sql.Open("sqlite", wDSN)
	if err != nil {
		return nil, fmt.Errorf("open writer sqlite: %w", err)
	}
	w.SetMaxOpenConns(1)
	// Keep the connection that rewrites an older schema out of the sync
	// pool. Reusing its pager after the first large reader scan can turn
	// each winner probe into several page reads. All writer settings live
	// in the DSN, so the first cycle opens a fully configured connection.
	w.SetMaxIdleConns(0)
	w.SetConnMaxIdleTime(0)
	w.SetConnMaxLifetime(0)

	r, err := sql.Open("sqlite", rDSN)
	if err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("open reader sqlite: %w", err)
	}
	r.SetMaxOpenConns(2)
	r.SetMaxIdleConns(2)
	r.SetConnMaxIdleTime(0)
	r.SetConnMaxLifetime(0)

	holder := &dbHolder{w: w, r: r, dbDir: dbDir}
	if err := initSchema(holder); err != nil {
		_ = holder.close()
		return nil, err
	}
	w.SetMaxIdleConns(1)
	chmodDBSidecars(dbDir)
	return holder, nil
}

func initSchema(h *dbHolder) error {
	var ver int
	if err := h.r.QueryRow("PRAGMA user_version").Scan(&ver); err == nil && ver >= currentSchemaVersion && hasOpsDedupSchema(h.r) {
		return nil
	}

	tx, err := h.w.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin schema init: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.QueryRow("PRAGMA user_version").Scan(&ver); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if ver < currentSchemaVersion {
		for _, stmt := range schemaDDL {
			if _, err := tx.Exec(stmt); err != nil {
				return fmt.Errorf("init schema: %w", err)
			}
		}
		if !hasOpsDedupSchema(tx) {
			if err := upgradeOpsTableDedupTx(tx); err != nil {
				return fmt.Errorf("upgrade ops schema: %w", err)
			}
		}
		if err := addMissingColumnsTx(tx, "fold_meta", pruneCursorColumns); err != nil {
			return fmt.Errorf("add prune cursor: %w", err)
		}
		if err := addMissingColumnsTx(tx, "sync_state", syncStateColumns); err != nil {
			return fmt.Errorf("add sync_state columns: %w", err)
		}
		if ver > 0 && ver < 3 {
			if err := recountOpCountersTx(tx); err != nil {
				return fmt.Errorf("recount ops: %w", err)
			}
		}
		if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", currentSchemaVersion)); err != nil {
			return fmt.Errorf("set user_version: %w", err)
		}
	} else if !hasOpsDedupSchema(tx) {
		if err := upgradeOpsTableDedupTx(tx); err != nil {
			return fmt.Errorf("upgrade ops schema: %w", err)
		}
		// The rebuilt ops table carries no proof the cursor can vouch for.
		if _, err := tx.Exec(`UPDATE fold_meta SET drained_gen = -1 WHERE id = 1`); err != nil {
			return fmt.Errorf("reset prune cursor: %w", err)
		}
		if err := recountOpCountersTx(tx); err != nil {
			return fmt.Errorf("recount ops: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit schema init: %w", err)
	}
	chmodDBSidecars(h.dbDir)
	return nil
}

// pruneCursorColumns are fold_meta's PruneOldOps cursor (see pruneCursor).
// Their defaults mean "no proof", so a schema-2 database gains them invalid,
// and a schema-2 binary's REPLACE of the row resets them to invalid too.
var pruneCursorColumns = []struct{ name, ddl string }{
	{"drained_id", "drained_id INTEGER NOT NULL DEFAULT 0"},
	{"drained_device", "drained_device TEXT NOT NULL DEFAULT ''"},
	{"drained_seq", "drained_seq INTEGER NOT NULL DEFAULT 0"},
	{"drained_gen", "drained_gen INTEGER NOT NULL DEFAULT -1"},
}

// syncStateColumns are sync_state columns added after schema 3 (the
// large-delete hold: SyncState.HeldDeletes + RecentDeletes as one JSON object).
var syncStateColumns = []struct{ name, ddl string }{
	{"deletes_json", "deletes_json TEXT NOT NULL DEFAULT '{}'"},
}

func addMissingColumnsTx(tx *sql.Tx, table string, cols []struct{ name, ddl string }) error {
	rows, err := tx.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	have := make(map[string]bool)
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, c := range cols {
		if have[c.name] {
			continue
		}
		if _, err := tx.Exec("ALTER TABLE " + table + " ADD COLUMN " + c.ddl); err != nil {
			return err
		}
	}
	return nil
}

// recountOpCountersTx makes total_ops and device_heads.op_count equal the ops
// table. PruneOldOps and appends maintain both by exact deltas and never
// recount, so this runs once where an older store's counts enter that regime:
// the upgrade of an existing database to schema 3 and the dedup rebuild,
// whose INSERT OR IGNORE copy may drop rows. Only rows that are wrong change.
func recountOpCountersTx(tx *sql.Tx) error {
	if _, err := tx.Exec(`UPDATE device_heads SET op_count = n
		FROM (SELECT h.device AS dev, (SELECT COUNT(*) FROM ops o WHERE o.device = h.device) AS n FROM device_heads h)
		WHERE device_heads.device = dev AND device_heads.op_count != n`); err != nil {
		return err
	}
	_, err := tx.Exec(`UPDATE fold_meta SET total_ops = n
		FROM (SELECT COUNT(*) AS n FROM ops)
		WHERE id = 1 AND total_ops != n`)
	return err
}

func hasOpsDedupSchema(q queryRunner) bool {
	rows, err := q.Query("PRAGMA table_info(ops)")
	if err != nil {
		return false
	}
	defer rows.Close()
	var hasID, hasDedup bool
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false
		}
		switch name {
		case "id":
			hasID = true
		case "dedup_key":
			hasDedup = true
		}
	}
	return rows.Err() == nil && hasID && hasDedup
}

func upgradeOpsTableDedupTx(tx *sql.Tx) error {
	if _, err := tx.Exec(`CREATE TABLE ops_new (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		device TEXT NOT NULL,
		seq INTEGER NOT NULL,
		dedup_key TEXT NOT NULL DEFAULT '',
		is_remote INTEGER NOT NULL DEFAULT 0,
		lamport INTEGER NOT NULL DEFAULT 0,
		op_time_str TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL,
		path TEXT NOT NULL,
		blob TEXT NOT NULL DEFAULT '',
		base TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		mode INTEGER NOT NULL DEFAULT 0,
		link TEXT NOT NULL DEFAULT '',
		user_email TEXT NOT NULL DEFAULT '',
		user_name TEXT NOT NULL DEFAULT '',
		author TEXT NOT NULL DEFAULT '',
		note TEXT NOT NULL DEFAULT '',
		session TEXT NOT NULL DEFAULT '',
		device_name TEXT NOT NULL DEFAULT '',
		mtime_str TEXT NOT NULL DEFAULT '',
		UNIQUE(device, seq, dedup_key)
	)`); err != nil {
		return err
	}

	type legacyRow struct {
		op        journal.Op
		isRemote  int
		opTimeStr string
		mtimeStr  string
		modeInt   int64
	}
	rows, err := tx.Query(`SELECT device, seq, is_remote, lamport, op_time_str, kind, path, blob, base,
		size, mode, link, user_email, user_name, author, note, session, device_name, mtime_str
		FROM ops ORDER BY rowid ASC`)
	if err != nil {
		return err
	}
	var existing []legacyRow
	for rows.Next() {
		var r legacyRow
		if err := rows.Scan(
			&r.op.Device, &r.op.Seq, &r.isRemote, &r.op.Lamport, &r.opTimeStr,
			&r.op.Kind, &r.op.Path, &r.op.Blob, &r.op.Base, &r.op.Size, &r.modeInt,
			&r.op.Link, &r.op.User, &r.op.UserName, &r.op.Author, &r.op.Note,
			&r.op.Session, &r.op.DeviceName, &r.mtimeStr,
		); err != nil {
			_ = rows.Close()
			return err
		}
		r.op.Mode = uint32(r.modeInt)
		r.op.Time = parseTimeStr(r.opTimeStr)
		r.op.Mtime = parseTimeStr(r.mtimeStr)
		existing = append(existing, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if len(existing) > 0 {
		stmt, err := tx.Prepare(`INSERT OR IGNORE INTO ops_new(
			device, seq, dedup_key, is_remote, lamport, op_time_str, kind, path, blob, base,
			size, mode, link, user_email, user_name, author, note, session, device_name, mtime_str
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range existing {
			dedupKey := opDedupKey(r.op, r.isRemote)
			if _, err := stmt.Exec(
				r.op.Device, r.op.Seq, dedupKey, r.isRemote, r.op.Lamport, r.opTimeStr,
				r.op.Kind, r.op.Path, r.op.Blob, r.op.Base, r.op.Size, r.modeInt,
				r.op.Link, r.op.User, r.op.UserName, r.op.Author, r.op.Note,
				r.op.Session, r.op.DeviceName, r.mtimeStr,
			); err != nil {
				return err
			}
		}
	}

	if _, err := tx.Exec(`DROP TABLE ops`); err != nil {
		return err
	}
	if _, err := tx.Exec(`ALTER TABLE ops_new RENAME TO ops`); err != nil {
		return err
	}
	for _, idx := range []string{
		`CREATE INDEX IF NOT EXISTS idx_ops_dev_seq ON ops(device, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_ops_path ON ops(path, lamport, seq)`,
		`CREATE INDEX IF NOT EXISTS idx_ops_blob ON ops(blob) WHERE blob != ''`,
	} {
		if _, err := tx.Exec(idx); err != nil {
			return err
		}
	}
	return nil
}

var schemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS schema_meta (
		key TEXT PRIMARY KEY,
		val TEXT NOT NULL
	)`,
	`INSERT OR IGNORE INTO schema_meta (key, val) VALUES ('migrated', '0')`,
	`INSERT OR IGNORE INTO schema_meta (key, val) VALUES ('legacy_archived', '0')`,
	`CREATE TABLE IF NOT EXISTS sync_state (
		id INTEGER PRIMARY KEY CHECK(id=1),
		device TEXT NOT NULL DEFAULT '',
		remote TEXT NOT NULL DEFAULT '',
		lamport INTEGER NOT NULL DEFAULT 0,
		pushed_ops INTEGER NOT NULL DEFAULT 0,
		pushed_seq INTEGER NOT NULL DEFAULT 0,
		after_seq INTEGER NOT NULL DEFAULT 0,
		own_max_seq INTEGER NOT NULL DEFAULT 0,
		conflict_op_count INTEGER NOT NULL DEFAULT 0,
		access TEXT NOT NULL DEFAULT '',
		access_reason TEXT NOT NULL DEFAULT '',
		ignore_accepted TEXT NOT NULL DEFAULT '',
		ignore_pulled TEXT NOT NULL DEFAULT '',
		read_only_json TEXT NOT NULL DEFAULT '[]',
		denied_json TEXT NOT NULL DEFAULT '[]',
		scope_tag TEXT NOT NULL DEFAULT '',
		snapshot_seeded INTEGER NOT NULL DEFAULT 0,
		deletes_json TEXT NOT NULL DEFAULT '{}'
	)`,
	`INSERT OR IGNORE INTO sync_state (id) VALUES (1)`,
	`CREATE TABLE IF NOT EXISTS mount_files (
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		blob TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		mode INTEGER NOT NULL DEFAULT 0,
		mtime_ns INTEGER NOT NULL DEFAULT 0,
		dev INTEGER NOT NULL DEFAULT 0,
		ino INTEGER NOT NULL DEFAULT 0,
		link TEXT NOT NULL DEFAULT '',
		PRIMARY KEY(mount_id, path)
	) WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS idx_mount_files_blob ON mount_files(blob) WHERE blob != ''`,
	`CREATE TABLE IF NOT EXISTS mount_meta (
		mount_id TEXT PRIMARY KEY,
		has_cache INTEGER NOT NULL DEFAULT 0,
		cache_gen INTEGER NOT NULL DEFAULT 0,
		ignore_fp BLOB,
		note_text TEXT NOT NULL DEFAULT '',
		note_expires_ns INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS ops (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		device TEXT NOT NULL,
		seq INTEGER NOT NULL,
		dedup_key TEXT NOT NULL DEFAULT '',
		is_remote INTEGER NOT NULL DEFAULT 0,
		lamport INTEGER NOT NULL DEFAULT 0,
		op_time_str TEXT NOT NULL DEFAULT '',
		kind TEXT NOT NULL,
		path TEXT NOT NULL,
		blob TEXT NOT NULL DEFAULT '',
		base TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		mode INTEGER NOT NULL DEFAULT 0,
		link TEXT NOT NULL DEFAULT '',
		user_email TEXT NOT NULL DEFAULT '',
		user_name TEXT NOT NULL DEFAULT '',
		author TEXT NOT NULL DEFAULT '',
		note TEXT NOT NULL DEFAULT '',
		session TEXT NOT NULL DEFAULT '',
		device_name TEXT NOT NULL DEFAULT '',
		mtime_str TEXT NOT NULL DEFAULT '',
		UNIQUE(device, seq, dedup_key)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_ops_dev_seq ON ops(device, seq)`,
	`CREATE INDEX IF NOT EXISTS idx_ops_path ON ops(path, lamport, seq)`,
	`CREATE INDEX IF NOT EXISTS idx_ops_blob ON ops(blob) WHERE blob != ''`,
	`CREATE TABLE IF NOT EXISTS device_heads (
		device TEXT PRIMARY KEY,
		max_seq INTEGER NOT NULL DEFAULT 0,
		op_count INTEGER NOT NULL DEFAULT 0,
		latest_time_str TEXT NOT NULL DEFAULT ''
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS peer_cursors (
		device TEXT PRIMARY KEY,
		remote_size INTEGER NOT NULL DEFAULT 0,
		remote_mod_ns INTEGER NOT NULL DEFAULT 0,
		byte_offset INTEGER NOT NULL DEFAULT 0,
		sha_state BLOB,
		prefix_sha TEXT NOT NULL DEFAULT '',
		ends_newline INTEGER NOT NULL DEFAULT 0
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS fold_winners (
		path TEXT PRIMARY KEY,
		kind TEXT NOT NULL,
		blob TEXT NOT NULL DEFAULT '',
		base TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0,
		mode INTEGER NOT NULL DEFAULT 0,
		link TEXT NOT NULL DEFAULT '',
		lamport INTEGER NOT NULL DEFAULT 0,
		op_time_str TEXT NOT NULL DEFAULT '',
		device TEXT NOT NULL DEFAULT '',
		seq INTEGER NOT NULL DEFAULT 0,
		mtime_str TEXT NOT NULL DEFAULT ''
	) WITHOUT ROWID`,
	`CREATE INDEX IF NOT EXISTS idx_fold_winners_blob ON fold_winners(blob) WHERE blob != ''`,
	`CREATE TABLE IF NOT EXISTS fold_meta (
		id INTEGER PRIMARY KEY CHECK(id=1),
		total_ops INTEGER NOT NULL DEFAULT 0,
		max_lamport INTEGER NOT NULL DEFAULT 0,
		has_ignore_put INTEGER NOT NULL DEFAULT 0,
		ignore_put_json TEXT NOT NULL DEFAULT '',
		has_ignore_winner INTEGER NOT NULL DEFAULT 0,
		ignore_winner_json TEXT NOT NULL DEFAULT '',
		fold_gen INTEGER NOT NULL DEFAULT 0,
		drained_id INTEGER NOT NULL DEFAULT 0,
		drained_device TEXT NOT NULL DEFAULT '',
		drained_seq INTEGER NOT NULL DEFAULT 0,
		drained_gen INTEGER NOT NULL DEFAULT -1
	)`,
	`INSERT OR IGNORE INTO fold_meta (id) VALUES (1)`,
	`CREATE TABLE IF NOT EXISTS quarantine (
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		sha TEXT NOT NULL,
		PRIMARY KEY(mount_id, path, sha)
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS secrets (
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		findings_json TEXT NOT NULL,
		PRIMARY KEY(mount_id, path)
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS inbound_spool (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		deleted INTEGER NOT NULL DEFAULT 0,
		ts_ns INTEGER NOT NULL DEFAULT 0,
		draining INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE TABLE IF NOT EXISTS read_spool (
		path TEXT NOT NULL,
		session TEXT NOT NULL,
		ts_ns INTEGER NOT NULL DEFAULT 0,
		draining INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY(path, session, draining)
	) WITHOUT ROWID`,
}

func chmodDBSidecars(dbDir string) {
	for _, name := range []string{"volume.db", "volume.db-wal", "volume.db-shm", "volume.db-journal"} {
		p := filepath.Join(dbDir, name)
		if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() != 0o600 {
			_ = os.Chmod(p, 0o600)
		}
	}
}

// Checkpoint runs PRAGMA wal_checkpoint(mode) on the writer pool and ensures
// database sidecar files remain 0600.
func (s *Store) Checkpoint(mode string) error {
	m := strings.ToUpper(strings.TrimSpace(mode))
	switch m {
	case "", "PASSIVE":
		m = "PASSIVE"
	case "FULL", "RESTART", "TRUNCATE":
	default:
		return fmt.Errorf("invalid checkpoint mode %q", mode)
	}
	if s.db == nil || s.db.w == nil {
		return nil
	}
	_, err := s.db.w.Exec("PRAGMA wal_checkpoint(" + m + ")")
	chmodDBSidecars(s.dbDir())
	return err
}

// openReadOnlyExistingDB opens an existing volume.db in strict read-only mode
// without creating directories, creating files, or triggering migrations.
func openReadOnlyExistingDB(vdir string) (*sql.DB, bool, error) {
	dbPath := filepath.Join(vdir, "db", "volume.db")
	fi, err := os.Lstat(dbPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !fi.Mode().IsRegular() {
		return nil, false, fmt.Errorf("%s is not a regular file", dbPath)
	}
	dsn := sqliteDSN(dbPath, "_pragma=query_only(1)&_pragma=busy_timeout(5000)&_pragma=cache_size(-1024)&_pragma=mmap_size(0)&_pragma=temp_store(FILE)")
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, false, err
	}
	var migrated string
	if err := db.QueryRow("SELECT val FROM schema_meta WHERE key = 'migrated'").Scan(&migrated); err != nil || migrated != "1" {
		_ = db.Close()
		return nil, false, nil
	}
	return db, true, nil
}
