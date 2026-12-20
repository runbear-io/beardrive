package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"

	"github.com/runbear-io/beardrive/internal/journal"
)

type cachedMountEntry struct {
	gen  int64
	data map[string]CachedFile
}

func validMountID(mountID string) error {
	if mountID == "" || mountID == "." || mountID == ".." || strings.ContainsAny(mountID, `/\`) {
		return fmt.Errorf("invalid mount id %q", mountID)
	}
	return nil
}

func encodeStringSliceJSON(s []string) (string, error) {
	if len(s) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func decodeStringSliceJSON(raw string) ([]string, error) {
	if raw == "" || raw == "[]" || raw == "null" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// syncDeletes is sync_state.deletes_json: the large-delete hold's per-mount
// counters, one column so the hold can grow without another migration.
type syncDeletes struct {
	Held   map[string]int           `json:"held,omitempty"`
	Recent map[string][]DeleteBatch `json:"recent,omitempty"`
}

func (s *Store) LoadSync() (SyncState, error) {
	if err := s.EnsureMigrated(); err != nil {
		return SyncState{}, err
	}
	var st SyncState
	var roJSON, denJSON, delJSON string
	var snapInt int
	err := s.db.r.QueryRow(`SELECT
		device, remote, lamport, pushed_ops, pushed_seq, after_seq, own_max_seq,
		conflict_op_count, access, access_reason, ignore_accepted, ignore_pulled,
		read_only_json, denied_json, scope_tag, snapshot_seeded, deletes_json
		FROM sync_state WHERE id = 1`).Scan(
		&st.Device, &st.Remote, &st.Lamport, &st.PushedOps, &st.PushedSeq,
		&st.AfterSeq, &st.OwnMaxSeq, &st.ConflictOpCount, &st.Access, &st.AccessReason,
		&st.IgnoreAccepted, &st.IgnorePulled, &roJSON, &denJSON, &st.ScopeTag, &snapInt, &delJSON,
	)
	if err == sql.ErrNoRows {
		return SyncState{}, nil
	}
	if err != nil {
		return SyncState{}, err
	}
	st.SnapshotSeeded = snapInt != 0
	if st.ReadOnly, err = decodeStringSliceJSON(roJSON); err != nil {
		return SyncState{}, err
	}
	if st.Denied, err = decodeStringSliceJSON(denJSON); err != nil {
		return SyncState{}, err
	}
	var del syncDeletes
	if err = json.Unmarshal([]byte(delJSON), &del); err != nil {
		return SyncState{}, err
	}
	st.HeldDeletes, st.RecentDeletes = del.Held, del.Recent
	return st, nil
}

func (s *Store) SaveSync(st SyncState) error {
	if err := s.EnsureMigrated(); err != nil {
		return err
	}
	roJSON, err := encodeStringSliceJSON(st.ReadOnly)
	if err != nil {
		return err
	}
	denJSON, err := encodeStringSliceJSON(st.Denied)
	if err != nil {
		return err
	}
	snapInt := 0
	if st.SnapshotSeeded {
		snapInt = 1
	}
	delJSON, err := json.Marshal(syncDeletes{Held: st.HeldDeletes, Recent: st.RecentDeletes})
	if err != nil {
		return err
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`INSERT OR REPLACE INTO sync_state(
		id, device, remote, lamport, pushed_ops, pushed_seq, after_seq, own_max_seq,
		conflict_op_count, access, access_reason, ignore_accepted, ignore_pulled,
		read_only_json, denied_json, scope_tag, snapshot_seeded, deletes_json
	) VALUES (1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		st.Device, st.Remote, st.Lamport, st.PushedOps, st.PushedSeq, st.AfterSeq, st.OwnMaxSeq,
		st.ConflictOpCount, st.Access, st.AccessReason, st.IgnoreAccepted, st.IgnorePulled,
		roJSON, denJSON, st.ScopeTag, snapInt, string(delJSON),
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}

// HasCache reports whether a materialization cache exists for mountID.
func (s *Store) HasCache(mountID string) bool {
	if err := validMountID(mountID); err != nil {
		return false
	}
	if err := s.EnsureMigrated(); err != nil {
		return false
	}
	var has int
	if err := s.db.r.QueryRow("SELECT has_cache FROM mount_meta WHERE mount_id = ?", mountID).Scan(&has); err != nil {
		return false
	}
	return has != 0
}

func (s *Store) loadCacheImmutable(mountID string) (map[string]CachedFile, error) {
	if err := validMountID(mountID); err != nil {
		return nil, err
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}

	var dbGen int64
	var hasCache int
	err := s.db.r.QueryRow("SELECT has_cache, cache_gen FROM mount_meta WHERE mount_id = ?", mountID).Scan(&hasCache, &dbGen)
	if err != nil && err != sql.ErrNoRows {
		return nil, err
	}

	s.mu.Lock()
	if ce, ok := s.stateCaches[mountID]; ok && ce.gen == dbGen && (dbGen > 0 || err == sql.ErrNoRows) {
		data := ce.data
		s.mu.Unlock()
		return data, nil
	}
	s.mu.Unlock()

	out, err := s.cacheRows(`WHERE mount_id = ?`, mountID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	if s.stateCaches == nil {
		s.stateCaches = make(map[string]cachedMountEntry)
	}
	if cur, ok := s.stateCaches[mountID]; ok && cur.gen > dbGen {
		data := cur.data
		s.mu.Unlock()
		return data, nil
	}
	s.stateCaches[mountID] = cachedMountEntry{gen: dbGen, data: out}
	s.mu.Unlock()
	return out, nil
}

const selectCachedFiles = `SELECT path, blob, size, mode, mtime_ns, dev, ino, link FROM mount_files `

// Reuse the Scan destinations while loading a full mount or a subtree.
// database/sql retains the destination pointers for the duration of Scan.
type cachedFileRow struct {
	rel            string
	cf             CachedFile
	mode, dev, ino int64
}

func (r *cachedFileRow) scan(row rowScanner) error {
	err := row.Scan(&r.rel, &r.cf.Blob, &r.cf.Size, &r.mode, &r.cf.MTimeNS, &r.dev, &r.ino, &r.cf.Link)
	r.cf.Mode, r.cf.Dev, r.cf.Ino = uint32(r.mode), uint64(r.dev), uint64(r.ino)
	return err
}

func (s *Store) cacheRows(where string, args ...any) (map[string]CachedFile, error) {
	rows, err := s.db.r.Query(selectCachedFiles+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]CachedFile)
	var row cachedFileRow
	for rows.Next() {
		if err := row.scan(rows); err != nil {
			return nil, err
		}
		if cleanRel(row.rel) {
			out[row.rel] = row.cf
		}
	}
	return out, rows.Err()
}

// CacheAt reads one materialization fingerprint without loading the mount.
func (s *Store) CacheAt(mountID, rel string) (CachedFile, bool, error) {
	if err := validMountID(mountID); err != nil {
		return CachedFile{}, false, err
	}
	if !cleanRel(rel) {
		return CachedFile{}, false, nil
	}
	if err := s.EnsureMigrated(); err != nil {
		return CachedFile{}, false, err
	}
	var row cachedFileRow
	err := row.scan(s.db.r.QueryRow(selectCachedFiles+`WHERE mount_id = ? AND path = ?`, mountID, rel))
	if err == sql.ErrNoRows {
		return CachedFile{}, false, nil
	}
	return row.cf, err == nil, err
}

// Subtree returns only strict descendants. In SQLite's BINARY collation,
// '0' immediately follows '/', so this range uses the mount's primary key
// and treats wildcard characters in directory names literally.
func (s *Store) Subtree(mountID, rel string) (map[string]CachedFile, error) {
	if err := validMountID(mountID); err != nil {
		return nil, err
	}
	if !cleanRel(rel) {
		return nil, fmt.Errorf("invalid subtree path %q", rel)
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	return s.cacheRows(`WHERE mount_id = ? AND path >= ? AND path < ?`, mountID, rel+"/", rel+"0")
}

// TracksPathOrDescendant lets the watcher check a removed directory without
// materializing its potentially large subtree or relying on the event type.
func (s *Store) TracksPathOrDescendant(mountID, rel string) (bool, error) {
	if err := validMountID(mountID); err != nil {
		return false, err
	}
	if !cleanRel(rel) {
		return false, fmt.Errorf("invalid cache path %q", rel)
	}
	if err := s.EnsureMigrated(); err != nil {
		return false, err
	}
	var tracked bool
	err := s.db.r.QueryRow(`SELECT EXISTS(SELECT 1 FROM mount_files WHERE mount_id = ? AND path = ?)
		OR EXISTS(SELECT 1 FROM mount_files WHERE mount_id = ? AND path >= ? AND path < ?)`,
		mountID, rel, mountID, rel+"/", rel+"0").Scan(&tracked)
	return tracked, err
}

func (s *Store) LoadCache(mountID string) (map[string]CachedFile, error) {
	data, err := s.loadCacheImmutable(mountID)
	if err != nil {
		return nil, err
	}
	return maps.Clone(data), nil
}

// LoadCacheReadOnly returns an immutable view of mountID's materialized cache.
// Callers must never mutate the returned map.
func (s *Store) LoadCacheReadOnly(mountID string) (map[string]CachedFile, error) {
	return s.loadCacheImmutable(mountID)
}

func (s *Store) SaveCache(mountID string, c map[string]CachedFile) error {
	if err := validMountID(mountID); err != nil {
		return err
	}
	if err := s.EnsureMigrated(); err != nil {
		return err
	}

	cleaned := make(map[string]CachedFile, len(c))
	for k, v := range c {
		if cleanRel(k) {
			cleaned[k] = v
		}
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DELETE FROM mount_files WHERE mount_id = ?", mountID); err != nil {
		return err
	}
	if len(cleaned) > 0 {
		stmt, err := tx.Prepare(`INSERT INTO mount_files(
			mount_id, path, blob, size, mode, mtime_ns, dev, ino, link
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		for rel, cf := range cleaned {
			if _, err := stmt.Exec(
				mountID, rel, cf.Blob, cf.Size, int64(cf.Mode), cf.MTimeNS,
				int64(cf.Dev), int64(cf.Ino), cf.Link,
			); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		_ = stmt.Close()
	}

	var newGen int64
	if err := tx.QueryRow(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen) VALUES (?, 1, 1)
		ON CONFLICT(mount_id) DO UPDATE SET has_cache = 1, cache_gen = mount_meta.cache_gen + 1
		RETURNING cache_gen`, mountID).Scan(&newGen); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())

	s.mu.Lock()
	if s.stateCaches == nil {
		s.stateCaches = make(map[string]cachedMountEntry)
	}
	s.stateCaches[mountID] = cachedMountEntry{gen: newGen, data: cleaned}
	s.mu.Unlock()
	return nil
}

// ApplyCacheDelta persists only the changed puts and deletes for mountID and
// swaps a fresh immutable in-memory snapshot when changes occurred.
func (s *Store) ApplyCacheDelta(mountID string, puts map[string]CachedFile, deletes []string) error {
	if err := validMountID(mountID); err != nil {
		return err
	}
	if err := s.EnsureMigrated(); err != nil {
		return err
	}

	validPuts := make(map[string]CachedFile, len(puts))
	for k, v := range puts {
		if cleanRel(k) {
			validPuts[k] = v
		}
	}
	validDeletes := make([]string, 0, len(deletes))
	for _, k := range deletes {
		if cleanRel(k) {
			validDeletes = append(validDeletes, k)
		}
	}

	if len(validPuts) == 0 && len(validDeletes) == 0 {
		// Ensure has_cache is marked true if this is a mount's first cycle.
		var has int
		if err := s.db.r.QueryRow("SELECT has_cache FROM mount_meta WHERE mount_id = ?", mountID).Scan(&has); err == nil && has != 0 {
			return nil
		}
		tx, err := s.db.w.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen) VALUES (?, 1, 1)
			ON CONFLICT(mount_id) DO UPDATE SET has_cache = 1`, mountID); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		chmodDBSidecars(s.dbDir())
		return nil
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(validDeletes) > 0 {
		delStmt, err := tx.Prepare("DELETE FROM mount_files WHERE mount_id = ? AND path = ?")
		if err != nil {
			return err
		}
		for _, rel := range validDeletes {
			if _, err := delStmt.Exec(mountID, rel); err != nil {
				_ = delStmt.Close()
				return err
			}
		}
		_ = delStmt.Close()
	}

	if len(validPuts) > 0 {
		putStmt, err := tx.Prepare(`INSERT OR REPLACE INTO mount_files(
			mount_id, path, blob, size, mode, mtime_ns, dev, ino, link
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		for rel, cf := range validPuts {
			if _, err := putStmt.Exec(
				mountID, rel, cf.Blob, cf.Size, int64(cf.Mode), cf.MTimeNS,
				int64(cf.Dev), int64(cf.Ino), cf.Link,
			); err != nil {
				_ = putStmt.Close()
				return err
			}
		}
		_ = putStmt.Close()
	}

	var newGen int64
	if err := tx.QueryRow(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen) VALUES (?, 1, 1)
		ON CONFLICT(mount_id) DO UPDATE SET has_cache = 1, cache_gen = mount_meta.cache_gen + 1
		RETURNING cache_gen`, mountID).Scan(&newGen); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())

	s.mu.Lock()
	if s.stateCaches == nil {
		s.stateCaches = make(map[string]cachedMountEntry)
	}
	if prev, ok := s.stateCaches[mountID]; ok && prev.gen == newGen-1 {
		next := maps.Clone(prev.data)
		if next == nil {
			next = make(map[string]CachedFile, len(validPuts))
		}
		for _, rel := range validDeletes {
			delete(next, rel)
		}
		for rel, cf := range validPuts {
			next[rel] = cf
		}
		s.stateCaches[mountID] = cachedMountEntry{gen: newGen, data: next}
	} else {
		delete(s.stateCaches, mountID)
	}
	s.mu.Unlock()
	return nil
}

func (s *Store) IgnoreFingerprintMatches(mountID string, sum [32]byte) bool {
	s.mu.Lock()
	v, ok := s.ignoreFingerprints[mountID]
	s.mu.Unlock()
	if ok {
		return v == sum
	}
	if err := validMountID(mountID); err != nil {
		return false
	}
	if err := s.EnsureMigrated(); err != nil {
		return false
	}
	var fp []byte
	if err := s.db.r.QueryRow("SELECT ignore_fp FROM mount_meta WHERE mount_id = ?", mountID).Scan(&fp); err != nil || len(fp) != 32 {
		return false
	}
	var loaded [32]byte
	copy(loaded[:], fp)
	s.mu.Lock()
	if s.ignoreFingerprints == nil {
		s.ignoreFingerprints = make(map[string][32]byte)
	}
	s.ignoreFingerprints[mountID] = loaded
	s.mu.Unlock()
	return loaded == sum
}

func (s *Store) SetIgnoreFingerprint(mountID string, sum [32]byte) {
	if s.IgnoreFingerprintMatches(mountID, sum) {
		return
	}
	s.mu.Lock()
	if s.ignoreFingerprints == nil {
		s.ignoreFingerprints = make(map[string][32]byte)
	}
	s.ignoreFingerprints[mountID] = sum
	s.mu.Unlock()

	if err := validMountID(mountID); err != nil {
		return
	}
	if err := s.EnsureMigrated(); err != nil {
		return
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, _ = tx.Exec(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen, ignore_fp) VALUES (?, 0, 0, ?)
		ON CONFLICT(mount_id) DO UPDATE SET ignore_fp = excluded.ignore_fp`, mountID, sum[:])
	if tx.Commit() == nil {
		chmodDBSidecars(s.dbDir())
	}
}

func (s *Store) ClearIgnoreFingerprint(mountID string) {
	s.mu.Lock()
	delete(s.ignoreFingerprints, mountID)
	s.mu.Unlock()

	if err := validMountID(mountID); err != nil {
		return
	}
	if err := s.EnsureMigrated(); err != nil {
		return
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, _ = tx.Exec("UPDATE mount_meta SET ignore_fp = NULL WHERE mount_id = ?", mountID)
	if tx.Commit() == nil {
		chmodDBSidecars(s.dbDir())
	}
}

// ListMountIDs returns all mount IDs known in this volume store.
func (s *Store) ListMountIDs() ([]string, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT mount_id FROM mount_meta WHERE mount_id != ''
		UNION
		SELECT DISTINCT mount_id FROM mount_files WHERE mount_id != ''
		ORDER BY mount_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// listMountIDsNonMigrating discovers mount IDs in dir without triggering
// migration or acquiring the volume flock.
func listMountIDsNonMigrating(dir string) ([]string, error) {
	ids := make(map[string]bool)
	if db, ok, err := openReadOnlyExistingDB(dir); err == nil && ok {
		rows, qerr := db.Query(`SELECT mount_id FROM mount_meta WHERE mount_id != ''
			UNION
			SELECT DISTINCT mount_id FROM mount_files WHERE mount_id != ''`)
		if qerr == nil {
			for rows.Next() {
				var id string
				if rows.Scan(&id) == nil && id != "" {
					ids[id] = true
				}
			}
			_ = rows.Close()
		}
		_ = db.Close()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, "state-") && strings.HasSuffix(name, ".json") {
			id := strings.TrimSuffix(strings.TrimPrefix(name, "state-"), ".json")
			if id != "" {
				ids[id] = true
			}
		}
	}
	out := make([]string, 0, len(ids))
	for id := range ids {
		out = append(out, id)
	}
	sort.Strings(out)
	return out, nil
}

// ReadVolumeRemote reads a volume's recorded remote without creating files or
// triggering legacy migration.
func ReadVolumeRemote(vdir string) (string, error) {
	if db, ok, err := openReadOnlyExistingDB(vdir); err == nil && ok {
		defer db.Close()
		var remote string
		if err := db.QueryRow("SELECT remote FROM sync_state WHERE id = 1").Scan(&remote); err == nil {
			return remote, nil
		} else if err != sql.ErrNoRows {
			return "", err
		}
		return "", nil
	} else if err != nil {
		return "", err
	}

	data, err := os.ReadFile(filepath.Join(vdir, "sync.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	var state struct {
		Remote string `json:"remote"`
	}
	if json.Unmarshal(data, &state) != nil {
		return "", nil
	}
	return state.Remote, nil
}

// StampVolumeRemote records remote in an existing volume directory if none is
// recorded yet, without creating the volume directory or triggering migration.
func StampVolumeRemote(vdir, remote string) error {
	if remote == "" {
		return nil
	}
	info, err := os.Stat(vdir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a volume directory", vdir)
	}
	if existing, err := ReadVolumeRemote(vdir); err == nil && strings.TrimSpace(existing) != "" {
		return nil
	}

	canon := canonicalVolumeDir(vdir)
	lockPath := filepath.Join(vdir, "lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lockFile.Close()
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	unlockMig := acquireMigLock(canon)
	defer unlockMig()

	if db, ok, err := openReadOnlyExistingDB(vdir); err == nil && ok {
		var existing string
		_ = db.QueryRow("SELECT remote FROM sync_state WHERE id = 1").Scan(&existing)
		_ = db.Close()
		if strings.TrimSpace(existing) != "" {
			return nil
		}
		dbPath := filepath.Join(vdir, "db", "volume.db")
		wDSN := sqliteDSN(dbPath, "_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-2048)&_pragma=mmap_size(0)&_pragma=temp_store(FILE)&_txlock=immediate")
		w, err := sql.Open("sqlite", wDSN)
		if err != nil {
			return err
		}
		defer func() {
			_ = w.Close()
			chmodDBSidecars(filepath.Join(vdir, "db"))
		}()
		tx, err := w.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.Exec("INSERT OR IGNORE INTO sync_state (id) VALUES (1)"); err != nil {
			return err
		}
		var cur string
		if err := tx.QueryRow("SELECT remote FROM sync_state WHERE id = 1").Scan(&cur); err == nil && strings.TrimSpace(cur) != "" {
			return tx.Commit()
		}
		if _, err := tx.Exec("UPDATE sync_state SET remote = ? WHERE id = 1", remote); err != nil {
			return err
		}
		return tx.Commit()
	}

	syncPath := filepath.Join(vdir, "sync.json")
	state := map[string]any{}
	if data, readErr := os.ReadFile(syncPath); readErr == nil {
		if len(strings.TrimSpace(string(data))) > 0 {
			if err := json.Unmarshal(data, &state); err != nil {
				return err
			}
			if state == nil {
				state = map[string]any{}
			}
		}
	} else if !os.IsNotExist(readErr) {
		return readErr
	}
	if existing, ok := state["remote"].(string); ok && strings.TrimSpace(existing) != "" {
		return nil
	}
	state["remote"] = remote
	return WriteJSONAtomic(syncPath, state)
}

const maxSummaryLamport = int64(1) << 62

// VolumeSummary holds lightweight volume ranking metadata read without
// triggering migration.
type VolumeSummary struct {
	DirExists        bool
	HasSyncState     bool
	HasJournal       bool
	TotalOps         int64
	OwnOps           int64
	OwnContiguousSeq int64
	PushedOps        int64
	Lamport          int64
}

// InspectVolumeSummary inspects either a migrated volume.db or legacy files
// without creating files or triggering migration.
func InspectVolumeSummary(vdir, ownDeviceID string) VolumeSummary {
	var sum VolumeSummary
	info, err := os.Stat(vdir)
	if err != nil || !info.IsDir() {
		return sum
	}
	sum.DirExists = true

	if db, ok, err := openReadOnlyExistingDB(vdir); err == nil && ok {
		defer db.Close()
		var stLamport, stPushedOps, stPushedSeq, stAfterSeq, stOwnMaxSeq int64
		var stDev, stRemote string
		var stSeeded int
		if err := db.QueryRow(`SELECT device, remote, lamport, pushed_ops, pushed_seq, after_seq, own_max_seq, snapshot_seeded
			FROM sync_state WHERE id = 1`).Scan(&stDev, &stRemote, &stLamport, &stPushedOps, &stPushedSeq, &stAfterSeq, &stOwnMaxSeq, &stSeeded); err == nil {
			if stDev != "" || stRemote != "" || stLamport != 0 || stPushedOps != 0 || stPushedSeq != 0 || stAfterSeq != 0 || stOwnMaxSeq != 0 || stSeeded != 0 {
				sum.HasSyncState = true
			}
			if stLamport > sum.Lamport && stLamport <= maxSummaryLamport {
				sum.Lamport = stLamport
			}
		}

		var foldTotalOps, foldMaxLamport int64
		_ = db.QueryRow("SELECT total_ops, max_lamport FROM fold_meta WHERE id = 1").Scan(&foldTotalOps, &foldMaxLamport)
		if foldMaxLamport > sum.Lamport && foldMaxLamport <= maxSummaryLamport {
			sum.Lamport = foldMaxLamport
		}

		var opsCount int64
		_ = db.QueryRow("SELECT COUNT(*) FROM ops").Scan(&opsCount)
		sum.TotalOps = max(opsCount, foldTotalOps)
		if sum.TotalOps > 0 {
			sum.HasJournal = true
		}

		var maxOpLamport int64
		if err := db.QueryRow("SELECT COALESCE(MAX(lamport), 0) FROM ops WHERE lamport <= ?", maxSummaryLamport).Scan(&maxOpLamport); err == nil {
			if maxOpLamport > sum.Lamport {
				sum.Lamport = maxOpLamport
			}
		}

		if ownDeviceID != "" {
			rows, qerr := db.Query("SELECT seq, lamport FROM ops WHERE device = ? ORDER BY seq ASC", ownDeviceID)
			if qerr == nil {
				var contig int64
				contigBroken := false
				for rows.Next() {
					var seq, lamp int64
					if rows.Scan(&seq, &lamp) != nil {
						continue
					}
					sum.OwnOps++
					if !contigBroken {
						if seq == contig+1 {
							contig = seq
						} else if seq > contig+1 {
							contigBroken = true
						}
					}
					if lamp > sum.Lamport && lamp <= maxSummaryLamport {
						sum.Lamport = lamp
					}
				}
				_ = rows.Close()
				sum.OwnContiguousSeq = contig
			}
		}

		if stPushedOps > 0 && stPushedOps <= maxSummaryLamport {
			if sum.OwnOps > 0 && stPushedOps > sum.OwnOps {
				sum.PushedOps = sum.OwnOps
			} else {
				sum.PushedOps = stPushedOps
			}
		} else if stPushedSeq > 0 && ownDeviceID != "" {
			var cnt int64
			if db.QueryRow("SELECT COUNT(*) FROM ops WHERE device = ? AND seq <= ?", ownDeviceID, stPushedSeq).Scan(&cnt) == nil {
				sum.PushedOps = cnt
			}
		}
		return sum
	}

	journalDir := filepath.Join(vdir, "journal")
	if info, err := os.Stat(journalDir); err == nil && info.IsDir() {
		sum.HasJournal = true
		if ownDeviceID != "" {
			if ownOps, err := journal.ReadFile(filepath.Join(journalDir, ownDeviceID+".jsonl")); err == nil {
				sum.OwnOps = int64(len(ownOps))
				var contig int64
				for _, op := range ownOps {
					if op.Seq == contig+1 {
						contig = op.Seq
					} else if op.Seq > contig+1 {
						break
					}
					if op.Lamport > sum.Lamport && op.Lamport <= maxSummaryLamport {
						sum.Lamport = op.Lamport
					}
				}
				sum.OwnContiguousSeq = contig
			}
		}
		if entries, err := os.ReadDir(journalDir); err == nil {
			for _, entry := range entries {
				if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
					continue
				}
				ops, err := journal.ReadFile(filepath.Join(journalDir, entry.Name()))
				if err != nil {
					continue
				}
				for _, op := range ops {
					sum.TotalOps++
					if op.Lamport > sum.Lamport && op.Lamport <= maxSummaryLamport {
						sum.Lamport = op.Lamport
					}
				}
			}
		}
	}

	if data, err := os.ReadFile(filepath.Join(vdir, "sync.json")); err == nil {
		sum.HasSyncState = true
		var state struct {
			Lamport   int64 `json:"lamport"`
			PushedOps int64 `json:"pushed_ops"`
		}
		if json.Unmarshal(data, &state) == nil {
			if state.Lamport > sum.Lamport && state.Lamport <= maxSummaryLamport {
				sum.Lamport = state.Lamport
			}
			if state.PushedOps > 0 && state.PushedOps <= maxSummaryLamport {
				if sum.OwnOps > 0 && state.PushedOps > sum.OwnOps {
					sum.PushedOps = sum.OwnOps
				} else {
					sum.PushedOps = state.PushedOps
				}
			}
		}
	}
	return sum
}

// VolumeHasIgnoreState reports whether vdir currently resolves .bdriveignore to
// a real file whose content is present either in blobs/ or in an active
// worktree root in mountPaths, without triggering migration.
func VolumeHasIgnoreState(vdir string, mountPaths []string) bool {
	hasIgnoreContent := func(blobSHA string) bool {
		if !blobSumRe.MatchString(blobSHA) {
			return false
		}
		blobPath := filepath.Join(vdir, "blobs", blobSHA[:2], blobSHA)
		if info, err := os.Lstat(blobPath); err == nil && info.Mode().IsRegular() {
			return true
		}
		for _, root := range mountPaths {
			if root == "" {
				continue
			}
			abs := filepath.Join(root, ".bdriveignore")
			f, fi, err := OpenRegularUnderRoot(root, abs)
			if err != nil {
				continue
			}
			h := sha256.New()
			_, cerr := io.Copy(h, f)
			fadviseDontNeed(f, fi.Size())
			_ = f.Close()
			if cerr == nil && hex.EncodeToString(h.Sum(nil)) == blobSHA {
				return true
			}
		}
		return false
	}

	if db, ok, err := openReadOnlyExistingDB(vdir); err == nil && ok {
		defer db.Close()
		var kind, blob, link string
		if err := db.QueryRow("SELECT kind, blob, link FROM fold_winners WHERE path = '.bdriveignore'").Scan(&kind, &blob, &link); err != nil {
			return false
		}
		if kind != journal.KindPut || link != "" {
			return false
		}
		return hasIgnoreContent(blob)
	}

	var ops []journal.Op
	entries, err := os.ReadDir(filepath.Join(vdir, "journal"))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		fileOps, err := journal.ReadFile(filepath.Join(vdir, "journal", entry.Name()))
		if err != nil {
			continue
		}
		ops = append(ops, fileOps...)
	}
	if len(ops) == 0 {
		return false
	}
	journal.Sort(ops)
	var want journal.Op
	found := false
	for _, op := range ops {
		if op.Path == ".bdriveignore" {
			want = op
			found = true
		}
	}
	state, replayed := journal.Replay(ops)[".bdriveignore"]
	if !found || !replayed || want.Kind != journal.KindPut || want.Link != "" ||
		state.Blob != want.Blob || state.Link != "" {
		return false
	}
	return hasIgnoreContent(want.Blob)
}
