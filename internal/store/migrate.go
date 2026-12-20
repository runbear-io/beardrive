package store

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/secrets"
)

const (
	migrateOpsBatchSize   = 5000
	migrateStateBatchSize = 10000
)

type volumeLockEntry struct {
	users int
	migMu sync.Mutex
}

var (
	heldVolumeLocksMu sync.Mutex
	heldVolumeLocks   = make(map[string]*volumeLockEntry)
)

func canonicalVolumeDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(real)
	}
	return filepath.Clean(abs)
}

func acquireMigLock(canonDir string) func() {
	heldVolumeLocksMu.Lock()
	e, ok := heldVolumeLocks[canonDir]
	if !ok {
		e = &volumeLockEntry{}
		heldVolumeLocks[canonDir] = e
	}
	e.users++
	heldVolumeLocksMu.Unlock()

	e.migMu.Lock()
	return func() {
		e.migMu.Unlock()
		heldVolumeLocksMu.Lock()
		if e.users > 0 {
			e.users--
		}
		if e.users == 0 {
			delete(heldVolumeLocks, canonDir)
		}
		heldVolumeLocksMu.Unlock()
	}
}

// EnsureMigrated runs any pending v0.20 -> v0.21 SQLite migration on first use.
// Once migrated and archived, subsequent calls hit an atomic fast path.
func (s *Store) EnsureMigrated() error {
	return s.ensureMigrated(false)
}

func (s *Store) readMigrationMeta() (migrated, legacyArchived bool, err error) {
	rows, err := s.db.r.Query("SELECT key, val FROM schema_meta WHERE key IN ('migrated', 'legacy_archived')")
	if err != nil {
		return false, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return false, false, err
		}
		switch k {
		case "migrated":
			migrated = v == "1"
		case "legacy_archived":
			legacyArchived = v == "1"
		}
	}
	return migrated, legacyArchived, rows.Err()
}

func (s *Store) ensureMigrated(alreadyLocked bool) error {
	if s.migrated.Load() {
		return nil
	}
	mig, arch, err := s.readMigrationMeta()
	if err == nil && mig && arch {
		s.migrated.Store(true)
		return nil
	}

	canon := canonicalVolumeDir(s.dir)
	if !alreadyLocked && s.flockHeld.Load() == 0 {
		unlock, err := s.lockRaw()
		if err != nil {
			return err
		}
		defer func() { _ = unlock() }()
	}

	unlockMig := acquireMigLock(canon)
	defer unlockMig()

	mig, arch, err = s.readMigrationMeta()
	if err != nil {
		return err
	}
	if mig && arch {
		s.migrated.Store(true)
		return nil
	}

	if !mig {
		if err := s.runLegacyMigrationLocked(); err != nil {
			return err
		}
	} else if !arch {
		if err := s.archiveLegacyFilesLocked(); err != nil {
			return err
		}
	}

	s.migrated.Store(true)
	chmodDBSidecars(s.dbDir())
	return nil
}

func (s *Store) runLegacyMigrationLocked() error {
	// Lock any legacy spool files while we read & archive them.
	spoolLocks, spoolLockPaths := s.lockLegacySpools()
	defer func() {
		for _, unlock := range spoolLocks {
			unlock()
		}
		for _, lp := range spoolLockPaths {
			_ = os.Remove(lp)
		}
	}()

	// 1. Read legacy sync.json if present.
	var st SyncState
	syncPath := filepath.Join(s.dir, "sync.json")
	if raw, err := os.ReadFile(syncPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("migrate sync.json: %w", err)
		}
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("read sync.json: %w", err)
	}

	// Preserve any remote already stamped in sync_state if sync.json had none.
	if st.Remote == "" {
		var existingRemote string
		if err := s.db.r.QueryRow("SELECT remote FROM sync_state WHERE id = 1").Scan(&existingRemote); err == nil && existingRemote != "" {
			st.Remote = existingRemote
		}
	}

	// Clear any partial state left by an earlier interrupted migration attempt
	// before streaming journals, state caches, and spools into SQLite.
	if err := s.clearPartialMigrationState(); err != nil {
		return err
	}

	// 2. Stream journal/*.jsonl in 5,000-op chunks.
	var pushedSeq int64
	var ownOpCount int64
	var lastOwnSeq int64
	winners := make(map[string]journal.Op)
	heads := make(map[string]*migrateHeadAcc)
	var (
		totalOps        int64
		maxLamport      int64
		hasIgnorePut    bool
		latestIgnorePut journal.Op
	)

	journalDir := filepath.Join(s.dir, "journal")
	if jEntries, err := os.ReadDir(journalDir); err == nil {
		var jFiles []string
		for _, e := range jEntries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
				jFiles = append(jFiles, e.Name())
			}
		}
		sort.Strings(jFiles)

		for _, fname := range jFiles {
			fileDev := strings.TrimSuffix(fname, ".jsonl")
			f, err := os.Open(filepath.Join(journalDir, fname))
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			err = streamJournalLines(f, migrateOpsBatchSize, func(ops []journal.Op) error {
				if len(ops) == 0 {
					return nil
				}
				tx, txErr := s.db.w.BeginTx(context.Background(), nil)
				if txErr != nil {
					return txErr
				}
				defer func() { _ = tx.Rollback() }()

				stmt, prepErr := tx.Prepare(`INSERT OR IGNORE INTO ops(
					device, seq, dedup_key, is_remote, lamport, op_time_str, kind, path, blob, base,
					size, mode, link, user_email, user_name, author, note, session, device_name, mtime_str
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
				if prepErr != nil {
					return prepErr
				}
				defer stmt.Close()

				for _, op := range ops {
					if op.Kind != journal.KindPut && op.Kind != journal.KindDelete {
						continue
					}
					dbDev := op.Device
					if dbDev == "" {
						dbDev = fileDev
					}
					isRemote := 1
					if st.Device != "" && (dbDev == st.Device || fileDev == st.Device) {
						isRemote = 0
					}
					dedupKey := opDedupKey(op, isRemote)
					res, execErr := stmt.Exec(
						dbDev, op.Seq, dedupKey, isRemote, op.Lamport, formatTimeStr(op.Time),
						op.Kind, op.Path, op.Blob, op.Base, op.Size, int64(op.Mode),
						op.Link, op.User, op.UserName, op.Author, op.Note, op.Session,
						op.DeviceName, formatTimeStr(op.Mtime),
					)
					if execErr != nil {
						return execErr
					}
					if n, _ := res.RowsAffected(); n > 0 {
						h := heads[dbDev]
						if h == nil {
							h = &migrateHeadAcc{}
							heads[dbDev] = h
						}
						h.opCount++
						if op.Seq > h.maxSeq {
							h.maxSeq = op.Seq
						}
						if op.Time.After(h.latestTime) {
							h.latestTime = op.Time
						}
						totalOps++
						if op.Lamport > 0 && op.Lamport <= journal.MaxValidLamport && op.Lamport > maxLamport {
							maxLamport = op.Lamport
						}
						if op.Path == ".bdriveignore" && op.Kind == journal.KindPut && (!hasIgnorePut || journal.Less(latestIgnorePut, op)) {
							hasIgnorePut = true
							latestIgnorePut = op
						}
						if prev, ok := winners[op.Path]; !ok || !journal.Less(op, prev) {
							winners[op.Path] = op
						}
					}
					if st.Device != "" && fileDev == st.Device {
						ownOpCount++
						lastOwnSeq = op.Seq
						if st.PushedOps > 0 && ownOpCount == st.PushedOps {
							pushedSeq = op.Seq
						}
					}
				}
				return tx.Commit()
			})
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("migrate journal %s: %w", fname, err)
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	if st.Device != "" && st.PushedOps > 0 {
		if ownOpCount < st.PushedOps {
			st.PushedOps = ownOpCount
			pushedSeq = lastOwnSeq
		}
	}
	if pushedSeq > st.PushedSeq {
		st.PushedSeq = pushedSeq
	}

	// Persist fold_winners, device_heads, and fold_meta.
	if err := s.commitMigratedFold(winners, heads, totalOps, maxLamport, hasIgnorePut, latestIgnorePut); err != nil {
		return err
	}

	// 3. Stream state*.json in 10,000-row chunks.
	dirEntries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	sort.Slice(dirEntries, func(i, j int) bool { return dirEntries[i].Name() < dirEntries[j].Name() })

	var mountStateFiles []string
	hasBaseState := false
	baseMountID := filepath.Base(s.dir)
	for _, e := range dirEntries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "state-") && strings.HasSuffix(name, ".json") {
			mountID := strings.TrimSuffix(strings.TrimPrefix(name, "state-"), ".json")
			if mountID == baseMountID {
				hasBaseState = true
			}
			mountStateFiles = append(mountStateFiles, name)
		}
	}
	if !hasBaseState {
		for _, e := range dirEntries {
			if !e.IsDir() && e.Name() == "state.json" {
				mountStateFiles = append(mountStateFiles, "state.json")
				break
			}
		}
	}
	for _, fname := range mountStateFiles {
		mountID := baseMountID
		if fname != "state.json" {
			mountID = strings.TrimSuffix(strings.TrimPrefix(fname, "state-"), ".json")
		}
		if err := validMountID(mountID); err != nil {
			continue
		}
		if err := s.migrateStateFile(filepath.Join(s.dir, fname), mountID); err != nil {
			return fmt.Errorf("migrate %s: %w", fname, err)
		}
	}

	// 4. Import quarantine-*.json, secrets-*.json, note*.json.
	for _, e := range dirEntries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasPrefix(name, "quarantine-") && strings.HasSuffix(name, ".json"):
			mountID := strings.TrimSuffix(strings.TrimPrefix(name, "quarantine-"), ".json")
			if err := validMountID(mountID); err != nil {
				continue
			}
			if err := s.migrateQuarantineFile(filepath.Join(s.dir, name), mountID); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case strings.HasPrefix(name, "secrets-") && strings.HasSuffix(name, ".json"):
			mountID := strings.TrimSuffix(strings.TrimPrefix(name, "secrets-"), ".json")
			if err := validMountID(mountID); err != nil {
				continue
			}
			if err := s.migrateSecretsFile(filepath.Join(s.dir, name), mountID); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case name == "note.json":
			if err := s.migrateNoteFile(filepath.Join(s.dir, name), ""); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case strings.HasPrefix(name, "note-") && strings.HasSuffix(name, ".json"):
			mountID := strings.TrimSuffix(strings.TrimPrefix(name, "note-"), ".json")
			if err := validMountID(mountID); err != nil {
				continue
			}
			if err := s.migrateNoteFile(filepath.Join(s.dir, name), mountID); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case name == "inbound.jsonl":
			if err := s.migrateInboundFile(filepath.Join(s.dir, name), "", 0); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case name == "inbound-draining.jsonl":
			if err := s.migrateInboundFile(filepath.Join(s.dir, name), "", 1); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case strings.HasPrefix(name, "inbound-draining-") && strings.HasSuffix(name, ".jsonl"):
			mountID := strings.TrimSuffix(strings.TrimPrefix(name, "inbound-draining-"), ".jsonl")
			if err := validMountID(mountID); err != nil {
				continue
			}
			if err := s.migrateInboundFile(filepath.Join(s.dir, name), mountID, 1); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case strings.HasPrefix(name, "inbound-") && strings.HasSuffix(name, ".jsonl"):
			mountID := strings.TrimSuffix(strings.TrimPrefix(name, "inbound-"), ".jsonl")
			if err := validMountID(mountID); err != nil {
				continue
			}
			if err := s.migrateInboundFile(filepath.Join(s.dir, name), mountID, 0); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case name == "reads.jsonl":
			if err := s.migrateReadsFile(filepath.Join(s.dir, name), 0); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		case name == "reads-flushing.jsonl":
			if err := s.migrateReadsFile(filepath.Join(s.dir, name), 1); err != nil {
				return fmt.Errorf("migrate %s: %w", name, err)
			}
		}
	}

	// 5. Commit sync_state and mark migrated='1'.
	if err := s.commitMigratedSyncState(st); err != nil {
		return err
	}

	// 6. Move migrated legacy files into legacy-v020.bak/ and set legacy_archived='1'.
	return s.archiveLegacyFilesLocked()
}

func (s *Store) clearPartialMigrationState() error {
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`DELETE FROM ops`,
		`DELETE FROM fold_winners`,
		`DELETE FROM device_heads`,
		`DELETE FROM mount_files`,
		`DELETE FROM mount_meta`,
		`DELETE FROM quarantine`,
		`DELETE FROM secrets`,
		`DELETE FROM inbound_spool`,
		`DELETE FROM read_spool`,
		`UPDATE fold_meta SET total_ops=0, max_lamport=0, has_ignore_put=0, ignore_put_json='', has_ignore_winner=0, ignore_winner_json='', fold_gen=0, drained_gen=-1 WHERE id=1`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) lockLegacySpools() (unlocks []func(), lockPaths []string) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, nil
	}
	var spools []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if name == "reads.jsonl" ||
			name == "inbound.jsonl" ||
			(strings.HasPrefix(name, "inbound-") && !strings.HasPrefix(name, "inbound-draining") && strings.HasSuffix(name, ".jsonl")) {
			spools = append(spools, filepath.Join(s.dir, name))
		}
	}
	sort.Strings(spools)
	for _, sp := range spools {
		if u, err := lockSpool(sp); err == nil {
			unlocks = append(unlocks, u)
			lockPaths = append(lockPaths, sp+".lock")
		}
	}
	return unlocks, lockPaths
}

func streamJournalLines(r io.Reader, batchSize int, onBatch func([]journal.Op) error) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var batchBuf bytes.Buffer
	lines := 0
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				batchBuf.Write(trimmed)
				batchBuf.WriteByte('\n')
				lines++
			}
		}
		if lines >= batchSize || (err != nil && batchBuf.Len() > 0) {
			ops, perr := journal.Parse(batchBuf.Bytes())
			if perr != nil {
				return perr
			}
			if len(ops) > 0 {
				if cerr := onBatch(ops); cerr != nil {
					return cerr
				}
			}
			batchBuf.Reset()
			lines = 0
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

type migrateHeadAcc struct {
	maxSeq     int64
	opCount    int64
	latestTime time.Time
}

func (s *Store) commitMigratedFold(winners map[string]journal.Op, heads map[string]*migrateHeadAcc, totalOps, maxLamport int64, hasIgnorePut bool, latestIgnorePut journal.Op) error {
	// Write winners in chunks of migrateOpsBatchSize so huge trees don't blow memory.
	winnerList := make([]journal.Op, 0, len(winners))
	for _, op := range winners {
		winnerList = append(winnerList, op)
	}
	for start := 0; start < len(winnerList); start += migrateOpsBatchSize {
		end := min(start+migrateOpsBatchSize, len(winnerList))
		tx, err := s.db.w.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		stmt, err := tx.Prepare(`INSERT OR REPLACE INTO fold_winners(
			path, kind, blob, base, size, mode, link, lamport, op_time_str, device, seq, mtime_str
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		for _, op := range winnerList[start:end] {
			if _, err := stmt.Exec(
				op.Path, op.Kind, op.Blob, op.Base, op.Size, int64(op.Mode), op.Link,
				op.Lamport, formatTimeStr(op.Time), op.Device, op.Seq, formatTimeStr(op.Mtime),
			); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return err
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(heads) > 0 {
		stmt, err := tx.Prepare(`INSERT OR REPLACE INTO device_heads(device, max_seq, op_count, latest_time_str) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		for dev, h := range heads {
			if _, err := stmt.Exec(dev, h.maxSeq, h.opCount, formatTimeStr(h.latestTime)); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		_ = stmt.Close()
	}

	var ignorePutJSON string
	hasIgnPutInt := 0
	if hasIgnorePut {
		if b, err := json.Marshal(latestIgnorePut); err == nil {
			ignorePutJSON = string(b)
			hasIgnPutInt = 1
		}
	}
	var ignoreWinJSON string
	hasIgnWinInt := 0
	if win, ok := winners[".bdriveignore"]; ok {
		if b, err := json.Marshal(win); err == nil {
			ignoreWinJSON = string(b)
			hasIgnWinInt = 1
		}
	}
	if _, err := tx.Exec(`UPDATE fold_meta SET
		total_ops = ?,
		max_lamport = ?,
		has_ignore_put = ?,
		ignore_put_json = ?,
		has_ignore_winner = ?,
		ignore_winner_json = ?,
		fold_gen = fold_gen + 1,
		drained_gen = -1
		WHERE id = 1`,
		totalOps, maxLamport, hasIgnPutInt, ignorePutJSON, hasIgnWinInt, ignoreWinJSON,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) migrateStateFile(path, mountID string) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	dec := json.NewDecoder(f)
	tok, err := dec.Token()
	if err != nil {
		if err == io.EOF {
			return nil
		}
		return err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return fmt.Errorf("expected JSON object in %s", path)
	}

	type row struct {
		path string
		cf   CachedFile
	}
	flush := func(batch []row) error {
		if len(batch) == 0 {
			return nil
		}
		tx, err := s.db.w.BeginTx(context.Background(), nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		stmt, err := tx.Prepare(`INSERT OR REPLACE INTO mount_files(
			mount_id, path, blob, size, mode, mtime_ns, dev, ino, link
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, r := range batch {
			if _, err := stmt.Exec(
				mountID, r.path, r.cf.Blob, r.cf.Size, int64(r.cf.Mode),
				r.cf.MTimeNS, int64(r.cf.Dev), int64(r.cf.Ino), r.cf.Link,
			); err != nil {
				return err
			}
		}
		return tx.Commit()
	}

	batch := make([]row, 0, min(migrateStateBatchSize, 1024))
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return err
		}
		rel, ok := keyTok.(string)
		if !ok {
			return fmt.Errorf("non-string key in %s", path)
		}
		var cf CachedFile
		if err := dec.Decode(&cf); err != nil {
			return err
		}
		if !cleanRel(rel) {
			continue
		}
		batch = append(batch, row{path: rel, cf: cf})
		if len(batch) >= migrateStateBatchSize {
			if err := flush(batch); err != nil {
				return err
			}
			batch = batch[:0]
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if err := flush(batch); err != nil {
		return err
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen) VALUES (?, 1, 1)
		ON CONFLICT(mount_id) DO UPDATE SET has_cache = 1, cache_gen = MAX(1, mount_meta.cache_gen + 1)`, mountID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) migrateQuarantineFile(path, mountID string) error {
	var q map[string][]string
	if err := readJSON(path, &q); err != nil {
		return err
	}
	if len(q) == 0 {
		return nil
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO quarantine(mount_id, path, sha) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for p, shas := range q {
		for _, sha := range shas {
			if _, err := stmt.Exec(mountID, p, sha); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func (s *Store) migrateSecretsFile(path, mountID string) error {
	var sec map[string][]secrets.Finding
	if err := readJSON(path, &sec); err != nil {
		return err
	}
	if len(sec) == 0 {
		return nil
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO secrets(mount_id, path, findings_json) VALUES (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for rel, findings := range sec {
		if !cleanRel(rel) || len(findings) == 0 {
			continue
		}
		b, err := json.Marshal(findings)
		if err != nil {
			return err
		}
		if _, err := stmt.Exec(mountID, rel, string(b)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) migrateNoteFile(path, mountID string) error {
	var n Note
	if err := readJSON(path, &n); err != nil {
		return err
	}
	if n.Text == "" {
		return nil
	}
	var newExp int64
	if !n.Expires.IsZero() {
		newExp = n.Expires.UnixNano()
		if time.Now().UnixNano() > newExp {
			return nil
		}
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var curText string
	var curExp int64
	err = tx.QueryRow("SELECT note_text, note_expires_ns FROM mount_meta WHERE mount_id = ?", mountID).Scan(&curText, &curExp)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil && curText != "" {
		// Keep newer expires (0 = never expires).
		if curExp == 0 || (newExp != 0 && curExp >= newExp) {
			return tx.Commit()
		}
	}

	if _, err := tx.Exec(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen, note_text, note_expires_ns)
		VALUES (?, 0, 0, ?, ?)
		ON CONFLICT(mount_id) DO UPDATE SET note_text = excluded.note_text, note_expires_ns = excluded.note_expires_ns`,
		mountID, n.Text, newExp); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) migrateInboundFile(path, mountID string, draining int) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var undrained int
	if draining == 0 {
		_ = tx.QueryRow("SELECT COUNT(*) FROM inbound_spool WHERE mount_id = ? AND draining = 0", mountID).Scan(&undrained)
	}
	stmt, err := tx.Prepare(`INSERT INTO inbound_spool(mount_id, path, deleted, ts_ns, draining) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	br := bufio.NewReaderSize(f, 64<<10)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var ev InboundEvent
				if json.Unmarshal(trimmed, &ev) == nil && ev.Path != "" {
					if draining == 0 && undrained >= inboundDrainMax {
						break
					}
					delInt := 0
					if ev.Deleted {
						delInt = 1
					}
					if _, err := stmt.Exec(mountID, ev.Path, delInt, ev.Time.UTC().UnixNano(), draining); err != nil {
						return err
					}
					if draining == 0 {
						undrained++
					}
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	return tx.Commit()
}

func (s *Store) migrateReadsFile(path string, draining int) error {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var undrained int
	if draining == 0 {
		_ = tx.QueryRow("SELECT COUNT(*) FROM read_spool WHERE draining = 0").Scan(&undrained)
	}
	stmt, err := tx.Prepare(`INSERT INTO read_spool(path, session, ts_ns, draining) VALUES (?, ?, ?, ?)
		ON CONFLICT(path, session, draining) DO UPDATE SET ts_ns = MAX(read_spool.ts_ns, excluded.ts_ns)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	br := bufio.NewReaderSize(f, 64<<10)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var ev ReadEvent
				if json.Unmarshal(trimmed, &ev) == nil && ev.Path != "" {
					if draining == 0 && undrained >= readReportMax {
						// Allow updating existing key? Check if key exists; simpler: skip new keys past cap.
						var exists int
						if tx.QueryRow("SELECT 1 FROM read_spool WHERE path = ? AND session = ? AND draining = 0", ev.Path, ev.Session).Scan(&exists) != nil {
							goto nextLine
						}
					}
					if _, err := stmt.Exec(ev.Path, ev.Session, ev.Time.UTC().UnixNano(), draining); err != nil {
						return err
					}
					if draining == 0 {
						undrained++
					}
				}
			}
		}
	nextLine:
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return rerr
		}
	}
	return tx.Commit()
}

func (s *Store) commitMigratedSyncState(st SyncState) error {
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
	if _, err := tx.Exec(`INSERT OR REPLACE INTO schema_meta(key, val) VALUES ('migrated', '1')`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) archiveLegacyFilesLocked() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var toArchive []string
	for _, e := range entries {
		name := e.Name()
		if isLegacyArchiveTarget(name) {
			toArchive = append(toArchive, name)
		}
	}

	if len(toArchive) > 0 {
		bakDir := filepath.Join(s.dir, "legacy-v020.bak")
		if err := os.MkdirAll(bakDir, 0o700); err != nil {
			return err
		}
		_ = os.Chmod(bakDir, 0o700)
		for _, name := range toArchive {
			src := filepath.Join(s.dir, name)
			dst := filepath.Join(bakDir, name)
			if err := os.Rename(src, dst); err != nil {
				// If destination exists (e.g. interrupted prior archive), remove old dst or skip.
				_ = os.RemoveAll(dst)
				if err2 := os.Rename(src, dst); err2 != nil && !os.IsNotExist(err2) {
					return err2
				}
			}
		}
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT OR REPLACE INTO schema_meta(key, val) VALUES ('legacy_archived', '1')`); err != nil {
		return err
	}
	return tx.Commit()
}

func isLegacyArchiveTarget(name string) bool {
	switch name {
	case "sync.json", "state.json", "journal", "fold-cache", "note.json",
		"inbound.jsonl", "inbound-draining.jsonl", "reads.jsonl", "reads-flushing.jsonl":
		return true
	}
	switch {
	case strings.HasPrefix(name, "state-") && strings.HasSuffix(name, ".json"):
		return true
	case strings.HasPrefix(name, "quarantine-") && strings.HasSuffix(name, ".json"):
		return true
	case strings.HasPrefix(name, "secrets-") && strings.HasSuffix(name, ".json"):
		return true
	case strings.HasPrefix(name, "note-") && strings.HasSuffix(name, ".json"):
		return true
	case strings.HasPrefix(name, "inbound-") && strings.HasSuffix(name, ".jsonl"):
		return true
	}
	return false
}

// CleanOldBackup removes <volDir>/legacy-v020.bak/ only when maxAge > 0 and it
// is at least maxAge old. Returns nil when absent or younger than maxAge.
func (s *Store) CleanOldBackup(maxAge time.Duration) error {
	if maxAge <= 0 {
		return nil
	}
	bakDir := filepath.Join(s.dir, "legacy-v020.bak")
	fi, err := os.Stat(bakDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if time.Since(fi.ModTime()) < maxAge {
		return nil
	}
	return os.RemoveAll(bakDir)
}
