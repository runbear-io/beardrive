package webapp

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runbear-io/beardrive/internal/pgdial"

	// Pure-Go drivers only, so static (CGO-free) builds keep working.
	_ "github.com/jackc/pgx/v5/stdlib" // "pgx" — Postgres / Supabase
	_ "modernc.org/sqlite"             // "sqlite" — embedded local DB
)

// The SQL backend: one *sql.DB shared by the repos, targeting SQLite (local)
// or Postgres/Supabase (production) through the same portable schema. Each
// record is a real row; multi-step writes (an org and its members) run in a
// transaction. Timestamps are stored as RFC3339 text and booleans as 0/1 so
// the same statements work on both engines.

type dialect int

const (
	dialectSQLite dialect = iota
	dialectPostgres
)

type sqlMetaStore struct {
	db *sql.DB
	d  dialect

	accounts *sqlAccountRepo
	ver      int // schema version the store recorded before this process migrated
	projects *sqlProjectRepo
	orgs     *sqlOrgRepo
	shares   *sqlShareRepo
	mcp      *sqlMCPRepo
	devices  *sqlDeviceRepo
	reads    *sqlReadRepo
	sessions *sqlSessionReadRepo
	pending  *sqlPendingRepo
	apps     *sqlAppRepo

	verBatch coalescedVersionMap
	writeMu  sync.Mutex // serializes SQLite writers so concurrent bursts do not hit SQLITE_BUSY
}

// pgMaxOpenConns bounds MetaStore's share of a Postgres server's connection
// budget. With OpStore and DataIndex sharing an 8-connection pool per process,
// 4 for MetaStore keeps total Postgres connections per hub instance at 12 and
// leaves session lookups isolated from /data/query bursts.
const pgMaxOpenConns = 4

// SQLiteDSN is how every pool on a hub's SQLite file opens it for writing.
// Several pools share one file (the metadata store, the data index, and
// whatever a deployment opens beside them), and SQLite admits one writer at a
// time:
//   - busy_timeout: a writer that meets another's lock waits for it, where the
//     default (zero) fails SQLITE_BUSY at once;
//   - WAL: a reader runs beside a writer rather than behind it;
//   - _txlock=immediate: a transaction takes the write lock when it begins. A
//     deferred one that reads before it writes fails SQLITE_BUSY as soon as
//     another writer has committed since its read, and no timeout helps it.
//
// Each is a per-connection setting, so it rides on the DSN and reaches every
// connection a pool opens; a PRAGMA run once reaches only the connection it
// ran on. A setting the DSN already names is left as the operator wrote it.
func SQLiteDSN(dsn string) string {
	return sqliteDSN(dsn, "_txlock=immediate")
}

// sqliteDSN is dsn with the settings every SQLite pool shares, and extra.
func sqliteDSN(dsn string, extra ...string) string {
	for _, p := range append([]string{"_pragma=busy_timeout(5000)", "_pragma=journal_mode(WAL)"}, extra...) {
		name := strings.TrimPrefix(p, "_pragma=")
		name = name[:strings.IndexAny(name, "(=")]
		if strings.Contains(dsn, name) {
			continue
		}
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + p
	}
	return dsn
}

// openSQL is sql.Open, except that Postgres goes through pgdial, so a Cloud
// SQL connector the process installed reaches every pool. Without one it is
// sql.Open for every driver.
func openSQL(driver, dsn string) (*sql.DB, error) {
	switch driver {
	case "pgx", "postgres", "pgx/v5":
		return pgdial.OpenDB(driver, dsn)
	}
	return sql.Open(driver, dsn)
}

// OpenSQLStore opens (and migrates) a SQL metadata store. driver is "sqlite"
// or "pgx" (Postgres/Supabase); dsn is the connection string / file path.
func OpenSQLStore(driver, dsn string) (MetaStore, error) {
	if driver == "sqlite" {
		dsn = SQLiteDSN(dsn)
	}
	db, err := openSQL(driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", driver, err)
	}
	d := dialectSQLite
	switch driver {
	case "pgx", "postgres", "pgx/v5":
		d = dialectPostgres
		/* Bound the pool. database/sql opens connections without limit by
		   default, and a Postgres server does not: a db-f1-micro allows about
		   25 in total, and every other pool in the process is drawing from
		   that same budget.

		   Unbounded, a burst of requests opens connections until the server
		   refuses — and what fails then is not the burst, it is whatever
		   asks next. On 2026-09-22 that was the SESSION LOOKUP: the hub
		   started answering 401 for a signed-in user, the SPA bounced to
		   /auth/login, the login page saw a valid session and bounced back,
		   and the reload put more load on the pool that caused it. A hub
		   reloading itself forever, out of one missing line.

		   Conservative on purpose. The cost of being too low is queueing
		   inside one process, which is invisible and self-correcting; the
		   cost of being too high is a database that refuses everyone,
		   including the requests that would have told you why. */
		db.SetMaxOpenConns(pgMaxOpenConns)
		db.SetMaxIdleConns(1)
		// Cloud SQL hangs up on idle connections, and a pooled-but-dead one
		// surfaces as a random query error rather than a reconnect.
		db.SetConnMaxLifetime(30 * time.Minute)
		db.SetConnMaxIdleTime(45 * time.Second)
	case "sqlite", "sqlite3":
		d = dialectSQLite
	default:
		db.Close()
		return nil, fmt.Errorf("unsupported database driver %q (use sqlite or pgx)", driver)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect %s: %w", driver, err)
	}
	s := &sqlMetaStore{db: db, d: d}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	s.accounts = &sqlAccountRepo{s: s, w: regWriter{s, regAccounts}}
	s.projects = &sqlProjectRepo{s: s, w: regWriter{s, regProjects}}
	s.orgs = &sqlOrgRepo{s: s, w: regWriter{s, regOrgs}}
	s.shares = &sqlShareRepo{s: s, w: regWriter{s, regShares}}
	s.mcp = &sqlMCPRepo{s: s, w: regWriter{s, regMCP}}
	s.devices = &sqlDeviceRepo{s: s, w: regWriter{s, regDevices}}
	s.reads = &sqlReadRepo{s: s, w: regWriter{s, regReads}}
	s.sessions = &sqlSessionReadRepo{s: s}
	s.pending = &sqlPendingRepo{s: s}
	s.apps = &sqlAppRepo{s: s, w: regWriter{s, regApps}}
	return s, nil
}

func (s *sqlMetaStore) Accounts() AccountRepo         { return s.accounts }
func (s *sqlMetaStore) Projects() ProjectRepo         { return s.projects }
func (s *sqlMetaStore) Orgs() OrgRepo                 { return s.orgs }
func (s *sqlMetaStore) Shares() ShareRepo             { return s.shares }
func (s *sqlMetaStore) MCP() MCPRepo                  { return s.mcp }
func (s *sqlMetaStore) Devices() DeviceRepo           { return s.devices }
func (s *sqlMetaStore) Reads() ReadRepo               { return s.reads }
func (s *sqlMetaStore) SessionReads() SessionReadRepo { return s.sessions }
func (s *sqlMetaStore) Pending() PendingRepo          { return s.pending }
func (s *sqlMetaStore) Apps() AppRepo                 { return s.apps }
func (s *sqlMetaStore) Close() error                  { return s.db.Close() }

// OpenSharedPostgresDataDB opens the shared Postgres connection pool used by
// OpStore and DataIndex in hub deployments so both stores stay within a single
// bounded pool (8 open, 2 idle) alongside MetaStore's separate 4-connection pool.
func OpenSharedPostgresDataDB(dsn string) (*sql.DB, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, fmt.Errorf("open shared postgres data db: empty dsn")
	}
	db, err := pgdial.OpenDB("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("open pgx: %w", err)
	}
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(45 * time.Second)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect pgx: %w", err)
	}
	return db, nil
}

// q rebinds ?-placeholders to $1,$2,… for Postgres; SQLite keeps ?.
func (s *sqlMetaStore) q(query string) string {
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

func (s *sqlMetaStore) exec(query string, args ...any) error {
	if s.d == dialectSQLite {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
	}
	_, err := s.db.Exec(s.q(query), args...)
	return err
}

// Registry names in meta_version. One per service registry, matching what a
// single refresh() reloads — so orgs, members and invites share one counter,
// because OrgDB.refresh reloads all three together.
const (
	regAccounts = "accounts"
	regProjects = "projects"
	regOrgs     = "orgs"
	regShares   = "shares"
	regMCP      = "mcp"
	regDevices  = "devices"
	regReads    = "reads"
	regApps     = "apps"
)

// inTx runs fn in a transaction that also bumps reg's change token. Same
// transaction on purpose: a token that has not moved must mean no write
// landed, or refresh() would skip a reload it needed. The upsert-increment is
// portable — both engines take excluded.* in DO UPDATE.
func (s *sqlMetaStore) inTx(reg string, fn func(*sql.Tx) error) error {
	if s.d == dialectSQLite {
		s.writeMu.Lock()
		defer s.writeMu.Unlock()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if _, err := tx.Exec(s.q(`INSERT INTO meta_version (name,version) VALUES (?,1)
		ON CONFLICT(name) DO UPDATE SET version = meta_version.version + 1`), reg); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// regWriter is one registry's write handle: sqlMetaStore.exec plus that
// registry's change-token bump, in one transaction. Repos hold one rather than
// passing the registry name at each call, so the QUERY stays argument zero and
// TestSec_DB_QueryRewriteOnlyEverSeesStaticSQL keeps checking every call site
// the way it already checks exec's.
type regWriter struct {
	s   *sqlMetaStore
	reg string
}

func (w regWriter) exec(query string, args ...any) error {
	return w.s.inTx(w.reg, func(tx *sql.Tx) error {
		_, err := tx.Exec(w.s.q(query), args...)
		return err
	})
}

type coalescedVersionMap struct {
	mu   sync.Mutex
	busy bool
	next *verMapCall
}

type verMapCall struct {
	done chan struct{}
	vers map[string]int64
	err  error
}

func (c *coalescedVersionMap) do(read func() (map[string]int64, error)) (map[string]int64, error) {
	c.mu.Lock()
	if !c.busy {
		c.busy = true
		c.mu.Unlock()
		call := &verMapCall{done: make(chan struct{})}
		c.run(call, read)
		return call.vers, call.err
	}
	if c.next == nil {
		c.next = &verMapCall{done: make(chan struct{})}
	}
	call := c.next
	c.mu.Unlock()
	<-call.done
	return call.vers, call.err
}

func (c *coalescedVersionMap) run(call *verMapCall, read func() (map[string]int64, error)) {
	call.vers, call.err = read()
	close(call.done)
	c.mu.Lock()
	next := c.next
	c.next = nil
	c.busy = next != nil
	c.mu.Unlock()
	if next != nil {
		go c.run(next, read)
	}
}

func (s *sqlMetaStore) loadVersionMap() (map[string]int64, error) {
	rows, err := s.db.Query(`SELECT name, version FROM meta_version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int64, 8)
	for rows.Next() {
		var name string
		var v int64
		if err := rows.Scan(&name, &v); err != nil {
			return nil, err
		}
		out[name] = v
	}
	return out, rows.Err()
}

// version reads a registry's change token. A store that predates the table has
// no row for it, which is version zero — correct, since no write has happened
// through a binary that counts.
func (s *sqlMetaStore) version(reg string) (string, error) {
	m, err := s.verBatch.do(s.loadVersionMap)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(m[reg], 10), nil
}

// tenc / tdec store times as RFC3339 text (empty string for the zero time),
// avoiding per-driver timestamp scanning differences.
func tenc(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func tdec(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *sqlMetaStore) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS accounts (
			id TEXT PRIMARY KEY, email TEXT NOT NULL, name TEXT NOT NULL,
			pass TEXT NOT NULL, status TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS tokens (
			hash TEXT PRIMARY KEY, user_id TEXT NOT NULL, device TEXT NOT NULL DEFAULT '',
			created TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS auth_policy (
			id INTEGER PRIMARY KEY, require_verification INTEGER NOT NULL DEFAULT 0,
			require_approval INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE IF NOT EXISTS projects (
			id TEXT PRIMARY KEY, name TEXT NOT NULL, org TEXT NOT NULL DEFAULT '',
			created TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS orgs (
			id TEXT PRIMARY KEY, name TEXT NOT NULL, created TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS org_members (
			org TEXT NOT NULL, email TEXT NOT NULL, role TEXT NOT NULL, PRIMARY KEY (org, email))`,
		`CREATE TABLE IF NOT EXISTS invites (
			token TEXT PRIMARY KEY, org TEXT NOT NULL, creator TEXT NOT NULL DEFAULT '',
			created TEXT NOT NULL DEFAULT '', expires TEXT NOT NULL DEFAULT '', uses INTEGER NOT NULL DEFAULT 0)`,
		`CREATE TABLE IF NOT EXISTS apps (
			id TEXT PRIMARY KEY, org TEXT NOT NULL, name TEXT NOT NULL,
			creator TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS app_keys (
			id TEXT PRIMARY KEY, app TEXT NOT NULL, digest TEXT NOT NULL UNIQUE,
			hint TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '', last_used TEXT NOT NULL DEFAULT '',
			minted_by TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS shares (
			token TEXT PRIMARY KEY, project TEXT NOT NULL, path TEXT NOT NULL,
			creator TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '', expires TEXT NOT NULL DEFAULT '')`,
		// projects is a comma-joined id list rather than a join table: a grant's
		// project set is read in full on every MCP request and never queried
		// across grants, so a second table would buy a JOIN on the hot path and
		// nothing else. Ids are opaque and contain no commas (see newID).
		`CREATE TABLE IF NOT EXISTS mcp_grants (
			id TEXT PRIMARY KEY, account TEXT NOT NULL DEFAULT '',
			client_id TEXT NOT NULL DEFAULT '', client_name TEXT NOT NULL DEFAULT '',
			projects TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '',
			last_used TEXT NOT NULL DEFAULT '', expires TEXT NOT NULL DEFAULT '',
			token_digest TEXT NOT NULL DEFAULT '', refresh_digest TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS mcp_clients (
			id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '',
			redirect_uris TEXT NOT NULL DEFAULT '', created TEXT NOT NULL DEFAULT '')`,
		// device_rows replaces the original `devices` table, whose primary key
		// was the id alone: two accounts naming one device id collapsed into a
		// single row, so a restart handed the device to whoever wrote last and
		// the hub then refused its real owner. The key is (user_email, id),
		// matching DeviceRegistry. The old table is left in place — it is a
		// display cache that every device rebuilds on its next sync cycle, and
		// the rows worth keeping are copied over once below.
		`CREATE TABLE IF NOT EXISTS devices (
			id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', os TEXT NOT NULL DEFAULT '',
			user_email TEXT NOT NULL DEFAULT '', ip TEXT NOT NULL DEFAULT '', last_seen TEXT NOT NULL DEFAULT '')`,
		`CREATE TABLE IF NOT EXISTS device_rows (
			user_email TEXT NOT NULL DEFAULT '', id TEXT NOT NULL,
			name TEXT NOT NULL DEFAULT '', os TEXT NOT NULL DEFAULT '',
			ip TEXT NOT NULL DEFAULT '', first_seen TEXT NOT NULL DEFAULT '',
			last_seen TEXT NOT NULL DEFAULT '', PRIMARY KEY (user_email, id))`,
		// The WHERE is not redundant: SQLite cannot parse ON CONFLICT directly
		// after an INSERT…SELECT (it reads as the SELECT's own ON clause), and
		// Postgres accepts it either way.
		`INSERT INTO device_rows (user_email,id,name,os,ip,first_seen,last_seen)
			SELECT user_email,id,name,os,ip,last_seen,last_seen FROM devices
			WHERE 1=1 ON CONFLICT (user_email,id) DO NOTHING`,
		`CREATE TABLE IF NOT EXISTS read_stats (
			project TEXT NOT NULL, path TEXT NOT NULL, day TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL, actor TEXT NOT NULL,
			count INTEGER NOT NULL DEFAULT 0, last TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, path, day, kind, actor))`,
		// Which paths one agent session read. Its own table, NOT a column on
		// read_stats: read_stats is loaded whole into ReadLedger's map at boot
		// and linearly scanned on every heat request, so session cardinality
		// there would cost every project on the hub. Queried by primary key
		// prefix, pruned by date — never loaded whole.
		`CREATE TABLE IF NOT EXISTS read_sessions (
			project TEXT NOT NULL, session TEXT NOT NULL, device TEXT NOT NULL,
			path TEXT NOT NULL, last TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, session, device, path))`,
		`CREATE INDEX IF NOT EXISTS read_sessions_last ON read_sessions (last)`,
		`CREATE TABLE IF NOT EXISTS project_perms (
			project TEXT NOT NULL, email TEXT NOT NULL, level TEXT NOT NULL,
			granted_by TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, email))`,
		// Folder rules (folders.go). Their own tables rather than a JSON
		// column on projects, for the reason rowScopedProjectRepo exists: a
		// column would be written by PutMeta, so a rename by a second hub
		// process would resurrect every rule an admin removed — which is the
		// bug that made per-project grants row-scoped in the first place.
		`CREATE TABLE IF NOT EXISTS project_folders (
			project TEXT NOT NULL, prefix TEXT NOT NULL,
			default_level TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, prefix))`,
		`CREATE TABLE IF NOT EXISTS project_folder_perms (
			project TEXT NOT NULL, prefix TEXT NOT NULL, email TEXT NOT NULL,
			level TEXT NOT NULL, granted_by TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, prefix, email))`,
		// Apps' grants on single folders (Project.AppFolders): beside the
		// folder rules, never in them. GUARDED (see guardedTable below): it
		// holds denials, and an empty one would drop them.
		`CREATE TABLE IF NOT EXISTS project_app_folders (
			project TEXT NOT NULL, prefix TEXT NOT NULL, app TEXT NOT NULL,
			level TEXT NOT NULL, granted_by TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (project, prefix, app))`,
		// pending is short-lived single-use sign-in state: a `bdrive login`
		// mid-flight, an OAuth state nonce, an MCP consent code. Keyed by
		// (kind, key) so several owners share one table without sharing a key
		// space. payload is opaque bytes — see PendingRepo for why.
		`CREATE TABLE IF NOT EXISTS pending_grants (
			kind TEXT NOT NULL DEFAULT '', pend_key TEXT NOT NULL DEFAULT '',
			payload TEXT NOT NULL DEFAULT '', expires TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (kind, pend_key))`,
		`CREATE TABLE IF NOT EXISTS schema_meta (
			key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`,
		// One counter per registry, bumped inside every write transaction, so
		// refresh() can ask "has anything moved?" with one primary-key lookup
		// instead of re-running the registry's whole (unfiltered, multi-table)
		// Load on every authenticated request. See Versioned.
		`CREATE TABLE IF NOT EXISTS meta_version (
			name TEXT PRIMARY KEY, version BIGINT NOT NULL DEFAULT 0)`,
	}
	// schema_meta is created first and the version read BEFORE the rest, so
	// requireTables below can tell a first migration from a rollback. The
	// CREATE is repeated in stmts; both are idempotent.
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_meta (
		key TEXT PRIMARY KEY, value TEXT NOT NULL DEFAULT '')`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	// The schema version this store last recorded, read before any CREATE or
	// ALTER: it is what tells a first-ever migration apart from a rollback.
	// See addColumns and requireTables.
	var err error
	if s.ver, err = s.readSchemaVersion(); err != nil {
		return err
	}
	// A GUARDED TABLE is one whose absence is silently permissive. CREATE
	// TABLE IF NOT EXISTS would hand a rollback (or an older dump) an empty
	// project_folders, and an empty rule set reads as "no folder is
	// restricted" — every confidential subtree re-opened to the whole
	// organization, with no error anywhere. Same failure mode as a missing
	// guarded COLUMN, one level up, so it fails closed the same way.
	//
	// The probe is spelled out here, with the table name as a LITERAL, rather
	// than built inside the helper: TestSec_DB_QueryRewriteOnlyEverSeesStaticSQL
	// sweeps this file for SQL text assembled from runtime values, and it is
	// right to — a table name concatenated into a query is the shape that
	// desynchronizes q()'s ?→$N rewrite, even in a statement that happens to
	// carry no placeholders today.
	folders, err := s.db.Query(`SELECT * FROM project_folders LIMIT 0`)
	if err == nil {
		folders.Close()
	}
	if err := s.guardedTable(err, "project_folders",
		"every restricted folder would re-open to the whole organization", 2); err != nil {
		return err
	}
	// The grant tables carry denials as well as grants: an explicit none on a
	// project, a none for one account inside a folder rule, a none for an app
	// on one folder. Recreated empty, each denial would fall back to a wider
	// default. project_perms predates schema versions (any store that recorded
	// one has it); the folder grants came with schema 2, apps' folder grants
	// with schema 3.
	perms, err := s.db.Query(`SELECT * FROM project_perms LIMIT 0`)
	if err == nil {
		perms.Close()
	}
	if err := s.guardedTable(err, "project_perms",
		"every explicit none on a project would fall back to the project default", 1); err != nil {
		return err
	}
	folderPerms, err := s.db.Query(`SELECT * FROM project_folder_perms LIMIT 0`)
	if err == nil {
		folderPerms.Close()
	}
	if err := s.guardedTable(err, "project_folder_perms",
		"every account denied a folder by its rule would get the rule's default there", 2); err != nil {
		return err
	}
	appFolders, err := s.db.Query(`SELECT * FROM project_app_folders LIMIT 0`)
	if err == nil {
		appFolders.Close()
	}
	if err := s.guardedTable(err, "project_app_folders",
		"every app denied a folder would read it through its project grant", 3); err != nil {
		return err
	}
	for _, st := range stmts {
		if _, err := s.db.Exec(st); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	// Columns added after the tables shipped. CREATE TABLE IF NOT EXISTS does
	// nothing for an existing table, so these need a real (idempotent) ALTER.
	//
	// `default_level` is GUARDED. It defaults to '' when added, and '' is READ
	// AS `write` (Project.level — a deliberate no-migration choice, safe
	// forward and fail-OPEN backward). So re-adding it to a table that already
	// holds projects re-opens every `none` and `read` project to its whole
	// organization, silently, and a rollback, an older dump or a half-applied
	// migration is exactly how the column goes missing again.
	if err := s.addColumns("projects", map[string]string{
		"description":   `TEXT NOT NULL DEFAULT ''`,
		"icon":          `TEXT NOT NULL DEFAULT ''`,
		"creator":       `TEXT NOT NULL DEFAULT ''`,
		"default_level": `TEXT NOT NULL DEFAULT ''`,
		"template":      `TEXT NOT NULL DEFAULT ''`,
		"data":          `INTEGER NOT NULL DEFAULT 0`,
	}, map[string]string{
		"default_level": "it silently re-opens every restricted project to its whole organization",
	}, 1); err != nil {
		return err
	}
	// A member row's join time. Rows written before it carry '' — the zero
	// time — which is what makes them the longest-standing members there are,
	// and that is the right answer for rows that predate the column.
	// Whether the Mac app signed in as this device (DeviceInfo.App). '' → 0
	// is "not seen yet", which the next app sign-in corrects: not guarded.
	if err := s.addColumns("device_rows", map[string]string{
		"app": `INTEGER NOT NULL DEFAULT 0`,
	}, map[string]string{}, 0); err != nil {
		return err
	}
	if err := s.addColumns("org_members", map[string]string{
		"joined": `TEXT NOT NULL DEFAULT ''`,
	}, map[string]string{}, 0); err != nil {
		return err
	}
	// Who gave each grant and who minted each app key, since schema 3. Both
	// are GUARDED: '' reads as "from before grants were attributed", which an
	// app's grant and an app's key count unconditionally (honoredGrants,
	// keyStands). Re-added to a table that already holds attributed rows, the
	// column would revive every grant a departed writer gave and every key a
	// departed member minted.
	if err := s.addColumns("project_perms", map[string]string{
		"granted_by": `TEXT NOT NULL DEFAULT ''`,
	}, map[string]string{"granted_by": "every app grant and app key it held would count again, whoever gave it"}, 3); err != nil {
		return err
	}
	if err := s.addColumns("project_folder_perms", map[string]string{
		"granted_by": `TEXT NOT NULL DEFAULT ''`,
	}, map[string]string{"granted_by": "every app grant and app key it held would count again, whoever gave it"}, 3); err != nil {
		return err
	}
	if err := s.addColumns("app_keys", map[string]string{
		"minted_by": `TEXT NOT NULL DEFAULT ''`,
	}, map[string]string{"minted_by": "every app grant and app key it held would count again, whoever gave it"}, 3); err != nil {
		return err
	}
	// An MCP grant's level, since schema 4. '' is full access — every grant
	// made before the column — so it is GUARDED: re-added to a table that
	// already holds grants, it would silently hand every read-only connection
	// write access.
	if err := s.addColumns("mcp_grants", map[string]string{
		"level": `TEXT NOT NULL DEFAULT ''`,
	}, map[string]string{"level": "every read-only MCP connection would be able to write"}, 4); err != nil {
		return err
	}
	return s.exec(`INSERT INTO schema_meta (key,value) VALUES (?,?)
		ON CONFLICT(key) DO UPDATE SET value=excluded.value`, "version", strconv.Itoa(schemaVersion))
}

// schemaVersion is what THIS binary's migration produces. Bump it when adding
// a column whose DEFAULT cannot be told apart from a real value — see the
// guarded set in migrate.
const schemaVersion = 4

// readSchemaVersion reads the version the store last recorded. 0 means a store
// written before versioning existed, which is the ordinary upgrade path and the
// one case where adding a guarded column is correct.
func (s *sqlMetaStore) readSchemaVersion() (int, error) {
	var v string
	err := s.db.QueryRow(s.q(`SELECT value FROM schema_meta WHERE key = ?`), "version").Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("migrate: read schema version: %w", err)
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("migrate: schema version %q is not a number", v)
	}
	return n, nil
}

// guardedTable turns "this table did not answer a probe" into a refusal, when
// the store has already recorded the schema version that created it and the
// table's absence would widen access. introduced is that version: a store
// older than it has simply never had the table, which is the ordinary upgrade
// path and the one case where creating it empty is correct.
//
// It takes the probe's ERROR rather than running the probe, so the query stays
// a literal at the call site — see the comment in migrate.
func (s *sqlMetaStore) guardedTable(probe error, table, why string, introduced int) error {
	if probe == nil || s.ver < introduced {
		return nil
	}
	return fmt.Errorf("this database records schema version %d but table %s is missing: "+
		"that is a rollback, an older dump, or a half-applied migration, and recreating it "+
		"empty would mean %s. Restore a dump taken at schema version %d or later, or "+
		"recreate the table by hand with the rows it should hold",
		s.ver, table, why, introduced)
}

// addColumns adds any of cols that the table doesn't already have. The live
// column set comes from an empty result set's metadata, which both drivers
// (modernc/sqlite and pgx) report the same way — no engine-specific catalog
// query, and safe to run on every start. since is the schema version that
// introduced the guarded columns: a store older than that has simply never
// had them.
func (s *sqlMetaStore) addColumns(table string, cols, guarded map[string]string, since int) error {
	rows, err := s.db.Query(`SELECT * FROM ` + table + ` LIMIT 0`)
	if err != nil {
		return fmt.Errorf("migrate %s: %w", table, err)
	}
	names, err := rows.Columns()
	rows.Close()
	if err != nil {
		return fmt.Errorf("migrate %s: %w", table, err)
	}
	have := make(map[string]bool, len(names))
	for _, n := range names {
		have[strings.ToLower(n)] = true
	}
	for col, spec := range cols {
		if have[col] {
			continue
		}
		// A guarded column's DEFAULT is indistinguishable from a real value, so
		// adding it rewrites the meaning of every row already in the table.
		// That is correct exactly once — the first migration, before this store
		// ever recorded a version — and on an empty table, where there is no
		// meaning to rewrite. Anywhere else it is a rollback or an older dump,
		// and it fails closed and loudly instead of widening access in silence.
		if why := guarded[col]; why != "" && s.ver > 0 && s.ver >= since {
			var rows int
			if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&rows); err != nil {
				return fmt.Errorf("migrate %s: %w", table, err)
			}
			if rows > 0 {
				return fmt.Errorf("this database records schema version %d but %s.%s is missing "+
					"while the table holds %d row(s): that is a rollback, an older dump, or a "+
					"half-applied migration, and re-adding the column would hand every row its "+
					"DEFAULT — %s. Restore a dump taken at schema version %d or later, or add "+
					"the column back by hand with the values it should hold",
					s.ver, table, col, rows, why, s.ver)
			}
		}
		if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + col + ` ` + spec); err != nil {
			return fmt.Errorf("migrate %s.%s: %w", table, col, err)
		}
	}
	return nil
}

// ---- accounts ----

type sqlAccountRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlAccountRepo) Version() (string, error) { return r.s.version(regAccounts) }

func (r *sqlAccountRepo) Load() ([]*authUser, []authToken, *authPolicy, error) {
	var users []*authUser
	rows, err := r.s.db.Query(`SELECT id, email, name, pass, status, created FROM accounts`)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var u authUser
		var created string
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.Pass, &u.Status, &created); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		u.Created = tdec(created)
		users = append(users, &u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}

	var tokens []authToken
	rows, err = r.s.db.Query(`SELECT hash, user_id, device, created FROM tokens`)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var t authToken
		var created string
		if err := rows.Scan(&t.Hash, &t.User, &t.Device, &created); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		t.Created = tdec(created)
		tokens = append(tokens, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}

	var policy *authPolicy
	var rv, ra int
	err = r.s.db.QueryRow(`SELECT require_verification, require_approval FROM auth_policy WHERE id = 1`).Scan(&rv, &ra)
	if err == nil {
		policy = &authPolicy{RequireVerification: rv != 0, RequireApproval: ra != 0}
	} else if err != sql.ErrNoRows {
		return nil, nil, nil, err
	}
	return users, tokens, policy, nil
}

func (r *sqlAccountRepo) PutAccount(u *authUser) error {
	if err := checkAccount(u); err != nil {
		return err
	}
	// The update arm is scoped to the SAME account: an id belongs to one
	// address for the life of the hub, so a row arriving under a live id with
	// a different email is a collision, not an update, and applying it hands
	// the victim's device tokens and memberships to the newcomer while their
	// password hash disappears. WHERE makes it a no-op; the rowcount check
	// turns that into an error the caller sees.
	return r.s.inTx(regAccounts, func(tx *sql.Tx) error {
		res, err := tx.Exec(r.s.q(`INSERT INTO accounts (id,email,name,pass,status,created) VALUES (?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET email=excluded.email, name=excluded.name, pass=excluded.pass,
			status=excluded.status, created=excluded.created
			WHERE lower(accounts.email) = lower(excluded.email)`),
			u.ID, u.Email, u.Name, u.Pass, u.Status, tenc(u.Created))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return fmt.Errorf("account id %s already belongs to another account", u.ID)
		}
		return nil
	})
}

func (r *sqlAccountRepo) DeleteAccount(id string) error {
	return r.w.exec(`DELETE FROM accounts WHERE id = ?`, id)
}

func (r *sqlAccountRepo) PutToken(t authToken) error {
	if err := checkToken(t); err != nil {
		return err
	}
	return r.w.exec(`INSERT INTO tokens (hash,user_id,device,created) VALUES (?,?,?,?)
		ON CONFLICT(hash) DO UPDATE SET user_id=excluded.user_id, device=excluded.device, created=excluded.created`,
		t.Hash, t.User, t.Device, tenc(t.Created))
}

func (r *sqlAccountRepo) DeleteToken(hash string) error {
	return r.w.exec(`DELETE FROM tokens WHERE hash = ?`, hash)
}

func (r *sqlAccountRepo) PutPolicy(p authPolicy) error {
	return r.w.exec(`INSERT INTO auth_policy (id,require_verification,require_approval) VALUES (1,?,?)
		ON CONFLICT(id) DO UPDATE SET require_verification=excluded.require_verification,
		require_approval=excluded.require_approval`,
		b2i(p.RequireVerification), b2i(p.RequireApproval))
}

// ---- projects ----

// rowScopedProjectRepo is reached by TYPE ASSERTION, so a backend that stops
// satisfying it does not fail to build — it silently falls back to
// whole-record writes, which is the exact race the interface exists to
// remove. These make that a compile error instead.
var (
	_ rowScopedProjectRepo = (*sqlProjectRepo)(nil)
	_ rowScopedProjectRepo = (*fileProjectRepo)(nil)
)

type sqlProjectRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlProjectRepo) Version() (string, error) { return r.s.version(regProjects) }

func (r *sqlProjectRepo) Load() ([]Project, error) {
	rows, err := r.s.db.Query(
		`SELECT id, name, org, created, description, icon, creator, default_level, template, data FROM projects`)
	if err != nil {
		return nil, err
	}
	byID := map[string]*Project{}
	var order []string
	for rows.Next() {
		var p Project
		var created string
		var data int
		if err := rows.Scan(&p.ID, &p.Name, &p.Org, &created,
			&p.Description, &p.Icon, &p.Creator, &p.Default, &p.Template, &data); err != nil {
			rows.Close()
			return nil, err
		}
		p.Created = tdec(created)
		p.Data = data != 0
		byID[p.ID] = &p
		order = append(order, p.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = r.s.db.Query(`SELECT project, email, level, granted_by FROM project_perms`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var project, email, level, by string
		if err := rows.Scan(&project, &email, &level, &by); err != nil {
			rows.Close()
			return nil, err
		}
		if p := byID[project]; p != nil {
			if p.Perms == nil {
				p.Perms = map[string]string{}
			}
			p.Perms[email] = level
			setGranter(&p.GrantedBy, email, by)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Folder rules, then their grants — same two-query shape as the project's
	// own grants above. Ordered by prefix so a Load is deterministic and two
	// backends can be compared row for row (db_conformance_test.go).
	rows, err = r.s.db.Query(`SELECT project, prefix, default_level FROM project_folders ORDER BY prefix`)
	if err != nil {
		return nil, err
	}
	at := map[string]map[string]int{} // project → prefix → index in p.Folders
	for rows.Next() {
		var project, prefix, level string
		if err := rows.Scan(&project, &prefix, &level); err != nil {
			rows.Close()
			return nil, err
		}
		p := byID[project]
		if p == nil {
			continue
		}
		if at[project] == nil {
			at[project] = map[string]int{}
		}
		at[project][prefix] = len(p.Folders)
		p.Folders = append(p.Folders, FolderRule{Prefix: prefix, Default: level})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = r.s.db.Query(`SELECT project, prefix, email, level, granted_by FROM project_folder_perms`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var project, prefix, email, level, by string
		if err := rows.Scan(&project, &prefix, &email, &level, &by); err != nil {
			rows.Close()
			return nil, err
		}
		p, idx := byID[project], -1
		if i, ok := at[project][prefix]; ok {
			idx = i
		}
		// A grant whose rule row is gone governs nothing: the resolver only
		// ever reaches Perms through a rule. Dropping it is what keeps a
		// half-deleted rule from resurrecting as a bare grant.
		if p == nil || idx < 0 {
			continue
		}
		if p.Folders[idx].Perms == nil {
			p.Folders[idx].Perms = map[string]string{}
		}
		p.Folders[idx].Perms[email] = level
		setGranter(&p.Folders[idx].GrantedBy, email, by)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	rows, err = r.s.db.Query(`SELECT project, prefix, app, level, granted_by FROM project_app_folders ORDER BY prefix, app`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var project string
		var g AppFolderGrant
		if err := rows.Scan(&project, &g.Prefix, &g.App, &g.Level, &g.By); err != nil {
			rows.Close()
			return nil, err
		}
		if p := byID[project]; p != nil {
			p.AppFolders = append(p.AppFolders, g)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]Project, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out, nil
}

// Put writes the project and replaces its grants in one transaction — same
// shape as PutOrg over orgs/org_members.
func (r *sqlProjectRepo) Put(p Project) error {
	if err := checkProject(p); err != nil {
		return err
	}
	return r.s.inTx(regProjects, func(tx *sql.Tx) error {
		if _, err := tx.Exec(r.s.q(
			`INSERT INTO projects (id,name,org,created,description,icon,creator,default_level,template,data)
			VALUES (?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(id) DO UPDATE SET name=excluded.name, org=excluded.org, created=excluded.created,
			description=excluded.description, icon=excluded.icon,
			creator=excluded.creator, default_level=excluded.default_level, template=excluded.template,
			data=excluded.data`),
			p.ID, p.Name, p.Org, tenc(p.Created), p.Description, p.Icon, p.Creator, p.Default, p.Template,
			boolInt(p.Data)); err != nil {
			return err
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_perms WHERE project = ?`), p.ID); err != nil {
			return err
		}
		for email, level := range p.Perms {
			if _, err := tx.Exec(r.s.q(`INSERT INTO project_perms (project,email,level,granted_by) VALUES (?,?,?,?)`),
				p.ID, email, level, p.GrantedBy[email]); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_folders WHERE project = ?`), p.ID); err != nil {
			return err
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_folder_perms WHERE project = ?`), p.ID); err != nil {
			return err
		}
		for _, f := range p.Folders {
			if _, err := tx.Exec(r.s.q(
				`INSERT INTO project_folders (project,prefix,default_level) VALUES (?,?,?)`),
				p.ID, f.Prefix, f.Default); err != nil {
				return err
			}
			for email, level := range f.Perms {
				if _, err := tx.Exec(r.s.q(
					`INSERT INTO project_folder_perms (project,prefix,email,level,granted_by) VALUES (?,?,?,?,?)`),
					p.ID, f.Prefix, email, level, f.GrantedBy[email]); err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_app_folders WHERE project = ?`), p.ID); err != nil {
			return err
		}
		for _, g := range p.AppFolders {
			if _, err := tx.Exec(r.s.q(
				`INSERT INTO project_app_folders (project,prefix,app,level,granted_by) VALUES (?,?,?,?,?)`),
				p.ID, g.Prefix, g.App, g.Level, g.By); err != nil {
				return err
			}
		}
		return nil
	})
}

// CreateProjectIfAbsent inserts a brand-new project (no grants, no folder
// rules — GetOrCreate's shape) unless (org, name) is already taken, in which
// case it returns the id that holds the name and created false. The check and
// the insert share one transaction behind the registry row lock, so two hub
// processes creating the same name concurrently converge on one project
// instead of each inserting its own.
func (r *sqlProjectRepo) CreateProjectIfAbsent(p Project) (id string, created bool, err error) {
	if err := checkProject(p); err != nil {
		return "", false, err
	}
	err = r.s.inTx(regProjects, func(tx *sql.Tx) error {
		if err := r.s.lockReg(tx, regProjects); err != nil {
			return err
		}
		switch err := tx.QueryRow(r.s.q(`SELECT id FROM projects WHERE org = ? AND LOWER(name) = LOWER(?) ORDER BY created, id LIMIT 1`),
			p.Org, p.Name).Scan(&id); {
		case err == nil:
			return nil
		case err != sql.ErrNoRows:
			return err
		}
		if _, err := tx.Exec(r.s.q(
			`INSERT INTO projects (id,name,org,created,description,icon,creator,default_level,template,data)
			VALUES (?,?,?,?,?,?,?,?,?,?)`),
			p.ID, p.Name, p.Org, tenc(p.Created), p.Description, p.Icon, p.Creator, p.Default, p.Template,
			boolInt(p.Data)); err != nil {
			return err
		}
		id, created = p.ID, true
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return id, created, nil
}

// PutFolder writes one rule and replaces that prefix's grants, in one
// transaction. It touches no other prefix and no project-level grant — see
// rowScopedProjectRepo for why a permission write is never part of a metadata
// write.
func (r *sqlProjectRepo) PutFolder(project string, rule FolderRule) error {
	if err := storable(project, rule.Prefix); err != nil {
		return err
	}
	for email, level := range rule.Perms {
		if err := storable(project, email, level); err != nil {
			return err
		}
	}
	return r.s.inTx(regProjects, func(tx *sql.Tx) error {
		if _, err := tx.Exec(r.s.q(`INSERT INTO project_folders (project,prefix,default_level)
			VALUES (?,?,?) ON CONFLICT(project,prefix) DO UPDATE SET default_level=excluded.default_level`),
			project, rule.Prefix, rule.Default); err != nil {
			return err
		}
		if _, err := tx.Exec(r.s.q(
			`DELETE FROM project_folder_perms WHERE project = ? AND prefix = ?`),
			project, rule.Prefix); err != nil {
			return err
		}
		for email, level := range rule.Perms {
			if _, err := tx.Exec(r.s.q(
				`INSERT INTO project_folder_perms (project,prefix,email,level,granted_by) VALUES (?,?,?,?,?)`),
				project, rule.Prefix, email, level, rule.GrantedBy[email]); err != nil {
				return err
			}
		}
		return nil
	})
}

// PutAppFolder writes one app's grant on one folder, and nothing else.
func (r *sqlProjectRepo) PutAppFolder(project string, g AppFolderGrant) error {
	if err := storable(project, g.Prefix, g.App, g.Level, g.By); err != nil {
		return err
	}
	return r.w.exec(`INSERT INTO project_app_folders (project,prefix,app,level,granted_by) VALUES (?,?,?,?,?)
		ON CONFLICT(project,prefix,app) DO UPDATE SET level=excluded.level, granted_by=excluded.granted_by`,
		project, g.Prefix, g.App, g.Level, g.By)
}

// DropAppFolder removes one app's grant on one folder.
func (r *sqlProjectRepo) DropAppFolder(project, prefix, app string) error {
	return r.w.exec(`DELETE FROM project_app_folders WHERE project = ? AND prefix = ? AND app = ?`,
		project, prefix, app)
}

// DropFolderPerm removes one grant from one rule, and only the grant: the
// rule's row is not written, so a rule another process removed stays removed.
func (r *sqlProjectRepo) DropFolderPerm(project, prefix, email string) error {
	return r.w.exec(`DELETE FROM project_folder_perms WHERE project = ? AND prefix = ? AND email = ?`,
		project, prefix, email)
}

// DeleteFolder removes one rule and its grants. A prefix with no rule is not
// an error: the caller's intent already holds.
func (r *sqlProjectRepo) DeleteFolder(project, prefix string) error {
	return r.s.inTx(regProjects, func(tx *sql.Tx) error {
		if _, err := tx.Exec(r.s.q(
			`DELETE FROM project_folder_perms WHERE project = ? AND prefix = ?`), project, prefix); err != nil {
			return err
		}
		_, err := tx.Exec(r.s.q(`DELETE FROM project_folders WHERE project = ? AND prefix = ?`),
			project, prefix)
		return err
	})
}

// PutMeta writes the project's own columns and does not touch project_perms —
// see rowScopedProjectRepo for why a metadata write must not carry a grant set.
func (r *sqlProjectRepo) PutMeta(p Project) error {
	if err := checkProject(p); err != nil {
		return err
	}
	return r.w.exec(`INSERT INTO projects (id,name,org,created,description,icon,creator,default_level,template)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, org=excluded.org, created=excluded.created,
		description=excluded.description, icon=excluded.icon,
		creator=excluded.creator, default_level=excluded.default_level, template=excluded.template`,
		p.ID, p.Name, p.Org, tenc(p.Created), p.Description, p.Icon, p.Creator, p.Default, p.Template)
}

// PutData writes the project's Data setting alone.
func (r *sqlProjectRepo) PutData(project string, on bool) error {
	return r.w.exec(`UPDATE projects SET data = ? WHERE id = ?`, boolInt(on), project)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// PutPerm writes one grant row. An empty level removes it.
func (r *sqlProjectRepo) PutPerm(project, email, level, by string) error {
	if err := storable(project, email, level, by); err != nil {
		return err
	}
	if level == "" {
		return r.w.exec(`DELETE FROM project_perms WHERE project = ? AND email = ?`, project, email)
	}
	return r.w.exec(`INSERT INTO project_perms (project,email,level,granted_by) VALUES (?,?,?,?)
		ON CONFLICT(project,email) DO UPDATE SET level=excluded.level, granted_by=excluded.granted_by`,
		project, email, level, by)
}

func (r *sqlProjectRepo) Delete(id string) error {
	return r.s.inTx(regProjects, func(tx *sql.Tx) error {
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_perms WHERE project = ?`), id); err != nil {
			return err
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_folder_perms WHERE project = ?`), id); err != nil {
			return err
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_folders WHERE project = ?`), id); err != nil {
			return err
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM project_app_folders WHERE project = ?`), id); err != nil {
			return err
		}
		_, err := tx.Exec(r.s.q(`DELETE FROM projects WHERE id = ?`), id)
		return err
	})
}

// ---- orgs (+ members, + invites) ----

type sqlOrgRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlOrgRepo) Version() (string, error) { return r.s.version(regOrgs) }

func (r *sqlOrgRepo) Load() ([]Org, []OrgInvite, error) {
	orgs := map[string]*Org{}
	var order []string
	rows, err := r.s.db.Query(`SELECT id, name, created FROM orgs`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var o Org
		var created string
		if err := rows.Scan(&o.ID, &o.Name, &created); err != nil {
			rows.Close()
			return nil, nil, err
		}
		o.Created = tdec(created)
		o.Members = map[string]string{}
		o.Joined = map[string]time.Time{}
		orgs[o.ID] = &o
		order = append(order, o.ID)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rows, err = r.s.db.Query(`SELECT org, email, role, joined FROM org_members`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var org, email, role, joined string
		if err := rows.Scan(&org, &email, &role, &joined); err != nil {
			rows.Close()
			return nil, nil, err
		}
		if o := orgs[org]; o != nil {
			o.Members[email] = role
			o.Joined[email] = tdec(joined)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	outOrgs := make([]Org, 0, len(order))
	for _, id := range order {
		outOrgs = append(outOrgs, *orgs[id])
	}

	var invites []OrgInvite
	rows, err = r.s.db.Query(`SELECT token, org, creator, created, expires, uses FROM invites`)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var i OrgInvite
		var created, expires string
		if err := rows.Scan(&i.Token, &i.Org, &i.Creator, &created, &expires, &i.Uses); err != nil {
			rows.Close()
			return nil, nil, err
		}
		i.Created, i.Expires = tdec(created), tdec(expires)
		invites = append(invites, i)
	}
	rows.Close()
	return outOrgs, invites, rows.Err()
}

func (r *sqlOrgRepo) PutOrg(o Org) error {
	if err := checkOrg(o); err != nil {
		return err
	}
	return r.s.inTx(regOrgs, func(tx *sql.Tx) error {
		if _, err := tx.Exec(r.s.q(`INSERT INTO orgs (id,name,created) VALUES (?,?,?)
			ON CONFLICT(id) DO UPDATE SET name=excluded.name, created=excluded.created`),
			o.ID, o.Name, tenc(o.Created)); err != nil {
			return err
		}
		if _, err := tx.Exec(r.s.q(`DELETE FROM org_members WHERE org = ?`), o.ID); err != nil {
			return err
		}
		for email, role := range o.Members {
			if _, err := tx.Exec(r.s.q(`INSERT INTO org_members (org,email,role,joined) VALUES (?,?,?,?)`),
				o.ID, email, role, tenc(o.Joined[email])); err != nil {
				return err
			}
		}
		return nil
	})
}

// PutOrgMeta writes the org's own columns and does not touch org_members —
// see rowScopedOrgRepo for why a rename must not carry a member set.
func (r *sqlOrgRepo) PutOrgMeta(o Org) error {
	if err := checkOrg(o); err != nil {
		return err
	}
	return r.w.exec(`INSERT INTO orgs (id,name,created) VALUES (?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, created=excluded.created`,
		o.ID, o.Name, tenc(o.Created))
}

// PutMember writes one membership row. An empty role removes it.
func (r *sqlOrgRepo) PutMember(org, email, role string, joined time.Time) error {
	if err := storable(org, email, role); err != nil {
		return err
	}
	if role == "" {
		return r.w.exec(`DELETE FROM org_members WHERE org = ? AND email = ?`, org, email)
	}
	return r.w.exec(`INSERT INTO org_members (org,email,role,joined) VALUES (?,?,?,?)
		ON CONFLICT(org,email) DO UPDATE SET role=excluded.role, joined=excluded.joined`,
		org, email, role, tenc(joined))
}

// PutMemberGuarded is PutMember that refuses (ErrLastOwner) to demote or
// remove the org's last owner, counting owners from the table inside the
// write's own transaction. The registry row lock taken first serializes every
// guarded write to the org registry — SQLite already does at BEGIN IMMEDIATE,
// and on Postgres two demotions of two different owners would otherwise each
// count two owners in their own snapshot and both commit, leaving none.
func (r *sqlOrgRepo) PutMemberGuarded(org, email, role string, joined time.Time) error {
	if err := storable(org, email, role); err != nil {
		return err
	}
	return r.s.inTx(regOrgs, func(tx *sql.Tx) error {
		if err := r.s.lockReg(tx, regOrgs); err != nil {
			return err
		}
		if role != RoleOwner {
			var cur string
			err := tx.QueryRow(r.s.q(`SELECT role FROM org_members WHERE org = ? AND email = ?`), org, email).Scan(&cur)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if cur == RoleOwner {
				var others int
				if err := tx.QueryRow(r.s.q(`SELECT COUNT(*) FROM org_members WHERE org = ? AND role = ? AND email <> ?`),
					org, RoleOwner, email).Scan(&others); err != nil {
					return err
				}
				if others == 0 {
					return ErrLastOwner
				}
			}
		}
		var err error
		if role == "" {
			_, err = tx.Exec(r.s.q(`DELETE FROM org_members WHERE org = ? AND email = ?`), org, email)
		} else {
			_, err = tx.Exec(r.s.q(`INSERT INTO org_members (org,email,role,joined) VALUES (?,?,?,?)
				ON CONFLICT(org,email) DO UPDATE SET role=excluded.role, joined=excluded.joined`),
				org, email, role, tenc(joined))
		}
		return err
	})
}

// CreateOrgIfAbsent inserts o (with its members) unless an org with its id
// already exists, in which case the stored one wins and created is false —
// two processes minting the same deterministic personal org converge on one.
func (r *sqlOrgRepo) CreateOrgIfAbsent(o Org) (created bool, err error) {
	if err := checkOrg(o); err != nil {
		return false, err
	}
	err = r.s.inTx(regOrgs, func(tx *sql.Tx) error {
		if err := r.s.lockReg(tx, regOrgs); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(r.s.q(`SELECT COUNT(*) FROM orgs WHERE id = ?`), o.ID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		if _, err := tx.Exec(r.s.q(`INSERT INTO orgs (id,name,created) VALUES (?,?,?)`),
			o.ID, o.Name, tenc(o.Created)); err != nil {
			return err
		}
		for email, role := range o.Members {
			if _, err := tx.Exec(r.s.q(`INSERT INTO org_members (org,email,role,joined) VALUES (?,?,?,?)`),
				o.ID, email, role, tenc(o.Joined[email])); err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	return created, err
}

func (r *sqlOrgRepo) DeleteOrg(id string) error {
	return r.s.inTx(regOrgs, func(tx *sql.Tx) error {
		if _, err := tx.Exec(r.s.q(`DELETE FROM org_members WHERE org = ?`), id); err != nil {
			return err
		}
		_, err := tx.Exec(r.s.q(`DELETE FROM orgs WHERE id = ?`), id)
		return err
	})
}

func (r *sqlOrgRepo) PutInvite(i OrgInvite) error {
	if err := checkInvite(i); err != nil {
		return err
	}
	return r.w.exec(`INSERT INTO invites (token,org,creator,created,expires,uses) VALUES (?,?,?,?,?,?)
		ON CONFLICT(token) DO UPDATE SET org=excluded.org, creator=excluded.creator,
		created=excluded.created, expires=excluded.expires, uses=excluded.uses`,
		i.Token, i.Org, i.Creator, tenc(i.Created), tenc(i.Expires), i.Uses)
}

func (r *sqlOrgRepo) DeleteInvite(token string) error {
	return r.w.exec(`DELETE FROM invites WHERE token = ?`, token)
}

// ---- shares ----

type sqlShareRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlShareRepo) Version() (string, error) { return r.s.version(regShares) }

func (r *sqlShareRepo) Load() ([]Share, error) {
	rows, err := r.s.db.Query(`SELECT token, project, path, creator, created, expires FROM shares`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Share
	for rows.Next() {
		var s Share
		var created, expires string
		if err := rows.Scan(&s.Token, &s.Project, &s.Path, &s.Creator, &created, &expires); err != nil {
			return nil, err
		}
		s.Created, s.Expires = tdec(created), tdec(expires)
		out = append(out, s)
	}
	return out, rows.Err()
}

func (r *sqlShareRepo) Put(s Share) error {
	if err := checkShare(s); err != nil {
		return err
	}
	return r.w.exec(`INSERT INTO shares (token,project,path,creator,created,expires) VALUES (?,?,?,?,?,?)
		ON CONFLICT(token) DO UPDATE SET project=excluded.project, path=excluded.path,
		creator=excluded.creator, created=excluded.created, expires=excluded.expires`,
		s.Token, s.Project, s.Path, s.Creator, tenc(s.Created), tenc(s.Expires))
}

// UpdateExpiry re-dates an existing link and nothing else. An UPDATE, never
// the upsert Put is: re-dating a link another process revoked a moment ago
// must fail (ErrShareNotFound), not write the link back into existence.
func (r *sqlShareRepo) UpdateExpiry(token string, expires time.Time) error {
	return r.s.inTx(regShares, func(tx *sql.Tx) error {
		res, err := tx.Exec(r.s.q(`UPDATE shares SET expires = ? WHERE token = ?`), tenc(expires), token)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrShareNotFound
		}
		return nil
	})
}

func (r *sqlShareRepo) Delete(token string) error {
	return r.w.exec(`DELETE FROM shares WHERE token = ?`, token)
}

// ---- apps + keys ----

type sqlAppRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlAppRepo) Version() (string, error) { return r.s.version(regApps) }

func (r *sqlAppRepo) Load() ([]App, []AppKey, error) {
	rows, err := r.s.db.Query(`SELECT id, org, name, creator, created FROM apps`)
	if err != nil {
		return nil, nil, err
	}
	var apps []App
	for rows.Next() {
		var a App
		var created string
		if err := rows.Scan(&a.ID, &a.Org, &a.Name, &a.Creator, &created); err != nil {
			rows.Close()
			return nil, nil, err
		}
		a.Created = tdec(created)
		apps = append(apps, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = r.s.db.Query(`SELECT id, app, digest, hint, created, last_used, minted_by FROM app_keys`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var keys []AppKey
	for rows.Next() {
		var k AppKey
		var created, used string
		if err := rows.Scan(&k.ID, &k.App, &k.Digest, &k.Hint, &created, &used, &k.MintedBy); err != nil {
			return nil, nil, err
		}
		k.Created, k.LastUsed = tdec(created), tdec(used)
		keys = append(keys, k)
	}
	return apps, keys, rows.Err()
}

func (r *sqlAppRepo) PutApp(a App) error {
	return r.w.exec(`INSERT INTO apps (id,org,name,creator,created) VALUES (?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET org=excluded.org, name=excluded.name,
		creator=excluded.creator, created=excluded.created`,
		a.ID, a.Org, a.Name, a.Creator, tenc(a.Created))
}

func (r *sqlAppRepo) DeleteApp(id string) error {
	return r.s.inTx(regApps, func(tx *sql.Tx) error {
		if _, err := tx.Exec(r.s.q(`DELETE FROM app_keys WHERE app = ?`), id); err != nil {
			return err
		}
		_, err := tx.Exec(r.s.q(`DELETE FROM apps WHERE id = ?`), id)
		return err
	})
}

func (r *sqlAppRepo) PutKey(k AppKey) error {
	return r.w.exec(`INSERT INTO app_keys (id,app,digest,hint,created,last_used,minted_by) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET last_used=excluded.last_used`,
		k.ID, k.App, k.Digest, k.Hint, tenc(k.Created), tenc(k.LastUsed), k.MintedBy)
}

func (r *sqlAppRepo) TouchKey(id string, at time.Time) error {
	return r.w.exec(`UPDATE app_keys SET last_used = ? WHERE id = ?`, tenc(at), id)
}

func (r *sqlAppRepo) DeleteKey(id string) error {
	return r.w.exec(`DELETE FROM app_keys WHERE id = ?`, id)
}

// ---- mcp grants + clients ----

type sqlMCPRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlMCPRepo) Version() (string, error) { return r.s.version(regMCP) }

func (r *sqlMCPRepo) LoadGrants() ([]MCPGrant, error) {
	rows, err := r.s.db.Query(`SELECT id, account, client_id, client_name, projects,
		created, last_used, expires, token_digest, refresh_digest, level FROM mcp_grants`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPGrant
	for rows.Next() {
		var g MCPGrant
		var projects, created, lastUsed, expires string
		if err := rows.Scan(&g.ID, &g.Account, &g.ClientID, &g.ClientName, &projects,
			&created, &lastUsed, &expires, &g.TokenDigest, &g.RefreshDigest, &g.Level); err != nil {
			return nil, err
		}
		g.Projects = splitList(projects)
		g.Created, g.LastUsed, g.Expires = tdec(created), tdec(lastUsed), tdec(expires)
		out = append(out, g)
	}
	return out, rows.Err()
}

func (r *sqlMCPRepo) PutGrant(g MCPGrant) error {
	return r.w.exec(`INSERT INTO mcp_grants (id,account,client_id,client_name,projects,
		created,last_used,expires,token_digest,refresh_digest,level) VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET account=excluded.account, client_id=excluded.client_id,
		client_name=excluded.client_name, projects=excluded.projects, created=excluded.created,
		last_used=excluded.last_used, expires=excluded.expires,
		token_digest=excluded.token_digest, refresh_digest=excluded.refresh_digest,
		level=excluded.level`,
		g.ID, g.Account, g.ClientID, g.ClientName, strings.Join(g.Projects, ","),
		tenc(g.Created), tenc(g.LastUsed), tenc(g.Expires), g.TokenDigest, g.RefreshDigest, g.Level)
}

func (r *sqlMCPRepo) DeleteGrant(id string) error {
	return r.w.exec(`DELETE FROM mcp_grants WHERE id = ?`, id)
}

func (r *sqlMCPRepo) LoadClients() ([]MCPClient, error) {
	rows, err := r.s.db.Query(`SELECT id, name, redirect_uris, created FROM mcp_clients`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MCPClient
	for rows.Next() {
		var c MCPClient
		var uris, created string
		if err := rows.Scan(&c.ID, &c.Name, &uris, &created); err != nil {
			return nil, err
		}
		c.RedirectURIs, c.Created = splitList(uris), tdec(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

func (r *sqlMCPRepo) PutClient(c MCPClient) error {
	return r.w.exec(`INSERT INTO mcp_clients (id,name,redirect_uris,created) VALUES (?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name,
		redirect_uris=excluded.redirect_uris, created=excluded.created`,
		c.ID, c.Name, strings.Join(c.RedirectURIs, "\n"), tenc(c.Created))
}

// splitList is the inverse of strings.Join for the two list columns above.
// Redirect URIs are newline-joined (a URI may contain a comma), project ids
// comma-joined; splitting on both is safe because neither separator can appear
// inside a value of the other kind.
func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' })
}

// ---- devices ----

type sqlDeviceRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlDeviceRepo) Version() (string, error) { return r.s.version(regDevices) }

func (r *sqlDeviceRepo) Load() ([]DeviceInfo, error) {
	rows, err := r.s.db.Query(`SELECT id, name, os, user_email, ip, first_seen, last_seen, app FROM device_rows`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceInfo
	for rows.Next() {
		var d DeviceInfo
		var firstSeen, lastSeen string
		var app int
		if err := rows.Scan(&d.ID, &d.Name, &d.OS, &d.User, &d.IP, &firstSeen, &lastSeen, &app); err != nil {
			return nil, err
		}
		d.App = app != 0
		d.FirstSeen, d.LastSeen = tdec(firstSeen), tdec(lastSeen)
		out = append(out, d)
	}
	return out, rows.Err()
}

func (r *sqlDeviceRepo) Put(d DeviceInfo) error {
	return r.putDevice(d, false)
}

func (r *sqlDeviceRepo) TouchLastSeen(user, id string, at time.Time) error {
	return r.s.exec(`UPDATE device_rows SET last_seen = ? WHERE LOWER(user_email) = ? AND LOWER(id) = ?`,
		tenc(at), normEmail(user), canonDeviceID(id))
}

func (r *sqlDeviceRepo) putDevice(d DeviceInfo, claim bool) error {
	if err := checkDevice(d); err != nil {
		return err
	}
	return r.s.inTx(regDevices, func(tx *sql.Tx) error {
		if err := r.lock(tx); err != nil {
			return err
		}
		if claim {
			rows, err := tx.Query(r.s.q(`SELECT user_email FROM device_rows WHERE LOWER(id) = ? AND user_email <> ''`), canonDeviceID(d.ID))
			if err != nil {
				return err
			}
			for rows.Next() {
				var owner string
				if err := rows.Scan(&owner); err != nil {
					rows.Close()
					return err
				}
				if normEmail(owner) != normEmail(d.User) {
					rows.Close()
					return &deviceClaimConflict{owner: owner}
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return err
			}
		}
		d.ID = canonDeviceID(d.ID)
		// app only ever turns on: another process's older row must not clear it.
		_, err := tx.Exec(r.s.q(`INSERT INTO device_rows (user_email,id,name,os,ip,first_seen,last_seen,app) VALUES (?,?,?,?,?,?,?,?)
			ON CONFLICT(user_email,id) DO UPDATE SET name=excluded.name, os=excluded.os,
			ip=excluded.ip, last_seen=excluded.last_seen,
			app=CASE WHEN excluded.app = 1 THEN 1 ELSE device_rows.app END`),
			d.User, d.ID, d.Name, d.OS, d.IP, tenc(d.FirstSeen), tenc(d.LastSeen), boolInt(d.App))
		return err
	})
}

// lock serializes claim/check/write even when an id has no row yet. Locking a
// missing device row cannot do that; the registry's existing change-token row
// supplies one portable transaction lock for both SQLite and Postgres.
func (r *sqlDeviceRepo) lock(tx *sql.Tx) error {
	_, err := tx.Exec(r.s.q(`INSERT INTO meta_version (name,version) VALUES (?,0)
		ON CONFLICT(name) DO UPDATE SET version = meta_version.version`), regDevices)
	return err
}

// lockReg takes reg's change-token row lock for the rest of tx — the same
// portable transaction lock sqlDeviceRepo.lock uses, for any check-then-write
// that must not interleave with another process's (Postgres READ COMMITTED
// re-snapshots each statement, so the reads after the lock see every commit
// that preceded it).
func (s *sqlMetaStore) lockReg(tx *sql.Tx, reg string) error {
	_, err := tx.Exec(s.q(`INSERT INTO meta_version (name,version) VALUES (?,0)
		ON CONFLICT(name) DO UPDATE SET version = meta_version.version`), reg)
	return err
}

func (r *sqlDeviceRepo) Delete(user, id string) error {
	return r.s.inTx(regDevices, func(tx *sql.Tx) error {
		if err := r.lock(tx); err != nil {
			return err
		}
		_, err := tx.Exec(r.s.q(`DELETE FROM device_rows WHERE LOWER(user_email) = ? AND LOWER(id) = ?`), normEmail(user), canonDeviceID(id))
		return err
	})
}

// ---- reads ----

type sqlReadRepo struct {
	s *sqlMetaStore
	w regWriter
}

func (r *sqlReadRepo) Version() (string, error) { return r.s.version(regReads) }

func (r *sqlReadRepo) Load() ([]ReadStat, error) {
	rows, err := r.s.db.Query(`SELECT project, path, day, kind, actor, count, last FROM read_stats`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReadStat
	for rows.Next() {
		var st ReadStat
		var last string
		if err := rows.Scan(&st.Project, &st.Path, &st.Day, &st.Kind, &st.Actor, &st.Count, &last); err != nil {
			return nil, err
		}
		st.Last = tdec(last)
		out = append(out, st)
	}
	return out, rows.Err()
}

func (r *sqlReadRepo) PutBatch(stats []ReadStat) error {
	for _, s := range stats {
		if err := checkReadStat(s); err != nil {
			return err
		}
	}
	return r.s.inTx(regReads, func(tx *sql.Tx) error {
		// These are absolute bucket totals, including Day == "" retention
		// folds. Adding excluded.count would double-count retries and flushes.
		for _, st := range stats {
			if _, err := tx.Exec(r.s.q(`INSERT INTO read_stats (project,path,day,kind,actor,count,last)
				VALUES (?,?,?,?,?,?,?)
				ON CONFLICT(project,path,day,kind,actor) DO UPDATE SET count=excluded.count, last=excluded.last`),
				st.Project, st.Path, st.Day, st.Kind, st.Actor, st.Count, tenc(st.Last)); err != nil {
				return err
			}
		}
		return nil
	})
}

// AddBatch adds increments without replacing a sibling's counts. tenc always
// emits UTC; stripping its trailing Z before comparing also orders a whole
// second before its fractions (RFC3339Nano omits zero fractions). REPLACE and
// CASE are portable to both engines.
func (r *sqlReadRepo) AddBatch(deltas []ReadStat) error {
	for _, s := range deltas {
		if err := checkReadStat(s); err != nil {
			return err
		}
	}
	return r.s.inTx(regReads, func(tx *sql.Tx) error {
		for _, st := range deltas {
			if _, err := tx.Exec(r.s.q(`INSERT INTO read_stats (project,path,day,kind,actor,count,last)
				VALUES (?,?,?,?,?,?,?)
				ON CONFLICT(project,path,day,kind,actor) DO UPDATE SET
				count = read_stats.count + excluded.count,
				last = CASE WHEN REPLACE(excluded.last, 'Z', '') > REPLACE(read_stats.last, 'Z', '')
					THEN excluded.last ELSE read_stats.last END`),
				st.Project, st.Path, st.Day, st.Kind, st.Actor, st.Count, tenc(st.Last)); err != nil {
				return err
			}
		}
		return nil
	})
}

func (r *sqlReadRepo) DeleteBatch(keys []ReadStatKey) error {
	return r.s.inTx(regReads, func(tx *sql.Tx) error {
		for _, k := range keys {
			if _, err := tx.Exec(r.s.q(`DELETE FROM read_stats
				WHERE project = ? AND path = ? AND day = ? AND kind = ? AND actor = ?`),
				k.Project, k.Path, k.Day, k.Kind, k.Actor); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- session reads ----

// No regWriter: these rows are telemetry detail, never read through a
// registry's refresh path, so there is no version counter to bump.
type sqlSessionReadRepo struct {
	s *sqlMetaStore
}

func (r *sqlSessionReadRepo) PutBatch(reads []SessionRead) error {
	for _, sr := range reads {
		if err := checkSessionRead(sr); err != nil {
			return err
		}
	}
	tx, err := r.s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, sr := range reads {
		if _, err := tx.Exec(r.s.q(`INSERT INTO read_sessions (project,session,device,path,last)
			VALUES (?,?,?,?,?)
			ON CONFLICT(project,session,device,path) DO UPDATE SET last=excluded.last`),
			sr.Project, sr.Session, sr.Device, sr.Path, tenc(sr.Last)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (r *sqlSessionReadRepo) ListBySession(project, session, device string) ([]SessionRead, error) {
	rows, err := r.s.db.Query(r.s.q(`SELECT project, session, device, path, last FROM read_sessions
		WHERE project = ? AND session = ? AND device = ? ORDER BY path`), project, session, device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SessionRead
	for rows.Next() {
		var sr SessionRead
		var last string
		if err := rows.Scan(&sr.Project, &sr.Session, &sr.Device, &sr.Path, &last); err != nil {
			return nil, err
		}
		sr.Last = tdec(last)
		out = append(out, sr)
	}
	return out, rows.Err()
}

func (r *sqlSessionReadRepo) PruneBefore(t time.Time) error {
	_, err := r.s.db.Exec(r.s.q(`DELETE FROM read_sessions WHERE last < ?`), tenc(t))
	return err
}

// ---- pending sign-in state ------------------------------------------------

/*
sqlPendingRepo is the SQL backend for PendingRepo.

	Deliberately NOT behind a regWriter: these rows have no in-memory registry
	to invalidate, so bumping a change token on every login attempt would move
	a version other registries poll against and make them all re-read for
	nothing.

	Take is a TRANSACTION rather than DELETE ... RETURNING, which both engines
	support but spell differently enough to be a dialect problem. The
	transaction alone is not enough: under READ COMMITTED both racers read the
	row, so the DELETE's rows-affected is what decides who won — otherwise two
	pollers win the same code — which is the bug takeGranted
	was written to fix inside one process, and would come straight back here.
*/
type sqlPendingRepo struct{ s *sqlMetaStore }

func (r *sqlPendingRepo) Put(g PendingGrant) error {
	_, err := r.s.db.Exec(r.s.q(`INSERT INTO pending_grants (kind,pend_key,payload,expires)
		VALUES (?,?,?,?)
		ON CONFLICT(kind,pend_key) DO UPDATE SET payload=excluded.payload, expires=excluded.expires`),
		g.Kind, g.Key, string(g.Payload), tenc(g.Expires))
	return err
}

func (r *sqlPendingRepo) Get(kind, key string) (PendingGrant, bool, error) {
	var payload, expires string
	err := r.s.db.QueryRow(r.s.q(`SELECT payload, expires FROM pending_grants
		WHERE kind = ? AND pend_key = ?`), kind, key).Scan(&payload, &expires)
	if err == sql.ErrNoRows {
		return PendingGrant{}, false, nil
	}
	if err != nil {
		return PendingGrant{}, false, err
	}
	g := PendingGrant{Kind: kind, Key: key, Payload: []byte(payload), Expires: tdec(expires)}
	if pendingExpired(g) {
		return PendingGrant{}, false, nil
	}
	return g, true, nil
}

func (r *sqlPendingRepo) Take(kind, key string) (PendingGrant, bool, error) {
	var g PendingGrant
	var found bool
	err := func() error {
		tx, err := r.s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var payload, expires string
		err = tx.QueryRow(r.s.q(`SELECT payload, expires FROM pending_grants
			WHERE kind = ? AND pend_key = ?`), kind, key).Scan(&payload, &expires)
		if err == sql.ErrNoRows {
			return tx.Commit()
		}
		if err != nil {
			return err
		}
		res, err := tx.Exec(r.s.q(`DELETE FROM pending_grants
			WHERE kind = ? AND pend_key = ?`), kind, key)
		if err != nil {
			return err
		}
		// The DELETE is the claim, not the SELECT. Under Postgres READ
		// COMMITTED two racing transactions both read the row; the second
		// DELETE waits for the first to commit and then removes nothing. Only
		// the one whose DELETE hit the row won the code.
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return err
		}
		g = PendingGrant{Kind: kind, Key: key, Payload: []byte(payload), Expires: tdec(expires)}
		found = true
		return tx.Commit()
	}()
	if err != nil {
		return PendingGrant{}, false, err
	}
	// Deleted even when expired — the row is spent either way — but never
	// HANDED BACK expired, or a grant that timed out still signs somebody in.
	if !found || pendingExpired(g) {
		return PendingGrant{}, false, nil
	}
	return g, true, nil
}

func (r *sqlPendingRepo) Delete(kind, key string) error {
	_, err := r.s.db.Exec(r.s.q(`DELETE FROM pending_grants WHERE kind = ? AND pend_key = ?`), kind, key)
	return err
}

/*
Prune compares in Go, not in SQL.

	tenc is RFC3339Nano, which STRIPS trailing zeros from the fraction — so
	"…:00Z" and "…:00.000000001Z" do not sort in time order as strings ('.' is
	below 'Z'), and a WHERE expires < ? would drop or keep rows by a nanosecond
	on the wrong side. That is harmless for a grant with a ten-minute life and
	still the wrong thing to write down, because the next person to copy this
	pattern may not be pruning something disposable.

	The table holds sign-ins that are currently in flight, so reading it whole
	is a handful of rows, and Prune is housekeeping rather than a hot path.
*/
func (r *sqlPendingRepo) Prune(now time.Time) error {
	rows, err := r.s.db.Query(r.s.q(`SELECT kind, pend_key, expires FROM pending_grants`))
	if err != nil {
		return err
	}
	type key struct{ kind, k string }
	var dead []key
	for rows.Next() {
		var kind, k, expires string
		if err := rows.Scan(&kind, &k, &expires); err != nil {
			rows.Close()
			return err
		}
		if t := tdec(expires); !t.IsZero() && now.After(t) {
			dead = append(dead, key{kind, k})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range dead {
		if err := r.Delete(d.kind, d.k); err != nil {
			return err
		}
	}
	return nil
}
