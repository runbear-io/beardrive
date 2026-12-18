package webapp

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"golang.org/x/sync/singleflight"
	"golang.org/x/text/unicode/norm"
)

var (
	errRedefinesOp           = errors.New("op conflicts with an already-committed slot")
	errTruncatesOps          = errors.New("journal drops committed ops")
	errInvalidOp             = errors.New("op contains unsupported characters")
	errDirtyLeaseBusy        = errors.New("dirty data queue lease held by another worker")
	errInvalidSnapshotCursor = errors.New("invalid snapshot cursor")
)

type redefinesOpError struct {
	seq int64
}

func (e *redefinesOpError) Error() string { return errRedefinesOp.Error() }
func (e *redefinesOpError) Unwrap() error { return errRedefinesOp }

type backfillCall struct {
	done chan struct{}
	err  error
}

// OpStore persists the authoritative per-project op log, materialized live file
// table, move-pair halves, data_dirty queue, and cold GCS archive watermark in
// SQLite (self-hosted single binary) or PostgreSQL (Cloud).
type OpStore struct {
	w      *sql.DB
	r      *sql.DB
	d      dialect
	ownsDB bool

	bfBaseCtx      context.Context
	bfCancel       context.CancelFunc
	bfWG           sync.WaitGroup
	backfillMu     sync.Mutex
	backfilled     sync.Map // project -> bool
	backfillFlight map[string]*backfillCall

	largeStreamOnce  sync.Once
	largeStreamSem   chan struct{}
	leaseSeq         atomic.Uint64
	bucketFlight     singleflight.Group
	dirsFlight       singleflight.Group
	cursorKeyMu      sync.Mutex
	cursorKey        []byte
	testBackfillHook func()
}

// acquireLargePage serializes SQL page fetches for >= 8 MiB full-history legacy
// journal streams (one page query at a time on OpStore.r) and is released before
// any network write so slow/stalled HTTP clients never block other projects.
func (s *OpStore) acquireLargePage(ctx context.Context) (func(), error) {
	s.largeStreamOnce.Do(func() {
		s.largeStreamSem = make(chan struct{}, 1)
	})
	select {
	case s.largeStreamSem <- struct{}{}:
		return func() { <-s.largeStreamSem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// OpenOpStore opens (and migrates) an OpStore over driver ("sqlite" or "pgx")
// and dsn. For SQLite, writers share one single-connection pool with immediate
// transactions while reads run concurrently on a query_only pool.
func OpenOpStore(driver, dsn string) (*OpStore, error) {
	d := dialectSQLite
	writeDSN, readDSN := dsn, dsn
	switch driver {
	case "pgx", "postgres", "pgx/v5":
		driver, d = "pgx", dialectPostgres
	case "sqlite", "sqlite3":
		driver = "sqlite"
		writeDSN = SQLiteDSN(dsn)
		readDSN = sqliteDSN(dsn, "_pragma=query_only(1)")
	default:
		return nil, fmt.Errorf("unsupported opstore database driver %q", driver)
	}
	w, err := openSQL(driver, writeDSN)
	if err != nil {
		return nil, fmt.Errorf("open opstore write pool: %w", err)
	}
	r, err := openSQL(driver, readDSN)
	if err != nil {
		w.Close()
		return nil, fmt.Errorf("open opstore read pool: %w", err)
	}
	if d == dialectSQLite {
		w.SetMaxOpenConns(1)
		r.SetMaxOpenConns(4)
	} else {
		w.SetMaxOpenConns(4)
		r.SetMaxOpenConns(4)
		for _, db := range []*sql.DB{w, r} {
			db.SetConnMaxLifetime(30 * time.Minute)
			db.SetConnMaxIdleTime(5 * time.Minute)
		}
	}
	if err := w.Ping(); err != nil {
		w.Close()
		r.Close()
		return nil, fmt.Errorf("ping opstore write pool: %w", err)
	}
	if err := r.Ping(); err != nil {
		w.Close()
		r.Close()
		return nil, fmt.Errorf("ping opstore read pool: %w", err)
	}
	bfBaseCtx, bfCancel := context.WithCancel(context.Background())
	s := &OpStore{w: w, r: r, d: d, ownsDB: true, bfBaseCtx: bfBaseCtx, bfCancel: bfCancel}
	if err := s.migrate(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// OpenOpStoreWithDB attaches an OpStore to an already-open shared Postgres
// *sql.DB pool without taking ownership of its lifecycle or connection bounds.
func OpenOpStoreWithDB(db *sql.DB, driver string) (*OpStore, error) {
	if db == nil {
		return nil, errors.New("opstore: nil shared db")
	}
	var d dialect
	switch driver {
	case "pgx", "postgres", "pgx/v5":
		d = dialectPostgres
	default:
		return nil, fmt.Errorf("OpenOpStoreWithDB supports postgres/pgx only, got %q", driver)
	}
	bfBaseCtx, bfCancel := context.WithCancel(context.Background())
	s := &OpStore{w: db, r: db, d: d, ownsDB: false, bfBaseCtx: bfBaseCtx, bfCancel: bfCancel}
	if err := s.migrate(); err != nil {
		_ = s.Close()
		return nil, err
	}
	return s, nil
}

func (s *OpStore) Close() error {
	if s == nil {
		return nil
	}
	if s.bfCancel != nil {
		s.bfCancel()
	}
	s.bfWG.Wait()
	if !s.ownsDB {
		return nil
	}
	errW := s.w.Close()
	errR := s.r.Close()
	return errors.Join(errW, errR)
}

// SetMaxConns bounds OpStore's writer and reader connection pools.
// On SQLite, writer concurrency stays capped at 1 to serialize WAL transactions.
// When backed by a caller-owned shared Postgres pool, pool bounds belong to
// the shared pool and are left unchanged.
func (s *OpStore) SetMaxConns(writeMax, readMax int) {
	if s == nil || !s.ownsDB {
		return
	}
	if writeMax > 0 && s.d != dialectSQLite {
		s.w.SetMaxOpenConns(writeMax)
		s.w.SetMaxIdleConns(min(writeMax, 2))
	}
	if readMax > 0 {
		s.r.SetMaxOpenConns(readMax)
		s.r.SetMaxIdleConns(min(readMax, 2))
	}
}

func (s *OpStore) q(query string) string {
	if s.d != dialectPostgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (s *OpStore) migrate() error {
	pathCol := "TEXT NOT NULL"
	pathFoldCol := "TEXT NOT NULL DEFAULT ''"
	nullablePathCol := "TEXT"
	if s.d == dialectPostgres {
		pathCol = `TEXT COLLATE "C" NOT NULL`
		pathFoldCol = `TEXT COLLATE "C" NOT NULL DEFAULT ''`
		nullablePathCol = `TEXT COLLATE "C"`
	}
	type ddlStmt struct {
		kind string // "table" or "index"
		name string
		sql  string
	}
	stmts := []ddlStmt{
		{"table", "project_seq", `CREATE TABLE IF NOT EXISTS project_seq (
			project TEXT PRIMARY KEY,
			seq BIGINT NOT NULL DEFAULT 0,
			rev BIGINT NOT NULL DEFAULT 0,
			backfilled INTEGER NOT NULL DEFAULT 0,
			max_lamport BIGINT NOT NULL DEFAULT 0,
			comment_rev BIGINT NOT NULL DEFAULT 0,
			history_buckets_seq BIGINT NOT NULL DEFAULT -1,
			dirs_seq BIGINT NOT NULL DEFAULT -1
		)`},
		{"table", "project_history_buckets", `CREATE TABLE IF NOT EXISTS project_history_buckets (
			project TEXT NOT NULL,
			bucket_unix BIGINT NOT NULL,
			journal_dev TEXT NOT NULL,
			total_cnt BIGINT NOT NULL DEFAULT 0,
			agent_cnt BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY (project, bucket_unix, journal_dev)
		)`},
		{"table", "comment_intents", `CREATE TABLE IF NOT EXISTS comment_intents (
			project TEXT NOT NULL,
			write_id TEXT NOT NULL,
			PRIMARY KEY (project, write_id)
		)`},
		{"table", "journal_ops", `CREATE TABLE IF NOT EXISTS journal_ops (
			project TEXT NOT NULL,
			server_seq BIGINT NOT NULL,
			journal_dev TEXT NOT NULL,
			device TEXT NOT NULL,
			dev_seq BIGINT NOT NULL,
			lamport BIGINT NOT NULL,
			op_time TEXT NOT NULL,
			op_unix BIGINT NOT NULL,
			op_nsec INTEGER NOT NULL,
			kind TEXT NOT NULL,
			path ` + pathCol + `,
			blob TEXT NOT NULL DEFAULT '',
			base TEXT NOT NULL DEFAULT '',
			size BIGINT NOT NULL DEFAULT 0,
			mode INTEGER NOT NULL DEFAULT 0,
			link TEXT NOT NULL DEFAULT '',
			user_email TEXT NOT NULL DEFAULT '',
			user_name TEXT NOT NULL DEFAULT '',
			author TEXT NOT NULL DEFAULT '',
			note TEXT NOT NULL DEFAULT '',
			session TEXT NOT NULL DEFAULT '',
			device_name TEXT NOT NULL DEFAULT '',
			mtime TEXT NOT NULL DEFAULT '',
			path_raw TEXT NOT NULL DEFAULT '',
			win BYTEA NOT NULL,
			hist_kind INTEGER NOT NULL DEFAULT 0,
			hist_prev TEXT NOT NULL DEFAULT '',
			end_offset BIGINT NOT NULL DEFAULT 0,
			prefix_sha TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, server_seq),
			UNIQUE (project, journal_dev, dev_seq)
		)`},
		{"index", "idx_jops_path", `CREATE INDEX IF NOT EXISTS idx_jops_path ON journal_ops (project, path, op_unix DESC, op_nsec DESC, win DESC)`},
		{"index", "idx_jops_path_win", `CREATE INDEX IF NOT EXISTS idx_jops_path_win ON journal_ops (project, path, win ASC)`},
		{"index", "idx_jops_time", `CREATE INDEX IF NOT EXISTS idx_jops_time ON journal_ops (project, op_unix DESC, op_nsec DESC, win DESC)`},
		{"index", "idx_jops_blob", `CREATE INDEX IF NOT EXISTS idx_jops_blob ON journal_ops (project, blob)`},
		{"index", "idx_jops_jdev", `CREATE INDEX IF NOT EXISTS idx_jops_jdev ON journal_ops (project, journal_dev, dev_seq DESC)`},
		{"table", "journal_dev_heads", `CREATE TABLE IF NOT EXISTS journal_dev_heads (
			project TEXT NOT NULL,
			journal_dev TEXT NOT NULL,
			max_dev_seq BIGINT NOT NULL DEFAULT 0,
			total_bytes BIGINT NOT NULL DEFAULT 0,
			sha_state BYTEA NOT NULL,
			sha_hex TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, journal_dev)
		)`},
		{"table", "project_files", `CREATE TABLE IF NOT EXISTS project_files (
			project TEXT NOT NULL,
			path ` + pathCol + `,
			win BYTEA NOT NULL,
			blob TEXT NOT NULL DEFAULT '',
			size BIGINT NOT NULL DEFAULT 0,
			mode INTEGER NOT NULL DEFAULT 0,
			link TEXT NOT NULL DEFAULT '',
			op_time TEXT NOT NULL DEFAULT '',
			user_email TEXT NOT NULL DEFAULT '',
			user_name TEXT NOT NULL DEFAULT '',
			author TEXT NOT NULL DEFAULT '',
			device TEXT NOT NULL DEFAULT '',
			device_id TEXT NOT NULL DEFAULT '',
			lamport BIGINT NOT NULL DEFAULT 0,
			dev_seq BIGINT NOT NULL DEFAULT 0,
			deleted INTEGER NOT NULL DEFAULT 0,
			ever_blob INTEGER NOT NULL DEFAULT 0,
			path_fold ` + pathFoldCol + `,
			parent_dir ` + nullablePathCol + `,
			base_fold ` + nullablePathCol + `,
			op_unix BIGINT,
			op_nsec INTEGER,
			PRIMARY KEY (project, path)
		)`},
		{"index", "idx_pfiles_live", `CREATE INDEX IF NOT EXISTS idx_pfiles_live ON project_files (project, deleted, path)`},
		{"table", "project_dirs", `CREATE TABLE IF NOT EXISTS project_dirs (
			project TEXT NOT NULL,
			dir_path ` + pathCol + `,
			parent_dir ` + pathCol + `,
			direct_items BIGINT NOT NULL DEFAULT 0,
			latest_unix BIGINT NOT NULL DEFAULT 0,
			latest_nsec INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (project, dir_path)
		)`},
		{"index", "idx_pdirs_parent", `CREATE INDEX IF NOT EXISTS idx_pdirs_parent ON project_dirs (project, parent_dir, dir_path)`},
		{"index", "idx_pdirs_parent_mtime", `CREATE INDEX IF NOT EXISTS idx_pdirs_parent_mtime ON project_dirs (project, parent_dir, latest_unix DESC, latest_nsec DESC, dir_path)`},
		{"table", "project_move_halves", `CREATE TABLE IF NOT EXISTS project_move_halves (
			project TEXT NOT NULL,
			half_kind TEXT NOT NULL,
			path ` + pathCol + `,
			blob TEXT NOT NULL,
			dev TEXT NOT NULL,
			op_unix BIGINT NOT NULL,
			op_nsec INTEGER NOT NULL,
			op_time TEXT NOT NULL,
			PRIMARY KEY (project, half_kind, path, op_time, dev, blob)
		)`},
		{"index", "idx_mhalves_key", `CREATE INDEX IF NOT EXISTS idx_mhalves_key ON project_move_halves (project, dev, blob, half_kind)`},
		{"index", "idx_mhalves_path", `CREATE INDEX IF NOT EXISTS idx_mhalves_path ON project_move_halves (project, path)`},
		{"index", "idx_mhalves_blob_cover", `CREATE INDEX IF NOT EXISTS idx_mhalves_blob_cover ON project_move_halves (project, blob, dev, half_kind, path, op_time)`},
		{"table", "data_dirty", `CREATE TABLE IF NOT EXISTS data_dirty (
			project TEXT NOT NULL,
			path ` + pathCol + `,
			gen BIGINT NOT NULL DEFAULT 0,
			epoch BIGINT NOT NULL DEFAULT 0,
			queued_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, path)
		)`},
		{"table", "ops_archive_cursor", `CREATE TABLE IF NOT EXISTS ops_archive_cursor (
			project TEXT PRIMARY KEY,
			archived_seq BIGINT NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL DEFAULT ''
		)`},
		{"table", "op_leases", `CREATE TABLE IF NOT EXISTS op_leases (
			name TEXT PRIMARY KEY,
			owner TEXT NOT NULL,
			expires_at BIGINT NOT NULL
		)`},
		{"table", "ydoc_heads", `CREATE TABLE IF NOT EXISTS ydoc_heads (
			project TEXT NOT NULL,
			path ` + pathCol + `,
			sha TEXT NOT NULL DEFAULT '',
			win ` + pathCol + ` DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, path)
		)`},
		{"table", "ydoc_states", `CREATE TABLE IF NOT EXISTS ydoc_states (
			project TEXT NOT NULL,
			path ` + pathCol + `,
			win ` + pathCol + `,
			sha TEXT NOT NULL,
			digest TEXT NOT NULL,
			PRIMARY KEY (project, path, win)
		)`},
		{"index", "ydoc_states_digest", `CREATE INDEX IF NOT EXISTS ydoc_states_digest ON ydoc_states (project, digest)`},
		{"table", "ydoc_pending", `CREATE TABLE IF NOT EXISTS ydoc_pending (
			project TEXT NOT NULL,
			digest TEXT NOT NULL,
			expires BIGINT NOT NULL,
			next_part BIGINT NOT NULL DEFAULT 0,
			PRIMARY KEY (project, digest)
		)`},
		{"index", "ydoc_pending_expiry", `CREATE INDEX IF NOT EXISTS ydoc_pending_expiry ON ydoc_pending (expires)`},
		{"table", "hub_revisions", `CREATE TABLE IF NOT EXISTS hub_revisions (
			revision TEXT PRIMARY KEY,
			last_active_ms BIGINT NOT NULL
		)`},
		{"table", "op_keys", `CREATE TABLE IF NOT EXISTS op_keys (
			name TEXT PRIMARY KEY,
			key_bytes BYTEA NOT NULL
		)`},
	}

	var ddlExec func(string) error
	var existingTables, existingIndexes map[string]bool
	var colExec sqlOpTarget = s.w
	var colQuery sqlOpTarget = s.r
	var pgConn *sql.Conn
	migrateLockHeld := false
	const migrateLockID int64 = 0x6264726976653031 // "bdrive01"
	if s.d == dialectPostgres {
		conn, err := s.w.Conn(context.Background())
		if err != nil {
			return fmt.Errorf("migrate opstore conn: %w", err)
		}
		defer conn.Close()
		pgConn = conn
		if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_lock($1)`, migrateLockID); err != nil {
			return fmt.Errorf("migrate opstore lock: %w", err)
		}
		migrateLockHeld = true
		defer func() {
			if migrateLockHeld {
				_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, migrateLockID)
			}
		}()
		colExec = &connQuerier{conn: conn}
		colQuery = colExec
		ddlExec = func(q string) error {
			_, err := conn.ExecContext(context.Background(), q)
			return err
		}
		existingTables, existingIndexes, err = s.pgCatalogObjectsWith(colQuery)
		if err != nil {
			return fmt.Errorf("migrate opstore catalog: %w", err)
		}
	} else {
		ddlExec = func(q string) error {
			_, err := s.w.Exec(q)
			return err
		}
	}
	for _, stmt := range stmts {
		if s.d == dialectPostgres {
			if stmt.kind == "table" && existingTables[stmt.name] {
				continue
			}
			if stmt.kind == "index" && existingIndexes[stmt.name] {
				continue
			}
		}
		if err := ddlExec(stmt.sql); err != nil {
			return fmt.Errorf("migrate opstore: %w", err)
		}
	}
	if err := s.ensureJournalOffsetColumnsWith(colExec, colQuery); err != nil {
		return fmt.Errorf("migrate opstore columns: %w", err)
	}
	if err := s.ensureDataDirtyEpochColumnWith(colExec, colQuery); err != nil {
		return fmt.Errorf("migrate opstore data_dirty columns: %w", err)
	}
	if err := s.ensureProjectFilesFoldColumnWith(colExec, colQuery, pathFoldCol); err != nil {
		return fmt.Errorf("migrate opstore project_files fold column: %w", err)
	}
	if err := s.ensureProjectFilesDirColumnsWith(colExec, colQuery, nullablePathCol); err != nil {
		return fmt.Errorf("migrate opstore project_files dir columns: %w", err)
	}
	if s.d != dialectPostgres {
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_fold ON project_files (project, path_fold) WHERE deleted = 0`); err != nil {
			return fmt.Errorf("migrate opstore fold index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_empty ON project_files (project, path) WHERE deleted = 0 AND size = 0 AND link = ''`); err != nil {
			return fmt.Errorf("migrate opstore empty index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_parent ON project_files (project, parent_dir, path) WHERE deleted = 0`); err != nil {
			return fmt.Errorf("migrate opstore parent index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_parent_mtime ON project_files (project, parent_dir, op_unix DESC, op_nsec DESC, path) WHERE deleted = 0`); err != nil {
			return fmt.Errorf("migrate opstore parent mtime index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_base_fold ON project_files (project, base_fold) WHERE deleted = 0`); err != nil {
			return fmt.Errorf("migrate opstore base fold index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_conflicts ON project_files (project, path) WHERE deleted = 0 AND path LIKE '%.bdrive-conflict-%'`); err != nil {
			return fmt.Errorf("migrate opstore conflicts index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pdirs_parent_name_ci ON project_dirs (project, parent_dir, lower(rtrim(dir_path, '/')), dir_path)`); err != nil {
			return fmt.Errorf("migrate opstore dir name ci index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pdirs_parent_mtime_v2 ON project_dirs (project, parent_dir, latest_unix DESC, latest_nsec DESC, lower(rtrim(dir_path, '/')), dir_path)`); err != nil {
			return fmt.Errorf("migrate opstore dir mtime v2 index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_parent_name_ci ON project_files (project, parent_dir, lower(path), path) WHERE deleted = 0`); err != nil {
			return fmt.Errorf("migrate opstore parent name ci index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_mtime ON project_files (project, op_unix DESC, op_nsec DESC, path) WHERE deleted = 0 AND op_unix IS NOT NULL`); err != nil {
			return fmt.Errorf("migrate opstore mtime index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_parent_mtime_v2 ON project_files (project, parent_dir, op_unix DESC, op_nsec DESC, lower(path), path) WHERE deleted = 0 AND op_unix IS NOT NULL`); err != nil {
			return fmt.Errorf("migrate opstore parent mtime v2 index: %w", err)
		}
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_pfiles_live_dir_nulls ON project_files (project) WHERE deleted = 0 AND (parent_dir IS NULL OR base_fold IS NULL OR op_unix IS NULL OR op_nsec IS NULL)`); err != nil {
			return fmt.Errorf("migrate opstore dir nulls index: %w", err)
		}
	}
	if s.d == dialectPostgres {
		if err := s.ensureProjectSeqMaxLamportPG(pgConn); err != nil {
			return fmt.Errorf("migrate opstore project_seq columns: %w", err)
		}
		if err := s.ensureTableColumnsWith(colExec, colQuery, "project_seq", []colDef{
			{"comment_rev", "BIGINT NOT NULL DEFAULT 0"},
			{"history_buckets_seq", "BIGINT NOT NULL DEFAULT -1"},
			{"dirs_seq", "BIGINT NOT NULL DEFAULT -1"},
		}); err != nil {
			return fmt.Errorf("migrate opstore project_seq comment_rev: %w", err)
		}
	} else {
		if err := s.ensureProjectSeqMaxLamportSQLite(); err != nil {
			return fmt.Errorf("migrate opstore project_seq columns: %w", err)
		}
		if err := s.ensureTableColumns("project_seq", []colDef{
			{"comment_rev", "BIGINT NOT NULL DEFAULT 0"},
			{"history_buckets_seq", "BIGINT NOT NULL DEFAULT -1"},
			{"dirs_seq", "BIGINT NOT NULL DEFAULT -1"},
		}); err != nil {
			return fmt.Errorf("migrate opstore project_seq comment_rev: %w", err)
		}
	}
	if s.d != dialectPostgres || !existingIndexes["idx_jops_dev_offset"] {
		if err := ddlExec(`CREATE INDEX IF NOT EXISTS idx_jops_dev_offset ON journal_ops (project, journal_dev, end_offset, prefix_sha)`); err != nil {
			return fmt.Errorf("migrate opstore index: %w", err)
		}
	}
	if s.d == dialectPostgres {
		if migrateLockHeld {
			if _, err := pgConn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, migrateLockID); err != nil {
				return fmt.Errorf("migrate opstore unlock: %w", err)
			}
			migrateLockHeld = false
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_fold", 0x6264726976653032, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_fold ON project_files (project, path_fold) WHERE deleted = 0`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_empty", 0x6264726976653034, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_empty ON project_files (project, path) WHERE deleted = 0 AND size = 0 AND link = ''`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_parent", 0x6264726976653035, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_parent ON project_files (project, parent_dir, path) WHERE deleted = 0`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_parent_mtime", 0x6264726976653036, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_parent_mtime ON project_files (project, parent_dir, op_unix DESC, op_nsec DESC, path) WHERE deleted = 0`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_base_fold", 0x6264726976653037, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_base_fold ON project_files (project, base_fold) WHERE deleted = 0`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_conflicts", 0x6264726976653038, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_conflicts ON project_files (project, path) WHERE deleted = 0 AND path LIKE '%.bdrive-conflict-%'`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_dir_nulls", 0x6264726976653039, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_dir_nulls ON project_files (project) WHERE deleted = 0 AND (parent_dir IS NULL OR base_fold IS NULL OR op_unix IS NULL OR op_nsec IS NULL)`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pdirs_parent_name_ci", 0x626472697665303a, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pdirs_parent_name_ci ON project_dirs (project, parent_dir, lower(rtrim(dir_path, '/') COLLATE "C"), dir_path)`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_parent_name_ci", 0x626472697665303b, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_parent_name_ci ON project_files (project, parent_dir, lower(path COLLATE "C"), path) WHERE deleted = 0`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_mtime", 0x626472697665303c, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_mtime ON project_files (project, op_unix DESC, op_nsec DESC, path) WHERE deleted = 0 AND op_unix IS NOT NULL`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_parent_mtime_v2", 0x626472697665303d, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_parent_mtime_v2 ON project_files (project, parent_dir, op_unix DESC, op_nsec DESC, lower(path COLLATE "C"), path) WHERE deleted = 0 AND op_unix IS NOT NULL`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pdirs_parent_mtime_v2", 0x6264726976653040, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pdirs_parent_mtime_v2 ON project_dirs (project, parent_dir, latest_unix DESC, latest_nsec DESC, lower(rtrim(dir_path, '/') COLLATE "C"), dir_path)`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_fold_inc", 0x626472697665303e, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_fold_inc ON project_files (project, path_fold) INCLUDE (path) WHERE deleted = 0`); err != nil {
			return err
		}
		if err := s.ensureConcurrentIndexPG(pgConn, "idx_pfiles_live_base_fold_inc", 0x626472697665303f, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_pfiles_live_base_fold_inc ON project_files (project, base_fold) INCLUDE (path) WHERE deleted = 0`); err != nil {
			return err
		}
	}
	return nil
}

func (s *OpStore) ensureConcurrentIndexPG(pgConn *sql.Conn, idxName string, lockID int64, createDDL string) error {
	ctx := context.Background()
	hasValidIdx := func() (hasIdx, idxValid bool, err error) {
		rows, err := pgConn.QueryContext(ctx, `SELECT i.indisvalid
			FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_namespace n ON n.oid = c.relnamespace
			WHERE n.nspname = current_schema() AND c.relname = $1`, idxName)
		if err != nil {
			return false, false, fmt.Errorf("migrate opstore %s check: %w", idxName, err)
		}
		defer rows.Close()
		if rows.Next() {
			hasIdx = true
			if err := rows.Scan(&idxValid); err != nil {
				return false, false, fmt.Errorf("migrate opstore %s scan: %w", idxName, err)
			}
		}
		if err := rows.Err(); err != nil {
			return false, false, fmt.Errorf("migrate opstore %s rows: %w", idxName, err)
		}
		return hasIdx, idxValid, nil
	}

	if hasIdx, idxValid, err := hasValidIdx(); err != nil {
		return err
	} else if hasIdx && idxValid {
		return nil
	}

	var acquired bool
	if err := pgConn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&acquired); err != nil {
		return fmt.Errorf("migrate opstore %s lock: %w", idxName, err)
	}
	if !acquired {
		// Another instance holds lockID and is building this index;
		// skip blocking on pg_advisory_lock so VirtualXIDs never form a cycle with
		// CREATE INDEX CONCURRENTLY's WaitForLockers phase.
		return nil
	}
	defer func() {
		_, _ = pgConn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, lockID)
	}()

	const maxAttempts = 3
	var lastErr error
	for attempt := range maxAttempts {
		hasIdx, idxValid, err := hasValidIdx()
		if err != nil {
			return err
		}
		if hasIdx && idxValid {
			return nil
		}
		if hasIdx && !idxValid {
			if _, err := pgConn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+idxName); err != nil {
				lastErr = fmt.Errorf("migrate opstore drop invalid %s: %w", idxName, err)
				if attempt+1 < maxAttempts {
					time.Sleep(time.Duration(attempt+1) * 150 * time.Millisecond)
					continue
				}
				return lastErr
			}
		}
		if _, err := pgConn.ExecContext(ctx, createDDL); err != nil {
			lastErr = fmt.Errorf("migrate opstore %s: %w", idxName, err)
			if attempt+1 < maxAttempts {
				time.Sleep(time.Duration(attempt+1) * 150 * time.Millisecond)
				continue
			}
			return lastErr
		}
		return nil
	}
	return lastErr
}

type sqlOpTarget interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
}

type connQuerier struct {
	conn *sql.Conn
}

func (c *connQuerier) Exec(query string, args ...any) (sql.Result, error) {
	return c.conn.ExecContext(context.Background(), query, args...)
}

func (c *connQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	return c.conn.QueryContext(context.Background(), query, args...)
}

type txQuerier struct {
	tx *sql.Tx
}

func (t *txQuerier) Exec(query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(context.Background(), query, args...)
}

func (t *txQuerier) Query(query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(context.Background(), query, args...)
}

func (s *OpStore) pgCatalogObjects() (tables, indexes map[string]bool, err error) {
	return s.pgCatalogObjectsWith(s.r)
}

func (s *OpStore) pgCatalogObjectsWith(qr sqlOpTarget) (tables, indexes map[string]bool, err error) {
	tables = map[string]bool{}
	indexes = map[string]bool{}
	trows, err := qr.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema()`)
	if err != nil {
		return nil, nil, err
	}
	for trows.Next() {
		var name string
		if err := trows.Scan(&name); err != nil {
			trows.Close()
			return nil, nil, err
		}
		tables[name] = true
	}
	if err := trows.Err(); err != nil {
		trows.Close()
		return nil, nil, err
	}
	trows.Close()

	irows, err := qr.Query(`SELECT indexname FROM pg_indexes WHERE schemaname = current_schema()`)
	if err != nil {
		return nil, nil, err
	}
	for irows.Next() {
		var name string
		if err := irows.Scan(&name); err != nil {
			irows.Close()
			return nil, nil, err
		}
		indexes[name] = true
	}
	if err := irows.Err(); err != nil {
		irows.Close()
		return nil, nil, err
	}
	irows.Close()
	return tables, indexes, nil
}

type colDef struct{ name, decl string }

func (s *OpStore) ensureJournalOffsetColumnsWith(ex, qr sqlOpTarget) error {
	return s.ensureTableColumnsWith(ex, qr, "journal_ops", []colDef{
		{"end_offset", "BIGINT NOT NULL DEFAULT 0"},
		{"prefix_sha", "TEXT NOT NULL DEFAULT ''"},
	})
}

func (s *OpStore) ensureDataDirtyEpochColumnWith(ex, qr sqlOpTarget) error {
	return s.ensureTableColumnsWith(ex, qr, "data_dirty", []colDef{
		{"epoch", "BIGINT NOT NULL DEFAULT 0"},
	})
}

func (s *OpStore) ensureProjectFilesFoldColumnWith(ex, qr sqlOpTarget, decl string) error {
	return s.ensureTableColumnsWith(ex, qr, "project_files", []colDef{
		{"path_fold", decl},
	})
}

func (s *OpStore) ensureProjectFilesDirColumnsWith(ex, qr sqlOpTarget, nullablePathDecl string) error {
	return s.ensureTableColumnsWith(ex, qr, "project_files", []colDef{
		{"parent_dir", nullablePathDecl},
		{"base_fold", nullablePathDecl},
		{"op_unix", "BIGINT"},
		{"op_nsec", "INTEGER"},
	})
}

func (s *OpStore) ensureMaxLamportTriggerWith(ex, qr sqlOpTarget, pgNeedFnUpdate, pgHasTrig bool) error {
	if s.d == dialectPostgres {
		if !pgHasTrig || pgNeedFnUpdate {
			if _, err := ex.Exec(`CREATE OR REPLACE FUNCTION bdrive_jops_max_lamport_fn() RETURNS TRIGGER AS $$
BEGIN
	UPDATE project_seq ps
	SET max_lamport = GREATEST(ps.max_lamport, nr.max_l)
	FROM (
		SELECT project, MAX(lamport) AS max_l
		FROM new_rows
		GROUP BY project
	) nr
	WHERE ps.project = nr.project AND ps.max_lamport >= 0 AND ps.max_lamport < nr.max_l;
	RETURN NULL;
END;
$$ LANGUAGE plpgsql`); err != nil {
				return err
			}
		}
		if !pgHasTrig {
			if _, err := ex.Exec(`CREATE TRIGGER trg_jops_max_lamport
				AFTER INSERT ON journal_ops
				REFERENCING NEW TABLE AS new_rows
				FOR EACH STATEMENT
				EXECUTE FUNCTION bdrive_jops_max_lamport_fn()`); err != nil {
				return err
			}
		} else {
			if _, err := ex.Exec(`LOCK TABLE journal_ops IN SHARE ROW EXCLUSIVE MODE`); err != nil {
				return err
			}
		}
		return nil
	}
	rows, err := qr.Query(`SELECT COALESCE(sql, '') FROM sqlite_master WHERE type = 'trigger' AND name = 'trg_jops_max_lamport'`)
	if err != nil {
		return err
	}
	var trigSQL string
	if rows.Next() {
		_ = rows.Scan(&trigSQL)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return rerr
	}
	if trigSQL != "" && !strings.Contains(trigSQL, "max_lamport >= 0") {
		if _, err := ex.Exec(`DROP TRIGGER IF EXISTS trg_jops_max_lamport`); err != nil {
			return err
		}
	}
	_, err = ex.Exec(`CREATE TRIGGER IF NOT EXISTS trg_jops_max_lamport
		AFTER INSERT ON journal_ops
		WHEN NEW.lamport > 0
		BEGIN
			UPDATE project_seq
			SET max_lamport = NEW.lamport
			WHERE project = NEW.project AND max_lamport >= 0 AND max_lamport < NEW.lamport;
		END`)
	return err
}

func (s *OpStore) ensureProjectSeqMaxLamportPG(conn *sql.Conn) error {
	cq := &connQuerier{conn: conn}
	crows, err := cq.Query(`SELECT COALESCE(column_default, '') FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = 'project_seq' AND column_name = 'max_lamport'`)
	if err != nil {
		return err
	}
	hasCol := crows.Next()
	var defExpr string
	if hasCol {
		if serr := crows.Scan(&defExpr); serr != nil {
			crows.Close()
			return serr
		}
	}
	crerr := crows.Err()
	crows.Close()
	if crerr != nil {
		return crerr
	}

	trows, err := cq.Query(`SELECT COALESCE(p.prosrc, '') FROM pg_trigger t
		JOIN pg_class c ON c.oid = t.tgrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_proc p ON p.oid = t.tgfoid
		WHERE n.nspname = current_schema() AND c.relname = 'journal_ops' AND t.tgname = 'trg_jops_max_lamport' AND NOT t.tgisinternal`)
	if err != nil {
		return err
	}
	hasTrig := trows.Next()
	var proSrc string
	if hasTrig {
		if serr := trows.Scan(&proSrc); serr != nil {
			trows.Close()
			return serr
		}
	}
	trerr := trows.Err()
	trows.Close()
	if trerr != nil {
		return trerr
	}
	needFnUpdate := !hasTrig || !strings.Contains(proSrc, "max_lamport >= 0")

	hasNegRow := false
	if hasCol {
		nrows, err := cq.Query(`SELECT 1 FROM project_seq WHERE max_lamport < 0 LIMIT 1`)
		if err != nil {
			return err
		}
		hasNegRow = nrows.Next()
		nrerr := nrows.Err()
		nrows.Close()
		if nrerr != nil {
			return nrerr
		}
	} else {
		hasNegRow = true
	}

	if hasCol && hasTrig && !needFnUpdate && !strings.Contains(defExpr, "-1") && !hasNegRow {
		return nil
	}

	tx, err := conn.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	txq := &txQuerier{tx: tx}

	// Lock project_seq BEFORE journal_ops so lock acquisition order matches CommitOps/BackfillFromBackend.
	if !hasCol {
		if _, err := txq.Exec(`ALTER TABLE project_seq ADD COLUMN IF NOT EXISTS max_lamport BIGINT NOT NULL DEFAULT -1`); err != nil {
			return err
		}
	} else {
		if _, err := txq.Exec(`LOCK TABLE project_seq IN ACCESS EXCLUSIVE MODE`); err != nil {
			return err
		}
	}
	if err := s.ensureMaxLamportTriggerWith(txq, txq, needFnUpdate, hasTrig); err != nil {
		return err
	}
	if _, err := txq.Exec(`UPDATE project_seq
		SET max_lamport = COALESCE((SELECT MAX(lamport) FROM journal_ops WHERE journal_ops.project = project_seq.project), 0)
		WHERE max_lamport < 0`); err != nil {
		return err
	}
	if !hasCol || strings.Contains(defExpr, "-1") {
		if _, err := txq.Exec(`ALTER TABLE project_seq ALTER COLUMN max_lamport SET DEFAULT 0`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *OpStore) ensureProjectSeqMaxLamportSQLite() error {
	tx, err := s.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	txq := &txQuerier{tx: tx}
	if err := s.ensureTableColumnsWith(txq, txq, "project_seq", []colDef{
		{"max_lamport", "BIGINT NOT NULL DEFAULT -1"},
	}); err != nil {
		return err
	}
	if err := s.ensureMaxLamportTriggerWith(txq, txq, false, false); err != nil {
		return err
	}
	if _, err := txq.Exec(`UPDATE project_seq
		SET max_lamport = COALESCE((SELECT MAX(lamport) FROM journal_ops WHERE journal_ops.project = project_seq.project), 0)
		WHERE max_lamport < 0`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *OpStore) ensureTableColumns(table string, cols []colDef) error {
	return s.ensureTableColumnsWith(s.w, s.r, table, cols)
}

func (s *OpStore) ensureTableColumnsWith(ex, qr sqlOpTarget, table string, cols []colDef) error {
	if s.d == dialectPostgres {
		haveCols := map[string]bool{}
		rows, err := qr.Query(`SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1`, table)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			haveCols[name] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, c := range cols {
			if haveCols[c.name] {
				continue
			}
			ddl := "ALTER TABLE " + table + " ADD COLUMN IF NOT EXISTS " + c.name + " " + c.decl
			if cq, ok := ex.(*connQuerier); ok {
				const maxAttempts = 5
				var lastErr error
				for attempt := range maxAttempts {
					tx, berr := cq.conn.BeginTx(context.Background(), nil)
					if berr != nil {
						return berr
					}
					if _, lerr := tx.ExecContext(context.Background(), `SET LOCAL lock_timeout = '3s'`); lerr != nil {
						_ = tx.Rollback()
						return lerr
					}
					if _, aerr := tx.ExecContext(context.Background(), ddl); aerr != nil {
						_ = tx.Rollback()
						lastErr = aerr
						if isPGLockTimeoutErr(aerr) && attempt+1 < maxAttempts {
							time.Sleep(time.Duration(attempt+1) * 150 * time.Millisecond)
							continue
						}
						return aerr
					}
					if cerr := tx.Commit(); cerr != nil {
						lastErr = cerr
						if isPGLockTimeoutErr(cerr) && attempt+1 < maxAttempts {
							time.Sleep(time.Duration(attempt+1) * 150 * time.Millisecond)
							continue
						}
						return cerr
					}
					lastErr = nil
					break
				}
				if lastErr != nil {
					return lastErr
				}
			} else {
				if _, ok := ex.(*txQuerier); ok {
					_, _ = ex.Exec(`SET LOCAL lock_timeout = '3s'`)
				}
				if _, err := ex.Exec(ddl); err != nil {
					return err
				}
			}
		}
		return nil
	}
	rows, err := ex.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range cols {
		if !have[c.name] {
			if _, err := ex.Exec("ALTER TABLE " + table + " ADD COLUMN " + c.name + " " + c.decl); err != nil {
				return err
			}
		}
	}
	return nil
}

func marshalOpLine(op journal.Op) ([]byte, error) {
	b, err := json.Marshal(op)
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func restoreDevHash(state []byte) (hash.Hash, error) {
	h := sha256.New()
	if len(state) > 0 {
		if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
			return nil, err
		}
	}
	return h, nil
}

func saveDevHashState(h hash.Hash) ([]byte, string, error) {
	st, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		return nil, "", err
	}
	return st, hex.EncodeToString(h.Sum(nil)), nil
}

func advanceDevHash(h hash.Hash, off *int64, op journal.Op) (endOff int64, prefixHex string, err error) {
	line, err := marshalOpLine(op)
	if err != nil {
		return 0, "", err
	}
	if _, err := h.Write(line); err != nil {
		return 0, "", err
	}
	*off += int64(len(line))
	return *off, hex.EncodeToString(h.Sum(nil)), nil
}

const rawPathSQLPrefix = "\x01b64:"

func encodeOpPath(p string) (utf8Path, rawB64 string) {
	if utf8.ValidString(p) {
		return p, ""
	}
	return strings.ToValidUTF8(p, "\uFFFD"), base64.StdEncoding.EncodeToString([]byte(p))
}

func decodeOpPath(utf8Path, rawB64 string) string {
	if rawB64 == "" {
		return utf8Path
	}
	if b, err := base64.StdEncoding.DecodeString(rawB64); err == nil {
		return string(b)
	}
	return utf8Path
}

func sqlPathKey(p string) string {
	if utf8.ValidString(p) && !strings.HasPrefix(p, rawPathSQLPrefix) {
		return p
	}
	return rawPathSQLPrefix + base64.StdEncoding.EncodeToString([]byte(p))
}

func decodeSQLPathKey(k string) string {
	if enc, ok := strings.CutPrefix(k, rawPathSQLPrefix); ok {
		if b, err := base64.StdEncoding.DecodeString(enc); err == nil {
			return string(b)
		}
	}
	return k
}

func validateOpText(op journal.Op) error {
	if strings.ContainsRune(op.Path, 0) {
		return errInvalidOp
	}
	for _, s := range []string{op.Blob, op.Base, op.Link, op.User, op.UserName, op.Author, op.Device, op.DeviceName, op.Note, op.Session} {
		if !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
			return errInvalidOp
		}
	}
	return nil
}

// CommitOpsRequest appends device-stamped ops (sync/push or backfill) OR stamps
// hub-authored ops inside one serialized per-project SQL transaction.
type CommitOpsRequest struct {
	Project             string
	JournalDev          string       // journal owner device id (required unless StampDevice is set)
	Ops                 []journal.Op // copied before mutation
	StampDevice         Identity     // non-empty ID stamps Seq/Lamport/Time inside the tx
	Base                *commitBase  // optional atomic If-Match guard
	MarkBackfil         bool
	RequireKeepExisting bool                            // refuse full-journal PUTs that drop already-committed slots
	ScopeCheck          func(newOps []journal.Op) error // optional folder-permission guard on non-replayed ops
}

// CommitOpsResult reports the committed ops and post-commit FileInfo for each
// modified path.
type CommitOpsResult struct {
	Seq       int64
	Rev       int64
	Committed []journal.Op
	Skipped   int // idempotent duplicates already in journal_ops
	Touched   map[string]FileInfo
	Receipt   string
}

type opRow struct {
	serverSeq  int64
	journalDev string
	op         journal.Op
	win        []byte
	histKind   uint8
	histPrev   string
}

// CommitOps atomically validates, sequences, inserts, folds per touched path,
// updates move halves, and marks data_dirty in a single transaction.
func (s *OpStore) CommitOps(ctx context.Context, req CommitOpsRequest) (CommitOpsResult, error) {
	if req.Project == "" {
		return CommitOpsResult{}, fmt.Errorf("missing project")
	}
	ops := make([]journal.Op, len(req.Ops))
	copy(ops, req.Ops)
	jdev := req.JournalDev
	if req.StampDevice.ID != "" {
		jdev = req.StampDevice.ID
	}
	if jdev == "" && len(ops) > 0 {
		return CommitOpsResult{}, fmt.Errorf("missing journal device")
	}
	for _, op := range ops {
		if err := validateOpText(op); err != nil {
			return CommitOpsResult{}, err
		}
	}

	var uniqueOps []journal.Op
	var batchSeen map[int64]journal.Op
	var preMatched map[int64]bool
	intraSkipped := 0
	if req.StampDevice.ID == "" {
		uniqueOps = make([]journal.Op, 0, len(ops))
		batchSeen = make(map[int64]journal.Op, len(ops))
		for _, op := range ops {
			if prev, dup := batchSeen[op.Seq]; dup {
				if req.Base == nil && !sameReplayOp(prev, op) {
					return CommitOpsResult{}, &redefinesOpError{seq: op.Seq}
				}
				continue
			}
			batchSeen[op.Seq] = op
			uniqueOps = append(uniqueOps, op)
		}
		intraSkipped = len(ops) - len(uniqueOps)
		if req.Base == nil && req.RequireKeepExisting && jdev != "" {
			var headMaxSeq int64
			herr := s.r.QueryRowContext(ctx, s.q(`SELECT max_dev_seq FROM journal_dev_heads WHERE project = ? AND journal_dev = ?`), req.Project, jdev).Scan(&headMaxSeq)
			if herr != nil && !errors.Is(herr, sql.ErrNoRows) {
				return CommitOpsResult{}, herr
			}
			if headMaxSeq > 0 {
				if _, ok := batchSeen[headMaxSeq]; !ok {
					return CommitOpsResult{}, errTruncatesOps
				}
			}
		}
		if req.Base == nil && (req.RequireKeepExisting || len(uniqueOps) > 16) {
			var preTruncated bool
			var perr error
			preMatched, preTruncated, perr = s.precheckCommitSlots(ctx, req.Project, jdev, uniqueOps, batchSeen, req.RequireKeepExisting)
			if perr != nil {
				return CommitOpsResult{}, perr
			}
			if preTruncated {
				return CommitOpsResult{}, errTruncatesOps
			}
		}
	}

	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return CommitOpsResult{}, err
	}
	defer tx.Rollback()

	curSeq, curRev, curMaxLam, _, curBucketsSeq, curDirsSeq, err := s.lockProjectSeqWithDirsTx(ctx, tx, req.Project)
	if err != nil {
		return CommitOpsResult{}, err
	}
	bucketsInSync := curBucketsSeq == curSeq && curBucketsSeq >= 0
	dirsInSync := curDirsSeq == curSeq && curDirsSeq >= 0

	if req.Base != nil {
		if err := s.checkBaseTx(ctx, tx, req.Project, req.Base); err != nil {
			return CommitOpsResult{}, err
		}
	}

	if len(ops) == 0 {
		if req.MarkBackfil {
			if _, err := tx.ExecContext(ctx, s.q(`UPDATE project_seq SET backfilled = 1 WHERE project = ?`), req.Project); err != nil {
				return CommitOpsResult{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return CommitOpsResult{}, err
		}
		return CommitOpsResult{Seq: curSeq, Rev: curRev}, nil
	}

	var committed []journal.Op
	skipped := 0
	txMatched := 0

	if req.StampDevice.ID != "" {
		if err := s.stampOpsTx(ctx, tx, req.Project, req.StampDevice, curMaxLam, ops); err != nil {
			return CommitOpsResult{}, err
		}
		committed = ops
	} else {
		// Re-check intra-batch duplicates when req.Base != nil (after checkBaseTx
		// preserves errStaleBase precedence over errRedefinesOp).
		if req.Base != nil {
			seen := make(map[int64]journal.Op, len(ops))
			uniqueOps = uniqueOps[:0]
			for _, op := range ops {
				if prev, dup := seen[op.Seq]; dup {
					if !sameReplayOp(prev, op) {
						return CommitOpsResult{}, &redefinesOpError{seq: op.Seq}
					}
					continue
				}
				seen[op.Seq] = op
				uniqueOps = append(uniqueOps, op)
			}
			batchSeen = seen
			intraSkipped = len(ops) - len(uniqueOps)
		}
		skipped = intraSkipped + len(preMatched)

		remaining := make([]journal.Op, 0, len(uniqueOps)-len(preMatched))
		remainingSeqs := make([]int64, 0, len(uniqueOps)-len(preMatched))
		for _, op := range uniqueOps {
			if preMatched[op.Seq] {
				continue
			}
			remaining = append(remaining, op)
			remainingSeqs = append(remainingSeqs, op.Seq)
		}

		var dbExisting map[int64]journal.Op
		if len(remainingSeqs) > 0 {
			dbExisting, err = s.loadSlotsBatch(ctx, tx, req.Project, jdev, remainingSeqs)
			if err != nil {
				return CommitOpsResult{}, err
			}
		}
		committed = make([]journal.Op, 0, len(remaining))
		for _, op := range remaining {
			if existing, found := dbExisting[op.Seq]; found {
				if !sameReplayOp(existing, op) {
					return CommitOpsResult{}, &redefinesOpError{seq: op.Seq}
				}
				skipped++
				txMatched++
				continue
			}
			committed = append(committed, op)
		}
	}

	if req.ScopeCheck != nil && len(committed) > 0 {
		if err := req.ScopeCheck(committed); err != nil {
			return CommitOpsResult{}, err
		}
	}
	if req.RequireKeepExisting && jdev != "" && req.StampDevice.ID == "" {
		var totalExisting int64
		if err := tx.QueryRowContext(ctx, s.q(`SELECT COUNT(*) FROM journal_ops WHERE project = ? AND journal_dev = ?`), req.Project, jdev).Scan(&totalExisting); err != nil {
			return CommitOpsResult{}, err
		}
		if totalExisting != int64(len(preMatched)+txMatched) {
			return CommitOpsResult{}, errTruncatesOps
		}
	}

	if len(committed) == 0 {
		if req.MarkBackfil {
			if _, err := tx.ExecContext(ctx, s.q(`UPDATE project_seq SET backfilled = 1 WHERE project = ?`), req.Project); err != nil {
				return CommitOpsResult{}, err
			}
		}
		if err := tx.Commit(); err != nil {
			return CommitOpsResult{}, err
		}
		return CommitOpsResult{Seq: curSeq, Rev: curRev, Skipped: skipped}, nil
	}

	// Keep per-device canonical JSONL stream order monotonic in dev_seq.
	sort.SliceStable(committed, func(i, j int) bool {
		return committed[i].Seq < committed[j].Seq
	})

	headSeq, headOff, headState, headFound, err := s.loadDevHeadTx(ctx, tx, req.Project, jdev)
	if err != nil {
		return CommitOpsResult{}, err
	}
	monotonic := !headFound || committed[0].Seq > headSeq
	var devHash hash.Hash
	if monotonic {
		devHash, err = restoreDevHash(headState)
		if err != nil {
			monotonic = false
		}
	}

	nextSeq := curSeq
	nextRev := curRev + 1

	touchedPaths := make(map[string]struct{}, len(committed))
	opsByPath := make(map[string][]journal.Op, len(committed))
	for _, op := range committed {
		touchedPaths[op.Path] = struct{}{}
		opsByPath[op.Path] = append(opsByPath[op.Path], op)
	}
	plan, err := s.planIncrementalRefoldTx(ctx, tx, req.Project, touchedPaths, opsByPath)
	if err != nil {
		return CommitOpsResult{}, err
	}

	opRows := make([][]any, len(committed))
	var bucketAcc map[historyBucketKey][2]int64
	if bucketsInSync && len(committed) > 0 {
		bucketAcc = make(map[historyBucketKey][2]int64, min(len(committed), 16))
	}
	for i, op := range committed {
		nextSeq++
		t := op.Time.UTC()
		if bucketAcc != nil {
			k := historyBucketKey{bucket: floorBucket900(t.Unix()), dev: jdev}
			c := bucketAcc[k]
			c[0]++
			if op.Session != "" {
				c[1]++
			}
			bucketAcc[k] = c
		}
		win := winKey(op)
		mtime := ""
		if !op.Mtime.IsZero() {
			mtime = op.Mtime.UTC().Format(time.RFC3339Nano)
		}
		var endOff int64
		var prefixHex string
		if monotonic {
			endOff, prefixHex, err = advanceDevHash(devHash, &headOff, op)
			if err != nil {
				return CommitOpsResult{}, err
			}
			headSeq = op.Seq
		}
		hk := histKindAdd
		hp := ""
		if pre, ok := plan.preHist[op.Seq]; ok {
			hk = pre.kind
			hp = pre.prev
		}
		pathUTF8, pathRaw := encodeOpPath(op.Path)
		opRows[i] = []any{
			req.Project, nextSeq, jdev, op.Device, op.Seq, op.Lamport,
			t.Format(time.RFC3339Nano), t.Unix(), int32(t.Nanosecond()),
			op.Kind, pathUTF8, op.Blob, op.Base, op.Size, int64(op.Mode), op.Link,
			op.User, op.UserName, op.Author, op.Note, op.Session, op.DeviceName,
			mtime, pathRaw, win, int(hk), hp,
			endOff, prefixHex,
		}
	}
	if err := s.execBatchInsert(ctx, tx, `INSERT INTO journal_ops (
		project, server_seq, journal_dev, device, dev_seq, lamport, op_time, op_unix, op_nsec,
		kind, path, blob, base, size, mode, link, user_email, user_name, author,
		note, session, device_name, mtime, path_raw, win, hist_kind, hist_prev,
		end_offset, prefix_sha
	) VALUES `, `(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, "", 250, opRows); err != nil {
		return CommitOpsResult{}, fmt.Errorf("insert ops: %w", err)
	}
	if len(bucketAcc) > 0 {
		if err := s.upsertHistoryBucketsTx(ctx, tx, req.Project, bucketAcc); err != nil {
			return CommitOpsResult{}, fmt.Errorf("upsert history buckets: %w", err)
		}
	}

	if monotonic {
		stBytes, hexSum, err := saveDevHashState(devHash)
		if err != nil {
			return CommitOpsResult{}, err
		}
		if err := s.saveDevHeadTx(ctx, tx, req.Project, jdev, headSeq, headOff, stBytes, hexSum); err != nil {
			return CommitOpsResult{}, err
		}
	} else {
		if err := s.rebuildDevHeadTx(ctx, tx, req.Project, jdev); err != nil {
			return CommitOpsResult{}, err
		}
	}

	nextMaxLam := curMaxLam
	for _, op := range committed {
		if op.Lamport > nextMaxLam {
			nextMaxLam = op.Lamport
		}
	}
	backfilVal := 0
	if req.MarkBackfil {
		backfilVal = 1
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE project_seq SET seq = ?, rev = ?, max_lamport = ?, backfilled = CASE WHEN backfilled = 1 THEN 1 ELSE ? END, history_buckets_seq = CASE WHEN history_buckets_seq = ? THEN ? ELSE history_buckets_seq END, dirs_seq = CASE WHEN dirs_seq = ? THEN ? ELSE dirs_seq END WHERE project = ?`),
		nextSeq, nextRev, nextMaxLam, backfilVal, curSeq, nextSeq, curSeq, nextSeq, req.Project); err != nil {
		return CommitOpsResult{}, fmt.Errorf("advance project_seq: %w", err)
	}

	touchedInfo, err := s.finishRefoldPathsTx(ctx, tx, req.Project, plan, nextRev)
	if err != nil {
		return CommitOpsResult{}, err
	}
	// Match claimRoomState's lock order: update the winning file before
	// consuming its stage and locking its history head.
	if err := s.bindRoomPublicationTx(ctx, tx, req.Project, committed); err != nil {
		return CommitOpsResult{}, err
	}
	if dirsInSync {
		if err := s.updateProjectDirsForCommitTx(ctx, tx, req.Project, plan.existing, plan.pathList, touchedInfo); err != nil {
			return CommitOpsResult{}, fmt.Errorf("update project_dirs: %w", err)
		}
	}

	if err := mirrorBeforeCommit(ctx); err != nil {
		return CommitOpsResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return CommitOpsResult{}, err
	}

	var maxSeq int64
	for _, op := range committed {
		if op.Seq > maxSeq {
			maxSeq = op.Seq
		}
	}
	rc := ""
	if jdev != "" && maxSeq > 0 {
		rc = journalReceipt{dev: jdev, seq: maxSeq}.String()
	}
	return CommitOpsResult{
		Seq:       nextSeq,
		Rev:       nextRev,
		Committed: committed,
		Skipped:   skipped,
		Touched:   touchedInfo,
		Receipt:   rc,
	}, nil
}

func (s *OpStore) loadDevHeadTx(ctx context.Context, tx *sql.Tx, project, jdev string) (maxSeq, totalBytes int64, shaState []byte, found bool, err error) {
	err = tx.QueryRowContext(ctx, s.q(`SELECT max_dev_seq, total_bytes, sha_state FROM journal_dev_heads WHERE project = ? AND journal_dev = ?`), project, jdev).
		Scan(&maxSeq, &totalBytes, &shaState)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil, false, nil
	}
	if err != nil {
		return 0, 0, nil, false, err
	}
	return maxSeq, totalBytes, shaState, true, nil
}

func (s *OpStore) saveDevHeadTx(ctx context.Context, tx *sql.Tx, project, jdev string, maxSeq, totalBytes int64, shaState []byte, shaHex string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := tx.ExecContext(ctx, s.q(`INSERT INTO journal_dev_heads (
		project, journal_dev, max_dev_seq, total_bytes, sha_state, sha_hex, updated_at
	) VALUES (?,?,?,?,?,?,?)
	ON CONFLICT (project, journal_dev) DO UPDATE SET
		max_dev_seq=excluded.max_dev_seq,
		total_bytes=excluded.total_bytes,
		sha_state=excluded.sha_state,
		sha_hex=excluded.sha_hex,
		updated_at=excluded.updated_at`),
		project, jdev, maxSeq, totalBytes, shaState, shaHex, now,
	)
	return err
}

func (s *OpStore) rebuildDevHeadTx(ctx context.Context, tx *sql.Tx, project, jdev string) error {
	rows, err := tx.QueryContext(ctx, s.q(`SELECT device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
		FROM journal_ops WHERE project = ? AND journal_dev = ? ORDER BY dev_seq ASC`), project, jdev)
	if err != nil {
		return err
	}
	var ops []journal.Op
	for rows.Next() {
		var op journal.Op
		var opTime, mtime, pathRaw string
		var mode int64
		if err := rows.Scan(
			&op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
			&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
			&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
		); err != nil {
			rows.Close()
			return err
		}
		op.Path = decodeOpPath(op.Path, pathRaw)
		op.Mode = uint32(mode)
		op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		ops = append(ops, op)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()

	h := sha256.New()
	var off, maxSeq int64
	type devHeadUpd struct {
		seq int64
		off int64
		sha string
	}
	upds := make([]devHeadUpd, 0, len(ops))
	for _, op := range ops {
		endOff, phex, err := advanceDevHash(h, &off, op)
		if err != nil {
			return err
		}
		upds = append(upds, devHeadUpd{seq: op.Seq, off: endOff, sha: phex})
		if op.Seq > maxSeq {
			maxSeq = op.Seq
		}
	}
	const devHeadBatch = 500
	for start := 0; start < len(upds); start += devHeadBatch {
		end := min(start+devHeadBatch, len(upds))
		chunk := upds[start:end]
		if s.d == dialectPostgres {
			var b strings.Builder
			b.WriteString(`UPDATE journal_ops AS j SET end_offset = v.o, prefix_sha = v.s FROM (VALUES `)
			args := make([]any, 0, 2+3*len(chunk))
			args = append(args, project, jdev)
			for i, u := range chunk {
				if i > 0 {
					b.WriteByte(',')
				}
				base := 3 + i*3
				fmt.Fprintf(&b, `($%d::bigint,$%d::bigint,$%d::text)`, base, base+1, base+2)
				args = append(args, u.seq, u.off, u.sha)
			}
			b.WriteString(`) AS v(seq, o, s) WHERE j.project = $1 AND j.journal_dev = $2 AND j.dev_seq = v.seq`)
			if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
				return err
			}
		} else {
			var b strings.Builder
			args := make([]any, 0, 2+5*len(chunk))
			b.WriteString(`UPDATE journal_ops SET end_offset = CASE dev_seq`)
			for _, u := range chunk {
				b.WriteString(` WHEN ? THEN ?`)
				args = append(args, u.seq, u.off)
			}
			b.WriteString(` END, prefix_sha = CASE dev_seq`)
			for _, u := range chunk {
				b.WriteString(` WHEN ? THEN ?`)
				args = append(args, u.seq, u.sha)
			}
			b.WriteString(` END WHERE project = ? AND journal_dev = ? AND dev_seq IN (`)
			args = append(args, project, jdev)
			for i, u := range chunk {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, u.seq)
			}
			b.WriteByte(')')
			if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
				return err
			}
		}
	}
	stBytes, hexSum, err := saveDevHashState(h)
	if err != nil {
		return err
	}
	return s.saveDevHeadTx(ctx, tx, project, jdev, maxSeq, off, stBytes, hexSum)
}

func (s *OpStore) lockProjectSeqTx(ctx context.Context, tx *sql.Tx, project string) (seq, rev, maxLamport int64, backfilled bool, historyBucketsSeq int64, err error) {
	seq, rev, maxLamport, backfilled, historyBucketsSeq, _, err = s.lockProjectSeqWithDirsTx(ctx, tx, project)
	return
}

func (s *OpStore) lockProjectSeqWithDirsTx(ctx context.Context, tx *sql.Tx, project string) (seq, rev, maxLamport int64, backfilled bool, historyBucketsSeq, dirsSeq int64, err error) {
	if _, err = tx.ExecContext(ctx, s.q(`INSERT INTO project_seq (project, seq, rev, backfilled, max_lamport, history_buckets_seq, dirs_seq) VALUES (?, 0, 0, 0, 0, 0, 0) ON CONFLICT (project) DO NOTHING`), project); err != nil {
		return 0, 0, 0, false, -1, -1, err
	}
	q := `SELECT seq, rev, max_lamport, backfilled, history_buckets_seq, dirs_seq FROM project_seq WHERE project = ?`
	if s.d == dialectPostgres {
		q += ` FOR UPDATE`
	}
	var bf int
	if err = tx.QueryRowContext(ctx, s.q(q), project).Scan(&seq, &rev, &maxLamport, &bf, &historyBucketsSeq, &dirsSeq); err != nil {
		return 0, 0, 0, false, -1, -1, err
	}
	if maxLamport < 0 {
		if err = tx.QueryRowContext(ctx, s.q(`SELECT COALESCE(MAX(lamport), 0) FROM journal_ops WHERE project = ?`), project).Scan(&maxLamport); err != nil {
			return 0, 0, 0, false, -1, -1, err
		}
	}
	return seq, rev, maxLamport, bf != 0, historyBucketsSeq, dirsSeq, nil
}

type opQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func scanJournalOp(rows *sql.Rows) (journal.Op, error) {
	var op journal.Op
	var opTime, mtime, pathRaw string
	var mode int64
	if err := rows.Scan(
		&op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path, &op.Blob, &op.Base,
		&op.Size, &mode, &op.Link, &op.User, &op.UserName, &op.Author, &op.Note, &op.Session,
		&op.DeviceName, &mtime, &pathRaw,
	); err != nil {
		return journal.Op{}, err
	}
	op.Path = decodeOpPath(op.Path, pathRaw)
	op.Mode = uint32(mode)
	op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
	if mtime != "" {
		op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
	}
	return op, nil
}

const commitSlotBatchSize = 500

// loadSlotsBatch fetches already-committed ops for (project, jdev) matching seqs
// in bounded IN (...) chunks so idempotent replays avoid N+1 SQL roundtrips.
func (s *OpStore) loadSlotsBatch(ctx context.Context, qr opQuerier, project, jdev string, seqs []int64) (map[int64]journal.Op, error) {
	out := make(map[int64]journal.Op, len(seqs))
	for start := 0; start < len(seqs); start += commitSlotBatchSize {
		end := min(start+commitSlotBatchSize, len(seqs))
		chunk := seqs[start:end]
		var b strings.Builder
		b.WriteString(`SELECT device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
			FROM journal_ops WHERE project = ? AND journal_dev = ? AND dev_seq IN (`)
		args := make([]any, 0, 2+len(chunk))
		args = append(args, project, jdev)
		for i, sq := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, sq)
		}
		b.WriteByte(')')
		rows, err := qr.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			op, serr := scanJournalOp(rows)
			if serr != nil {
				rows.Close()
				return nil, serr
			}
			out[op.Seq] = op
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// precheckCommitSlots validates immutable already-committed slots on the read
// pool before acquiring project_seq FOR UPDATE, eliminating write-lock convoys
// on large legacy full-journal replays.
func (s *OpStore) precheckCommitSlots(ctx context.Context, project, jdev string, uniqueOps []journal.Op, batchSeen map[int64]journal.Op, keepExisting bool) (matched map[int64]bool, truncated bool, err error) {
	matched = make(map[int64]bool, len(uniqueOps))
	if keepExisting {
		const pageSize = 5000
		cursor := int64(-1)
		for {
			rows, qerr := s.r.QueryContext(ctx, s.q(`SELECT device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
				FROM journal_ops WHERE project = ? AND journal_dev = ? AND dev_seq > ?
				ORDER BY dev_seq ASC LIMIT ?`), project, jdev, cursor, pageSize)
			if qerr != nil {
				return nil, false, qerr
			}
			count := 0
			for rows.Next() {
				op, serr := scanJournalOp(rows)
				if serr != nil {
					rows.Close()
					return nil, false, serr
				}
				count++
				cursor = op.Seq
				bop, ok := batchSeen[op.Seq]
				if !ok {
					rows.Close()
					return nil, true, nil
				}
				if !sameReplayOp(op, bop) {
					rows.Close()
					return nil, false, &redefinesOpError{seq: op.Seq}
				}
				matched[op.Seq] = true
			}
			if rerr := rows.Err(); rerr != nil {
				rows.Close()
				return nil, false, rerr
			}
			rows.Close()
			if count < pageSize {
				break
			}
		}
		return matched, false, nil
	}

	seqs := make([]int64, len(uniqueOps))
	for i, op := range uniqueOps {
		seqs[i] = op.Seq
	}
	existing, err := s.loadSlotsBatch(ctx, s.r, project, jdev, seqs)
	if err != nil {
		return nil, false, err
	}
	for sq, ex := range existing {
		if !sameReplayOp(ex, batchSeen[sq]) {
			return nil, false, &redefinesOpError{seq: sq}
		}
		matched[sq] = true
	}
	return matched, false, nil
}

func (s *OpStore) stampOpsTx(ctx context.Context, tx *sql.Tx, project string, id Identity, curMaxLamport int64, ops []journal.Op) error {
	var mySeq int64
	err := tx.QueryRowContext(ctx, s.q(`SELECT COALESCE(MAX(dev_seq), 0) FROM journal_ops WHERE project = ? AND journal_dev = ?`), project, id.ID).Scan(&mySeq)
	if err != nil {
		return err
	}
	if mySeq > math.MaxInt64-int64(len(ops)) {
		return fmt.Errorf("hub device seq exhausted (%d)", mySeq)
	}
	now := time.Now().UTC()
	lam := curMaxLamport
	for i := range ops {
		if lam >= journal.MaxValidLamport {
			return fmt.Errorf("hub lamport clock exhausted (%d)", lam)
		}
		lam++
		mySeq++
		ops[i].Seq = mySeq
		ops[i].Lamport = lam
		ops[i].Time = now
		ops[i].Device = id.ID
		ops[i].DeviceName = id.Name
		if ops[i].Author == "" {
			ops[i].Author = id.Author
		}
	}
	return nil
}

func (s *OpStore) checkBaseTx(ctx context.Context, tx *sql.Tx, project string, cb *commitBase) error {
	checkOne := func(b commitBase) error {
		var blob, link string
		var deleted int
		err := tx.QueryRowContext(ctx, s.q(`SELECT blob, link, deleted FROM project_files WHERE project = ? AND path = ?`), project, sqlPathKey(b.path)).Scan(&blob, &link, &deleted)
		exists := err == nil && deleted == 0
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		head := ""
		if exists {
			if link != "" {
				head = link
			} else {
				head = blob
			}
		}
		if b.mustBeAbsent {
			if !exists {
				return nil
			}
			if (b.blob != "" && blob == b.blob) || (b.writeLink != "" && link == b.writeLink) {
				return nil
			}
			return &staleWriteError{head: head}
		}
		if !exists {
			if b.mustExist || b.sha != "" || b.link != "" {
				return &staleWriteError{head: ""}
			}
			return nil
		}
		if (b.writeLink != "" && link == b.writeLink) || (b.blob != "" && blob == b.blob && link == "") {
			return nil
		}
		if b.link != "" {
			if link != b.link {
				return &staleWriteError{head: head}
			}
			return nil
		}
		if b.sha != "" && blob != b.sha {
			return &staleWriteError{head: head}
		}
		return nil
	}
	if err := checkOne(*cb); err != nil {
		return err
	}
	for _, extra := range cb.extra {
		if err := checkOne(extra); err != nil {
			return err
		}
	}
	return nil
}

type opPathAccum struct {
	fi        FileInfo
	win       []byte
	hasFile   bool
	tomb      winOp
	tombOp    journal.Op
	hasTomb   bool
	liveBlob  string
	hasLive   bool
	everBlob  bool
	hasNonMat bool
	nonMatWin []byte
	prevBlob  string
	exists    bool
}

func (st *opPathAccum) step(op journal.Op, win []byte) (hk uint8, prev string, half *moveHalfRow) {
	if op.Kind != journal.KindDelete || st.exists {
		prev = st.prevBlob
	}
	if op.Kind != journal.KindDelete {
		st.prevBlob = op.Blob
	}
	switch {
	case op.Kind == journal.KindDelete:
		hk = histKindDelete
		st.exists = false
	case st.exists:
		hk = histKindEdit
	default:
		hk = histKindAdd
		st.exists = true
	}

	t := op.Time.UTC()
	switch op.Kind {
	case journal.KindPut:
		if op.Link != "" || isBlobSHA(op.Blob) {
			if !st.hasTomb || st.tomb.less(op) {
				st.fi = opStoreFileInfoFromOp(op)
				st.win = win
				st.hasFile = true
			}
		} else {
			if !st.hasNonMat || bytes.Compare(st.nonMatWin, win) < 0 {
				st.nonMatWin = win
				st.hasNonMat = true
			}
		}
		if isBlobSHA(op.Blob) {
			if !st.everBlob {
				st.everBlob = true
				half = &moveHalfRow{
					kind: "C", path: op.Path, blob: op.Blob, dev: op.Device, ts: t,
				}
			}
			st.liveBlob = op.Blob
			st.hasLive = true
		}
	case journal.KindDelete:
		w := winOpOf(op)
		if !st.hasTomb || st.tomb.less(op) {
			st.tomb = w
			st.tombOp = op
			st.hasTomb = true
			if !st.hasFile {
				st.win = win
			}
		}
		if st.hasFile && journal.Less(st.fi.winOp(op.Path), op) {
			st.hasFile = false
			st.win = win
		}
		if st.hasLive {
			st.hasLive = false
			half = &moveHalfRow{
				kind: "D", path: op.Path, blob: st.liveBlob, dev: op.Device, ts: t,
			}
		}
	}
	return hk, prev, half
}

func (st *opPathAccum) projectFileRow() (FileInfo, int) {
	if st.hasFile {
		return st.fi, 0
	}
	t := st.tombOp
	return FileInfo{
		Time: t.Time.UTC(), User: t.User, UserName: t.UserName,
		Author: t.Author, Device: t.DeviceName, DeviceID: t.Device,
		Lamport: t.Lamport, Seq: t.Seq,
	}, 1
}

// refoldPathsTx updates project_files, hist_kind/hist_prev, project_move_halves,
// and data_dirty strictly for the distinct paths touched in this transaction.
// Every path's ops are ordered by `win ASC` (exact journal.Less total order),
// guaranteeing bit-for-bit parity with journal.Replay and foldParsedJournals even
// under out-of-order offline pushes.
type preHistEntry struct {
	kind uint8
	prev string
}

type existingPFMeta struct {
	win      []byte
	blob     string
	link     string
	deleted  int
	everBlob bool
	opUnix   int64
	opNsec   int32
}

type refoldPlan struct {
	pathList       []string
	existing       map[string]existingPFMeta
	preHist        map[int64]preHistEntry
	fastFileInfo   map[string]FileInfo
	fastWin        map[string][]byte
	fastMoveHalves []moveHalfRow
	fallbackPaths  []string
}

func (s *OpStore) loadProjectFilesMetaTx(ctx context.Context, tx *sql.Tx, project string, pathList []string) (map[string]existingPFMeta, error) {
	out := make(map[string]existingPFMeta, len(pathList))
	const batchSize = 250
	for start := 0; start < len(pathList); start += batchSize {
		end := min(start+batchSize, len(pathList))
		chunk := pathList[start:end]
		var b strings.Builder
		b.WriteString(`SELECT path, win, blob, link, deleted, ever_blob, op_time FROM project_files WHERE project = ? AND path IN (`)
		args := make([]any, 0, 1+len(chunk))
		args = append(args, project)
		for i, p := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, sqlPathKey(p))
		}
		b.WriteByte(')')
		rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var pKey, blob, link, opTime string
			var win []byte
			var deleted, everBlob int
			if err := rows.Scan(&pKey, &win, &blob, &link, &deleted, &everBlob, &opTime); err != nil {
				rows.Close()
				return nil, err
			}
			var u int64
			var ns int32
			if opTime != "" {
				if ts, perr := time.Parse(time.RFC3339Nano, opTime); perr == nil {
					u, ns = opUnixNsec(ts)
				}
			}
			out[decodeSQLPathKey(pKey)] = existingPFMeta{
				win:      append([]byte(nil), win...),
				blob:     blob,
				link:     link,
				deleted:  deleted,
				everBlob: everBlob != 0,
				opUnix:   u,
				opNsec:   ns,
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// planIncrementalRefoldTx determines which touched paths can fold strictly from their
// current project_files snapshot (new regular-blob puts or strictly monotonic win
// overwrites of an existing live regular file) vs paths that require a full
// journal_ops replay (deletes, re-adds after delete, symlinks, out-of-order ops).
func (s *OpStore) planIncrementalRefoldTx(ctx context.Context, tx *sql.Tx, project string, paths map[string]struct{}, opsByPath map[string][]journal.Op) (refoldPlan, error) {
	pathList := make([]string, 0, len(paths))
	for p := range paths {
		pathList = append(pathList, p)
	}
	sort.Strings(pathList)

	plan := refoldPlan{
		pathList:     pathList,
		preHist:      make(map[int64]preHistEntry),
		fastFileInfo: make(map[string]FileInfo),
		fastWin:      make(map[string][]byte),
	}
	if len(pathList) == 0 {
		return plan, nil
	}

	existingMap, err := s.loadProjectFilesMetaTx(ctx, tx, project, pathList)
	if err != nil {
		return plan, err
	}
	plan.existing = existingMap

	for _, p := range pathList {
		pOps := opsByPath[p]
		if len(pOps) == 0 {
			plan.fallbackPaths = append(plan.fallbackPaths, p)
			continue
		}
		type winOpEntry struct {
			op  journal.Op
			win []byte
		}
		wrapped := make([]winOpEntry, len(pOps))
		allRegularPut := true
		for i, op := range pOps {
			if op.Kind != journal.KindPut || op.Link != "" || !isBlobSHA(op.Blob) {
				allRegularPut = false
				break
			}
			wrapped[i] = winOpEntry{op: op, win: winKey(op)}
		}
		if !allRegularPut {
			plan.fallbackPaths = append(plan.fallbackPaths, p)
			continue
		}
		if len(wrapped) > 1 {
			sort.Slice(wrapped, func(i, j int) bool {
				return bytes.Compare(wrapped[i].win, wrapped[j].win) < 0
			})
		}

		ex, hasEx := existingMap[p]
		if hasEx {
			// Must match opPathAccum invariant: existing must be a live regular blob
			// (deleted == 0, link == "", isBlobSHA(blob), everBlob == true) and every new
			// op must sort strictly after existing.win. Deletes or re-adds after delete
			// fall back to full replay so hist_prev preserves pre-delete blob lineage.
			if ex.deleted != 0 || ex.link != "" || !isBlobSHA(ex.blob) || !ex.everBlob || bytes.Compare(wrapped[0].win, ex.win) <= 0 {
				plan.fallbackPaths = append(plan.fallbackPaths, p)
				continue
			}
			prev := ex.blob
			for _, wop := range wrapped {
				plan.preHist[wop.op.Seq] = preHistEntry{kind: histKindEdit, prev: prev}
				prev = wop.op.Blob
			}
			last := wrapped[len(wrapped)-1]
			plan.fastFileInfo[p] = opStoreFileInfoFromOp(last.op)
			plan.fastWin[p] = last.win
			continue
		}

		// Brand-new path with only live regular puts.
		prev := ""
		for i, wop := range wrapped {
			hk := histKindEdit
			if i == 0 {
				hk = histKindAdd
				plan.fastMoveHalves = append(plan.fastMoveHalves, moveHalfRow{
					kind: "C", path: p, blob: wop.op.Blob, dev: wop.op.Device, ts: wop.op.Time.UTC(),
				})
			}
			plan.preHist[wop.op.Seq] = preHistEntry{kind: hk, prev: prev}
			prev = wop.op.Blob
		}
		last := wrapped[len(wrapped)-1]
		plan.fastFileInfo[p] = opStoreFileInfoFromOp(last.op)
		plan.fastWin[p] = last.win
	}
	return plan, nil
}

// finishRefoldPathsTx runs full history replay only for fallbackPaths, then persists
// project_files, project_move_halves, hist_kind/hist_prev updates, and data_dirty
// in batched SQL statements.
func (s *OpStore) finishRefoldPathsTx(ctx context.Context, tx *sql.Tx, project string, plan refoldPlan, rev int64) (map[string]FileInfo, error) {
	out := make(map[string]FileInfo, len(plan.pathList))
	nowStr := dataTime(time.Now())

	var pfRows [][]any
	var moveDeleteKeys []string
	var moveInsertRows [][]any
	var dirtyRows [][]any
	type histUpd struct {
		seq  int64
		kind uint8
		prev string
	}
	var histUpds []histUpd

	for p, info := range plan.fastFileInfo {
		out[p] = info
		pKey := sqlPathKey(p)
		opTimeStr := ""
		if !info.Time.IsZero() {
			opTimeStr = info.Time.UTC().Format(time.RFC3339Nano)
		}
		u, ns := opUnixNsec(info.Time)
		pfRows = append(pfRows, []any{
			project, pKey, plan.fastWin[p], info.Blob, info.Size, int64(info.Mode), info.Link,
			opTimeStr, info.User, info.UserName, info.Author, info.Device, info.DeviceID,
			info.Lamport, info.Seq, 0, 1, pathFold(p),
			parentDir(p), baseFold(p), u, ns,
		})
	}
	for _, h := range plan.fastMoveHalves {
		moveInsertRows = append(moveInsertRows, []any{
			project, h.kind, sqlPathKey(h.path), h.blob, h.dev, h.ts.Unix(), int32(h.ts.Nanosecond()), h.ts.Format(time.RFC3339Nano),
		})
	}
	for _, p := range plan.pathList {
		if dataExt(p) {
			dirtyRows = append(dirtyRows, []any{project, sqlPathKey(p), rev, nowStr})
		}
	}

	for _, p := range plan.fallbackPaths {
		pUTF8, _ := encodeOpPath(p)
		rows, err := tx.QueryContext(ctx, s.q(`SELECT server_seq, journal_dev, device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw, win, hist_kind, hist_prev
			FROM journal_ops WHERE project = ? AND path = ? ORDER BY win ASC`), project, pUTF8)
		if err != nil {
			return nil, err
		}
		var all []opRow
		for rows.Next() {
			var r opRow
			var opTime, mtime, pathRaw string
			var mode, hk int64
			if err := rows.Scan(
				&r.serverSeq, &r.journalDev, &r.op.Device, &r.op.Seq, &r.op.Lamport, &opTime,
				&r.op.Kind, &r.op.Path, &r.op.Blob, &r.op.Base, &r.op.Size, &mode, &r.op.Link,
				&r.op.User, &r.op.UserName, &r.op.Author, &r.op.Note, &r.op.Session, &r.op.DeviceName,
				&mtime, &pathRaw, &r.win, &hk, &r.histPrev,
			); err != nil {
				rows.Close()
				return nil, err
			}
			r.op.Path = decodeOpPath(r.op.Path, pathRaw)
			if r.op.Path != p {
				continue
			}
			r.op.Mode = uint32(mode)
			r.op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
			if mtime != "" {
				r.op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
			}
			r.histKind = uint8(hk)
			all = append(all, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		var st opPathAccum
		for i := range all {
			r := &all[i]
			newKind, newPrev, half := st.step(r.op, r.win)
			if half != nil {
				moveInsertRows = append(moveInsertRows, []any{
					project, half.kind, sqlPathKey(half.path), half.blob, half.dev,
					half.ts.Unix(), int32(half.ts.Nanosecond()), half.ts.Format(time.RFC3339Nano),
				})
			}
			if newKind != r.histKind || newPrev != r.histPrev {
				histUpds = append(histUpds, histUpd{seq: r.serverSeq, kind: newKind, prev: newPrev})
			}
		}

		pKey := sqlPathKey(p)
		useInfo, deletedFlag := st.projectFileRow()
		if st.hasFile {
			out[p] = useInfo
		}
		pfWin := st.win
		if len(pfWin) == 0 && st.hasNonMat {
			pfWin = st.nonMatWin
		}
		if len(pfWin) > 0 {
			opTimeStr := ""
			if !useInfo.Time.IsZero() {
				opTimeStr = useInfo.Time.UTC().Format(time.RFC3339Nano)
			}
			u, ns := opUnixNsec(useInfo.Time)
			pfRows = append(pfRows, []any{
				project, pKey, pfWin, useInfo.Blob, useInfo.Size, int64(useInfo.Mode), useInfo.Link,
				opTimeStr, useInfo.User, useInfo.UserName, useInfo.Author, useInfo.Device, useInfo.DeviceID,
				useInfo.Lamport, useInfo.Seq, deletedFlag, b2i(st.everBlob && !st.hasNonMat), pathFold(p),
				parentDir(p), baseFold(p), u, ns,
			})
		}
		moveDeleteKeys = append(moveDeleteKeys, pKey)
	}

	// Batch hist_kind/hist_prev corrections from fallback paths.
	const histBatch = 500
	for start := 0; start < len(histUpds); start += histBatch {
		end := min(start+histBatch, len(histUpds))
		chunk := histUpds[start:end]
		if s.d == dialectPostgres {
			var b strings.Builder
			b.WriteString(`UPDATE journal_ops AS j SET hist_kind = v.k, hist_prev = v.p FROM (VALUES `)
			args := make([]any, 0, 1+3*len(chunk))
			args = append(args, project)
			for i, u := range chunk {
				if i > 0 {
					b.WriteByte(',')
				}
				base := 2 + i*3
				fmt.Fprintf(&b, `($%d::bigint,$%d::integer,$%d::text)`, base, base+1, base+2)
				args = append(args, u.seq, int(u.kind), u.prev)
			}
			b.WriteString(`) AS v(seq, k, p) WHERE j.project = $1 AND j.server_seq = v.seq`)
			if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
				return nil, err
			}
		} else {
			var b strings.Builder
			args := make([]any, 0, 1+5*len(chunk))
			b.WriteString(`UPDATE journal_ops SET hist_kind = CASE server_seq`)
			for _, u := range chunk {
				b.WriteString(` WHEN ? THEN ?`)
				args = append(args, u.seq, int(u.kind))
			}
			b.WriteString(` END, hist_prev = CASE server_seq`)
			for _, u := range chunk {
				b.WriteString(` WHEN ? THEN ?`)
				args = append(args, u.seq, u.prev)
			}
			b.WriteString(` END WHERE project = ? AND server_seq IN (`)
			args = append(args, project)
			for i, u := range chunk {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, u.seq)
			}
			b.WriteByte(')')
			if _, err := tx.ExecContext(ctx, b.String(), args...); err != nil {
				return nil, err
			}
		}
	}

	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO project_files (project, path, win, blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq, deleted, ever_blob, path_fold, parent_dir, base_fold, op_unix, op_nsec) VALUES `,
		`(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		` ON CONFLICT (project, path) DO UPDATE SET
			win=excluded.win, blob=excluded.blob, size=excluded.size, mode=excluded.mode, link=excluded.link,
			op_time=excluded.op_time, user_email=excluded.user_email, user_name=excluded.user_name,
			author=excluded.author, device=excluded.device, device_id=excluded.device_id,
			lamport=excluded.lamport, dev_seq=excluded.dev_seq, deleted=excluded.deleted, ever_blob=excluded.ever_blob,
			path_fold=excluded.path_fold, parent_dir=excluded.parent_dir, base_fold=excluded.base_fold,
			op_unix=excluded.op_unix, op_nsec=excluded.op_nsec`,
		250, pfRows,
	); err != nil {
		return nil, fmt.Errorf("upsert project_files: %w", err)
	}

	for start := 0; start < len(moveDeleteKeys); start += 500 {
		end := min(start+500, len(moveDeleteKeys))
		chunk := moveDeleteKeys[start:end]
		var b strings.Builder
		b.WriteString(`DELETE FROM project_move_halves WHERE project = ? AND path IN (`)
		args := make([]any, 0, 1+len(chunk))
		args = append(args, project)
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, k)
		}
		b.WriteByte(')')
		if _, err := tx.ExecContext(ctx, s.q(b.String()), args...); err != nil {
			return nil, err
		}
	}

	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO project_move_halves (project, half_kind, path, blob, dev, op_unix, op_nsec, op_time) VALUES `,
		`(?,?,?,?,?,?,?,?)`,
		` ON CONFLICT DO NOTHING`,
		500, moveInsertRows,
	); err != nil {
		return nil, fmt.Errorf("insert move halves: %w", err)
	}

	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO data_dirty (project, path, gen, queued_at) VALUES `,
		`(?,?,?,?)`,
		` ON CONFLICT (project, path) DO UPDATE SET gen=excluded.gen, queued_at=excluded.queued_at`,
		250, dirtyRows,
	); err != nil {
		return nil, err
	}

	return out, nil
}

func opStoreFileInfoFromOp(op journal.Op) FileInfo {
	return FileInfo{
		Blob: op.Blob, Size: op.Size, Time: op.Time, Link: op.Link,
		User: op.User, UserName: op.UserName, Author: op.Author,
		Device: op.DeviceName, Lamport: op.Lamport, Seq: op.Seq,
		DeviceID: op.Device, Mode: op.Mode,
	}
}

func dataExt(p string) bool {
	i := strings.LastIndexByte(p, '.')
	if i < 0 {
		return false
	}
	ext := strings.ToLower(p[i+1:])
	return ext == "json" || ext == "md"
}

type moveHalfRow struct {
	kind, path, blob, dev string
	ts                    time.Time
}

// EnsureBackfilled imports existing journal/*.jsonl objects from backend once
// into OpStore when the project has not yet been backfilled. Concurrent callers
// share one in-flight backfill per project, and the leader's DB work runs under
// a bounded store-scoped context so a single caller disconnecting does not
// abort an active project backfill.
func (s *OpStore) EnsureBackfilled(ctx context.Context, project string, be remote.Backend) error {
	if s == nil || be == nil || project == "" {
		return nil
	}
	if _, ok := s.backfilled.Load(project); ok {
		return nil
	}
	var bf int
	if err := s.r.QueryRowContext(ctx, s.q(`SELECT backfilled FROM project_seq WHERE project = ?`), project).Scan(&bf); err == nil && bf == 1 {
		s.backfilled.Store(project, true)
		return nil
	}

	s.backfillMu.Lock()
	if _, ok := s.backfilled.Load(project); ok {
		s.backfillMu.Unlock()
		return nil
	}
	if s.backfillFlight == nil {
		s.backfillFlight = make(map[string]*backfillCall)
	}
	call, running := s.backfillFlight[project]
	if !running {
		call = &backfillCall{done: make(chan struct{})}
		s.backfillFlight[project] = call
		base := s.bfBaseCtx
		if base == nil {
			base = context.WithoutCancel(ctx)
		}
		s.bfWG.Add(1)
		go func(c *backfillCall) {
			defer s.bfWG.Done()
			defer func() {
				s.backfillMu.Lock()
				if c.err == nil {
					s.backfilled.Store(project, true)
				}
				delete(s.backfillFlight, project)
				s.backfillMu.Unlock()
				close(c.done)
			}()
			bfCtx, cancel := context.WithTimeout(base, 10*time.Minute)
			defer cancel()
			_, c.err = s.BackfillFromBackend(bfCtx, project, be)
		}(call)
	}
	s.backfillMu.Unlock()

	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// BackfillStats reports what one idempotent backfill imported.
type BackfillStats struct {
	Journals int
	Ops      int
	Files    int
	Skipped  int
}

func (s *OpStore) execBatchInsert(ctx context.Context, tx *sql.Tx, prefix, tuple, suffix string, batchRows int, rows [][]any) error {
	if len(rows) == 0 {
		return nil
	}
	if batchRows <= 0 {
		batchRows = 250
	}
	buildQuery := func(n int) string {
		var b strings.Builder
		b.Grow(len(prefix) + n*(len(tuple)+1) + len(suffix))
		b.WriteString(prefix)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(tuple)
		}
		b.WriteString(suffix)
		return s.q(b.String())
	}
	var fullStmt *sql.Stmt
	defer func() {
		if fullStmt != nil {
			_ = fullStmt.Close()
		}
	}()
	for i := 0; i < len(rows); i += batchRows {
		end := min(i+batchRows, len(rows))
		chunk := rows[i:end]
		args := make([]any, 0, len(chunk)*len(chunk[0]))
		for _, r := range chunk {
			args = append(args, r...)
		}
		if len(chunk) == batchRows {
			if fullStmt == nil {
				var err error
				fullStmt, err = tx.PrepareContext(ctx, buildQuery(batchRows))
				if err != nil {
					return err
				}
			}
			if _, err := fullStmt.ExecContext(ctx, args...); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, buildQuery(len(chunk)), args...); err != nil {
				return err
			}
		}
	}
	return nil
}

// BackfillFromBackend reads all journal/*.jsonl objects in be and populates the
// OpStore if not already backfilled.
func (s *OpStore) BackfillFromBackend(ctx context.Context, project string, be remote.Backend) (BackfillStats, error) {
	var stats BackfillStats
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return stats, err
	}
	defer tx.Rollback()

	curSeq, curRev, curMaxLam, already, curBucketsSeq, curDirsSeq, err := s.lockProjectSeqWithDirsTx(ctx, tx, project)
	if err != nil {
		return stats, err
	}
	if already {
		return stats, tx.Commit()
	}
	bucketsInSync := curSeq == 0 && curBucketsSeq == 0
	dirsInSync := curSeq == 0 && curDirsSeq == 0

	objs, err := be.List(ctx, "journal/")
	if err != nil {
		return stats, err
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })

	type srcOps struct {
		jdev string
		ops  []journal.Op
	}
	var all []srcOps
	for _, o := range objs {
		name, ok := strings.CutPrefix(o.Key, "journal/")
		if !ok || !strings.HasSuffix(name, ".jsonl") || strings.Contains(name, "/") {
			continue
		}
		jdev := strings.TrimSuffix(name, ".jsonl")
		if jdev == "" {
			continue
		}
		rc, err := be.Get(ctx, o.Key)
		if err != nil {
			return stats, err
		}
		raw, rerr := io.ReadAll(rc)
		rc.Close()
		if rerr != nil {
			return stats, rerr
		}
		ops, _ := journal.Parse(raw)
		if len(ops) == 0 {
			continue
		}
		stats.Journals++
		all = append(all, srcOps{jdev: jdev, ops: ops})
	}
	if len(all) == 0 {
		if _, err := tx.ExecContext(ctx, s.q(`UPDATE project_seq SET backfilled = 1 WHERE project = ?`), project); err != nil {
			return stats, err
		}
		return stats, tx.Commit()
	}

	// Deduplicate per device by Seq ASC, compute canonical JSONL offsets/hashes,
	// then sort globally by journal.Less matching foldParsedJournals + buildHistIndex identically.
	type flatOp struct {
		jdev      string
		op        journal.Op
		win       []byte
		endOff    int64
		prefixSHA string
	}
	total := 0
	for _, src := range all {
		total += len(src.ops)
	}
	flat := make([]flatOp, 0, total)
	headRows := make([][]any, 0, len(all))
	nowUpdated := time.Now().UTC().Format(time.RFC3339Nano)
	for _, src := range all {
		seenSeq := make(map[int64]bool, len(src.ops))
		deduped := make([]journal.Op, 0, len(src.ops))
		for _, op := range src.ops {
			if seenSeq[op.Seq] {
				continue
			}
			seenSeq[op.Seq] = true
			if err := validateOpText(op); err != nil {
				// Sanitize legacy invalid UTF-8 / NUL if present so historical journals never fail backfill.
				op = sanitizeOpText(op)
			}
			deduped = append(deduped, op)
		}
		sort.SliceStable(deduped, func(i, j int) bool {
			return deduped[i].Seq < deduped[j].Seq
		})
		h := sha256.New()
		var off, maxSeq int64
		for _, op := range deduped {
			endOff, phex, aerr := advanceDevHash(h, &off, op)
			if aerr != nil {
				return stats, aerr
			}
			if op.Seq > maxSeq {
				maxSeq = op.Seq
			}
			flat = append(flat, flatOp{
				jdev:      src.jdev,
				op:        op,
				win:       winKey(op),
				endOff:    endOff,
				prefixSHA: phex,
			})
		}
		stBytes, hexSum, serr := saveDevHashState(h)
		if serr != nil {
			return stats, serr
		}
		headRows = append(headRows, []any{project, src.jdev, maxSeq, off, stBytes, hexSum, nowUpdated})
	}
	sort.SliceStable(flat, func(i, j int) bool {
		return journal.Less(flat[i].op, flat[j].op)
	})

	acc := make(map[string]*opPathAccum, len(flat)/4+1)
	var halves []moveHalfRow
	opRows := make([][]any, 0, len(flat))

	nextSeq := curSeq
	var bucketAcc map[historyBucketKey][2]int64
	if bucketsInSync && len(flat) > 0 {
		bucketAcc = make(map[historyBucketKey][2]int64, min(len(flat), 32))
	}
	nextMaxLam := curMaxLam
	for i := range flat {
		it := &flat[i]
		op := it.op
		if op.Lamport > nextMaxLam {
			nextMaxLam = op.Lamport
		}
		st := acc[op.Path]
		if st == nil {
			st = &opPathAccum{}
			acc[op.Path] = st
		}
		hk, prev, half := st.step(op, it.win)
		if half != nil {
			halves = append(halves, *half)
		}

		nextSeq++
		t := op.Time.UTC()
		if bucketAcc != nil {
			k := historyBucketKey{bucket: floorBucket900(t.Unix()), dev: it.jdev}
			c := bucketAcc[k]
			c[0]++
			if op.Session != "" {
				c[1]++
			}
			bucketAcc[k] = c
		}
		mtime := ""
		if !op.Mtime.IsZero() {
			mtime = op.Mtime.UTC().Format(time.RFC3339Nano)
		}
		pathUTF8, pathRaw := encodeOpPath(op.Path)
		opRows = append(opRows, []any{
			project, nextSeq, it.jdev, op.Device, op.Seq, op.Lamport,
			t.Format(time.RFC3339Nano), t.Unix(), int32(t.Nanosecond()),
			op.Kind, pathUTF8, op.Blob, op.Base, op.Size, int64(op.Mode), op.Link,
			op.User, op.UserName, op.Author, op.Note, op.Session, op.DeviceName,
			mtime, pathRaw, it.win, int(hk), prev, it.endOff, it.prefixSHA,
		})
		stats.Ops++
	}

	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO journal_ops (
			project, server_seq, journal_dev, device, dev_seq, lamport, op_time, op_unix, op_nsec,
			kind, path, blob, base, size, mode, link, user_email, user_name, author,
			note, session, device_name, mtime, path_raw, win, hist_kind, hist_prev,
			end_offset, prefix_sha
		) VALUES `,
		`(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		` ON CONFLICT (project, journal_dev, dev_seq) DO NOTHING`,
		500, opRows,
	); err != nil {
		return stats, fmt.Errorf("backfill insert ops: %w", err)
	}
	if len(bucketAcc) > 0 {
		if err := s.upsertHistoryBucketsTx(ctx, tx, project, bucketAcc); err != nil {
			return stats, fmt.Errorf("backfill insert history buckets: %w", err)
		}
	}

	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO journal_dev_heads (
			project, journal_dev, max_dev_seq, total_bytes, sha_state, sha_hex, updated_at
		) VALUES `,
		`(?,?,?,?,?,?,?)`,
		` ON CONFLICT (project, journal_dev) DO UPDATE SET
			max_dev_seq=excluded.max_dev_seq, total_bytes=excluded.total_bytes,
			sha_state=excluded.sha_state, sha_hex=excluded.sha_hex, updated_at=excluded.updated_at`,
		250, headRows,
	); err != nil {
		return stats, fmt.Errorf("backfill insert heads: %w", err)
	}

	nowStr := dataTime(time.Now())
	accPaths := make([]string, 0, len(acc))
	for p := range acc {
		accPaths = append(accPaths, p)
	}
	sort.Strings(accPaths)
	fileRows := make([][]any, 0, len(accPaths))
	dirtyRows := make([][]any, 0, len(accPaths))
	seenKeys := make(map[string]bool, len(accPaths))
	for _, p := range accPaths {
		st := acc[p]
		pKey := sqlPathKey(p)
		if seenKeys[pKey] {
			continue
		}
		seenKeys[pKey] = true
		useInfo, deletedFlag := st.projectFileRow()
		if st.hasFile {
			stats.Files++
		}
		pfWin := st.win
		if len(pfWin) == 0 && st.hasNonMat {
			pfWin = st.nonMatWin
		}
		if len(pfWin) > 0 {
			opTimeStr := ""
			if !useInfo.Time.IsZero() {
				opTimeStr = useInfo.Time.UTC().Format(time.RFC3339Nano)
			}
			u, ns := opUnixNsec(useInfo.Time)
			fileRows = append(fileRows, []any{
				project, pKey, pfWin, useInfo.Blob, useInfo.Size, int64(useInfo.Mode), useInfo.Link,
				opTimeStr, useInfo.User, useInfo.UserName, useInfo.Author, useInfo.Device, useInfo.DeviceID,
				useInfo.Lamport, useInfo.Seq, deletedFlag, b2i(st.everBlob && !st.hasNonMat), pathFold(p),
				parentDir(p), baseFold(p), u, ns,
			})
		}
		if dataExt(p) {
			dirtyRows = append(dirtyRows, []any{project, pKey, curRev + 1, nowStr})
		}
	}

	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO project_files (
			project, path, win, blob, size, mode, link, op_time, user_email, user_name, author,
			device, device_id, lamport, dev_seq, deleted, ever_blob, path_fold,
			parent_dir, base_fold, op_unix, op_nsec
		) VALUES `,
		`(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		` ON CONFLICT (project, path) DO UPDATE SET
			win=excluded.win, blob=excluded.blob, size=excluded.size, mode=excluded.mode, link=excluded.link,
			op_time=excluded.op_time, user_email=excluded.user_email, user_name=excluded.user_name,
			author=excluded.author, device=excluded.device, device_id=excluded.device_id,
			lamport=excluded.lamport, dev_seq=excluded.dev_seq, deleted=excluded.deleted, ever_blob=excluded.ever_blob,
			path_fold=excluded.path_fold, parent_dir=excluded.parent_dir, base_fold=excluded.base_fold,
			op_unix=excluded.op_unix, op_nsec=excluded.op_nsec
		WHERE project_files.win < excluded.win`,
		250, fileRows,
	); err != nil {
		return stats, fmt.Errorf("backfill insert files: %w", err)
	}

	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO data_dirty (project, path, gen, queued_at) VALUES `,
		`(?,?,?,?)`,
		` ON CONFLICT (project, path) DO UPDATE SET gen=excluded.gen, queued_at=excluded.queued_at`,
		500, dirtyRows,
	); err != nil {
		return stats, fmt.Errorf("backfill insert dirty: %w", err)
	}

	halfRows := make([][]any, 0, len(halves))
	for _, h := range halves {
		halfRows = append(halfRows, []any{
			project, h.kind, sqlPathKey(h.path), h.blob, h.dev, h.ts.Unix(), int32(h.ts.Nanosecond()), h.ts.Format(time.RFC3339Nano),
		})
	}
	if err := s.execBatchInsert(ctx, tx,
		`INSERT INTO project_move_halves (
			project, half_kind, path, blob, dev, op_unix, op_nsec, op_time
		) VALUES `,
		`(?,?,?,?,?,?,?,?)`,
		` ON CONFLICT DO NOTHING`,
		500, halfRows,
	); err != nil {
		return stats, fmt.Errorf("backfill insert halves: %w", err)
	}

	nextBucketsSeq := int64(-1)
	if bucketsInSync {
		nextBucketsSeq = nextSeq
	}
	nextDirsSeq := int64(-1)
	if dirsInSync {
		liveFiles := make(map[string]FileInfo, stats.Files)
		for p, st := range acc {
			if st.hasFile {
				liveFiles[p] = st.fi
			}
		}
		if err := s.replaceProjectDirsTx(ctx, tx, project, buildProjectDirRows(liveFiles)); err != nil {
			return stats, fmt.Errorf("backfill insert dirs: %w", err)
		}
		nextDirsSeq = nextSeq
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE project_seq SET seq = ?, rev = ?, max_lamport = ?, backfilled = 1, history_buckets_seq = ?, dirs_seq = ? WHERE project = ?`),
		nextSeq, curRev+1, nextMaxLam, nextBucketsSeq, nextDirsSeq, project); err != nil {
		return stats, err
	}
	if nextSeq > 0 {
		// Legacy journals are already durable in object storage; skip re-archiving them.
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO ops_archive_cursor (project, archived_seq, updated_at) VALUES (?,?,?)
			ON CONFLICT (project) DO UPDATE SET archived_seq = CASE WHEN excluded.archived_seq > ops_archive_cursor.archived_seq THEN excluded.archived_seq ELSE ops_archive_cursor.archived_seq END, updated_at = excluded.updated_at`),
			project, nextSeq, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return stats, err
		}
	}
	return stats, tx.Commit()
}

func sanitizeOpText(op journal.Op) journal.Op {
	clean := func(s string) string {
		s = strings.ReplaceAll(s, "\x00", "")
		return strings.ToValidUTF8(s, "\uFFFD")
	}
	op.Path = clean(op.Path)
	op.Note = clean(op.Note)
	op.Author = clean(op.Author)
	op.User = clean(op.User)
	op.UserName = clean(op.UserName)
	op.Session = clean(op.Session)
	op.DeviceName = clean(op.DeviceName)
	return op
}

// ProjectState returns the current (seq, rev) for O(1) ETag/304 checks.
func (s *OpStore) ProjectState(ctx context.Context, project string) (seq, rev int64, err error) {
	err = s.r.QueryRowContext(ctx, s.q(`SELECT seq, rev FROM project_seq WHERE project = ?`), project).Scan(&seq, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	return seq, rev, err
}

// EventCursor returns (seq, rev, commentRev, commentDirty) for SSE Last-Event-ID
// construction and reconnect catch-up in a single primary-key lookup.
func (s *OpStore) EventCursor(ctx context.Context, project string) (seq, rev, commentRev int64, commentDirty bool, err error) {
	var dirty int
	err = s.r.QueryRowContext(ctx, s.q(`SELECT COALESCE(p.seq, 0), COALESCE(p.rev, 0), COALESCE(p.comment_rev, 0),
		CASE WHEN EXISTS (SELECT 1 FROM comment_intents ci WHERE ci.project = ?) THEN 1 ELSE 0 END
		FROM (SELECT 1) _unused LEFT JOIN project_seq p ON p.project = ?`), project, project).Scan(&seq, &rev, &commentRev, &dirty)
	return seq, rev, commentRev, dirty != 0, err
}

// BeginCommentWrite records a per-write durable intent in comment_intents before
// writing to object storage so concurrent writes or retries never interfere.
func (s *OpStore) BeginCommentWrite(ctx context.Context, project, writeID string) error {
	if s == nil || project == "" || writeID == "" {
		return nil
	}
	_, err := s.w.ExecContext(ctx, s.q(`INSERT INTO comment_intents (project, write_id) VALUES (?, ?)
		ON CONFLICT (project, write_id) DO NOTHING`), project, writeID)
	return err
}

// CancelCommentWrite removes a specific pending write intent when storage write
// or cap enforcement aborts before completion.
func (s *OpStore) CancelCommentWrite(ctx context.Context, project, writeID string) error {
	if s == nil || project == "" || writeID == "" {
		return nil
	}
	_, err := s.w.ExecContext(ctx, s.q(`DELETE FROM comment_intents WHERE project = ? AND write_id = ?`), project, writeID)
	return err
}

// CompleteCommentWrite idempotently clears writeID's intent and advances
// project_seq.comment_rev once iff that intent was still present. Retries of an
// already-committed write see 0 deleted rows and never consume concurrent intents.
func (s *OpStore) CompleteCommentWrite(ctx context.Context, project, writeID string) (rev int64, advanced bool, err error) {
	if s == nil || project == "" || writeID == "" {
		return 0, false, nil
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, s.q(`DELETE FROM comment_intents WHERE project = ? AND write_id = ?`), project, writeID)
	if err != nil {
		return 0, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, err
	}
	if n > 0 {
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO project_seq (project, comment_rev, history_buckets_seq, dirs_seq) VALUES (?, 1, 0, 0)
			ON CONFLICT(project) DO UPDATE SET comment_rev = project_seq.comment_rev + 1`), project); err != nil {
			return 0, false, err
		}
	}
	if err := tx.QueryRowContext(ctx, s.q(`SELECT COALESCE((SELECT comment_rev FROM project_seq WHERE project = ?), 0)`), project).Scan(&rev); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return rev, n > 0, nil
}

// BumpCommentRev advances project_seq.comment_rev directly without altering
// comment_intents (used by internal helpers and tests).
func (s *OpStore) BumpCommentRev(ctx context.Context, project string) (int64, error) {
	if s == nil || project == "" {
		return 0, nil
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO project_seq (project, comment_rev, history_buckets_seq, dirs_seq) VALUES (?, 1, 0, 0)
		ON CONFLICT(project) DO UPDATE SET comment_rev = project_seq.comment_rev + 1`), project); err != nil {
		return 0, err
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, s.q(`SELECT comment_rev FROM project_seq WHERE project = ?`), project).Scan(&rev); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return rev, nil
}

// CommentDirty reports whether shared comment_intents has any un-completed
// writes for project; DB lookup errors fail-safe to true.
func (s *OpStore) CommentDirty(ctx context.Context, project string) bool {
	if s == nil || project == "" {
		return false
	}
	var dirty int
	err := s.r.QueryRowContext(ctx, s.q(`SELECT CASE WHEN EXISTS (SELECT 1 FROM comment_intents WHERE project = ?) THEN 1 ELSE 0 END`), project).Scan(&dirty)
	if err != nil {
		return true
	}
	return dirty != 0
}

// LiveFiles returns the current live file map (matching journal.Replay LWW order).
func (s *OpStore) LiveFiles(ctx context.Context, project string) (map[string]FileInfo, error) {
	return s.liveFilesWith(ctx, s.r, project)
}

func (s *OpStore) liveFilesWith(ctx context.Context, q opQuerier, project string) (map[string]FileInfo, error) {
	rows, err := q.QueryContext(ctx, s.q(`SELECT path, blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq
		FROM project_files WHERE project = ? AND deleted = 0`), project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]FileInfo{}
	for rows.Next() {
		var p, opTime string
		var fi FileInfo
		var mode int64
		if err := rows.Scan(&p, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime, &fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq); err != nil {
			return nil, err
		}
		if opTime != "" {
			fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		}
		fi.Mode = uint32(mode)
		out[decodeSQLPathKey(p)] = fi
	}
	return out, rows.Err()
}

// SnapshotDeltaResult holds a consistent (files, moves, cov) view and state watermark.
type SnapshotDeltaResult struct {
	Seq       int64
	Rev       int64
	Files     map[string]FileInfo
	Moves     moveIndex
	Cov       *seqCoverage
	Unchanged bool
	FullLoad  bool
}

const maxSnapshotDeltaOps = 2000

// beginReadSnapshotTx starts a read-only snapshot transaction (REPEATABLE READ on Postgres).
func (s *OpStore) beginReadSnapshotTx(ctx context.Context) (*sql.Tx, error) {
	txOpts := &sql.TxOptions{ReadOnly: true}
	if s.d == dialectPostgres {
		txOpts.Isolation = sql.LevelRepeatableRead
	}
	return s.r.BeginTx(ctx, txOpts)
}

// LoadSnapshotDelta advances (prevFiles, prevMoves, prevCov) from (prevSeq, prevRev)
// inside one snapshot-isolated read-only SQL transaction, falling back to a full load
// when the cache is cold, regressed, or the delta exceeds maxSnapshotDeltaOps.
func (s *OpStore) LoadSnapshotDelta(ctx context.Context, project string, prevSeq, prevRev int64, prevFiles map[string]FileInfo, prevMoves moveIndex, prevCov *seqCoverage) (SnapshotDeltaResult, error) {
	return s.LoadSnapshotDeltaWithMoves(ctx, project, prevSeq, prevRev, prevFiles, prevMoves, prevCov, true)
}

// LoadSnapshotDeltaWithMoves is LoadSnapshotDelta with optional eager loading of
// the rename moveIndex (callers that only need the file listing pass includeMoves=false
// and load moves lazily when a missing path needs rename resolution).
func (s *OpStore) LoadSnapshotDeltaWithMoves(ctx context.Context, project string, prevSeq, prevRev int64, prevFiles map[string]FileInfo, prevMoves moveIndex, prevCov *seqCoverage, includeMoves bool) (SnapshotDeltaResult, error) {
	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return SnapshotDeltaResult{}, err
	}
	defer tx.Rollback()

	var curSeq, curRev int64
	err = tx.QueryRowContext(ctx, s.q(`SELECT seq, rev FROM project_seq WHERE project = ?`), project).Scan(&curSeq, &curRev)
	if errors.Is(err, sql.ErrNoRows) {
		curSeq, curRev = 0, 0
	} else if err != nil {
		return SnapshotDeltaResult{}, err
	}

	if prevFiles != nil && (!includeMoves || prevMoves != nil) && prevCov != nil && curSeq == prevSeq && curRev == prevRev {
		_ = tx.Commit()
		var moves moveIndex
		if includeMoves {
			moves = prevMoves
		}
		return SnapshotDeltaResult{
			Seq: curSeq, Rev: curRev, Files: prevFiles, Moves: moves, Cov: prevCov, Unchanged: true,
		}, nil
	}

	fullLoad := func() (SnapshotDeltaResult, error) {
		files, err := s.liveFilesWith(ctx, tx, project)
		if err != nil {
			return SnapshotDeltaResult{}, err
		}
		var moves moveIndex
		if includeMoves {
			moves, err = s.moveIndexWith(ctx, tx, project)
			if err != nil {
				return SnapshotDeltaResult{}, err
			}
		}
		seqs, err := s.deviceSeqCoverageWith(ctx, tx, project)
		if err != nil {
			return SnapshotDeltaResult{}, err
		}
		_ = tx.Commit()
		return SnapshotDeltaResult{
			Seq: curSeq, Rev: curRev, Files: files, Moves: moves, Cov: &seqCoverage{seqs: seqs}, FullLoad: true,
		}, nil
	}

	if prevFiles == nil || (includeMoves && prevMoves == nil) || prevCov == nil || prevSeq <= 0 ||
		curSeq < prevSeq || curRev < prevRev || (curSeq == prevSeq && curRev != prevRev) ||
		curSeq-prevSeq > maxSnapshotDeltaOps {
		return fullLoad()
	}

	opRows, err := tx.QueryContext(ctx, s.q(`SELECT kind, path, path_raw, device, dev_seq, lamport, op_time, blob, link
		FROM journal_ops WHERE project = ? AND server_seq > ? AND server_seq <= ?`), project, prevSeq, curSeq)
	if err != nil {
		return SnapshotDeltaResult{}, err
	}
	touchedSet := map[string]struct{}{}
	needMoveIndex := false
	for opRows.Next() {
		var kind, rawP, pathRaw, dev, opTime, blob, link string
		var devSeq, lamport int64
		if err := opRows.Scan(&kind, &rawP, &pathRaw, &dev, &devSeq, &lamport, &opTime, &blob, &link); err != nil {
			opRows.Close()
			return SnapshotDeltaResult{}, err
		}
		p := decodeOpPath(rawP, pathRaw)
		touchedSet[p] = struct{}{}
		if includeMoves && !needMoveIndex {
			prevFI, wasLive := prevFiles[p]
			if kind != journal.KindPut || link != "" || !isBlobSHA(blob) || !wasLive || prevFI.Link != "" || !isBlobSHA(prevFI.Blob) {
				needMoveIndex = true
			} else {
				ts, _ := time.Parse(time.RFC3339Nano, opTime)
				op := journal.Op{
					Kind:    kind,
					Path:    p,
					Device:  dev,
					Seq:     devSeq,
					Lamport: lamport,
					Time:    ts,
				}
				if !journal.Less(prevFI.winOp(p), op) {
					needMoveIndex = true
				}
			}
		}
	}
	if err := opRows.Err(); err != nil {
		opRows.Close()
		return SnapshotDeltaResult{}, err
	}
	opRows.Close()

	newFiles := maps.Clone(prevFiles)
	if len(touchedSet) > 0 {
		touched := make([]string, 0, len(touchedSet))
		for p := range touchedSet {
			touched = append(touched, p)
		}
		sort.Strings(touched)
		const chunkLimit = 500
		seen := make(map[string]bool, len(touched))
		for start := 0; start < len(touched); start += chunkLimit {
			end := min(start+chunkLimit, len(touched))
			batch := touched[start:end]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT path, blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq, deleted FROM project_files WHERE project = ? AND path IN (`)
			for i, p := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, sqlPathKey(p))
			}
			b.WriteByte(')')
			pfRows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return SnapshotDeltaResult{}, err
			}
			for pfRows.Next() {
				var pKey, opTime string
				var fi FileInfo
				var mode, deleted int64
				if err := pfRows.Scan(&pKey, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime, &fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq, &deleted); err != nil {
					pfRows.Close()
					return SnapshotDeltaResult{}, err
				}
				p := decodeSQLPathKey(pKey)
				seen[p] = true
				if deleted == 0 {
					if opTime != "" {
						fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
					}
					fi.Mode = uint32(mode)
					newFiles[p] = fi
				} else {
					delete(newFiles, p)
				}
			}
			if err := pfRows.Err(); err != nil {
				pfRows.Close()
				return SnapshotDeltaResult{}, err
			}
			pfRows.Close()
		}
		for _, p := range touched {
			if !seen[p] {
				delete(newFiles, p)
			}
		}
	}

	var newMoves moveIndex
	if includeMoves {
		newMoves = prevMoves
		if needMoveIndex {
			newMoves, err = s.moveIndexWith(ctx, tx, project)
			if err != nil {
				return SnapshotDeltaResult{}, err
			}
		}
	}
	seqs, err := s.deviceSeqCoverageWith(ctx, tx, project)
	if err != nil {
		return SnapshotDeltaResult{}, err
	}
	_ = tx.Commit()
	return SnapshotDeltaResult{
		Seq:   curSeq,
		Rev:   curRev,
		Files: newFiles,
		Moves: newMoves,
		Cov:   &seqCoverage{seqs: seqs},
	}, nil
}

// LiveFile performs an O(1) lookup for one live path.
func (s *OpStore) LiveFile(ctx context.Context, project, path string) (FileInfo, bool, error) {
	var fi FileInfo
	var opTime string
	var mode int64
	err := s.r.QueryRowContext(ctx, s.q(`SELECT blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq
		FROM project_files WHERE project = ? AND path = ? AND deleted = 0`), project, sqlPathKey(path)).Scan(
		&fi.Blob, &fi.Size, &mode, &fi.Link, &opTime, &fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return FileInfo{}, false, nil
	}
	if err != nil {
		return FileInfo{}, false, err
	}
	if opTime != "" {
		fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
	}
	fi.Mode = uint32(mode)
	return fi, true, nil
}

// ExistingLivePaths returns the subset of paths currently live (deleted = 0)
// in project using chunked primary-key lookups instead of loading all files.
func (s *OpStore) ExistingLivePaths(ctx context.Context, project string, paths []string) (map[string]bool, error) {
	out := make(map[string]bool, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	keyToPaths := make(map[string][]string, len(paths))
	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		k := sqlPathKey(p)
		if _, seen := keyToPaths[k]; !seen {
			keys = append(keys, k)
		}
		keyToPaths[k] = append(keyToPaths[k], p)
	}
	const chunk = 500
	for i := 0; i < len(keys); i += chunk {
		part := keys[i:min(i+chunk, len(keys))]
		var b strings.Builder
		args := make([]any, 0, 1+len(part))
		args = append(args, project)
		b.WriteString(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path IN (`)
		for j, k := range part {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, k)
		}
		b.WriteByte(')')
		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				rows.Close()
				return nil, err
			}
			for _, p := range keyToPaths[k] {
				out[p] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// SnapshotFilesResult holds one paginated slice of live project files
// anchored to a single snapshot transaction (seq, max_lamport, own_max_seq).
type SnapshotFilesResult struct {
	Ops          []journal.Op
	NextPath     string
	HasMore      bool
	Seq          int64
	MaxLamport   int64
	OwnMaxSeq    int64
	HasOwnMaxSeq bool
}

type snapshotCursor struct {
	Phase    string `json:"ph"`
	HasAfter bool   `json:"h,omitempty"`
	After    []byte `json:"a,omitempty"`
}

const snapshotCursorKeyName = "snapshot-cursor-v1"

func snapshotCursorAAD(project string, vis pathFilter) []byte {
	tag := vis.tag
	if tag == "" && vis.on {
		tag = scopeTag(vis.project, vis.email, vis.base)
	}
	return []byte(project + "\x00" + tag + "\x00" + vis.email)
}

func (s *OpStore) loadOrInitSnapshotKey(ctx context.Context) ([]byte, error) {
	s.cursorKeyMu.Lock()
	if len(s.cursorKey) == 32 {
		k := s.cursorKey
		s.cursorKeyMu.Unlock()
		return k, nil
	}
	s.cursorKeyMu.Unlock()

	var key []byte
	err := s.r.QueryRowContext(ctx, s.q(`SELECT key_bytes FROM op_keys WHERE name = ?`), snapshotCursorKeyName).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		gen := make([]byte, 32)
		if _, rerr := rand.Read(gen); rerr != nil {
			return nil, rerr
		}
		if _, werr := s.w.ExecContext(ctx, s.q(`INSERT INTO op_keys (name, key_bytes) VALUES (?, ?) ON CONFLICT (name) DO NOTHING`), snapshotCursorKeyName, gen); werr != nil {
			return nil, werr
		}
		err = s.r.QueryRowContext(ctx, s.q(`SELECT key_bytes FROM op_keys WHERE name = ?`), snapshotCursorKeyName).Scan(&key)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("invalid snapshot cursor key length %d", len(key))
	}
	s.cursorKeyMu.Lock()
	s.cursorKey = key
	s.cursorKeyMu.Unlock()
	return key, nil
}

func (s *OpStore) sealSnapshotCursor(ctx context.Context, project string, vis pathFilter, cur snapshotCursor) (string, error) {
	key, err := s.loadOrInitSnapshotKey(ctx)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(cur)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, plain, snapshotCursorAAD(project, vis))
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (s *OpStore) unsealSnapshotCursor(ctx context.Context, project string, vis pathFilter, token string) (snapshotCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return snapshotCursor{}, errInvalidSnapshotCursor
	}
	key, err := s.loadOrInitSnapshotKey(ctx)
	if err != nil {
		return snapshotCursor{}, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return snapshotCursor{}, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return snapshotCursor{}, err
	}
	if len(raw) < gcm.NonceSize() {
		return snapshotCursor{}, errInvalidSnapshotCursor
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, snapshotCursorAAD(project, vis))
	if err != nil {
		return snapshotCursor{}, errInvalidSnapshotCursor
	}
	var cur snapshotCursor
	if err := json.Unmarshal(plain, &cur); err != nil {
		return snapshotCursor{}, errInvalidSnapshotCursor
	}
	if cur.Phase != "raw" && cur.Phase != "utf8" {
		return snapshotCursor{}, errInvalidSnapshotCursor
	}
	return cur, nil
}

func snapshotOpFromFileInfo(path string, fi FileInfo, deleted bool) journal.Op {
	kind := journal.KindPut
	if deleted {
		kind = journal.KindDelete
	}
	op := journal.Op{
		Seq:        fi.Seq,
		Lamport:    fi.Lamport,
		Time:       fi.Time,
		Device:     fi.DeviceID,
		DeviceName: fi.Device,
		Author:     fi.Author,
		User:       fi.User,
		UserName:   fi.UserName,
		Kind:       kind,
		Path:       path,
	}
	if !deleted {
		op.Blob = fi.Blob
		op.Size = fi.Size
		op.Mode = fi.Mode
		op.Link = fi.Link
	}
	return op
}

// SnapshotFiles returns one paginated slice of currently live files anchored to
// a single read-only snapshot transaction alongside project_seq (seq, max_lamport)
// and (when deviceID != "") JournalHead (own_max_seq).
func (s *OpStore) SnapshotFiles(ctx context.Context, project, deviceID, afterPath string, limit int, vis pathFilter) (SnapshotFilesResult, error) {
	if limit <= 0 || limit > 10000 {
		limit = 5000
	}
	cur := snapshotCursor{Phase: "raw"}
	if afterPath != "" {
		var err error
		cur, err = s.unsealSnapshotCursor(ctx, project, vis, afterPath)
		if err != nil {
			return SnapshotFilesResult{}, err
		}
	}

	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return SnapshotFilesResult{}, err
	}
	defer tx.Rollback()

	var res SnapshotFilesResult
	var wins [][]byte
	err = tx.QueryRowContext(ctx, s.q(`SELECT seq, max_lamport FROM project_seq WHERE project = ?`), project).Scan(&res.Seq, &res.MaxLamport)
	if errors.Is(err, sql.ErrNoRows) {
		res.Seq, res.MaxLamport = 0, 0
	} else if err != nil {
		return SnapshotFilesResult{}, err
	}

	if deviceID != "" {
		maxSeq, _, _, found, herr := s.journalHeadWith(ctx, tx, project, deviceID)
		if herr != nil {
			return SnapshotFilesResult{}, herr
		}
		res.HasOwnMaxSeq = true
		if found {
			res.OwnMaxSeq = maxSeq
		}
	}

	var nextCur snapshotCursor
	if cur.Phase == "raw" {
		raws, err := s.listRawSnapshotFilesWith(ctx, tx, project, vis)
		if err != nil {
			return SnapshotFilesResult{}, err
		}
		afterStr := string(cur.After)
		var lastRaw []byte
		for _, r := range raws {
			if cur.HasAfter && r.path <= afterStr {
				continue
			}
			if len(res.Ops) >= limit {
				res.HasMore = true
				nextCur = snapshotCursor{Phase: "raw", HasAfter: true, After: lastRaw}
				break
			}
			res.Ops = append(res.Ops, snapshotOpFromFileInfo(r.path, r.fi, r.deleted))
			wins = append(wins, r.win)
			lastRaw = []byte(r.path)
		}
		if !res.HasMore {
			cur = snapshotCursor{Phase: "utf8"}
		}
	}

	if !res.HasMore && cur.Phase == "utf8" {
		nextCur = snapshotCursor{Phase: "utf8", HasAfter: cur.HasAfter, After: cur.After}
		for {
			rem := limit - len(res.Ops)
			batchLimit := rem + 1
			if vis.hides() && batchLimit < 64 {
				batchLimit = 64
			}
			var b strings.Builder
			args := []any{project}
			b.WriteString(`SELECT ` + liveFileCols + `, deleted, path, win FROM project_files WHERE project = ?`)
			appendExcludeRawPathSQL(&b, &args)
			if cur.HasAfter {
				b.WriteString(` AND path > ?`)
				args = append(args, string(cur.After))
			}
			appendVisiblePathSQL(&b, &args, "path", vis)
			b.WriteString(` ORDER BY path ASC LIMIT ?`)
			args = append(args, batchLimit)

			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return SnapshotFilesResult{}, err
			}
			sqlCount := 0
			type pfRow struct {
				path    string
				rawKey  string
				fi      FileInfo
				deleted bool
				win     []byte
			}
			var pageRows []pfRow
			for rows.Next() {
				var pKey, opTime, rawKey string
				var mode int64
				var delInt int
				var win []byte
				var fi FileInfo
				if err := rows.Scan(
					&pKey, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime,
					&fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq,
					&delInt, &rawKey, &win,
				); err != nil {
					rows.Close()
					return SnapshotFilesResult{}, err
				}
				if opTime != "" {
					fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
				}
				fi.Mode = uint32(mode)
				sqlCount++
				pageRows = append(pageRows, pfRow{path: decodeSQLPathKey(pKey), rawKey: rawKey, fi: fi, deleted: delInt != 0, win: append([]byte(nil), win...)})
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return SnapshotFilesResult{}, err
			}
			rows.Close()

			for _, row := range pageRows {
				if vis.hides() && !vis.canRead(row.path) {
					cur = snapshotCursor{Phase: "utf8", HasAfter: true, After: []byte(row.rawKey)}
					nextCur = cur
					continue
				}
				if len(res.Ops) >= limit {
					res.HasMore = true
					break
				}
				res.Ops = append(res.Ops, snapshotOpFromFileInfo(row.path, row.fi, row.deleted))
				wins = append(wins, row.win)
				cur = snapshotCursor{Phase: "utf8", HasAfter: true, After: []byte(row.rawKey)}
				nextCur = cur
			}
			if res.HasMore || sqlCount < batchLimit {
				break
			}
		}
	}

	if err := s.populateSnapshotMtimesTx(ctx, tx, project, res.Ops, wins); err != nil {
		return SnapshotFilesResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return SnapshotFilesResult{}, err
	}
	if res.HasMore {
		tok, err := s.sealSnapshotCursor(ctx, project, vis, nextCur)
		if err != nil {
			return SnapshotFilesResult{}, err
		}
		res.NextPath = tok
	}
	return res, nil
}

// populateSnapshotMtimesTx resolves original file modification times (mtime) for
// live snapshot put ops inside the caller's read snapshot transaction.
func (s *OpStore) populateSnapshotMtimesTx(ctx context.Context, tx *sql.Tx, project string, ops []journal.Op, wins [][]byte) error {
	var putIdx []int
	for i := range ops {
		if ops[i].Kind == journal.KindPut && i < len(wins) && len(wins[i]) > 0 {
			putIdx = append(putIdx, i)
		}
	}
	if len(putIdx) == 0 {
		return nil
	}

	if s.d == dialectPostgres {
		type mtimeKey struct {
			path string
			win  string
		}
		mtimes := make(map[mtimeKey]time.Time, len(putIdx))
		const chunk = 250
		for start := 0; start < len(putIdx); start += chunk {
			end := min(start+chunk, len(putIdx))
			part := putIdx[start:end]
			var b strings.Builder
			args := make([]any, 0, 1+2*len(part))
			args = append(args, project)
			b.WriteString(`SELECT path, path_raw, win, mtime FROM journal_ops WHERE project = ? AND mtime <> '' AND (path, win) IN (`)
			for j, idx := range part {
				if j > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`(?, ?)`)
				pUTF8, _ := encodeOpPath(ops[idx].Path)
				args = append(args, pUTF8, wins[idx])
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return err
			}
			for rows.Next() {
				var jPath, jPathRaw, mtimeStr string
				var jWin []byte
				if err := rows.Scan(&jPath, &jPathRaw, &jWin, &mtimeStr); err != nil {
					rows.Close()
					return err
				}
				mt, err := time.Parse(time.RFC3339Nano, mtimeStr)
				if err != nil {
					continue
				}
				mtimes[mtimeKey{path: decodeOpPath(jPath, jPathRaw), win: string(jWin)}] = mt
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
		}
		for _, idx := range putIdx {
			if mt, ok := mtimes[mtimeKey{path: ops[idx].Path, win: string(wins[idx])}]; ok {
				ops[idx].Mtime = mt
			}
		}
		return nil
	}

	stmt, err := tx.PrepareContext(ctx, s.q(`SELECT path_raw, mtime FROM journal_ops WHERE project = ? AND path = ? AND win = ? AND mtime <> ''`))
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, idx := range putIdx {
		pUTF8, _ := encodeOpPath(ops[idx].Path)
		rows, err := stmt.QueryContext(ctx, project, pUTF8, wins[idx])
		if err != nil {
			return err
		}
		for rows.Next() {
			var jPathRaw, mtimeStr string
			if err := rows.Scan(&jPathRaw, &mtimeStr); err != nil {
				rows.Close()
				return err
			}
			if decodeOpPath(pUTF8, jPathRaw) != ops[idx].Path {
				continue
			}
			if mt, perr := time.Parse(time.RFC3339Nano, mtimeStr); perr == nil {
				ops[idx].Mtime = mt
				break
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
	}
	return nil
}

// PullOpsResult holds one paginated slice of committed ops ordered by server_seq.
type PullOpsResult struct {
	Ops     []journal.Op
	NextSeq int64
	HasMore bool
}

// PullOps returns ops with server_seq > afterSeq up to limit, filtered by vis.
// NextSeq always advances to the last scanned server_seq so filtered readers
// never stall on ranges containing only hidden ops.
func (s *OpStore) PullOps(ctx context.Context, project string, afterSeq int64, limit int, vis pathFilter) (PullOpsResult, error) {
	if limit <= 0 || limit > 10000 {
		limit = 5000
	}
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT server_seq, journal_dev, device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
		FROM journal_ops WHERE project = ? AND server_seq > ? ORDER BY server_seq ASC LIMIT ?`),
		project, afterSeq, limit+1)
	if err != nil {
		return PullOpsResult{}, err
	}
	defer rows.Close()
	res := PullOpsResult{NextSeq: afterSeq}
	scanned := 0
	for rows.Next() {
		var seq int64
		var jdev, opTime, mtime, pathRaw string
		var mode int64
		var op journal.Op
		if err := rows.Scan(
			&seq, &jdev, &op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
			&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
			&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
		); err != nil {
			return PullOpsResult{}, err
		}
		op.Path = decodeOpPath(op.Path, pathRaw)
		scanned++
		if scanned > limit {
			res.HasMore = true
			break
		}
		res.NextSeq = seq
		if !vis.canRead(op.Path) {
			continue
		}
		op.Mode = uint32(mode)
		op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		if op.Device == "" {
			op.Device = jdev
		}
		res.Ops = append(res.Ops, op)
	}
	return res, rows.Err()
}

// ExportDeviceOps streams ops grouped by journal_dev for `bdrive export`.
func (s *OpStore) ExportDeviceOps(ctx context.Context, project string, vis pathFilter) (map[string][]journal.Op, error) {
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT journal_dev, device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
		FROM journal_ops WHERE project = ? ORDER BY journal_dev ASC, dev_seq ASC`), project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]journal.Op{}
	for rows.Next() {
		var jdev, opTime, mtime, pathRaw string
		var mode int64
		var op journal.Op
		if err := rows.Scan(
			&jdev, &op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
			&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
			&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
		); err != nil {
			return nil, err
		}
		op.Path = decodeOpPath(op.Path, pathRaw)
		if !vis.canRead(op.Path) {
			continue
		}
		op.Mode = uint32(mode)
		op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		out[jdev] = append(out[jdev], op)
	}
	return out, rows.Err()
}

// VisibleSHA checks via idx_jops_blob whether any readable op references sha.
func (s *OpStore) VisibleSHA(ctx context.Context, project, sha string, vis pathFilter) (bool, error) {
	if !vis.hides() {
		var one int
		err := s.r.QueryRowContext(ctx, s.q(`SELECT 1 FROM journal_ops WHERE project = ? AND blob = ? LIMIT 1`), project, sha).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT DISTINCT path, path_raw FROM journal_ops WHERE project = ? AND blob = ?`), project, sha)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var p, pathRaw string
		if err := rows.Scan(&p, &pathRaw); err != nil {
			return false, err
		}
		if vis.canRead(decodeOpPath(p, pathRaw)) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// VisibleSHAs returns the distinct blob SHAs referenced by ops readable under vis.
func (s *OpStore) VisibleSHAs(ctx context.Context, project string, vis pathFilter) (map[string]struct{}, error) {
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT DISTINCT blob, path, path_raw FROM journal_ops WHERE project = ? AND blob <> ''`), project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]struct{})
	hides := vis.hides()
	for rows.Next() {
		var sha, p, pathRaw string
		if err := rows.Scan(&sha, &p, &pathRaw); err != nil {
			return nil, err
		}
		if hides && !vis.canRead(decodeOpPath(p, pathRaw)) {
			continue
		}
		out[sha] = struct{}{}
	}
	return out, rows.Err()
}

// MoveIndex derives the project's moveIndex from project_move_halves using a
// del_keys CTE join on idx_mhalves_blob_cover (proportional to deleted pairs
// rather than scanning all historical create halves).
func (s *OpStore) MoveIndex(ctx context.Context, project string) (moveIndex, error) {
	return s.moveIndexWith(ctx, s.r, project)
}

func (s *OpStore) moveIndexWith(ctx context.Context, q opQuerier, project string) (moveIndex, error) {
	rows, err := q.QueryContext(ctx, s.q(`WITH del_keys AS (
		SELECT DISTINCT dev, blob
		FROM project_move_halves
		WHERE project = ? AND half_kind = 'D'
	)
	SELECT m.half_kind, m.path, m.blob, m.dev, m.op_time
	FROM del_keys d
	JOIN project_move_halves m
	  ON m.project = ? AND m.blob = d.blob AND m.dev = d.dev`), project, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var creates, deletes []moveHalf
	for rows.Next() {
		var hk, p, b, d, opTime string
		if err := rows.Scan(&hk, &p, &b, &d, &opTime); err != nil {
			return nil, err
		}
		var ts time.Time
		if opTime != "" {
			if parsed, perr := time.Parse(time.RFC3339Nano, opTime); perr == nil {
				ts = parsed.UTC()
			}
		}
		mh := moveHalf{path: decodeSQLPathKey(p), blob: b, dev: d, at: ts}
		if hk == "C" {
			creates = append(creates, mh)
		} else {
			deletes = append(deletes, mh)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(deletes) == 0 {
		return moveIndex{}, nil
	}
	return pairMoves(creates, deletes), nil
}

// ChainSegments walks the move chain ending at path in O(chain hops) by querying
// only related (dev, blob) keys in project_move_halves.
func (s *OpStore) ChainSegments(ctx context.Context, project, path string) ([]segment, error) {
	var segs []segment
	seen := map[string]bool{path: true}
	cur, upper := path, time.Time{}

	for i := 0; i < maxChain; i++ {
		rows, err := s.r.QueryContext(ctx, s.q(`SELECT dev, blob FROM project_move_halves WHERE project = ? AND half_kind = 'C' AND path = ?`), project, sqlPathKey(cur))
		if err != nil {
			return nil, err
		}
		type keyPair struct{ dev, blob string }
		var keys []keyPair
		for rows.Next() {
			var k keyPair
			if err := rows.Scan(&k.dev, &k.blob); err != nil {
				rows.Close()
				return nil, err
			}
			keys = append(keys, k)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if len(keys) == 0 {
			return append(segs, segment{Path: cur, To: upper}), nil
		}

		// Pair candidates in each matching (dev, blob) bucket identically to pairMoves.
		var inbounds []inbound
		for _, kp := range keys {
			mrows, err := s.r.QueryContext(ctx, s.q(`SELECT half_kind, path, op_time FROM project_move_halves WHERE project = ? AND dev = ? AND blob = ?`),
				project, kp.dev, kp.blob)
			if err != nil {
				return nil, err
			}
			var cs, ds []moveHalf
			for mrows.Next() {
				var hk, mp, opTime string
				if err := mrows.Scan(&hk, &mp, &opTime); err != nil {
					mrows.Close()
					return nil, err
				}
				ts, _ := time.Parse(time.RFC3339Nano, opTime)
				mh := moveHalf{path: decodeSQLPathKey(mp), blob: kp.blob, dev: kp.dev, at: ts.UTC()}
				if hk == "C" {
					cs = append(cs, mh)
				} else {
					ds = append(ds, mh)
				}
			}
			mrows.Close()
			if err := mrows.Err(); err != nil {
				return nil, err
			}
			mi := pairMoves(cs, ds)
			for src, evs := range mi {
				for _, e := range evs {
					if e.To == cur {
						inbounds = append(inbounds, inbound{from: src, hop: e.hop()})
					}
				}
			}
		}
		if len(inbounds) != 1 || seen[inbounds[0].from] {
			return append(segs, segment{Path: cur, To: upper}), nil
		}
		segs = append(segs, segment{Path: cur, From: inbounds[0].hop, To: upper})
		seen[inbounds[0].from] = true
		cur, upper = inbounds[0].from, inbounds[0].hop
	}
	return segs, nil
}

// FollowFileReq describes one (path, since) thread/share origin to trace through moves.
type FollowFileReq struct {
	Path  string
	Since time.Time
}

// FollowFileResult holds the traced path chain and current liveness for a FollowFileReq.
type FollowFileResult struct {
	Last  string
	Chain []string
	Live  bool
	Blob  string
	File  FileInfo
}

// FollowFilesBatch traces a batch of (path, since) requests through move history
// inside one snapshot-isolated read-only transaction without loading the full snapshot.
func (s *OpStore) FollowFilesBatch(ctx context.Context, project string, reqs []FollowFileReq) ([]FollowFileResult, error) {
	return s.followFilesBatch(ctx, project, reqs, nil)
}

func (s *OpStore) followFilesBatch(ctx context.Context, project string, reqs []FollowFileReq, beforeLiveHook func()) ([]FollowFileResult, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	type followState struct {
		cur           string
		since         time.Time
		seen          map[string]bool
		chain         []string
		done          bool
		needLiveCheck bool
		live          bool
		blob          string
		file          FileInfo
	}
	type moveKey struct {
		dev  string
		blob string
	}
	states := make([]followState, len(reqs))
	for i, req := range reqs {
		states[i] = followState{
			cur:   req.Path,
			since: req.Since,
			seen:  map[string]bool{req.Path: true},
			chain: []string{req.Path},
		}
	}

	const chunkLimit = 500
	for hop := 0; hop < maxChain; hop++ {
		pathSet := map[string]struct{}{}
		for i := range states {
			if !states[i].done {
				pathSet[states[i].cur] = struct{}{}
			}
		}
		if len(pathSet) == 0 {
			break
		}
		curPaths := make([]string, 0, len(pathSet))
		for p := range pathSet {
			curPaths = append(curPaths, p)
		}
		sort.Strings(curPaths)

		deletesByPath := make(map[string][]moveHalf, len(curPaths))
		for start := 0; start < len(curPaths); start += chunkLimit {
			end := min(start+chunkLimit, len(curPaths))
			batch := curPaths[start:end]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT path, blob, dev, op_time FROM project_move_halves WHERE project = ? AND half_kind = 'D' AND path IN (`)
			for i, p := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, sqlPathKey(p))
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var pKey, blob, dev, opTime string
				if err := rows.Scan(&pKey, &blob, &dev, &opTime); err != nil {
					rows.Close()
					return nil, err
				}
				p := decodeSQLPathKey(pKey)
				ts, _ := time.Parse(time.RFC3339Nano, opTime)
				deletesByPath[p] = append(deletesByPath[p], moveHalf{
					path: p,
					blob: blob,
					dev:  dev,
					at:   ts,
				})
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}
		for p, ds := range deletesByPath {
			sort.Slice(ds, func(i, j int) bool {
				if !ds[i].at.Equal(ds[j].at) {
					return ds[i].at.Before(ds[j].at)
				}
				if ds[i].dev != ds[j].dev {
					return ds[i].dev < ds[j].dev
				}
				return ds[i].blob < ds[j].blob
			})
			deletesByPath[p] = ds
		}

		earliestIdx := make([]int, len(states))
		for i := range earliestIdx {
			earliestIdx[i] = -1
		}
		needBlobsMap := map[string]struct{}{}
		needKeys := map[moveKey]bool{}
		for i := range states {
			st := &states[i]
			if st.done {
				continue
			}
			ds := deletesByPath[st.cur]
			foundIdx := -1
			for j := range ds {
				if ds[j].at.After(st.since) {
					foundIdx = j
					break
				}
			}
			if foundIdx < 0 {
				st.done = true
				st.needLiveCheck = true
				continue
			}
			earliestIdx[i] = foundIdx
			d := ds[foundIdx]
			needBlobsMap[d.blob] = struct{}{}
			needKeys[moveKey{dev: d.dev, blob: d.blob}] = true
		}

		if len(needBlobsMap) == 0 {
			continue
		}

		needBlobs := make([]string, 0, len(needBlobsMap))
		for blob := range needBlobsMap {
			needBlobs = append(needBlobs, blob)
		}
		sort.Strings(needBlobs)

		type bucket struct {
			creates []moveHalf
			deletes []moveHalf
		}
		buckets := map[moveKey]*bucket{}
		for start := 0; start < len(needBlobs); start += chunkLimit {
			end := min(start+chunkLimit, len(needBlobs))
			batch := needBlobs[start:end]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT half_kind, path, blob, dev, op_time FROM project_move_halves WHERE project = ? AND blob IN (`)
			for i, bl := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, bl)
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var hk, pKey, blob, dev, opTime string
				if err := rows.Scan(&hk, &pKey, &blob, &dev, &opTime); err != nil {
					rows.Close()
					return nil, err
				}
				k := moveKey{dev: dev, blob: blob}
				if !needKeys[k] {
					continue
				}
				bk := buckets[k]
				if bk == nil {
					bk = &bucket{}
					buckets[k] = bk
				}
				ts, _ := time.Parse(time.RFC3339Nano, opTime)
				mh := moveHalf{
					path: decodeSQLPathKey(pKey),
					blob: blob,
					dev:  dev,
					at:   ts,
				}
				if hk == "C" {
					bk.creates = append(bk.creates, mh)
				} else {
					bk.deletes = append(bk.deletes, mh)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}

		paired := make(map[moveKey]moveIndex, len(buckets))
		for k, bk := range buckets {
			if len(bk.creates) > 0 && len(bk.deletes) > 0 {
				paired[k] = pairMoves(bk.creates, bk.deletes)
			}
		}

		for i := range states {
			j := earliestIdx[i]
			if j < 0 {
				continue
			}
			st := &states[i]
			d := deletesByPath[st.cur][j]
			k := moveKey{dev: d.dev, blob: d.blob}
			to := ""
			var at time.Time
			if mi, ok := paired[k]; ok {
				for _, ev := range mi[st.cur] {
					if ev.At.Equal(d.at) {
						to, at = ev.To, ev.At
						break
					}
				}
			}
			if at.IsZero() {
				at = d.at
			}
			if to == "" || st.seen[to] {
				st.done = true
				st.live = false
				continue
			}
			st.seen[to] = true
			st.cur = to
			st.since = at
			st.chain = append(st.chain, to)
		}
	}

	if beforeLiveHook != nil {
		beforeLiveHook()
	}

	liveCheckSet := map[string]struct{}{}
	for i := range states {
		if states[i].needLiveCheck {
			liveCheckSet[states[i].cur] = struct{}{}
		}
	}
	liveFiles := make(map[string]FileInfo, len(liveCheckSet))
	if len(liveCheckSet) > 0 {
		paths := make([]string, 0, len(liveCheckSet))
		for p := range liveCheckSet {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for start := 0; start < len(paths); start += chunkLimit {
			end := min(start+chunkLimit, len(paths))
			batch := paths[start:end]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT ` + liveFileCols + ` FROM project_files WHERE project = ? AND deleted = 0 AND path IN (`)
			for i, p := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, sqlPathKey(p))
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				p, fi, err := scanLiveFileRow(rows)
				if err != nil {
					rows.Close()
					return nil, err
				}
				liveFiles[p] = fi
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}
	}
	_ = tx.Commit()

	out := make([]FollowFileResult, len(states))
	for i := range states {
		st := &states[i]
		if st.needLiveCheck {
			if fi, ok := liveFiles[st.cur]; ok {
				st.live = true
				st.blob = fi.Blob
				st.file = fi
			}
		}
		out[i] = FollowFileResult{
			Last:  st.cur,
			Chain: st.chain,
			Live:  st.live,
			Blob:  st.blob,
			File:  st.file,
		}
	}
	return out, nil
}

// HistoryQueryResult holds paginated history entries matching handleHistory.
type HistoryQueryResult struct {
	Entries    []HistoryEntry
	NextCursor string
	Chain      []segment
}

type histOpItem struct {
	op       journal.Op
	from     string
	histKind uint8
	histPrev string
}

// QueryHistory reads history directly from journal_ops using indexed scans.
func (s *OpStore) QueryHistory(ctx context.Context, project, path, prefix string, n int, f histFilter, cur journal.Op, haveCur bool, vis pathFilter, devVisible func(string) bool, devices *DeviceRegistry) (HistoryQueryResult, error) {
	var chain []segment
	if path != "" {
		if f.exact {
			chain = []segment{{Path: path}}
		} else {
			var err error
			chain, err = s.ChainSegments(ctx, project, path)
			if err != nil {
				return HistoryQueryResult{}, err
			}
		}
	}

	if path != "" && len(chain) == 1 && chain[0].Path == path {
		// Common O(log N) single-path fast query.
		matched, hasMore, err := s.scanHistoryPath(ctx, project, path, chain, n, f, cur, haveCur, vis)
		if err != nil {
			return HistoryQueryResult{}, err
		}
		res := s.formatHistoryResult(ctx, project, matched, hasMore, n, devVisible, devices)
		res.Chain = chain
		return res, nil
	}

	// Build SQL filter clause with bound arguments for project-wide / prefix / multi-hop queries.
	matched, hasMore, err := s.scanHistoryGeneral(ctx, project, path, chain, prefix, n, f, cur, haveCur, vis)
	if err != nil {
		return HistoryQueryResult{}, err
	}
	res := s.formatHistoryResult(ctx, project, matched, hasMore, n, devVisible, devices)
	res.Chain = chain
	return res, nil
}

func (s *OpStore) scanHistoryPath(ctx context.Context, project, path string, chain []segment, n int, f histFilter, cur journal.Op, haveCur bool, vis pathFilter) ([]histOpItem, bool, error) {
	var b strings.Builder
	pUTF8, _ := encodeOpPath(path)
	args := []any{project, pUTF8}
	b.WriteString(`SELECT journal_dev, device, dev_seq, lamport, op_time, mtime, kind, path, path_raw, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, hist_kind, hist_prev
		FROM journal_ops WHERE project = ? AND path = ?`)
	appendHistWhere(&b, &args, f, cur, haveCur)
	b.WriteString(` ORDER BY op_unix DESC, op_nsec DESC, win DESC`)
	return s.execHistoryScan(ctx, b.String(), args, n, f, chain, path, "", vis)
}

// slashPrefixRange returns the half-open [lo, hi) UTF-8/C-collation byte bounds
// equivalent to strings.HasPrefix(p, strings.TrimSuffix(prefix, "/")+"/"), allowing
// B-tree index range scans instead of non-sargable SUBSTR filters.
func slashPrefixRange(prefix string) (lo, hi string, ok bool) {
	if prefix == "" || !utf8.ValidString(prefix) {
		return "", "", false
	}
	lo = strings.TrimSuffix(prefix, "/") + "/"
	hi = lo[:len(lo)-1] + "0" // '/' (0x2f) + 1 == '0' (0x30)
	return lo, hi, true
}

func (s *OpStore) scanHistoryGeneral(ctx context.Context, project, path string, chain []segment, prefix string, n int, f histFilter, cur journal.Op, haveCur bool, vis pathFilter) ([]histOpItem, bool, error) {
	var b strings.Builder
	args := []any{project}
	b.WriteString(`SELECT journal_dev, device, dev_seq, lamport, op_time, mtime, kind, path, path_raw, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, hist_kind, hist_prev
		FROM journal_ops WHERE project = ?`)
	if path != "" && len(chain) > 0 {
		b.WriteString(` AND path IN (`)
		for i, seg := range chain {
			if i > 0 {
				b.WriteString(`,`)
			}
			b.WriteString(`?`)
			segUTF8, _ := encodeOpPath(seg.Path)
			args = append(args, segUTF8)
		}
		b.WriteString(`)`)
	} else if path == "" && prefix != "" {
		if lo, hi, ok := slashPrefixRange(prefix); ok {
			b.WriteString(` AND path >= ? AND path < ?`)
			args = append(args, lo, hi)
		}
	}
	appendHistWhere(&b, &args, f, cur, haveCur)
	b.WriteString(` ORDER BY op_unix DESC, op_nsec DESC, win DESC`)
	// Unfiltered fast LIMIT when no path-substring / visibility filtering can skip rows.
	if f.needle == "" && !vis.hides() && path == "" && (prefix == "" || utf8.ValidString(prefix)) {
		b.WriteString(` LIMIT ?`)
		args = append(args, n+1)
	}
	return s.execHistoryScan(ctx, b.String(), args, n, f, chain, "", prefix, vis)
}

func appendHistWhere(b *strings.Builder, args *[]any, f histFilter, cur journal.Op, haveCur bool) {
	if f.device != "" {
		b.WriteString(` AND journal_dev = ?`)
		*args = append(*args, f.device)
	}
	if f.user != "" {
		b.WriteString(` AND user_email = ?`)
		*args = append(*args, f.user)
	}
	switch f.actor {
	case "agent":
		b.WriteString(` AND session <> ''`)
	case "human":
		b.WriteString(` AND session = ''`)
	}
	if !f.since.IsZero() {
		u := f.since.UTC()
		b.WriteString(` AND (op_unix > ? OR (op_unix = ? AND op_nsec >= ?))`)
		*args = append(*args, u.Unix(), u.Unix(), int32(u.Nanosecond()))
	}
	if !f.until.IsZero() {
		u := f.until.UTC()
		b.WriteString(` AND (op_unix < ? OR (op_unix = ? AND op_nsec < ?))`)
		*args = append(*args, u.Unix(), u.Unix(), int32(u.Nanosecond()))
	}
	if haveCur {
		cu := cur.Time.UTC()
		cWin := winKey(cur)
		b.WriteString(` AND (op_unix < ? OR (op_unix = ? AND (op_nsec < ? OR (op_nsec = ? AND win < ?))))`)
		*args = append(*args, cu.Unix(), cu.Unix(), int32(cu.Nanosecond()), int32(cu.Nanosecond()), cWin)
	}
}

func (s *OpStore) execHistoryScan(ctx context.Context, query string, args []any, n int, f histFilter, chain []segment, exactPath, prefix string, vis pathFilter) ([]histOpItem, bool, error) {
	rows, err := s.r.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	matched := make([]histOpItem, 0, min(n+1, 256))
	cleanPfx := ""
	if prefix != "" {
		cleanPfx = strings.TrimSuffix(prefix, "/") + "/"
	}
	for rows.Next() {
		var it histOpItem
		var opTime, mtime, pathRaw string
		var mode, hk int64
		if err := rows.Scan(
			&it.from, &it.op.Device, &it.op.Seq, &it.op.Lamport, &opTime, &mtime, &it.op.Kind, &it.op.Path, &pathRaw,
			&it.op.Blob, &it.op.Base, &it.op.Size, &mode, &it.op.Link, &it.op.User, &it.op.UserName,
			&it.op.Author, &it.op.Note, &it.op.Session, &it.op.DeviceName, &hk, &it.histPrev,
		); err != nil {
			return nil, false, err
		}
		it.op.Path = decodeOpPath(it.op.Path, pathRaw)
		if exactPath != "" && it.op.Path != exactPath {
			continue
		}
		it.op.Mode = uint32(mode)
		it.op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			it.op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		it.histKind = uint8(hk)

		if !vis.canRead(it.op.Path) {
			continue
		}
		if len(chain) > 0 && !inSegments(chain, it.op.Path, it.op.Time) {
			continue
		}
		if len(chain) == 0 && cleanPfx != "" && !strings.HasPrefix(it.op.Path, cleanPfx) {
			continue
		}
		if !f.keepOp(&it.op, it.from) {
			continue
		}
		matched = append(matched, it)
		if len(matched) > n {
			return matched[:n], true, nil
		}
	}
	return matched, false, rows.Err()
}

func (s *OpStore) formatHistoryResult(ctx context.Context, project string, matched []histOpItem, hasMore bool, n int, visible func(string) bool, devices *DeviceRegistry) HistoryQueryResult {
	if visible == nil {
		visible = func(string) bool { return true }
	}
	var next string
	if hasMore && len(matched) > 0 {
		next = encodeCursor(matched[len(matched)-1].op)
	}
	var liveMap map[string]bool
	if len(matched) > 0 {
		seen := make(map[string]struct{}, len(matched))
		uniquePaths := make([]string, 0, len(matched))
		for _, it := range matched {
			if _, ok := seen[it.op.Path]; !ok {
				seen[it.op.Path] = struct{}{}
				uniquePaths = append(uniquePaths, it.op.Path)
			}
		}
		if lm, err := s.ExistingLivePaths(ctx, project, uniquePaths); err == nil {
			liveMap = lm
		}
	}
	type resolved struct {
		dev        historyDevice
		registered bool
	}
	devs := map[string]resolved{}
	entries := make([]HistoryEntry, len(matched))
	for k, it := range matched {
		res, ok := devs[it.from]
		if !ok {
			res = resolved{dev: historyDevice{ID: it.from}}
			if info, ok := devices.LookupIn(it.from, visible); ok && info.ID != "" {
				res = resolved{historyDevice{ID: info.ID, Name: info.Name, OS: info.OS}, true}
			}
			devs[it.from] = res
		}
		dev := res.dev
		if !res.registered && it.op.Device == it.from {
			dev.Name = it.op.DeviceName
		}
		kindStr := "edit"
		switch it.histKind {
		case histKindAdd:
			kindStr = "add"
		case histKindDelete:
			kindStr = "delete"
		}
		entries[k] = HistoryEntry{
			Time: it.op.Time.UTC().Format("2006-01-02T15:04:05Z"), OpTime: it.op.Time.UTC().Format(time.RFC3339Nano), Mtime: formatOptionalRFC3339Nano(it.op.Mtime), Kind: kindStr,
			Path: journal.LossyUTF8(it.op.Path), PathRaw: journal.EncodePathRaw(it.op.Path), Size: it.op.Size, Blob: it.op.Blob, Prev: it.histPrev,
			User: it.op.User, UserName: it.op.UserName, Author: it.op.Author,
			Device: dev, Note: it.op.Note, Session: it.op.Session, Seq: it.op.Seq, Lamport: it.op.Lamport,
			Live: liveMap[it.op.Path],
		}
	}
	return HistoryQueryResult{Entries: entries, NextCursor: next}
}

type historyBucketKey struct {
	bucket int64
	dev    string
}

func floorBucket900(u int64) int64 {
	r := u % 900
	if r < 0 {
		r += 900
	}
	return u - r
}

func (s *OpStore) upsertHistoryBucketsTx(ctx context.Context, tx *sql.Tx, project string, acc map[historyBucketKey][2]int64) error {
	if len(acc) == 0 {
		return nil
	}
	keys := make([]historyBucketKey, 0, len(acc))
	for k := range acc {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].bucket != keys[j].bucket {
			return keys[i].bucket < keys[j].bucket
		}
		return keys[i].dev < keys[j].dev
	})
	rows := make([][]any, 0, len(keys))
	for _, k := range keys {
		c := acc[k]
		rows = append(rows, []any{project, k.bucket, k.dev, c[0], c[1]})
	}
	return s.execBatchInsert(ctx, tx,
		`INSERT INTO project_history_buckets (project, bucket_unix, journal_dev, total_cnt, agent_cnt) VALUES `,
		`(?,?,?,?,?)`,
		` ON CONFLICT (project, bucket_unix, journal_dev) DO UPDATE SET
			total_cnt = project_history_buckets.total_cnt + excluded.total_cnt,
			agent_cnt = project_history_buckets.agent_cnt + excluded.agent_cnt`,
		500, rows,
	)
}

func (s *OpStore) queryHistoryBucketAgg(ctx context.Context, q opQuerier, project string, afterSeq, maxSeq int64) (map[historyBucketKey][2]int64, error) {
	rows, err := q.QueryContext(ctx, s.q(`SELECT (op_unix - (((op_unix % 900) + 900) % 900)), journal_dev, COUNT(*), COALESCE(SUM(CASE WHEN session <> '' THEN 1 ELSE 0 END), 0)
		FROM journal_ops WHERE project = ? AND server_seq > ? AND server_seq <= ?
		GROUP BY (op_unix - (((op_unix % 900) + 900) % 900)), journal_dev`), project, afterSeq, maxSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	acc := make(map[historyBucketKey][2]int64)
	for rows.Next() {
		var bucket, totalCnt, agentCnt int64
		var dev string
		if err := rows.Scan(&bucket, &dev, &totalCnt, &agentCnt); err != nil {
			return nil, err
		}
		acc[historyBucketKey{bucket: bucket, dev: dev}] = [2]int64{totalCnt, agentCnt}
	}
	return acc, rows.Err()
}

func (s *OpStore) ensureHistoryBucketsReady(ctx context.Context, project string) error {
	var liveSeq, bucketSeq int64
	err := s.r.QueryRowContext(ctx, s.q(`SELECT seq, history_buckets_seq FROM project_seq WHERE project = ?`), project).Scan(&liveSeq, &bucketSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if bucketSeq == liveSeq && bucketSeq >= 0 {
		return nil
	}
	ch := s.bucketFlight.DoChan(project, func() (any, error) {
		bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		return nil, s.rebuildOrCatchUpHistoryBuckets(bctx, project)
	})
	select {
	case res := <-ch:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *OpStore) rebuildOrCatchUpHistoryBuckets(ctx context.Context, project string) error {
	// Aggregate outside project_seq FOR UPDATE so writers (CommitOps) are never
	// blocked while scanning a large project's journal_ops history.
	rtx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return err
	}
	var snapLiveSeq, snapBucketSeq int64
	err = rtx.QueryRowContext(ctx, s.q(`SELECT seq, history_buckets_seq FROM project_seq WHERE project = ?`), project).Scan(&snapLiveSeq, &snapBucketSeq)
	if errors.Is(err, sql.ErrNoRows) {
		_ = rtx.Rollback()
		return nil
	}
	if err != nil {
		_ = rtx.Rollback()
		return err
	}
	if snapBucketSeq == snapLiveSeq && snapBucketSeq >= 0 {
		_ = rtx.Rollback()
		return nil
	}
	fullRebuild := snapBucketSeq < 0 || snapBucketSeq > snapLiveSeq
	fromSeq := snapBucketSeq
	if fullRebuild {
		fromSeq = 0
	}
	var snapBuckets map[historyBucketKey][2]int64
	if snapLiveSeq > fromSeq {
		snapBuckets, err = s.queryHistoryBucketAgg(ctx, rtx, project, fromSeq, snapLiveSeq)
		if err != nil {
			_ = rtx.Rollback()
			return err
		}
	}
	_ = rtx.Rollback()

	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	liveSeq, _, _, _, liveBucketSeq, err := s.lockProjectSeqTx(ctx, tx, project)
	if err != nil {
		return err
	}
	if liveBucketSeq == liveSeq && liveBucketSeq >= 0 {
		return tx.Commit()
	}

	if liveBucketSeq != snapBucketSeq || liveSeq < snapLiveSeq {
		// Another pod altered the watermark concurrently: recompute directly under lock.
		full := liveBucketSeq < 0 || liveBucketSeq > liveSeq
		baseSeq := liveBucketSeq
		if full {
			baseSeq = 0
			if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM project_history_buckets WHERE project = ?`), project); err != nil {
				return err
			}
		}
		if liveSeq > baseSeq {
			acc, err := s.queryHistoryBucketAgg(ctx, tx, project, baseSeq, liveSeq)
			if err != nil {
				return err
			}
			if err := s.upsertHistoryBucketsTx(ctx, tx, project, acc); err != nil {
				return err
			}
		}
	} else {
		if fullRebuild {
			if _, err := tx.ExecContext(ctx, s.q(`DELETE FROM project_history_buckets WHERE project = ?`), project); err != nil {
				return err
			}
		}
		if err := s.upsertHistoryBucketsTx(ctx, tx, project, snapBuckets); err != nil {
			return err
		}
		if liveSeq > snapLiveSeq {
			tailBuckets, err := s.queryHistoryBucketAgg(ctx, tx, project, snapLiveSeq, liveSeq)
			if err != nil {
				return err
			}
			if err := s.upsertHistoryBucketsTx(ctx, tx, project, tailBuckets); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE project_seq SET history_buckets_seq = ? WHERE project = ?`), liveSeq, project); err != nil {
		return err
	}
	return tx.Commit()
}

// HistorySummary aggregates history counts/bars from 15-minute buckets when
// eligible, falling back to filtered SQL pushdown or Go row scans otherwise.
func (s *OpStore) HistorySummary(ctx context.Context, project, prefix string, f histFilter, allTime bool, start time.Time, days int, y int, m time.Month, d int, loc *time.Location, vis pathFilter) (struct {
	Total   int       `json:"total"`
	Agent   int       `json:"agent"`
	Human   int       `json:"human"`
	Devices int       `json:"devices"`
	Days    []histDay `json:"days"`
}, error) {
	out := struct {
		Total   int       `json:"total"`
		Agent   int       `json:"agent"`
		Human   int       `json:"human"`
		Devices int       `json:"devices"`
		Days    []histDay `json:"days"`
	}{Days: make([]histDay, days)}
	index := make(map[string]int, days)
	dayBounds := make([]time.Time, days+1)
	tzHasSubsecond := false
	allDayBounds900 := true
	for i := 0; i <= days; i++ {
		tLoc := time.Date(y, m, d-days+1+i, 0, 0, 0, 0, loc)
		tUTC := tLoc.UTC()
		dayBounds[i] = tUTC
		if tUTC.Nanosecond() != 0 {
			tzHasSubsecond = true
			allDayBounds900 = false
		} else if tUTC.Unix()%900 != 0 {
			allDayBounds900 = false
		}
		if i < days {
			day := tLoc.Format("2006-01-02")
			out.Days[i].Date = day
			index[day] = i
		}
	}

	canRollup := !vis.hides() && f.needle == "" && prefix == "" && f.user == "" && f.since.IsZero() && f.until.IsZero() && allDayBounds900 && start.Equal(dayBounds[0])
	if canRollup {
		if !allTime && days == 0 {
			return out, nil
		}
		if err := s.ensureHistoryBucketsReady(ctx, project); err != nil {
			return out, err
		}
		windowEnd := dayBounds[days]
		var b strings.Builder
		args := make([]any, 0, days+4)
		b.WriteString(`SELECT `)
		if days == 0 {
			b.WriteString(`-1 AS day_idx`)
		} else {
			b.WriteString(`CASE`)
			for i := days - 1; i >= 0; i-- {
				b.WriteString(` WHEN bucket_unix >= ? THEN `)
				b.WriteString(fmt.Sprintf("%d", i))
				args = append(args, dayBounds[i].Unix())
			}
			b.WriteString(` ELSE -1 END AS day_idx`)
		}
		b.WriteString(`, journal_dev, CAST(COALESCE(SUM(total_cnt), 0) AS BIGINT), CAST(COALESCE(SUM(agent_cnt), 0) AS BIGINT) FROM project_history_buckets WHERE project = ? AND bucket_unix < ?`)
		args = append(args, project, windowEnd.Unix())
		if !allTime {
			b.WriteString(` AND bucket_unix >= ?`)
			args = append(args, dayBounds[0].Unix())
		}
		if f.device != "" {
			b.WriteString(` AND journal_dev = ?`)
			args = append(args, f.device)
		}
		b.WriteString(` GROUP BY day_idx, journal_dev`)

		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		devs := map[string]bool{}
		for rows.Next() {
			var dayIdx, totalCnt, agentCnt int
			var from string
			if err := rows.Scan(&dayIdx, &from, &totalCnt, &agentCnt); err != nil {
				return out, err
			}
			humanCnt := totalCnt - agentCnt
			switch f.actor {
			case "agent":
				if agentCnt == 0 {
					continue
				}
				out.Total += agentCnt
				out.Agent += agentCnt
				devs[from] = true
				if dayIdx >= 0 && dayIdx < days {
					out.Days[dayIdx].Agent += agentCnt
				}
			case "human":
				if humanCnt == 0 {
					continue
				}
				out.Total += humanCnt
				out.Human += humanCnt
				devs[from] = true
				if dayIdx >= 0 && dayIdx < days {
					out.Days[dayIdx].Human += humanCnt
				}
			default:
				if totalCnt == 0 {
					continue
				}
				out.Total += totalCnt
				out.Agent += agentCnt
				out.Human += humanCnt
				devs[from] = true
				if dayIdx >= 0 && dayIdx < days {
					out.Days[dayIdx].Agent += agentCnt
					out.Days[dayIdx].Human += humanCnt
				}
			}
		}
		out.Devices = len(devs)
		return out, rows.Err()
	}

	loPfx, hiPfx, okPfx := slashPrefixRange(prefix)
	canPushdown := !vis.hides() && f.needle == "" && !tzHasSubsecond && start.Equal(dayBounds[0]) && (prefix == "" || okPfx)
	if canPushdown {
		if !allTime && days == 0 {
			return out, nil
		}
		windowEnd := dayBounds[days]
		var b strings.Builder
		args := make([]any, 0, days+8)
		b.WriteString(`SELECT `)
		if days == 0 {
			b.WriteString(`-1 AS day_idx`)
		} else {
			b.WriteString(`CASE`)
			for i := days - 1; i >= 0; i-- {
				b.WriteString(` WHEN op_unix >= ? THEN `)
				b.WriteString(fmt.Sprintf("%d", i))
				args = append(args, dayBounds[i].Unix())
			}
			b.WriteString(` ELSE -1 END AS day_idx`)
		}
		b.WriteString(`, journal_dev, COUNT(*), COALESCE(SUM(CASE WHEN session <> '' THEN 1 ELSE 0 END), 0) FROM journal_ops WHERE project = ? AND op_unix < ?`)
		args = append(args, project, windowEnd.Unix())
		if !allTime {
			b.WriteString(` AND op_unix >= ?`)
			args = append(args, dayBounds[0].Unix())
		}
		if prefix != "" {
			b.WriteString(` AND path >= ? AND path < ?`)
			args = append(args, loPfx, hiPfx)
		}
		appendHistWhere(&b, &args, f, journal.Op{}, false)
		b.WriteString(` GROUP BY day_idx, journal_dev`)

		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return out, err
		}
		defer rows.Close()
		devs := map[string]bool{}
		for rows.Next() {
			var dayIdx, totalCnt, agentCnt int
			var from string
			if err := rows.Scan(&dayIdx, &from, &totalCnt, &agentCnt); err != nil {
				return out, err
			}
			out.Total += totalCnt
			out.Agent += agentCnt
			out.Human += totalCnt - agentCnt
			devs[from] = true
			if dayIdx >= 0 && dayIdx < days {
				out.Days[dayIdx].Agent += agentCnt
				out.Days[dayIdx].Human += totalCnt - agentCnt
			}
		}
		out.Devices = len(devs)
		return out, rows.Err()
	}

	var b strings.Builder
	args := []any{project}
	b.WriteString(`SELECT journal_dev, path, path_raw, op_time, user_email, session FROM journal_ops WHERE project = ?`)
	if !allTime {
		su := start.UTC()
		b.WriteString(` AND (op_unix > ? OR (op_unix = ? AND op_nsec >= ?))`)
		args = append(args, su.Unix(), su.Unix(), int32(su.Nanosecond()))
	}
	cleanPfx := ""
	if prefix != "" {
		cleanPfx = strings.TrimSuffix(prefix, "/") + "/"
		if okPfx {
			b.WriteString(` AND path >= ? AND path < ?`)
			args = append(args, loPfx, hiPfx)
		}
	}
	appendHistWhere(&b, &args, f, journal.Op{}, false)

	rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return out, err
	}
	defer rows.Close()

	devs := map[string]bool{}
	for rows.Next() {
		var from, p, pathRaw, opTime, user, sess string
		if err := rows.Scan(&from, &p, &pathRaw, &opTime, &user, &sess); err != nil {
			return out, err
		}
		p = decodeOpPath(p, pathRaw)
		if !vis.canRead(p) {
			continue
		}
		if cleanPfx != "" && !strings.HasPrefix(p, cleanPfx) {
			continue
		}
		ts, _ := time.Parse(time.RFC3339Nano, opTime)
		op := journal.Op{Path: p, User: user, Session: sess, Time: ts.UTC()}
		if !f.keepOp(&op, from) || (!allTime && op.Time.Before(start)) {
			continue
		}
		dayIdx, ok := index[op.Time.In(loc).Format("2006-01-02")]
		if !ok && (!allTime || !op.Time.Before(start)) {
			continue
		}
		out.Total++
		devs[from] = true
		if sess != "" {
			out.Agent++
		} else {
			out.Human++
		}
		if ok {
			if sess != "" {
				out.Days[dayIdx].Agent++
			} else {
				out.Days[dayIdx].Human++
			}
		}
	}
	out.Devices = len(devs)
	return out, rows.Err()
}

// chainSegmentsBatch resolves the move segment chains for all paths inside tx using
// batched BFS queries over project_move_halves (avoiding per-candidate N+1 queries).
func (s *OpStore) chainSegmentsBatch(ctx context.Context, tx *sql.Tx, project string, paths []string) ([][]segment, error) {
	type chainState struct {
		cur   string
		upper time.Time
		seen  map[string]bool
		segs  []segment
		done  bool
	}
	type keyPair struct{ dev, blob string }

	states := make([]chainState, len(paths))
	for i, p := range paths {
		states[i] = chainState{
			cur:  p,
			seen: map[string]bool{p: true},
		}
	}

	const chunkLimit = 500
	for hop := 0; hop < maxChain; hop++ {
		pathSet := map[string]struct{}{}
		for i := range states {
			if !states[i].done {
				pathSet[states[i].cur] = struct{}{}
			}
		}
		if len(pathSet) == 0 {
			break
		}
		curPaths := make([]string, 0, len(pathSet))
		for p := range pathSet {
			curPaths = append(curPaths, p)
		}
		sort.Strings(curPaths)

		keysByPath := make(map[string][]keyPair, len(curPaths))
		needKeys := map[keyPair]bool{}
		needBlobsMap := map[string]struct{}{}
		for start := 0; start < len(curPaths); start += chunkLimit {
			end := min(start+chunkLimit, len(curPaths))
			batch := curPaths[start:end]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT DISTINCT path, dev, blob FROM project_move_halves WHERE project = ? AND half_kind = 'C' AND path IN (`)
			for i, p := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, sqlPathKey(p))
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var pKey, dev, blob string
				if err := rows.Scan(&pKey, &dev, &blob); err != nil {
					rows.Close()
					return nil, err
				}
				p := decodeSQLPathKey(pKey)
				kp := keyPair{dev: dev, blob: blob}
				keysByPath[p] = append(keysByPath[p], kp)
				needKeys[kp] = true
				needBlobsMap[blob] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}

		for i := range states {
			st := &states[i]
			if st.done {
				continue
			}
			if len(keysByPath[st.cur]) == 0 {
				st.segs = append(st.segs, segment{Path: st.cur, To: st.upper})
				st.done = true
			}
		}
		if len(needBlobsMap) == 0 {
			break
		}

		needBlobs := make([]string, 0, len(needBlobsMap))
		for bl := range needBlobsMap {
			needBlobs = append(needBlobs, bl)
		}
		sort.Strings(needBlobs)

		type bucket struct {
			creates []moveHalf
			deletes []moveHalf
		}
		buckets := map[keyPair]*bucket{}
		for start := 0; start < len(needBlobs); start += chunkLimit {
			end := min(start+chunkLimit, len(needBlobs))
			batch := needBlobs[start:end]
			var b strings.Builder
			args := make([]any, 0, 1+len(batch))
			args = append(args, project)
			b.WriteString(`SELECT half_kind, path, blob, dev, op_time FROM project_move_halves WHERE project = ? AND blob IN (`)
			for i, bl := range batch {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteByte('?')
				args = append(args, bl)
			}
			b.WriteByte(')')
			rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var hk, pKey, blob, dev, opTime string
				if err := rows.Scan(&hk, &pKey, &blob, &dev, &opTime); err != nil {
					rows.Close()
					return nil, err
				}
				kp := keyPair{dev: dev, blob: blob}
				if !needKeys[kp] {
					continue
				}
				bk := buckets[kp]
				if bk == nil {
					bk = &bucket{}
					buckets[kp] = bk
				}
				ts, _ := time.Parse(time.RFC3339Nano, opTime)
				mh := moveHalf{
					path: decodeSQLPathKey(pKey),
					blob: blob,
					dev:  dev,
					at:   ts.UTC(),
				}
				if hk == "C" {
					bk.creates = append(bk.creates, mh)
				} else {
					bk.deletes = append(bk.deletes, mh)
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, err
			}
			rows.Close()
		}

		// Invert paired moves per (dev, blob) by target path so state lookup is O(1).
		inboundByKeyTo := make(map[keyPair]map[string][]inbound, len(buckets))
		for kp, bk := range buckets {
			mi := pairMoves(bk.creates, bk.deletes)
			byTo := map[string][]inbound{}
			for src, evs := range mi {
				for _, e := range evs {
					if e.To != "" {
						byTo[e.To] = append(byTo[e.To], inbound{from: src, hop: e.hop()})
					}
				}
			}
			inboundByKeyTo[kp] = byTo
		}

		for i := range states {
			st := &states[i]
			if st.done {
				continue
			}
			var inbounds []inbound
			for _, kp := range keysByPath[st.cur] {
				if list := inboundByKeyTo[kp][st.cur]; len(list) > 0 {
					inbounds = append(inbounds, list...)
				}
			}
			if len(inbounds) != 1 || st.seen[inbounds[0].from] {
				st.segs = append(st.segs, segment{Path: st.cur, To: st.upper})
				st.done = true
				continue
			}
			st.segs = append(st.segs, segment{Path: st.cur, From: inbounds[0].hop, To: st.upper})
			st.seen[inbounds[0].from] = true
			st.cur, st.upper = inbounds[0].from, inbounds[0].hop
		}
	}

	out := make([][]segment, len(states))
	for i := range states {
		out[i] = states[i].segs
	}
	return out, nil
}

// HistoryEmptied lists live 0-byte regular files that previously had >0 byte
// content along their visible move chain.
func (s *OpStore) HistoryEmptied(ctx context.Context, project string, vis pathFilter) ([]string, error) {
	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND size = 0 AND link = ''`), project)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return nil, err
		}
		p = decodeSQLPathKey(p)
		if vis.canRead(p) {
			candidates = append(candidates, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		_ = tx.Commit()
		return []string{}, nil
	}

	chains, err := s.chainSegmentsBatch(ctx, tx, project, candidates)
	if err != nil {
		return nil, err
	}

	// Query journal_ops once in chunks over the union of all chain paths instead of per candidate.
	allPathSet := map[string]struct{}{}
	for _, ch := range chains {
		for _, seg := range ch {
			allPathSet[seg.Path] = struct{}{}
		}
	}
	allPaths := make([]string, 0, len(allPathSet))
	for p := range allPathSet {
		allPaths = append(allPaths, p)
	}
	sort.Strings(allPaths)

	type emptyCheckOp struct {
		opTime time.Time
		kind   string
		path   string
		blob   string
		size   int64
		link   string
		win    []byte
	}
	opsByPath := make(map[string][]emptyCheckOp, len(allPaths))
	const chunkLimit = 500
	for start := 0; start < len(allPaths); start += chunkLimit {
		end := min(start+chunkLimit, len(allPaths))
		batch := allPaths[start:end]
		var b strings.Builder
		args := make([]any, 0, 1+len(batch))
		args = append(args, project)
		b.WriteString(`SELECT op_time, kind, path, path_raw, blob, size, link, win FROM journal_ops WHERE project = ? AND path IN (`)
		for i, cp := range batch {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			cpUTF8, _ := encodeOpPath(cp)
			args = append(args, cpUTF8)
		}
		b.WriteByte(')')
		opRows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return nil, err
		}
		for opRows.Next() {
			var opTimeStr, kind, opPath, opPathRaw, blob, link string
			var sz int64
			var win []byte
			if err := opRows.Scan(&opTimeStr, &kind, &opPath, &opPathRaw, &blob, &sz, &link, &win); err != nil {
				opRows.Close()
				return nil, err
			}
			opPath = decodeOpPath(opPath, opPathRaw)
			if !vis.canRead(opPath) {
				continue
			}
			ts, _ := time.Parse(time.RFC3339Nano, opTimeStr)
			winCopy := make([]byte, len(win))
			copy(winCopy, win)
			opsByPath[opPath] = append(opsByPath[opPath], emptyCheckOp{
				opTime: ts.UTC(),
				kind:   kind,
				path:   opPath,
				blob:   blob,
				size:   sz,
				link:   link,
				win:    winCopy,
			})
		}
		if err := opRows.Err(); err != nil {
			opRows.Close()
			return nil, err
		}
		opRows.Close()
	}
	_ = tx.Commit()

	paths := []string{}
	for i, p := range candidates {
		chain := chains[i]
		seenSegPath := make(map[string]struct{}, len(chain))
		var chainOps []emptyCheckOp
		for _, seg := range chain {
			if _, ok := seenSegPath[seg.Path]; ok {
				continue
			}
			seenSegPath[seg.Path] = struct{}{}
			chainOps = append(chainOps, opsByPath[seg.Path]...)
		}
		sort.Slice(chainOps, func(a, b int) bool {
			return bytes.Compare(chainOps[a].win, chainOps[b].win) < 0
		})
		had := false
		for _, op := range chainOps {
			if op.kind == journal.KindDelete {
				if op.path == p {
					had = false
				}
				continue
			}
			if op.kind != journal.KindPut || op.link != "" || op.size <= 0 || !isBlobSHA(op.blob) {
				continue
			}
			if inSegments(chain, op.path, op.opTime) {
				had = true
			}
		}
		if had {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

func (s *OpStore) nextLeaseOwner() string {
	return fmt.Sprintf("%d-%d", time.Now().UTC().UnixNano(), s.leaseSeq.Add(1))
}

func (s *OpStore) tryAcquireOpLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	now := time.Now().UTC().UnixNano()
	exp := now + ttl.Nanoseconds()
	res, err := s.w.ExecContext(ctx, s.q(`INSERT INTO op_leases (name, owner, expires_at) VALUES (?,?,?)
		ON CONFLICT (name) DO UPDATE SET owner = excluded.owner, expires_at = excluded.expires_at
		WHERE op_leases.expires_at <= ? OR op_leases.owner = ?`),
		name, owner, exp, now, owner)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *OpStore) releaseOpLease(name, owner string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = s.w.ExecContext(ctx, s.q(`DELETE FROM op_leases WHERE name = ? AND owner = ?`), name, owner)
}

// ClearDirtyDataPaths removes processed paths from data_dirty only when their
// queued gen does not exceed maxGen[path] and their build epoch does not exceed
// maxEpoch (so newer concurrent writes or Data re-enables remain queued).
func (s *OpStore) ClearDirtyDataPaths(ctx context.Context, project string, paths []string, maxGen map[string]int64, maxEpoch int64) error {
	return s.clearDirtyDataPaths(ctx, project, paths, maxGen, func(string) int64 { return maxEpoch })
}

func (s *OpStore) clearDirtyDataPaths(ctx context.Context, project string, paths []string, maxGen map[string]int64, maxEpoch func(string) int64) error {
	if len(paths) == 0 {
		return nil
	}
	sorted := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)
	const chunkSize = 100
	for start := 0; start < len(sorted); start += chunkSize {
		end := min(start+chunkSize, len(sorted))
		chunk := sorted[start:end]
		tx, err := s.w.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		var b strings.Builder
		var args []any
		if s.d == dialectPostgres {
			b.WriteString(`DELETE FROM data_dirty d USING (SELECT d2.ctid FROM data_dirty d2 JOIN (VALUES `)
			args = make([]any, 0, 1+3*len(chunk))
			for i, p := range chunk {
				if i > 0 {
					b.WriteByte(',')
				}
				b.WriteString(`(CAST(? AS TEXT),CAST(? AS BIGINT),CAST(? AS BIGINT))`)
				args = append(args, sqlPathKey(p), maxGen[p], maxEpoch(p))
			}
			b.WriteString(`) AS v(path, max_gen, max_epoch) ON d2.project = ? AND d2.path = v.path AND d2.gen <= v.max_gen AND d2.epoch <= v.max_epoch ORDER BY d2.path COLLATE "C" ASC FOR UPDATE) s WHERE d.ctid = s.ctid`)
			args = append(args, project)
		} else {
			b.WriteString(`DELETE FROM data_dirty WHERE project = ? AND (`)
			args = make([]any, 0, 1+3*len(chunk))
			args = append(args, project)
			for i, p := range chunk {
				if i > 0 {
					b.WriteString(` OR `)
				}
				b.WriteString(`(path = ? AND gen <= ? AND epoch <= ?)`)
				args = append(args, sqlPathKey(p), maxGen[p], maxEpoch(p))
			}
			b.WriteByte(')')
		}
		if _, err := tx.ExecContext(ctx, s.q(b.String()), args...); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// HasDirtyData reports whether any paths remain queued in data_dirty for project.
func (s *OpStore) HasDirtyData(ctx context.Context, project string) (bool, error) {
	var one int
	err := s.r.QueryRowContext(ctx, s.q(`SELECT 1 FROM data_dirty WHERE project = ? LIMIT 1`), project).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *OpStore) queueDirtyPathsChunked(ctx context.Context, project string, paths []string, epoch int64) error {
	if len(paths) == 0 {
		return nil
	}
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	nowStr := dataTime(time.Now())
	rows := make([][]any, 0, len(sorted))
	seen := make(map[string]struct{}, len(sorted))
	for _, p := range sorted {
		k := sqlPathKey(p)
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		rows = append(rows, []any{project, k, int64(0), epoch, nowStr})
	}
	suffix := ` ON CONFLICT (project, path) DO UPDATE SET epoch = CASE WHEN excluded.epoch > data_dirty.epoch THEN excluded.epoch ELSE data_dirty.epoch END, queued_at = excluded.queued_at`
	// Commit in small 200-row transactions so queueing 50k paths on cold pods never
	// pins data_dirty row locks across an entire multi-second transaction.
	const chunkSize = 200
	for start := 0; start < len(rows); start += chunkSize {
		end := min(start+chunkSize, len(rows))
		tx, err := s.w.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err := s.execBatchInsert(ctx, tx,
			`INSERT INTO data_dirty (project, path, gen, epoch, queued_at) VALUES `,
			`(?,?,?,?,?)`,
			suffix, chunkSize, rows[start:end],
		); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// RunDirtyDataPass acquires a short-TTL lease without holding any SQL write
// connection or transaction across fn(batch). Returns errDirtyLeaseBusy if
// another worker holds the lease. Reads snapshot dirty (path, gen, epoch) rows
// using the read pool, runs fn outside any SQL connection, then deletes only
// rows whose gen <= snapshot gen AND epoch <= snapshot epoch.
func (s *OpStore) RunDirtyDataPass(ctx context.Context, project string, limit int, fn func(txPaths []string) (processed []string, err error)) (int, error) {
	if limit <= 0 {
		limit = 200
	}
	leaseName := "dirty:" + project
	leaseOwner := s.nextLeaseOwner()
	gotLease, err := s.tryAcquireOpLease(ctx, leaseName, leaseOwner, 5*time.Minute)
	if err != nil {
		return 0, err
	}
	if !gotLease {
		return 0, errDirtyLeaseBusy
	}
	defer s.releaseOpLease(leaseName, leaseOwner)

	orderCol := "path"
	if s.d == dialectPostgres {
		orderCol = `path COLLATE "C"`
	}
	rows, err := s.r.QueryContext(ctx, s.q(fmt.Sprintf(`SELECT path, gen, epoch FROM data_dirty WHERE project = ? ORDER BY %s ASC LIMIT ?`, orderCol)), project, limit)
	if err != nil {
		return 0, err
	}
	var batch []string
	gens := map[string]int64{}
	epochs := map[string]int64{}
	for rows.Next() {
		var p string
		var gen, ep int64
		if err := rows.Scan(&p, &gen, &ep); err != nil {
			rows.Close()
			return 0, err
		}
		p = decodeSQLPathKey(p)
		batch = append(batch, p)
		gens[p] = gen
		epochs[p] = ep
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(batch) == 0 {
		return 0, nil
	}

	done, err := fn(batch)
	if err != nil {
		return 0, err
	}
	if len(done) == 0 {
		return 0, nil
	}

	if err := s.clearDirtyDataPaths(ctx, project, done, gens, func(p string) int64 { return epochs[p] }); err != nil {
		return 0, err
	}
	return len(done), nil
}

// MarkAllDataFilesDirty queues every live JSON/Markdown path when Data indexing
// is enabled or recovering an epoch.
func (s *OpStore) MarkAllDataFilesDirty(ctx context.Context, project string, epoch int64) error {
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT path FROM project_files WHERE project = ?`), project)
	if err != nil {
		return err
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return err
		}
		p = decodeSQLPathKey(p)
		if dataExt(p) {
			paths = append(paths, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return s.queueDirtyPathsChunked(ctx, project, paths, epoch)
}

// ReconcileDataDirtyLeased acquires the shared dirty:<project> lease before
// reading existing data_items winners and queueing mismatched data_dirty paths.
func (s *OpStore) ReconcileDataDirtyLeased(ctx context.Context, project string, loadKnown func() (map[string]dataKnown, error), epoch int64) error {
	leaseName := "dirty:" + project
	leaseOwner := s.nextLeaseOwner()
	gotLease, err := s.tryAcquireOpLease(ctx, leaseName, leaseOwner, 5*time.Minute)
	if err != nil {
		return err
	}
	if !gotLease {
		return errDirtyLeaseBusy
	}
	defer s.releaseOpLease(leaseName, leaseOwner)
	known, err := loadKnown()
	if err != nil {
		return err
	}
	return s.ReconcileDataDirty(ctx, project, known, epoch)
}

// ReconcileDataDirty diffs materialized project_files against the existing SQL
// data_items winners (`known`) on epoch change or legacy recovery, queueing any
// missing, stale, or newly tombstoned data paths into data_dirty.
func (s *OpStore) ReconcileDataDirty(ctx context.Context, project string, known map[string]dataKnown, epoch int64) error {
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT path, deleted, blob, link, win FROM project_files WHERE project = ?`), project)
	if err != nil {
		return err
	}
	var dirty []string
	for rows.Next() {
		var p, blob, link string
		var deleted int
		var win []byte
		if err := rows.Scan(&p, &deleted, &blob, &link, &win); err != nil {
			rows.Close()
			return err
		}
		p = decodeSQLPathKey(p)
		k, hasKnown := known[p]
		isLive := deleted == 0 && isDataFile(p, FileInfo{Blob: blob, Link: link})
		if isLive {
			if !hasKnown || k.deleted || k.win != string(win) {
				dirty = append(dirty, p)
			}
		} else if hasKnown && !k.deleted {
			dirty = append(dirty, p)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return s.queueDirtyPathsChunked(ctx, project, dirty, epoch)
}

// ArchiveBatch packs committed ops beyond ops_archive_cursor into an immutable
// gzipped JSONL object `archive/ops/<start>-<end>.jsonl.gz` on backend (off the
// critical write path and without holding SQL write connections during upload)
// and advances the cursor cleanly.
func (s *OpStore) ArchiveBatch(ctx context.Context, project string, be remote.Backend, maxOps int) (int, error) {
	if be == nil {
		return 0, nil
	}
	if maxOps <= 0 {
		maxOps = 5000
	}
	leaseName := "archive:" + project
	leaseOwner := s.nextLeaseOwner()
	gotLease, err := s.tryAcquireOpLease(ctx, leaseName, leaseOwner, 2*time.Minute)
	if err != nil {
		return 0, err
	}
	if !gotLease {
		return 0, nil
	}
	defer s.releaseOpLease(leaseName, leaseOwner)

	var archivedSeq int64
	err = s.r.QueryRowContext(ctx, s.q(`SELECT archived_seq FROM ops_archive_cursor WHERE project = ?`), project).Scan(&archivedSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT server_seq, journal_dev, device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
		FROM journal_ops WHERE project = ? AND server_seq > ? ORDER BY server_seq ASC LIMIT ?`),
		project, archivedSeq, maxOps)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ops []journal.Op
	var startSeq, endSeq int64
	for rows.Next() {
		var seq int64
		var jdev, opTime, mtime, pathRaw string
		var mode int64
		var op journal.Op
		if err := rows.Scan(
			&seq, &jdev, &op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
			&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
			&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
		); err != nil {
			return 0, err
		}
		op.Path = decodeOpPath(op.Path, pathRaw)
		op.Mode = uint32(mode)
		op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		if startSeq == 0 {
			startSeq = seq
		}
		endSeq = seq
		ops = append(ops, op)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil || len(ops) == 0 {
		return 0, rowsErr
	}
	raw, err := journal.Marshal(ops)
	if err != nil {
		return 0, err
	}
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	if _, err := zw.Write(raw); err != nil {
		return 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	key := fmt.Sprintf("archive/ops/%012d-%012d.jsonl.gz", startSeq, endSeq)
	payload := gzBuf.Bytes()
	if cp, ok := be.(remote.ConditionalPutter); ok {
		_, err = cp.PutIf(ctx, key, bytes.NewReader(payload), int64(len(payload)), remote.VersionAbsent)
		if err != nil && !errors.Is(err, remote.ErrVersionMismatch) {
			return 0, err
		}
	} else {
		if err := be.Put(ctx, key, bytes.NewReader(payload), int64(len(payload))); err != nil {
			return 0, err
		}
	}
	cursorQuery := s.q(`INSERT INTO ops_archive_cursor (project, archived_seq, updated_at) VALUES (?,?,?)
		ON CONFLICT (project) DO UPDATE SET archived_seq = CASE WHEN excluded.archived_seq > ops_archive_cursor.archived_seq THEN excluded.archived_seq ELSE ops_archive_cursor.archived_seq END, updated_at = excluded.updated_at`)
	cursorArgs := []any{project, endSeq, time.Now().UTC().Format(time.RFC3339Nano)}
	_, err = s.w.ExecContext(ctx, cursorQuery, cursorArgs...)
	return len(ops), err
}

// DeviceSeqCoverage returns the highest committed dev_seq per journal_dev
// for a project from journal_dev_heads so causal receipt checks avoid scanning
// full journal_ops.
func (s *OpStore) DeviceSeqCoverage(ctx context.Context, project string) (map[string]int64, error) {
	return s.deviceSeqCoverageWith(ctx, s.r, project)
}

func (s *OpStore) deviceSeqCoverageWith(ctx context.Context, q opQuerier, project string) (map[string]int64, error) {
	rows, err := q.QueryContext(ctx, s.q(`SELECT journal_dev, max_dev_seq FROM journal_dev_heads WHERE project = ? AND max_dev_seq > 0`), project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var dev string
		var seq int64
		if err := rows.Scan(&dev, &seq); err != nil {
			return nil, err
		}
		out[dev] = seq
	}
	return out, rows.Err()
}

// ProjectStateAndCoversReceipts reads (seq, rev) and checks whether all causal
// receipts in rcs are already committed in a single snapshot-isolated transaction.
func (s *OpStore) ProjectStateAndCoversReceipts(ctx context.Context, project string, rcs []journalReceipt) (seq, rev int64, covered bool, err error) {
	if len(rcs) == 0 {
		seq, rev, err = s.ProjectState(ctx, project)
		return seq, rev, err == nil, err
	}
	tx, err := s.beginReadSnapshotTx(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	defer tx.Rollback()

	err = tx.QueryRowContext(ctx, s.q(`SELECT seq, rev FROM project_seq WHERE project = ?`), project).Scan(&seq, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		seq, rev = 0, 0
	} else if err != nil {
		return 0, 0, false, err
	}

	needDevs := map[string]int64{}
	for _, rc := range rcs {
		if rc.dev == "" || rc.seq <= 0 {
			continue
		}
		if rc.seq > needDevs[rc.dev] {
			needDevs[rc.dev] = rc.seq
		}
	}
	if len(needDevs) == 0 {
		_ = tx.Commit()
		return seq, rev, true, nil
	}

	var b strings.Builder
	args := make([]any, 0, 1+len(needDevs))
	args = append(args, project)
	b.WriteString(`SELECT journal_dev, max_dev_seq FROM journal_dev_heads WHERE project = ? AND journal_dev IN (`)
	devs := make([]string, 0, len(needDevs))
	for d := range needDevs {
		devs = append(devs, d)
	}
	sort.Strings(devs)
	for i, d := range devs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		args = append(args, d)
	}
	b.WriteByte(')')
	rows, err := tx.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return 0, 0, false, err
	}
	have := make(map[string]int64, len(devs))
	for rows.Next() {
		var dev string
		var maxSeq int64
		if err := rows.Scan(&dev, &maxSeq); err != nil {
			rows.Close()
			return 0, 0, false, err
		}
		have[dev] = maxSeq
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, 0, false, err
	}
	rows.Close()
	_ = tx.Commit()

	for d, want := range needDevs {
		if have[d] < want {
			return seq, rev, false, nil
		}
	}
	return seq, rev, true, nil
}

// HasReceipt checks whether (dev, >=seq) has already committed to OpStore.
func (s *OpStore) HasReceipt(ctx context.Context, project, dev string, seq int64) (bool, error) {
	if dev == "" || seq <= 0 {
		return true, nil
	}
	var one int
	err := s.r.QueryRowContext(ctx, s.q(`SELECT 1 FROM journal_ops WHERE project = ? AND journal_dev = ? AND dev_seq >= ? LIMIT 1`), project, dev, seq).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// PathOps returns every committed op touching path ordered by win ASC (journal.Less).
func (s *OpStore) PathOps(ctx context.Context, project, path string) ([]journal.Op, error) {
	pUTF8, _ := encodeOpPath(path)
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
		FROM journal_ops WHERE project = ? AND path = ? ORDER BY win ASC`), project, pUTF8)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ops []journal.Op
	for rows.Next() {
		var op journal.Op
		var opTime, mtime, pathRaw string
		var mode int64
		if err := rows.Scan(
			&op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
			&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
			&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
		); err != nil {
			return nil, err
		}
		op.Path = decodeOpPath(op.Path, pathRaw)
		if op.Path != path {
			continue
		}
		op.Mode = uint32(mode)
		op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		ops = append(ops, op)
	}
	return ops, rows.Err()
}

// FindVersionInChain returns the earliest put op matching sha along path's move chain.
func (s *OpStore) FindVersionInChain(ctx context.Context, project, path, sha string) (journal.Op, bool, error) {
	chain, err := s.ChainSegments(ctx, project, path)
	if err != nil {
		return journal.Op{}, false, err
	}
	if len(chain) == 0 {
		return journal.Op{}, false, nil
	}
	var b strings.Builder
	args := []any{project, sha, journal.KindPut}
	b.WriteString(`SELECT device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
		FROM journal_ops WHERE project = ? AND blob = ? AND kind = ? AND path IN (`)
	for i, seg := range chain {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		segUTF8, _ := encodeOpPath(seg.Path)
		args = append(args, segUTF8)
	}
	b.WriteString(`) ORDER BY win ASC`)
	rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return journal.Op{}, false, err
	}
	defer rows.Close()
	var best journal.Op
	found := false
	for rows.Next() {
		var op journal.Op
		var opTime, mtime, pathRaw string
		var mode int64
		if err := rows.Scan(
			&op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
			&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
			&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
		); err != nil {
			return journal.Op{}, false, err
		}
		op.Path = decodeOpPath(op.Path, pathRaw)
		op.Mode = uint32(mode)
		op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		if !inSegments(chain, op.Path, op.Time) {
			continue
		}
		if !found || journal.Less(op, best) {
			best, found = op, true
		}
	}
	return best, found, rows.Err()
}

// LoadRunOps loads only the ops for paths touched by sel, grouped by journal_dev,
// so planUndoJournals produces the exact same plan as loading full journals.
func (s *OpStore) LoadRunOps(ctx context.Context, project string, sel undoSel) ([]sourcedJournal, error) {
	var q string
	var args []any
	if sel.Session != "" {
		q = `SELECT DISTINCT path FROM journal_ops WHERE project = ? AND journal_dev = ? AND session = ?`
		args = []any{project, sel.Device, sel.Session}
	} else {
		q = `SELECT DISTINCT path FROM journal_ops WHERE project = ? AND journal_dev = ? AND note = ? AND session = ''`
		args = []any{project, sel.Device, sel.Note}
	}
	pr, err := s.r.QueryContext(ctx, s.q(q), args...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for pr.Next() {
		var p string
		if err := pr.Scan(&p); err != nil {
			pr.Close()
			return nil, err
		}
		paths = append(paths, p)
	}
	pr.Close()
	if err := pr.Err(); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	var b strings.Builder
	qargs := []any{project}
	b.WriteString(`SELECT journal_dev, device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
		FROM journal_ops WHERE project = ? AND path IN (`)
	for i, p := range paths {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteByte('?')
		qargs = append(qargs, p)
	}
	b.WriteString(`) ORDER BY journal_dev ASC, dev_seq ASC`)
	rows, err := s.r.QueryContext(ctx, s.q(b.String()), qargs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byDev := map[string][]journal.Op{}
	var order []string
	for rows.Next() {
		var jdev, opTime, mtime, pathRaw string
		var mode int64
		var op journal.Op
		if err := rows.Scan(
			&jdev, &op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
			&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
			&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
		); err != nil {
			return nil, err
		}
		op.Path = decodeOpPath(op.Path, pathRaw)
		op.Mode = uint32(mode)
		op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		if mtime != "" {
			op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
		}
		if _, exists := byDev[jdev]; !exists {
			order = append(order, jdev)
		}
		byDev[jdev] = append(byDev[jdev], op)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]sourcedJournal, len(order))
	for i, dev := range order {
		out[i] = sourcedJournal{From: dev, Ops: byDev[dev]}
	}
	return out, nil
}

// FileRecord returns the materialized row (live or tombstone) and its win key for path.
func (s *OpStore) FileRecord(ctx context.Context, project, path string) (fi FileInfo, deleted, exists bool, win []byte, err error) {
	var opTime string
	var mode int64
	var del int
	err = s.r.QueryRowContext(ctx, s.q(`SELECT win, blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq, deleted
		FROM project_files WHERE project = ? AND path = ?`), project, sqlPathKey(path)).Scan(
		&win, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime, &fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq, &del,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return FileInfo{}, false, false, nil, nil
	}
	if err != nil {
		return FileInfo{}, false, false, nil, err
	}
	if opTime != "" {
		fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
	}
	fi.Mode = uint32(mode)
	return fi, del != 0, true, win, nil
}

// ListJournals returns virtual journal/<dev>.jsonl entries backed by journal_dev_heads.
func (s *OpStore) ListJournals(ctx context.Context, project string) ([]remote.Object, error) {
	rows, err := s.r.QueryContext(ctx, s.q(`SELECT journal_dev, total_bytes, updated_at
		FROM journal_dev_heads WHERE project = ? AND total_bytes > 0 ORDER BY journal_dev ASC`), project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []remote.Object
	for rows.Next() {
		var dev, updatedAt string
		var totalBytes int64
		if err := rows.Scan(&dev, &totalBytes, &updatedAt); err != nil {
			return nil, err
		}
		var ts time.Time
		if updatedAt != "" {
			ts, _ = time.Parse(time.RFC3339Nano, updatedAt)
		}
		out = append(out, remote.Object{
			Key:      "journal/" + dev + ".jsonl",
			Size:     totalBytes,
			Modified: ts,
		})
	}
	return out, rows.Err()
}

// JournalExists reports whether OpStore holds any ops/head for jdev.
func (s *OpStore) JournalExists(ctx context.Context, project, jdev string) (bool, error) {
	var one int
	err := s.r.QueryRowContext(ctx, s.q(`SELECT 1 FROM journal_dev_heads WHERE project = ? AND journal_dev = ? AND total_bytes > 0`), project, jdev).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// JournalHead returns the current dev head metadata for (project, jdev).
func (s *OpStore) JournalHead(ctx context.Context, project, jdev string) (maxSeq, totalBytes int64, shaHex string, found bool, err error) {
	return s.journalHeadWith(ctx, s.r, project, jdev)
}

func (s *OpStore) journalHeadWith(ctx context.Context, q opQuerier, project, jdev string) (maxSeq, totalBytes int64, shaHex string, found bool, err error) {
	rows, err := q.QueryContext(ctx, s.q(`SELECT max_dev_seq, total_bytes, sha_hex
		FROM journal_dev_heads WHERE project = ? AND journal_dev = ?`), project, jdev)
	if err != nil {
		return 0, 0, "", false, err
	}
	defer rows.Close()
	if !rows.Next() {
		if rerr := rows.Err(); rerr != nil {
			return 0, 0, "", false, rerr
		}
		return 0, 0, "", false, nil
	}
	if err := rows.Scan(&maxSeq, &totalBytes, &shaHex); err != nil {
		return 0, 0, "", false, err
	}
	if err := rows.Err(); err != nil {
		return 0, 0, "", false, err
	}
	return maxSeq, totalBytes, shaHex, true, nil
}

// FindJournalTail resolves whether a legacy offset+prefix_sha256 matches either the
// exact tail head (afterSeq == headSeq) or an interior committed op offset.
func (s *OpStore) FindJournalTail(ctx context.Context, project, jdev string, offset int64, prefixSHA string) (afterSeq, maxSeq, headBytes int64, headSHA string, exists, tailHit bool, err error) {
	maxSeq, headBytes, headSHA, exists, err = s.JournalHead(ctx, project, jdev)
	if err != nil || !exists || headBytes == 0 {
		return 0, 0, 0, "", exists && headBytes > 0, false, err
	}
	if offset == 0 && prefixSHA == "" {
		return 0, maxSeq, headBytes, headSHA, true, false, nil
	}
	if offset == headBytes && strings.EqualFold(prefixSHA, headSHA) {
		return maxSeq, maxSeq, headBytes, headSHA, true, true, nil
	}
	err = s.r.QueryRowContext(ctx, s.q(`SELECT dev_seq FROM journal_ops
		WHERE project = ? AND journal_dev = ? AND end_offset = ? AND prefix_sha = ? LIMIT 1`),
		project, jdev, offset, strings.ToLower(prefixSHA),
	).Scan(&afterSeq)
	if err == nil {
		return afterSeq, maxSeq, headBytes, headSHA, true, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, maxSeq, headBytes, headSHA, true, false, nil
	}
	return 0, 0, 0, "", false, false, err
}

// FindFilteredJournalTail resolves (offset, prefixSHA) against the visibility-filtered
// canonical JSONL stream for (project, jdev).
func (s *OpStore) FindFilteredJournalTail(ctx context.Context, project, jdev string, offset int64, prefixSHA string, filter pathFilter) (afterSeq, headBytes int64, headSHA string, exists, tailHit bool, err error) {
	_, headBytes, headSHA, exists, err = s.JournalHead(ctx, project, jdev)
	if err != nil || !exists || headBytes == 0 {
		return 0, 0, "", exists && headBytes > 0, false, err
	}
	if offset <= 0 || prefixSHA == "" {
		return 0, headBytes, headSHA, true, false, nil
	}
	var errTailMatch = errors.New("filtered tail matched")
	var errTailMiss = errors.New("filtered tail missed")
	h := sha256.New()
	var total, lastMatchedSeq int64
	streamErr := s.streamJournalOpsBoundedSeq(ctx, project, jdev, 0, 0, filter, headBytes >= largeLegacyJournalBytes, func(seq int64, line []byte) error {
		next := total + int64(len(line))
		if next > offset {
			return errTailMiss
		}
		_, _ = h.Write(line)
		total = next
		lastMatchedSeq = seq
		if total == offset {
			if strings.EqualFold(hex.EncodeToString(h.Sum(nil)), prefixSHA) {
				return errTailMatch
			}
			return errTailMiss
		}
		return nil
	})
	switch {
	case errors.Is(streamErr, errTailMatch):
		return lastMatchedSeq, headBytes, headSHA, true, true, nil
	case streamErr == nil || errors.Is(streamErr, errTailMiss):
		return 0, headBytes, headSHA, true, false, nil
	default:
		return 0, 0, "", false, false, streamErr
	}
}

// StreamJournalOps streams canonical JSONL lines for (project, jdev) with
// dev_seq > afterSeq in bounded 5,000-row keyset pages, applying filter when set.
func (s *OpStore) StreamJournalOps(ctx context.Context, project, jdev string, afterSeq int64, filter pathFilter, fn func(line []byte) error) error {
	return s.StreamJournalOpsBounded(ctx, project, jdev, afterSeq, 0, filter, false, fn)
}

// StreamJournalOpsBounded is like StreamJournalOps, optionally bounding dev_seq
// to maxDevSeq (> 0) and holding the per-store large-page slot strictly around each
// SQL page query (never across fn(line) network writes).
func (s *OpStore) StreamJournalOpsBounded(ctx context.Context, project, jdev string, afterSeq, maxDevSeq int64, filter pathFilter, limitLargeSQL bool, fn func(line []byte) error) error {
	return s.streamJournalOpsBoundedSeq(ctx, project, jdev, afterSeq, maxDevSeq, filter, limitLargeSQL, func(_ int64, line []byte) error {
		return fn(line)
	})
}

func (s *OpStore) streamJournalOpsBoundedSeq(ctx context.Context, project, jdev string, afterSeq, maxDevSeq int64, filter pathFilter, limitLargeSQL bool, fn func(seq int64, line []byte) error) error {
	const pageSize = 5000
	cursor := afterSeq
	hiding := filter.hides()
	fetchPage := func(after int64) ([]journal.Op, int64, error) {
		if limitLargeSQL {
			release, err := s.acquireLargePage(ctx)
			if err != nil {
				return nil, after, err
			}
			defer release()
		}
		var rows *sql.Rows
		var err error
		if maxDevSeq > 0 {
			rows, err = s.r.QueryContext(ctx, s.q(`SELECT device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
				FROM journal_ops WHERE project = ? AND journal_dev = ? AND dev_seq > ? AND dev_seq <= ?
				ORDER BY dev_seq ASC LIMIT ?`), project, jdev, after, maxDevSeq, pageSize)
		} else {
			rows, err = s.r.QueryContext(ctx, s.q(`SELECT device, dev_seq, lamport, op_time, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime, path_raw
				FROM journal_ops WHERE project = ? AND journal_dev = ? AND dev_seq > ?
				ORDER BY dev_seq ASC LIMIT ?`), project, jdev, after, pageSize)
		}
		if err != nil {
			return nil, after, err
		}
		defer rows.Close()
		var batch []journal.Op
		nextCursor := after
		for rows.Next() {
			var op journal.Op
			var opTime, mtime, pathRaw string
			var mode int64
			if err := rows.Scan(
				&op.Device, &op.Seq, &op.Lamport, &opTime, &op.Kind, &op.Path,
				&op.Blob, &op.Base, &op.Size, &mode, &op.Link, &op.User, &op.UserName,
				&op.Author, &op.Note, &op.Session, &op.DeviceName, &mtime, &pathRaw,
			); err != nil {
				return nil, nextCursor, err
			}
			op.Path = decodeOpPath(op.Path, pathRaw)
			op.Mode = uint32(mode)
			op.Time, _ = time.Parse(time.RFC3339Nano, opTime)
			if mtime != "" {
				op.Mtime, _ = time.Parse(time.RFC3339Nano, mtime)
			}
			nextCursor = op.Seq
			batch = append(batch, op)
		}
		if err := rows.Err(); err != nil {
			return nil, nextCursor, err
		}
		return batch, nextCursor, nil
	}
	for {
		batch, nextCursor, err := fetchPage(cursor)
		if err != nil {
			return err
		}
		cursor = nextCursor
		for _, op := range batch {
			if hiding && !filter.canRead(op.Path) {
				continue
			}
			line, merr := marshalOpLine(op)
			if merr != nil {
				return merr
			}
			if werr := fn(op.Seq, line); werr != nil {
				return werr
			}
		}
		if len(batch) < pageSize {
			return nil
		}
	}
}

// FilteredJournalSize returns the exact byte length StreamJournalOps produces for (project, jdev, filter).
func (s *OpStore) FilteredJournalSize(ctx context.Context, project, jdev string, filter pathFilter) (int64, error) {
	var total int64
	err := s.StreamJournalOps(ctx, project, jdev, 0, filter, func(line []byte) error {
		total += int64(len(line))
		return nil
	})
	return total, err
}

// opWinHash computes a deterministic 16-byte hash of a binary winKey for compact comparisons.
func opWinHash(win []byte) string {
	sum := sha256.Sum256(win)
	return hex.EncodeToString(sum[:16])
}

// HasBlob reports whether project already has a committed op referencing blob.
func (s *OpStore) HasBlob(ctx context.Context, project, blob string) (bool, error) {
	if blob == "" {
		return false, nil
	}
	var one int
	err := s.r.QueryRowContext(ctx, s.q(`SELECT 1 FROM journal_ops WHERE project = ? AND blob = ? LIMIT 1`), project, blob).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// GetYDocHead reads the latest durable Yjs room head recorded in SQL for (project, path).
func (s *OpStore) GetYDocHead(ctx context.Context, project, path string) (sha, win string, found bool, err error) {
	err = s.r.QueryRowContext(ctx,
		s.q(`SELECT sha, win FROM ydoc_heads WHERE project = ? AND path = ?`),
		project, sqlPathKey(path),
	).Scan(&sha, &win)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, err
	}
	return sha, win, true, nil
}

// UpsertYDocHeadMonotonic inserts or advances ydoc_heads for (project, path)
// when win strictly advances replay order or fills in the win fence for the
// same sha. Returns updated=true when the row was inserted or updated.
func (s *OpStore) UpsertYDocHeadMonotonic(ctx context.Context, project, path, sha, win string) (bool, error) {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.w.ExecContext(ctx, s.q(`INSERT INTO ydoc_heads (project, path, sha, win, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (project, path) DO UPDATE
		SET sha = excluded.sha, win = excluded.win, updated_at = excluded.updated_at
		WHERE (ydoc_heads.win = '' AND ydoc_heads.sha = excluded.sha AND excluded.win != '')
		   OR (ydoc_heads.win != '' AND excluded.win > ydoc_heads.win)`),
		project, sqlPathKey(path), sha, win, nowStr,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// InsertYDocHeadIfAbsent seeds ydoc_heads only if no row currently exists.
func (s *OpStore) InsertYDocHeadIfAbsent(ctx context.Context, project, path, sha, win string) (bool, error) {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.w.ExecContext(ctx, s.q(`INSERT INTO ydoc_heads (project, path, sha, win, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (project, path) DO NOTHING`),
		project, sqlPathKey(path), sha, win, nowStr,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// CompareAndSwapYDocHead updates ydoc_heads only when (sha, win) matches the expected values.
func (s *OpStore) CompareAndSwapYDocHead(ctx context.Context, project, path, oldSha, oldWin, newSha, newWin string) (bool, error) {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	res, err := s.w.ExecContext(ctx, s.q(`UPDATE ydoc_heads
		SET sha = ?, win = ?, updated_at = ?
		WHERE project = ? AND path = ? AND sha = ? AND win = ?`),
		newSha, newWin, nowStr, project, sqlPathKey(path), oldSha, oldWin,
	)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

const liveFileCols = `path, blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq`

func scanLiveFileRow(sc interface{ Scan(...any) error }) (string, FileInfo, error) {
	var pKey, opTime string
	var mode int64
	var fi FileInfo
	if err := sc.Scan(
		&pKey, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime,
		&fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq,
	); err != nil {
		return "", FileInfo{}, err
	}
	if opTime != "" {
		fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
	}
	fi.Mode = uint32(mode)
	return decodeSQLPathKey(pKey), fi, nil
}

func minSimpleFold(r rune) rune {
	if r < utf8.RuneSelf {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		return r
	}
	minR := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < minR {
			minR = f
		}
	}
	return minR
}

// pathFold computes a canonical NFC + Unicode simple-case-folded lookup key
// matching Go strings.EqualFold equivalence classes for uploadTwin lookups.
func pathFold(p string) string {
	n := norm.NFC.String(p)
	var b strings.Builder
	b.Grow(len(n))
	for _, r := range n {
		b.WriteRune(minSimpleFold(r))
	}
	return sqlPathKey(b.String())
}

func escapeLikeSQL(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func appendVisiblePathPredicate(b *strings.Builder, args *[]any, col string, vis pathFilter) {
	otherwise := 0
	if atLeast(vis.base, PermRead) {
		otherwise = 1
	}
	rules := append([]FolderRule(nil), vis.project.Folders...)
	sort.SliceStable(rules, func(i, j int) bool { return len(rules[i].Prefix) > len(rules[j].Prefix) })
	b.WriteString(`(CASE`)
	for _, r := range rules {
		v := 0
		if atLeast(folderLevel(vis.project, vis.email, r.Prefix, vis.base), PermRead) {
			v = 1
		}
		if r.Prefix == "" {
			otherwise = v
			continue
		}
		if strings.HasSuffix(r.Prefix, "/") {
			b.WriteString(` WHEN `)
			b.WriteString(col)
			b.WriteString(` >= ? AND `)
			b.WriteString(col)
			b.WriteString(` < ? THEN `)
			fmt.Fprintf(b, "%d", v)
			*args = append(*args, sqlPathKey(r.Prefix), sqlPathKey(prefixUpper(r.Prefix)))
		} else {
			b.WriteString(` WHEN `)
			b.WriteString(col)
			b.WriteString(` LIKE ? ESCAPE '\' THEN `)
			fmt.Fprintf(b, "%d", v)
			*args = append(*args, escapeLikeSQL(r.Prefix)+"%")
		}
	}
	fmt.Fprintf(b, ` ELSE %d END) = 1`, otherwise)
}

func appendVisiblePathSQL(b *strings.Builder, args *[]any, col string, vis pathFilter) {
	if !vis.hides() {
		return
	}
	b.WriteString(` AND (`)
	appendVisiblePathPredicate(b, args, col, vis)
	fmt.Fprintf(b, ` OR (%s >= ? AND %s < ?))`, col, col)
	*args = append(*args, rawPathSQLPrefix, rawPathSQLUpper)
}

func appendVisibleJournalOpPathSQL(b *strings.Builder, args *[]any, vis pathFilter) {
	if !vis.hides() {
		return
	}
	b.WriteString(` AND ((path_raw = '' AND `)
	appendVisiblePathPredicate(b, args, "path", vis)
	b.WriteString(`) OR path_raw <> '')`)
}

const rawPathSQLUpper = "\x01b64;"

type rawLiveEntry struct {
	path string
	fi   FileInfo
}

type rawSnapshotEntry struct {
	path    string
	fi      FileInfo
	deleted bool
	win     []byte
}

func appendExcludeRawPathSQL(b *strings.Builder, args *[]any) {
	b.WriteString(` AND (path < ? OR path >= ?)`)
	*args = append(*args, rawPathSQLPrefix, rawPathSQLUpper)
}

func (s *OpStore) listRawLiveFiles(ctx context.Context, project string, vis pathFilter) ([]rawLiveEntry, error) {
	return s.listRawLiveFilesWith(ctx, s.r, project, vis)
}

func (s *OpStore) listRawLiveFilesWith(ctx context.Context, q opQuerier, project string, vis pathFilter) ([]rawLiveEntry, error) {
	entries, err := s.listRawFilesWith(ctx, q, project, vis, false)
	if err != nil {
		return nil, err
	}
	out := make([]rawLiveEntry, len(entries))
	for i, e := range entries {
		out[i] = rawLiveEntry{path: e.path, fi: e.fi}
	}
	return out, nil
}

func (s *OpStore) listRawSnapshotFilesWith(ctx context.Context, q opQuerier, project string, vis pathFilter) ([]rawSnapshotEntry, error) {
	return s.listRawFilesWith(ctx, q, project, vis, true)
}

func (s *OpStore) listRawFilesWith(ctx context.Context, q opQuerier, project string, vis pathFilter, includeDeleted bool) ([]rawSnapshotEntry, error) {
	var b strings.Builder
	b.WriteString(`SELECT ` + liveFileCols + `, deleted, win FROM project_files WHERE project = ?`)
	if !includeDeleted {
		b.WriteString(` AND deleted = 0`)
	}
	b.WriteString(` AND path >= ? AND path < ?`)
	rows, err := q.QueryContext(ctx, s.q(b.String()), project, rawPathSQLPrefix, rawPathSQLUpper)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []rawSnapshotEntry
	for rows.Next() {
		var pKey, opTime string
		var mode int64
		var delInt int
		var win []byte
		var fi FileInfo
		if err := rows.Scan(
			&pKey, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime,
			&fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq,
			&delInt, &win,
		); err != nil {
			return nil, err
		}
		if opTime != "" {
			fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
		}
		fi.Mode = uint32(mode)
		p := decodeSQLPathKey(pKey)
		if vis.hides() && !vis.canRead(p) {
			continue
		}
		out = append(out, rawSnapshotEntry{path: p, fi: fi, deleted: delInt != 0, win: append([]byte(nil), win...)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, nil
}

func appendPathScopeSQL(b *strings.Builder, args *[]any, rest string) {
	if rest == "" {
		return
	}
	clean := strings.TrimSuffix(rest, "/")
	b.WriteString(` AND (path = ? OR (path >= ? AND path < ?))`)
	*args = append(*args, sqlPathKey(clean), sqlPathKey(clean+"/"), sqlPathKey(prefixUpper(clean+"/")))
}

func (s *OpStore) backfillMissingPathFold(ctx context.Context, project string) error {
	const batchLimit = 500
	for {
		rows, err := s.r.QueryContext(ctx,
			s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND path_fold = '' LIMIT ?`),
			project, batchLimit,
		)
		if err != nil {
			return err
		}
		var raws []string
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return err
			}
			raws = append(raws, raw)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(raws) == 0 {
			return nil
		}
		var b strings.Builder
		args := make([]any, 0, len(raws)*3+1)
		b.WriteString(`UPDATE project_files SET path_fold = CASE path`)
		for _, raw := range raws {
			b.WriteString(` WHEN ? THEN ?`)
			args = append(args, raw, pathFold(decodeSQLPathKey(raw)))
		}
		b.WriteString(` END WHERE project = ? AND path IN (`)
		args = append(args, project)
		for i, raw := range raws {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, raw)
		}
		b.WriteByte(')')
		if _, err := s.w.ExecContext(ctx, s.q(b.String()), args...); err != nil {
			return err
		}
		if len(raws) < batchLimit {
			return nil
		}
	}
}

// FindLiveTwin checks whether project holds a live file whose path matches p
// modulo NFC normalization or Unicode simple case-folding, returning the
// lexicographically smallest twin other than p itself.
func (s *OpStore) FindLiveTwin(ctx context.Context, project, p string) (string, error) {
	if err := s.backfillMissingPathFold(ctx, project); err != nil {
		return "", err
	}
	fold := pathFold(p)
	rows, err := s.r.QueryContext(ctx,
		s.q(`SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND (path_fold = ? OR path_fold = '')`),
		project, fold,
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	n := norm.NFC.String(p)
	var hit string
	hasHit := false
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return "", err
		}
		decoded := decodeSQLPathKey(raw)
		if decoded == p {
			continue
		}
		e := norm.NFC.String(decoded)
		if (e == n || strings.EqualFold(e, n)) && (!hasHit || decoded < hit) {
			hit = decoded
			hasHit = true
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hit, nil
}

// FirstLiveFileUnder returns the lexicographically first visible live file whose
// path starts with prefix (or any live file when prefix == "").
func (s *OpStore) FirstLiveFileUnder(ctx context.Context, project, prefix string, vis pathFilter) (string, FileInfo, bool, error) {
	var b strings.Builder
	args := []any{project}
	b.WriteString(`SELECT ` + liveFileCols + ` FROM project_files WHERE project = ? AND deleted = 0`)
	if prefix != "" {
		b.WriteString(` AND path >= ? AND path < ?`)
		args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
	}
	appendExcludeRawPathSQL(&b, &args)
	appendVisiblePathSQL(&b, &args, "path", vis)
	b.WriteString(` ORDER BY path ASC LIMIT 1`)
	candP, candFI, err := scanLiveFileRow(s.r.QueryRowContext(ctx, s.q(b.String()), args...))
	hasCand := true
	if errors.Is(err, sql.ErrNoRows) {
		hasCand = false
	} else if err != nil {
		return "", FileInfo{}, false, err
	} else if vis.hides() && !vis.canRead(candP) {
		hasCand = false
	}

	raws, err := s.listRawLiveFiles(ctx, project, vis)
	if err != nil {
		return "", FileInfo{}, false, err
	}
	for _, r := range raws {
		if prefix != "" && !strings.HasPrefix(r.path, prefix) {
			continue
		}
		if !hasCand || r.path < candP {
			return r.path, r.fi, true, nil
		}
		break
	}
	if !hasCand {
		return "", FileInfo{}, false, nil
	}
	return candP, candFI, true, nil
}

// LiveFilesBatch returns visible live FileInfo rows for the requested paths.
func (s *OpStore) LiveFilesBatch(ctx context.Context, project string, paths []string, vis pathFilter) (map[string]FileInfo, error) {
	out := make(map[string]FileInfo, len(paths))
	if len(paths) == 0 {
		return out, nil
	}
	keySet := make(map[string]struct{}, len(paths))
	keys := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" || (vis.hides() && !vis.canRead(p)) {
			continue
		}
		k := sqlPathKey(p)
		if _, seen := keySet[k]; !seen {
			keySet[k] = struct{}{}
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return out, nil
	}
	const chunk = 500
	for i := 0; i < len(keys); i += chunk {
		part := keys[i:min(i+chunk, len(keys))]
		var b strings.Builder
		args := make([]any, 0, 1+len(part))
		args = append(args, project)
		b.WriteString(`SELECT ` + liveFileCols + ` FROM project_files WHERE project = ? AND deleted = 0 AND path IN (`)
		for j, k := range part {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			args = append(args, k)
		}
		b.WriteByte(')')
		appendVisiblePathSQL(&b, &args, "path", vis)
		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			p, fi, err := scanLiveFileRow(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if !vis.hides() || vis.canRead(p) {
				out[p] = fi
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// HasLivePrefix reports whether at least one visible live file exists under prefix.
func (s *OpStore) HasLivePrefix(ctx context.Context, project, prefix string, vis pathFilter) (bool, error) {
	var b strings.Builder
	args := []any{project}
	b.WriteString(`SELECT 1 FROM project_files WHERE project = ? AND deleted = 0`)
	if prefix != "" {
		b.WriteString(` AND path >= ? AND path < ?`)
		args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
	}
	appendExcludeRawPathSQL(&b, &args)
	appendVisiblePathSQL(&b, &args, "path", vis)
	b.WriteString(` LIMIT 1`)
	var one int
	err := s.r.QueryRowContext(ctx, s.q(b.String()), args...).Scan(&one)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	raws, rerr := s.listRawLiveFiles(ctx, project, vis)
	if rerr != nil {
		return false, rerr
	}
	for _, r := range raws {
		if prefix == "" || strings.HasPrefix(r.path, prefix) {
			return true, nil
		}
	}
	return false, nil
}

// ListLivePathsPrefix returns sorted visible live paths under prefix.
func (s *OpStore) ListLivePathsPrefix(ctx context.Context, project, prefix string, vis pathFilter) ([]string, error) {
	var b strings.Builder
	args := []any{project}
	b.WriteString(`SELECT path FROM project_files WHERE project = ? AND deleted = 0`)
	if prefix != "" {
		b.WriteString(` AND path >= ? AND path < ?`)
		args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
	}
	appendExcludeRawPathSQL(&b, &args)
	appendVisiblePathSQL(&b, &args, "path", vis)
	b.WriteString(` ORDER BY path ASC`)
	rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		p := decodeSQLPathKey(raw)
		if prefix != "" && !strings.HasPrefix(p, prefix) {
			continue
		}
		if vis.hides() && !vis.canRead(p) {
			continue
		}
		out = append(out, p)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	raws, err := s.listRawLiveFiles(ctx, project, vis)
	if err != nil {
		return nil, err
	}
	for _, r := range raws {
		if prefix == "" || strings.HasPrefix(r.path, prefix) {
			out = append(out, r.path)
		}
	}
	sort.Strings(out)
	return out, nil
}

// LiveDirEntry holds a relative file entry returned by ListLiveDir.
type LiveDirEntry struct {
	Name string
	Info FileInfo
}

// ListLiveDir lists directories and direct files under prefix up to depth using
// index skip-scan jumps over deep subtrees. When maxEntries > 0, up to
// maxEntries+1 direct files are collected so callers can detect truncation while
// still discovering all subdirectories.
func (s *OpStore) ListLiveDir(ctx context.Context, project, prefix string, depth, maxEntries int, vis pathFilter) ([]string, []LiveDirEntry, bool, error) {
	if depth <= 0 {
		depth = 1
	}
	const pageSize = 256
	dirSet := map[string]bool{}
	var entries []LiveDirEntry
	truncated := false
	dirsOnly := false
	hasGE := prefix != ""
	geRaw := ""
	if hasGE {
		geRaw = sqlPathKey(prefix)
	}
	hasGT := false
	gtRaw := ""

	for {
		var b strings.Builder
		args := []any{project}
		b.WriteString(`SELECT ` + liveFileCols + `, path FROM project_files WHERE project = ? AND deleted = 0`)
		if prefix != "" {
			b.WriteString(` AND path >= ? AND path < ?`)
			args = append(args, sqlPathKey(prefix), sqlPathKey(prefixUpper(prefix)))
		}
		if hasGT {
			b.WriteString(` AND path > ?`)
			args = append(args, gtRaw)
		} else if hasGE {
			b.WriteString(` AND path >= ?`)
			args = append(args, geRaw)
		}
		if dirsOnly {
			b.WriteString(` AND path LIKE ? ESCAPE '\'`)
			args = append(args, escapeLikeSQL(prefix)+"%/%")
		}
		appendExcludeRawPathSQL(&b, &args)
		appendVisiblePathSQL(&b, &args, "path", vis)
		b.WriteString(` ORDER BY path ASC LIMIT ?`)
		args = append(args, pageSize)

		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return nil, nil, false, err
		}
		count := 0
		lastRaw := ""
		jumpedPrefix := ""
		for rows.Next() {
			var pKey, opTime, rawKey string
			var mode int64
			var fi FileInfo
			if err := rows.Scan(
				&pKey, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime,
				&fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq,
				&rawKey,
			); err != nil {
				rows.Close()
				return nil, nil, false, err
			}
			if opTime != "" {
				fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
			}
			fi.Mode = uint32(mode)
			count++
			lastRaw = rawKey
			p := decodeSQLPathKey(pKey)
			if vis.hides() && !vis.canRead(p) {
				continue
			}
			if prefix != "" && !strings.HasPrefix(p, prefix) {
				continue
			}
			if jumpedPrefix != "" && strings.HasPrefix(p, jumpedPrefix) {
				continue
			}
			jumpedPrefix = ""
			tail := strings.TrimPrefix(p, prefix)
			parts := strings.Split(tail, "/")
			if len(parts) > depth {
				dirRel := strings.Join(parts[:depth], "/") + "/"
				dirSet[dirRel] = true
				cand := prefix + dirRel
				if !strings.HasPrefix(rawKey, rawPathSQLPrefix) && utf8.ValidString(cand) {
					jumpedPrefix = cand
				}
				continue
			}
			if !dirsOnly {
				entries = append(entries, LiveDirEntry{Name: tail, Info: fi})
				if maxEntries > 0 && len(entries) > maxEntries {
					truncated = true
					if !strings.HasPrefix(rawKey, rawPathSQLPrefix) {
						dirsOnly = true
					}
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, false, err
		}
		rows.Close()
		if count < pageSize {
			break
		}
		if jumpedPrefix != "" {
			upper := prefixUpper(jumpedPrefix)
			if upper > lastRaw {
				hasGE = true
				geRaw = upper
				hasGT = false
				continue
			}
		}
		hasGT = true
		gtRaw = lastRaw
		hasGE = false
	}

	raws, err := s.listRawLiveFiles(ctx, project, vis)
	if err != nil {
		return nil, nil, false, err
	}
	for _, r := range raws {
		if prefix != "" && !strings.HasPrefix(r.path, prefix) {
			continue
		}
		tail := strings.TrimPrefix(r.path, prefix)
		parts := strings.Split(tail, "/")
		if len(parts) > depth {
			dirSet[strings.Join(parts[:depth], "/")+"/"] = true
			continue
		}
		entries = append(entries, LiveDirEntry{Name: tail, Info: r.fi})
		if maxEntries > 0 && len(entries) > maxEntries {
			truncated = true
		}
	}

	dirs := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return dirs, entries, truncated, nil
}

// LivePathTime holds path and modification timestamp for mcpGlob without loading full snapshot maps.
type LivePathTime struct {
	Path string
	Time time.Time
}

// ListLivePathTimesPrefix returns visible live (path, Time) pairs matching rest (exact file or under rest/).
func (s *OpStore) ListLivePathTimesPrefix(ctx context.Context, project, rest string, vis pathFilter) ([]LivePathTime, error) {
	var b strings.Builder
	args := []any{project}
	b.WriteString(`SELECT path, op_time FROM project_files WHERE project = ? AND deleted = 0`)
	appendPathScopeSQL(&b, &args, rest)
	appendExcludeRawPathSQL(&b, &args)
	appendVisiblePathSQL(&b, &args, "path", vis)
	b.WriteString(` ORDER BY path ASC`)
	rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	clean := strings.TrimSuffix(rest, "/")
	var out []LivePathTime
	for rows.Next() {
		var raw, opTime string
		if err := rows.Scan(&raw, &opTime); err != nil {
			return nil, err
		}
		p := decodeSQLPathKey(raw)
		if clean != "" && p != clean && !strings.HasPrefix(p, clean+"/") {
			continue
		}
		if vis.hides() && !vis.canRead(p) {
			continue
		}
		var t time.Time
		if opTime != "" {
			t, _ = time.Parse(time.RFC3339Nano, opTime)
		}
		out = append(out, LivePathTime{Path: p, Time: t})
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	raws, err := s.listRawLiveFiles(ctx, project, vis)
	if err != nil {
		return nil, err
	}
	for _, r := range raws {
		if clean != "" && r.path != clean && !strings.HasPrefix(r.path, clean+"/") {
			continue
		}
		out = append(out, LivePathTime{Path: r.path, Time: r.fi.Time})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// HeartbeatRevision records real traffic for revision (when recordTraffic is
// true) and inspects active hub revisions within activeTTL. On Postgres,
// server UTC time (EXTRACT(EPOCH FROM NOW())) avoids container clock skew.
func (s *OpStore) HeartbeatRevision(ctx context.Context, revision string, recordTraffic bool, sqliteNowMS int64, activeTTL time.Duration) (selfMS int64, otherRev string, otherMS int64, serverNowMS int64, err error) {
	if s == nil || revision == "" {
		return 0, "", 0, 0, nil
	}
	if recordTraffic {
		if s.d == dialectPostgres {
			_, err = s.w.ExecContext(ctx, s.q(`INSERT INTO hub_revisions (revision, last_active_ms)
				VALUES (?, (EXTRACT(EPOCH FROM NOW()) * 1000)::BIGINT)
				ON CONFLICT (revision) DO UPDATE SET last_active_ms = EXCLUDED.last_active_ms`), revision)
		} else {
			_, err = s.w.ExecContext(ctx, s.q(`INSERT INTO hub_revisions (revision, last_active_ms)
				VALUES (?, ?)
				ON CONFLICT (revision) DO UPDATE SET last_active_ms = excluded.last_active_ms`), revision, sqliteNowMS)
		}
		if err != nil {
			return 0, "", 0, 0, err
		}
	}

	var rows *sql.Rows
	if s.d == dialectPostgres {
		rows, err = s.r.QueryContext(ctx, `SELECT revision, last_active_ms, (EXTRACT(EPOCH FROM NOW()) * 1000)::BIGINT FROM hub_revisions`)
	} else {
		serverNowMS = sqliteNowMS
		rows, err = s.r.QueryContext(ctx, `SELECT revision, last_active_ms FROM hub_revisions`)
	}
	if err != nil {
		return 0, "", 0, 0, err
	}
	defer rows.Close()

	ttlMS := activeTTL.Milliseconds()
	for rows.Next() {
		var rev string
		var ts, rowNow int64
		if s.d == dialectPostgres {
			if err := rows.Scan(&rev, &ts, &rowNow); err != nil {
				return 0, "", 0, 0, err
			}
			serverNowMS = rowNow
		} else {
			if err := rows.Scan(&rev, &ts); err != nil {
				return 0, "", 0, 0, err
			}
		}
		if ttlMS > 0 && ts < serverNowMS-ttlMS {
			continue
		}
		if rev == revision {
			selfMS = ts
		} else if ts > otherMS {
			otherRev = rev
			otherMS = ts
		}
	}
	if err := rows.Err(); err != nil {
		return 0, "", 0, 0, err
	}
	_ = rows.Close()

	// Periodically prune ancient entries only well past activeTTL.
	if recordTraffic && serverNowMS > 0 {
		pruneWindow := max(24*time.Hour, activeTTL*10).Milliseconds()
		if cutoff := serverNowMS - pruneWindow; cutoff > 0 {
			_, _ = s.w.ExecContext(ctx, s.q(`DELETE FROM hub_revisions WHERE last_active_ms < ?`), cutoff)
		}
	}
	return selfMS, otherRev, otherMS, serverNowMS, nil
}

// ScanLiveFilesKeyset streams visible live files matching rest in sorted path
// order via keyset pagination, stopping immediately when fn returns stop=true.
func (s *OpStore) ScanLiveFilesKeyset(ctx context.Context, project, rest string, vis pathFilter, fn func(path string, fi FileInfo) (stop bool, err error)) error {
	const pageSize = 256
	clean := strings.TrimSuffix(rest, "/")
	allRaw, err := s.listRawLiveFiles(ctx, project, vis)
	if err != nil {
		return err
	}
	raws := make([]rawLiveEntry, 0, len(allRaw))
	for _, r := range allRaw {
		if clean != "" && r.path != clean && !strings.HasPrefix(r.path, clean+"/") {
			continue
		}
		raws = append(raws, r)
	}
	rawIdx := 0

	hasGT := false
	gtRaw := ""
	type rowItem struct {
		path string
		fi   FileInfo
	}
	batch := make([]rowItem, 0, pageSize)
	for {
		batch = batch[:0]
		var b strings.Builder
		args := []any{project}
		b.WriteString(`SELECT ` + liveFileCols + `, path FROM project_files WHERE project = ? AND deleted = 0`)
		appendPathScopeSQL(&b, &args, rest)
		appendExcludeRawPathSQL(&b, &args)
		if hasGT {
			b.WriteString(` AND path > ?`)
			args = append(args, gtRaw)
		}
		appendVisiblePathSQL(&b, &args, "path", vis)
		b.WriteString(` ORDER BY path ASC LIMIT ?`)
		args = append(args, pageSize)

		rows, err := s.r.QueryContext(ctx, s.q(b.String()), args...)
		if err != nil {
			return err
		}
		count := 0
		lastRaw := ""
		for rows.Next() {
			var pKey, opTime, rawKey string
			var mode int64
			var fi FileInfo
			if err := rows.Scan(
				&pKey, &fi.Blob, &fi.Size, &mode, &fi.Link, &opTime,
				&fi.User, &fi.UserName, &fi.Author, &fi.Device, &fi.DeviceID, &fi.Lamport, &fi.Seq,
				&rawKey,
			); err != nil {
				rows.Close()
				return err
			}
			if opTime != "" {
				fi.Time, _ = time.Parse(time.RFC3339Nano, opTime)
			}
			fi.Mode = uint32(mode)
			count++
			lastRaw = rawKey
			p := decodeSQLPathKey(pKey)
			if clean != "" && p != clean && !strings.HasPrefix(p, clean+"/") {
				continue
			}
			if vis.hides() && !vis.canRead(p) {
				continue
			}
			batch = append(batch, rowItem{path: p, fi: fi})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		for _, item := range batch {
			for rawIdx < len(raws) && raws[rawIdx].path < item.path {
				stop, err := fn(raws[rawIdx].path, raws[rawIdx].fi)
				if err != nil {
					return err
				}
				if stop {
					return nil
				}
				rawIdx++
			}
			stop, err := fn(item.path, item.fi)
			if err != nil {
				return err
			}
			if stop {
				return nil
			}
		}
		if count < pageSize {
			break
		}
		hasGT = true
		gtRaw = lastRaw
	}
	for rawIdx < len(raws) {
		stop, err := fn(raws[rawIdx].path, raws[rawIdx].fi)
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
		rawIdx++
	}
	return nil
}

// Keep unused imports clean; opWinHash uses sha256+hex and winKey uses binary.
var _ = binary.BigEndian
