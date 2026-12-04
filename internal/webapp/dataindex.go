package webapp

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"modernc.org/sqlite"

	"github.com/runbear-io/beardrive/internal/journal"
)

/*
DataIndex is the hub's index of project data: one row per JSON file, and

	per Markdown file's frontmatter, in every project whose Data setting is on.

	Files stay the truth. A row is derived from two things the hub already has:
	the fold (which version of each path is current) and the blob (what that
	version says). Rows live in the hub's SQL database, not in process memory,
	so every hub process answers a query the same way and a process that has
	just started answers it without folding a journal or fetching a blob.

	Each row carries `win`, the replay-order key of the op that produced it
	(winKey). Every write is conditional on the stored key being older, so an
	applier holding an older fold — a slower process, a background pass that
	lost a race with the write that came after it — can never put back what a
	newer fold replaced. A deletion is a row too (deleted, keyed on the delete
	op) for the same reason: without it an older fold would put the file back.

	Queries run on their own small, read-only pool with a statement timeout, so
	a slow aggregate waits on its own connections and never on the ones sign-in
	and sync use.
*/
type DataIndex struct {
	w        *sql.DB // the applier
	r        *sql.DB // queries: read-only, few connections, bounded statements
	d        dialect
	ownsDB   bool
	querySem chan struct{}
}

const (
	// dataQueryConns bounds the query pool. Against the ~25 connections a
	// db-f1-micro allows, beside the metadata store's 10 and the applier's 2.
	dataQueryConns = 4
	// dataStatementTimeout bounds one query. A screen that waits longer than
	// this is broken anyway; the cap is what keeps it from taking the pool.
	dataStatementTimeout = 2 * time.Second
)

var registerSQLiteFuncs sync.Once

// OpenDataIndex opens (and migrates) the data index. driver and dsn are the
// metadata database's own ("sqlite" or "pgx"), or "sqlite" and a file path
// for a hub whose metadata is files.
func OpenDataIndex(driver, dsn string) (*DataIndex, error) {
	d := dialectSQLite
	readDSN := dsn
	switch driver {
	case "pgx", "postgres", "pgx/v5":
		driver, d = "pgx", dialectPostgres
	case "sqlite", "sqlite3":
		driver = "sqlite"
		registerSQLiteFuncs.Do(registerDataSQLiteFuncs)
		// The file may be the metadata store's too (SQLiteDSN). Queries keep
		// deferred transactions: they never write, and query_only says so.
		readDSN = sqliteDSN(dsn, "_pragma=query_only(1)")
		dsn = SQLiteDSN(dsn)
	default:
		return nil, fmt.Errorf("unsupported database driver %q for the data index", driver)
	}
	w, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	r, err := sql.Open(driver, readDSN)
	if err != nil {
		w.Close()
		return nil, err
	}
	w.SetMaxOpenConns(2)
	r.SetMaxOpenConns(dataQueryConns)
	if d == dialectPostgres {
		for _, db := range []*sql.DB{w, r} {
			db.SetConnMaxLifetime(30 * time.Minute)
			db.SetConnMaxIdleTime(5 * time.Minute)
		}
	}
	x := &DataIndex{w: w, r: r, d: d, ownsDB: true, querySem: make(chan struct{}, dataQueryConns)}
	if err := x.migrate(); err != nil {
		x.Close()
		return nil, err
	}
	return x, nil
}

// OpenDataIndexWithDB attaches a DataIndex to an already-open shared Postgres
// *sql.DB pool without taking ownership of its lifecycle or connection limits.
func OpenDataIndexWithDB(db *sql.DB, driver string) (*DataIndex, error) {
	if db == nil {
		return nil, errors.New("data index: nil shared db")
	}
	var d dialect
	switch driver {
	case "pgx", "postgres", "pgx/v5":
		d = dialectPostgres
	default:
		return nil, fmt.Errorf("OpenDataIndexWithDB supports postgres/pgx only, got %q", driver)
	}
	x := &DataIndex{
		w:        db,
		r:        db,
		d:        d,
		ownsDB:   false,
		querySem: make(chan struct{}, dataQueryConns),
	}
	if err := x.migrate(); err != nil {
		_ = x.Close()
		return nil, err
	}
	return x, nil
}

// SetMaxConns bounds the index's two pools: the applier's and the queries'.
// The defaults (2 and 4) assume a database with room to spare; a deployment
// sharing a small one — a db-f1-micro allows about 25 connections for every
// pool in the process — sizes them to its own budget. When backed by a caller-
// owned shared Postgres pool, pool bounds belong to the shared pool and are
// left unchanged.
func (x *DataIndex) SetMaxConns(applier, queries int) {
	if x == nil || !x.ownsDB {
		return
	}
	x.w.SetMaxOpenConns(applier)
	x.r.SetMaxOpenConns(queries)
	if queries > 0 {
		x.querySem = make(chan struct{}, queries)
	}
}

func (x *DataIndex) Close() error {
	if x == nil || !x.ownsDB {
		return nil
	}
	x.r.Close()
	return x.w.Close()
}

func (x *DataIndex) migrate() error {
	path, win, doc := `TEXT NOT NULL`, `BLOB NOT NULL`, `TEXT`
	if x.d == dialectPostgres {
		// C collation so the primary key orders paths byte-wise: prefix
		// ranges then use it, and ordering agrees with SQLite and with Go.
		path, win, doc = `TEXT COLLATE "C" NOT NULL`, `BYTEA NOT NULL`, `JSONB`
	}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS data_items (
			project    TEXT NOT NULL,
			path       ` + path + `,
			win        ` + win + `,
			sha        TEXT NOT NULL DEFAULT '',
			changed_at TEXT NOT NULL DEFAULT '',
			changed_by TEXT NOT NULL DEFAULT '',
			doc        ` + doc + `,
			error      TEXT NOT NULL DEFAULT '',
			deleted    INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (project, path))`,
		`CREATE TABLE IF NOT EXISTS data_projects (
			project    TEXT PRIMARY KEY,
			complete   INTEGER NOT NULL DEFAULT 0,
			applied_at TEXT NOT NULL DEFAULT '',
			gen        BIGINT NOT NULL DEFAULT 0,
			epoch      BIGINT NOT NULL DEFAULT 0)`,
	} {
		if _, err := x.w.Exec(stmt); err != nil {
			return fmt.Errorf("migrate data index: %w", err)
		}
	}
	// Older indexes may lack either fence. A second process that adds the
	// column first is not an error.
	for _, column := range []string{"gen", "epoch"} {
		if x.d == dialectPostgres {
			if _, err := x.w.Exec(`ALTER TABLE data_projects ADD COLUMN IF NOT EXISTS ` + column + ` BIGINT NOT NULL DEFAULT 0`); err != nil {
				return fmt.Errorf("migrate data index: %w", err)
			}
			continue
		}
		has := func() (bool, error) {
			var n int
			err := x.w.QueryRow(`SELECT count(*) FROM pragma_table_info('data_projects') WHERE name = ?`, column).Scan(&n)
			return n > 0, err
		}
		if ok, err := has(); err != nil {
			return err
		} else if ok {
			continue
		}
		if _, err := x.w.Exec(`ALTER TABLE data_projects ADD COLUMN ` + column + ` BIGINT NOT NULL DEFAULT 0`); err != nil {
			if ok, _ := has(); !ok {
				return fmt.Errorf("migrate data index: %w", err)
			}
		}
	}
	return nil
}

// q rebinds ?-placeholders to $1,$2,… for Postgres.
func (x *DataIndex) q(query string) string {
	if x.d != dialectPostgres {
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

// winKey encodes the fields journal.Less reads so that comparing two keys
// byte-wise orders them exactly as Less orders the ops: signed integers with
// the sign bit flipped, big-endian; a time as seconds then nanoseconds;
// strings with NUL escaped and a terminator that sorts below every byte.
func winKey(op journal.Op) []byte {
	b := make([]byte, 0, 96+len(op.Device)+len(op.Path)+len(op.Blob))
	i64 := func(v int64) { b = binary.BigEndian.AppendUint64(b, uint64(v)^(1<<63)) }
	str := func(s string) {
		for i := 0; i < len(s); i++ {
			if s[i] == 0 {
				b = append(b, 0, 0xff)
			} else {
				b = append(b, s[i])
			}
		}
		b = append(b, 0, 0)
	}
	i64(op.Lamport)
	t := op.Time.UTC()
	i64(t.Unix())
	b = binary.BigEndian.AppendUint32(b, uint32(t.Nanosecond()))
	str(op.Device)
	i64(op.Seq)
	str(op.Kind)
	str(op.Path)
	str(op.Blob)
	i64(op.Size)
	b = binary.BigEndian.AppendUint32(b, op.Mode)
	return b
}

// dataRow is one row the applier writes.
type dataRow struct {
	path      string
	win       []byte
	sha       string
	changedAt time.Time
	changedBy string
	doc       []byte // JSON; nil for an error or a deletion
	err       string
	deleted   bool
}

// dataTime is how a time is stored: fixed-width UTC text, so that comparing
// the text compares the instants in every dialect.
func dataTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

// known is what the index holds for a project: path → (win, deleted).
func (x *DataIndex) known(ctx context.Context, project string) (map[string]dataKnown, error) {
	rows, err := x.r.QueryContext(ctx, x.q(`SELECT path, win, deleted FROM data_items WHERE project = ?`), project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]dataKnown{}
	for rows.Next() {
		var path string
		var win []byte
		var deleted int
		if err := rows.Scan(&path, &win, &deleted); err != nil {
			return nil, err
		}
		out[path] = dataKnown{win: string(win), deleted: deleted != 0}
	}
	return out, rows.Err()
}

type dataKnown struct {
	win     string
	deleted bool
}

var errEpochStale = errors.New("data epoch is no longer active")

// write applies rows, each only over an older one, and reports how many it
// refused because the index already held a newer one. Chunked so the
// initial build of a large project is not one transaction.
func (x *DataIndex) write(ctx context.Context, project string, rows []dataRow) (refused int, err error) {
	return x.writeRows(ctx, project, rows, false, 0)
}

// writeForEpoch is like write, but verifies within each chunk transaction that
// (project, epoch) is still present in data_projects (FOR SHARE on Postgres) so
// concurrent cross-instance Data deactivation/dropProject can never be
// resurrected by an in-flight writer.
func (x *DataIndex) writeForEpoch(ctx context.Context, project string, epoch int64, rows []dataRow) (refused int, err error) {
	if epoch < 0 {
		return 0, errEpochStale
	}
	return x.writeRows(ctx, project, rows, true, epoch)
}

func (x *DataIndex) writeRows(ctx context.Context, project string, rows []dataRow, checkEpoch bool, epoch int64) (refused int, err error) {
	if len(rows) > 1 {
		// Sort by path so concurrent hub writes lock data_items in a fixed order and avoid PG 40P01 deadlocks.
		rows = slices.Clone(rows)
		slices.SortFunc(rows, func(a, b dataRow) int {
			return strings.Compare(a.path, b.path)
		})
	}
	docParam := "?"
	epochQ := `SELECT 1 FROM data_projects WHERE project = ? AND epoch = ? AND epoch >= 0`
	if x.d == dialectPostgres {
		docParam = "CAST(? AS JSONB)"
		epochQ += ` FOR SHARE`
	}
	epochQ = x.q(epochQ)
	tuple := `(?, ?, ?, ?, ?, ?, ` + docParam + `, ?, ?)`
	stmtPrefix := `INSERT INTO data_items (project, path, win, sha, changed_at, changed_by, doc, error, deleted) VALUES `
	stmtSuffix := `
		ON CONFLICT (project, path) DO UPDATE SET
			win = excluded.win, sha = excluded.sha, changed_at = excluded.changed_at,
			changed_by = excluded.changed_by, doc = excluded.doc, error = excluded.error,
			deleted = excluded.deleted
		WHERE data_items.win < excluded.win`
	buildBatchSQL := func(n int) string {
		var b strings.Builder
		b.Grow(len(stmtPrefix) + n*(len(tuple)+1) + len(stmtSuffix))
		b.WriteString(stmtPrefix)
		for i := 0; i < n; i++ {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(tuple)
		}
		b.WriteString(stmtSuffix)
		return x.q(b.String())
	}
	const txChunk = 500
	const subChunk = 50 // 50 * 9 = 450 args (< SQLite 32766 / PG 65535)
	for len(rows) > 0 {
		n := min(txChunk, len(rows))
		txRows := rows[:n]
		tx, err := x.w.BeginTx(ctx, nil)
		if err != nil {
			return refused, err
		}
		if checkEpoch {
			var one int
			if qerr := tx.QueryRowContext(ctx, epochQ, project, epoch).Scan(&one); qerr != nil {
				tx.Rollback()
				if errors.Is(qerr, sql.ErrNoRows) {
					return refused, errEpochStale
				}
				return refused, qerr
			}
		}
		for i := 0; i < len(txRows); {
			// Postgres rejects ON CONFLICT DO UPDATE when two rows in the same
			// statement target the same (project, path). Emit maximal distinct-path
			// sub-batches so valid writes batch cleanly while duplicate-path batches
			// preserve exact sequential refusal semantics.
			seen := make(map[string]struct{}, subChunk)
			end := i
			for end < len(txRows) && end-i < subChunk {
				if _, dup := seen[txRows[end].path]; dup {
					break
				}
				seen[txRows[end].path] = struct{}{}
				end++
			}
			sub := txRows[i:end]
			args := make([]any, 0, len(sub)*9)
			for _, r := range sub {
				var doc any
				if r.doc != nil {
					doc = string(r.doc)
				}
				args = append(args, project, r.path, r.win, r.sha, dataTime(r.changedAt),
					r.changedBy, doc, r.err, boolInt(r.deleted))
			}
			res, err := tx.ExecContext(ctx, buildBatchSQL(len(sub)), args...)
			if err != nil {
				tx.Rollback()
				return refused, fmt.Errorf("index batch from %s: %w", sub[0].path, err)
			}
			if aff, aerr := res.RowsAffected(); aerr == nil && aff < int64(len(sub)) {
				refused += len(sub) - int(aff)
			}
			i = end
		}
		if err := tx.Commit(); err != nil {
			return refused, err
		}
		rows = rows[n:]
	}
	return refused, nil
}

// dropProject marks data_projects with a negative-epoch tombstone (blocking any
// concurrent legacy recovery or stale-epoch writes across processes) and removes
// the project's data_items inside a single transaction.
func (x *DataIndex) dropProject(ctx context.Context, project string) error {
	tx, err := x.w.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, x.q(`INSERT INTO data_projects (project, complete, applied_at, gen, epoch) VALUES (?, 0, '', 1, -1)
		ON CONFLICT (project) DO UPDATE SET
			complete = 0,
			applied_at = '',
			gen = data_projects.gen + 1,
			epoch = CASE
				WHEN data_projects.epoch > 0 THEN -data_projects.epoch
				WHEN data_projects.epoch < 0 THEN data_projects.epoch
				ELSE -1
			END`), project); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, x.q(`DELETE FROM data_items WHERE project = ?`), project); err != nil {
		return err
	}
	return tx.Commit()
}

// The project's state row is the completion fence, and it is shared by every
// hub process. gen moves with each change the index must catch up with; a pass
// reads it before its fold and may raise complete only while it has not moved.
// A fold read before a change, on any process, therefore cannot report the
// index complete after it.

// start records a fresh build. epoch invalidates cached winners in every hub
// process and advances even when clocks skew or two starts share a timestamp.
func (x *DataIndex) start(ctx context.Context, project string) error {
	now := max(time.Now().UnixNano(), int64(1))
	_, err := x.w.ExecContext(ctx, x.q(`INSERT INTO data_projects (project, complete, applied_at, gen, epoch) VALUES (?, 0, '', ?, ?)
		ON CONFLICT (project) DO UPDATE SET complete = 0, applied_at = '', gen = excluded.gen,
		epoch = CASE WHEN excluded.epoch > ABS(data_projects.epoch) THEN excluded.epoch ELSE ABS(data_projects.epoch) + 1 END`),
		project, now, now)
	return err
}

// passFence is the shared generation and build epoch a pass reads before its fold.
// Negative epochs are drop tombstones and report exists = false.
func (x *DataIndex) passFence(ctx context.Context, project string) (gen, epoch int64, exists bool, err error) {
	err = x.w.QueryRowContext(ctx, x.q(`SELECT gen, epoch FROM data_projects WHERE project = ?`), project).Scan(&gen, &epoch)
	if err == sql.ErrNoRows || (err == nil && epoch < 0) {
		return 0, 0, false, nil
	}
	return gen, epoch, err == nil, err
}

// finish raises complete only under the generation and epoch read before the fold.
func (x *DataIndex) finish(ctx context.Context, project string, gen, epoch int64, at time.Time) (bool, error) {
	res, err := x.w.ExecContext(ctx, x.q(`UPDATE data_projects SET complete = 1, applied_at = ? WHERE project = ? AND gen = ? AND epoch = ? AND epoch >= 0`),
		dataTime(at), project, gen, epoch)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// beginReadTx acquires a query concurrency slot (preserving dataQueryConns
// throttling even on a shared pool) and starts a read-only snapshot tx.
func (x *DataIndex) beginReadTx(ctx context.Context) (*sql.Tx, func(), error) {
	release := func() {}
	if x.querySem != nil {
		select {
		case x.querySem <- struct{}{}:
		case <-ctx.Done():
			return nil, release, ctx.Err()
		}
		var once sync.Once
		release = func() {
			once.Do(func() { <-x.querySem })
		}
	}
	tx, err := x.readTx(ctx)
	if err != nil {
		release()
		return nil, func() {}, err
	}
	return tx, release, nil
}

// readTx is a consistent, read-only view for one query: its ETag and its rows
// come from the same snapshot of the index.
func (x *DataIndex) readTx(ctx context.Context) (*sql.Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if x.d == dialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := x.r.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	if x.d == dialectPostgres {
		// UTC so a timestamp with no offset means the same instant here as in
		// week() on SQLite, where it is read as UTC.
		for _, set := range []string{
			fmt.Sprintf(`SET LOCAL statement_timeout = %d`, dataStatementTimeout.Milliseconds()),
			`SET LOCAL TimeZone = 'UTC'`,
		} {
			if _, err := tx.ExecContext(ctx, set); err != nil {
				tx.Rollback()
				return nil, err
			}
		}
	}
	return tx, nil
}

// lower marks a project's index behind and moves its generation, keeping as_of
// at the last pass that caught up. Every change the index must catch up with
// lowers it: a write through the hub, a push, a pass that could not fetch every
// file. A pass that read the old generation then cannot raise it.
func (x *DataIndex) lower(ctx context.Context, project string) error {
	_, err := x.w.ExecContext(ctx, x.q(`UPDATE data_projects SET complete = 0, gen = gen + 1 WHERE project = ? AND epoch >= 0`), project)
	return err
}

// state is a project's index state as a query reports it.
func (x *DataIndex) state(ctx context.Context, tx *sql.Tx, project string) (complete bool, asOf string, err error) {
	var c int
	err = tx.QueryRowContext(ctx, x.q(`SELECT complete, applied_at FROM data_projects WHERE project = ?`), project).
		Scan(&c, &asOf)
	if err == sql.ErrNoRows {
		return false, "", nil
	}
	return c != 0, asOf, err
}

// rowsDigest hashes the (path, win) of every row a query reads, in path order,
// and counts the ones that failed to index. It is the part of a query's ETag
// that moves when the data does — over the rows THIS caller can see, so a
// change behind a folder rule never moves it.
func (x *DataIndex) rowsDigest(ctx context.Context, tx *sql.Tx, where string, args []any) (string, int, error) {
	if x.d == dialectPostgres {
		var digest string
		var errs int
		err := tx.QueryRowContext(ctx, `SELECT
			md5(coalesce(string_agg(f.path || ':' || encode(f.win, 'hex'), ',' ORDER BY f.path), '')),
			count(*) FILTER (WHERE f.error <> '')
			FROM data_items AS f WHERE `+where, args...).Scan(&digest, &errs)
		return digest, errs, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT f.path, f.win, f.error <> '' FROM data_items AS f WHERE `+where+
		` ORDER BY f.path`, args...)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var b bytes.Buffer
	errs := 0
	for rows.Next() {
		var path string
		var win []byte
		var failed bool
		if err := rows.Scan(&path, &win, &failed); err != nil {
			return "", 0, err
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(path)
		b.WriteByte(':')
		b.WriteString(hex.EncodeToString(win))
		if failed {
			errs++
		}
	}
	sum := md5.Sum(b.Bytes())
	return hex.EncodeToString(sum[:]), errs, rows.Err()
}

// registerDataSQLiteFuncs gives SQLite the functions Postgres has built in and
// it does not, with the same answers: a path segment by position (split_part),
// Unicode lower(), and the ISO week of a timestamp in a time zone.
func registerDataSQLiteFuncs() {
	sqlite.MustRegisterDeterministicScalarFunction("bd_seg", 2, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		s, _ := a[0].(string)
		n, _ := a[1].(int64)
		return pathSegment(s, int(n)), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("bd_lower", 1, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		s, ok := a[0].(string)
		if !ok {
			return nil, nil
		}
		return strings.ToLower(s), nil
	})
	sqlite.MustRegisterDeterministicScalarFunction("bd_week", 2, func(_ *sqlite.FunctionContext, a []driver.Value) (driver.Value, error) {
		s, _ := a[0].(string)
		tz, _ := a[1].(string)
		w, ok := isoWeek(s, tz)
		if !ok {
			return nil, nil
		}
		return w, nil
	})
}

// pathSegment is split_part(s, '/', n): 1-based, negative from the end, ""
// past either end.
func pathSegment(s string, n int) string {
	segs := strings.Split(s, "/")
	switch {
	case n > 0 && n <= len(segs):
		return segs[n-1]
	case n < 0 && -n <= len(segs):
		return segs[len(segs)+n]
	}
	return ""
}

// isoWeek is week(): the ISO year-week ("2026-W43") of an ISO 8601 date or
// timestamp, in a time zone. A string that is not one has no week. A time with
// no offset is UTC, as it is in the Postgres session (readTx).
func isoWeek(s, tz string) (string, bool) {
	if !isoTimeRe.MatchString(s) {
		return "", false
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", false
	}
	layout := "2006-01-02T15:04:05.999999999Z07:00"
	switch {
	case len(s) == 10:
		layout = "2006-01-02"
	case !strings.HasSuffix(s, "Z") && !strings.ContainsAny(s[19:], "+-"):
		layout = "2006-01-02T15:04:05.999999999"
	}
	t, err := time.Parse(layout, s)
	if err != nil {
		return "", false
	}
	y, w := t.In(loc).ISOWeek()
	return fmt.Sprintf("%04d-W%02d", y, w), true
}
