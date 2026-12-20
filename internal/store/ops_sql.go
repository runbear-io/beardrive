package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

type FoldMeta struct {
	TotalOps        int
	MaxLamport      int64
	HasIgnorePut    bool
	LatestIgnorePut journal.Op
	HasIgnoreWinner bool
	IgnoreWinner    journal.Op
	FoldGen         int64
}

type PeerCursor struct {
	Device      string
	RemoteSize  int64
	RemoteModNS int64
	ByteOffset  int64
	SHAState    []byte
	PrefixSHA   string
	EndsNewline bool
}

type DeviceJournalStat struct {
	Device     string
	Size       int64
	OpCount    int64
	MaxSeq     int64
	LatestTime time.Time
}

type journalStatCacheEntry struct {
	opCount    int64
	maxSeq     int64
	size       int64
	latestTime time.Time
}

func formatTimeStr(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTimeStr(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanOpRow(sc rowScanner) (journal.Op, error) {
	var op journal.Op
	var opTimeStr, mtimeStr string
	var modeInt int64
	err := sc.Scan(
		&op.Device, &op.Seq, &op.Lamport, &opTimeStr, &op.Kind, &op.Path,
		&op.Blob, &op.Base, &op.Size, &modeInt, &op.Link,
		&op.User, &op.UserName, &op.Author, &op.Note, &op.Session,
		&op.DeviceName, &mtimeStr,
	)
	if err != nil {
		return journal.Op{}, err
	}
	op.Mode = uint32(modeInt)
	op.Time = parseTimeStr(opTimeStr)
	op.Mtime = parseTimeStr(mtimeStr)
	return op, nil
}

const opSelectCols = `device, seq, lamport, op_time_str, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime_str`

func scanWinnerRow(sc rowScanner) (journal.Op, error) {
	var op journal.Op
	var opTimeStr, mtimeStr string
	var modeInt int64
	err := sc.Scan(
		&op.Path, &op.Kind, &op.Blob, &op.Base, &op.Size, &modeInt,
		&op.Link, &op.Lamport, &opTimeStr, &op.Device, &op.Seq, &mtimeStr,
	)
	if err != nil {
		return journal.Op{}, err
	}
	op.Mode = uint32(modeInt)
	op.Time = parseTimeStr(opTimeStr)
	op.Mtime = parseTimeStr(mtimeStr)
	return op, nil
}

const winnerSelectCols = `path, kind, blob, base, size, mode, link, lamport, op_time_str, device, seq, mtime_str`

// FoldMeta returns the persistent fold metadata without loading the winner map.
func (s *Store) FoldMeta() (FoldMeta, error) {
	if err := s.EnsureMigrated(); err != nil {
		return FoldMeta{}, err
	}
	return s.readFoldMeta(s.db.r)
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

func (s *Store) readFoldMeta(q queryRower) (FoldMeta, error) {
	var meta FoldMeta
	var hasIgnPut, hasIgnWin int
	var ignPutJSON, ignWinJSON string
	err := q.QueryRow(`SELECT total_ops, max_lamport, has_ignore_put, ignore_put_json,
		has_ignore_winner, ignore_winner_json, fold_gen FROM fold_meta WHERE id = 1`).Scan(
		&meta.TotalOps, &meta.MaxLamport, &hasIgnPut, &ignPutJSON,
		&hasIgnWin, &ignWinJSON, &meta.FoldGen,
	)
	if err == sql.ErrNoRows {
		return FoldMeta{}, nil
	}
	if err != nil {
		return FoldMeta{}, err
	}
	meta.HasIgnorePut = hasIgnPut != 0
	if meta.HasIgnorePut && ignPutJSON != "" {
		_ = json.Unmarshal([]byte(ignPutJSON), &meta.LatestIgnorePut)
	}
	meta.HasIgnoreWinner = hasIgnWin != 0
	if meta.HasIgnoreWinner && ignWinJSON != "" {
		_ = json.Unmarshal([]byte(ignWinJSON), &meta.IgnoreWinner)
	}
	return meta, nil
}

// MaxLamport returns the highest valid Lamport clock across all known ops.
func (s *Store) MaxLamport() (int64, error) {
	meta, err := s.FoldMeta()
	if err != nil {
		return 0, err
	}
	return meta.MaxLamport, nil
}

// LookupWinner returns the current winning op for rel from fold_winners.
func (s *Store) LookupWinner(rel string) (journal.Op, bool, error) {
	if err := s.EnsureMigrated(); err != nil {
		return journal.Op{}, false, err
	}
	row := s.db.r.QueryRow(`SELECT `+winnerSelectCols+` FROM fold_winners WHERE path = ?`, rel)
	op, err := scanWinnerRow(row)
	if err == sql.ErrNoRows {
		return journal.Op{}, false, nil
	}
	if err != nil {
		return journal.Op{}, false, err
	}
	return op, true, nil
}

func (s *Store) loadFoldReadOnly() (FoldResult, error) {
	if err := s.EnsureMigrated(); err != nil {
		return FoldResult{}, err
	}
	tx, err := s.db.r.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return FoldResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	meta, err := s.readFoldMeta(tx)
	if err != nil {
		return FoldResult{}, err
	}

	s.mu.Lock()
	if s.cachedFoldOK && s.cachedFoldGen == meta.FoldGen && meta.FoldGen > 0 {
		target := s.cachedFold.Target
		s.mu.Unlock()
		// PruneOldOps lowers total_ops without moving fold_gen (it never
		// touches a winner), so metadata comes from this read, not the cache.
		return meta.result(target), nil
	}
	s.mu.Unlock()

	rows, err := tx.Query(`SELECT path, blob, size, mode, link FROM fold_winners WHERE kind = 'put'`)
	if err != nil {
		return FoldResult{}, err
	}

	target := make(map[string]journal.FileState)
	if err := readFoldRows(rows, target); err != nil {
		return FoldResult{}, err
	}

	result := meta.result(target)

	s.mu.Lock()
	if !s.cachedFoldOK || meta.FoldGen >= s.cachedFoldGen {
		s.cachedFold = result
		s.cachedFoldGen = meta.FoldGen
		s.cachedFoldOK = true
	}
	s.mu.Unlock()
	return result, nil
}

// ReplayFoldReadOnly returns the cached/SQLite-backed immutable FoldResult
// without cloning the Target map. Callers must never mutate Target.
func (s *Store) ReplayFoldReadOnly() (FoldResult, error) {
	return s.loadFoldReadOnly()
}

func (s *Store) ReplayFold() (FoldResult, error) {
	r, err := s.loadFoldReadOnly()
	if err != nil {
		return FoldResult{}, err
	}
	return cloneFoldResult(r), nil
}

func (s *Store) AppendOps(device string, ops []journal.Op) error {
	return s.appendOps(device, ops, 0)
}

// AppendRemoteOps inserts pulled peer (or remote-sourced) ops with is_remote=1.
func (s *Store) AppendRemoteOps(device string, ops []journal.Op) error {
	return s.appendOps(device, ops, 1)
}

func (s *Store) appendOps(device string, ops []journal.Op, isRemote int) error {
	if len(ops) == 0 {
		return nil
	}
	if err := s.EnsureMigrated(); err != nil {
		return err
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.insertOpsInTx(tx, device, ops, isRemote, false); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	s.invalidateFoldCache()
	return nil
}

func (s *Store) invalidateFoldCache() {
	s.mu.Lock()
	s.cachedFoldOK = false
	s.mu.Unlock()
}

func canonicalOpDedupKey(op journal.Op) string {
	h := sha256.New()
	writeStr := func(s string) {
		fmt.Fprintf(h, "%d:%s|", len(s), s)
	}
	fmt.Fprintf(h, "%d|%d|", op.Seq, op.Lamport)
	writeStr(formatTimeStr(op.Time))
	writeStr(op.Kind)
	writeStr(op.Path)
	writeStr(op.Blob)
	writeStr(op.Base)
	fmt.Fprintf(h, "%d|%d|", op.Size, int64(op.Mode))
	writeStr(op.Link)
	writeStr(op.User)
	writeStr(op.UserName)
	writeStr(op.Author)
	writeStr(op.Note)
	writeStr(op.Session)
	writeStr(op.DeviceName)
	writeStr(formatTimeStr(op.Mtime))
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func opDedupKey(op journal.Op, isRemote int) string {
	if isRemote == 0 {
		return "L"
	}
	return canonicalOpDedupKey(op)
}

func (s *Store) insertOpsInTx(tx *sql.Tx, fallbackDevice string, ops []journal.Op, isRemote int, forceSnapshotFold bool) error {
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO ops(
		device, seq, dedup_key, is_remote, lamport, op_time_str, kind, path, blob, base,
		size, mode, link, user_email, user_name, author, note, session, device_name, mtime_str
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	type headDelta struct {
		maxSeq     int64
		opCount    int64
		latestTime time.Time
	}
	heads := make(map[string]*headDelta)
	winners := make(map[string]journal.Op)
	var (
		totalInserted   int
		maxValidLamport int64
		hasIgnPut       bool
		bestIgnPut      journal.Op
	)

	for _, op := range ops {
		if op.Kind != journal.KindPut && op.Kind != journal.KindDelete {
			continue
		}
		dbDev := op.Device
		if dbDev == "" {
			dbDev = fallbackDevice
		}
		dedupKey := opDedupKey(op, isRemote)
		res, err := stmt.Exec(
			dbDev, op.Seq, dedupKey, isRemote, op.Lamport, formatTimeStr(op.Time),
			op.Kind, op.Path, op.Blob, op.Base, op.Size, int64(op.Mode),
			op.Link, op.User, op.UserName, op.Author, op.Note, op.Session,
			op.DeviceName, formatTimeStr(op.Mtime),
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 && !forceSnapshotFold {
			continue
		}
		if n > 0 {
			totalInserted++
		}
		opForFold := op
		opForFold.Device = dbDev
		if op.Lamport > 0 && op.Lamport <= journal.MaxValidLamport && op.Lamport > maxValidLamport {
			maxValidLamport = op.Lamport
		}
		if op.Path == ".bdriveignore" && op.Kind == journal.KindPut && (!hasIgnPut || journal.Less(bestIgnPut, opForFold)) {
			hasIgnPut = true
			bestIgnPut = opForFold
		}
		if cur, ok := winners[op.Path]; !ok || !journal.Less(opForFold, cur) {
			winners[op.Path] = opForFold
		}
		if n > 0 {
			hd := heads[dbDev]
			if hd == nil {
				hd = &headDelta{}
				heads[dbDev] = hd
			}
			hd.opCount++
			if op.Seq > hd.maxSeq {
				hd.maxSeq = op.Seq
			}
			if op.Time.After(hd.latestTime) {
				hd.latestTime = op.Time
			}
		}
	}

	if totalInserted == 0 && len(winners) == 0 {
		return nil
	}

	for dev, hd := range heads {
		if err := upsertDeviceHeadTx(tx, dev, hd.maxSeq, hd.opCount, hd.latestTime); err != nil {
			return err
		}
	}

	meta, err := s.readFoldMeta(tx)
	if err != nil {
		return err
	}

	winSelect, err := tx.Prepare(`SELECT ` + winnerSelectCols + ` FROM fold_winners WHERE path = ?`)
	if err != nil {
		return err
	}
	defer winSelect.Close()

	winUpsert, err := tx.Prepare(`INSERT OR REPLACE INTO fold_winners(
		path, kind, blob, base, size, mode, link, lamport, op_time_str, device, seq, mtime_str
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer winUpsert.Close()

	// allNew: every inserted op is the only op ever seen on its path, so each
	// one is now that path's winner and none can be pruned (see pruneCursor).
	allNew := !forceSnapshotFold && totalInserted == len(winners)
	for rel, candidate := range winners {
		cur, qerr := scanWinnerRow(winSelect.QueryRow(rel))
		if qerr != nil && qerr != sql.ErrNoRows {
			return qerr
		}
		if qerr == nil {
			allNew = false
		}
		if qerr == nil && journal.Less(candidate, cur) {
			continue
		}
		if _, err := winUpsert.Exec(
			rel, candidate.Kind, candidate.Blob, candidate.Base, candidate.Size,
			int64(candidate.Mode), candidate.Link, candidate.Lamport,
			formatTimeStr(candidate.Time), candidate.Device, candidate.Seq,
			formatTimeStr(candidate.Mtime),
		); err != nil {
			return err
		}
		if rel == ".bdriveignore" {
			meta.HasIgnoreWinner = true
			meta.IgnoreWinner = candidate
		}
	}

	meta.TotalOps += totalInserted
	if maxValidLamport > meta.MaxLamport {
		meta.MaxLamport = maxValidLamport
	}
	if hasIgnPut && (!meta.HasIgnorePut || journal.Less(meta.LatestIgnorePut, bestIgnPut)) {
		meta.HasIgnorePut = true
		meta.LatestIgnorePut = bestIgnPut
	}

	// writeFoldMetaTx's REPLACE resets the prune cursor to invalid. Carry it
	// to the new generation when it held at the one read above and this
	// batch is an ordinary append: new ops get ids above drained_id, which is
	// exactly what an incremental prune rechecks. A snapshot fold or a
	// .bdriveignore put (it moves the ignore guard) leaves it invalid.
	carry := !forceSnapshotFold && !hasIgnPut
	var st pruneState
	if carry {
		if st, err = readPruneState(tx); err != nil {
			return err
		}
		carry = st.cursor.gen == st.gen
	}
	if err := writeFoldMetaTx(tx, meta); err != nil {
		return err
	}
	if !carry {
		return nil
	}
	cursor := st.cursor
	// Advance past this batch only when its ids directly follow the cursor;
	// any gap may hold an op no pass has examined.
	if allNew && st.maxID-cursor.drainedID == int64(totalInserted) {
		cursor.drainedID = st.maxID
	}
	_, err = tx.Exec(`UPDATE fold_meta SET drained_id = ?, drained_device = ?, drained_seq = ?, drained_gen = fold_gen WHERE id = 1`,
		cursor.drainedID, cursor.device, cursor.pushedSeq)
	return err
}

// pruneIncrementalMaxTail bounds how many ops appended since the prune cursor
// an incremental pass rechecks; a longer tail takes the full search.
const pruneIncrementalMaxTail = 5000

// pruneCursor is PruneOldOps' persisted proof, stored in fold_meta: every op
// with id <= drainedID was deleted or found ineligible, under device and
// pushedSeq, by a search that returned fewer rows than its LIMIT while
// fold_gen was gen. Such an op can become eligible again only through a newer
// op on its path (id > drainedID), a push of the own op that held its path
// pending (seq in (pushedSeq, new cutoff]), or a .bdriveignore put moving the
// ignore guard. An incremental pass rechecks every op on the paths of the
// first two. The third, and every other writer of ops or fold_winners
// (snapshot, rebase, eviction, migration, an older binary), moves fold_gen,
// and writeFoldMetaTx's REPLACE resets these columns to their defaults, so gen
// stops matching and the next pass runs the full search. drained_gen defaults
// to -1, which no fold_gen equals.
type pruneCursor struct {
	drainedID int64
	device    string
	pushedSeq int64
	gen       int64
}

// pruneState is what PruneOldOps decides from: one fold_meta row plus the
// highest op id. The ignore guard stays JSON until a search needs it.
type pruneState struct {
	totalOps  int64
	gen       int64
	cursor    pruneCursor
	maxID     int64
	hasIgnPut bool
	ignPut    string
}

func readPruneState(q queryRower) (pruneState, error) {
	var st pruneState
	err := q.QueryRow(`SELECT total_ops, fold_gen, drained_id, drained_device, drained_seq, drained_gen,
		has_ignore_put != 0, ignore_put_json, (SELECT COALESCE(MAX(id), 0) FROM ops)
		FROM fold_meta WHERE id = 1`).Scan(
		&st.totalOps, &st.gen, &st.cursor.drainedID, &st.cursor.device, &st.cursor.pushedSeq, &st.cursor.gen,
		&st.hasIgnPut, &st.ignPut, &st.maxID,
	)
	return st, err
}

// ignoreGuard is the (device, seq) of the latest .bdriveignore put, which
// PruneOldOps must keep; (-1) matches no op.
func (st pruneState) ignoreGuard() (string, int64) {
	var op journal.Op
	if !st.hasIgnPut || st.ignPut == "" || json.Unmarshal([]byte(st.ignPut), &op) != nil {
		return "", -1
	}
	return op.Device, op.Seq
}

func (st pruneState) limit(keepRecent, batchLimit int) int64 {
	return min(st.totalOps-int64(keepRecent), int64(batchLimit))
}

// incremental reports whether the cursor still proves every op up to
// drainedID for this owner and cutoff, so only the tail needs rechecking.
func (st pruneState) incremental(ownDevice string, pushedSeq int64) bool {
	c := st.cursor
	return c.gen == st.gen && c.device == ownDevice && pushedSeq >= c.pushedSeq &&
		st.maxID >= c.drainedID && st.maxID-c.drainedID <= pruneIncrementalMaxTail
}

func (st pruneState) nothingToPrune(ownDevice string, pushedSeq int64, keepRecent, batchLimit int) bool {
	if st.limit(keepRecent, batchLimit) <= 0 {
		return true
	}
	return st.incremental(ownDevice, pushedSeq) && st.maxID == st.cursor.drainedID && pushedSeq == st.cursor.pushedSeq
}

func upsertDeviceHeadTx(tx *sql.Tx, dev string, maxSeq, addOps int64, latestTime time.Time) error {
	var curMaxSeq, curOps int64
	var curTimeStr string
	err := tx.QueryRow("SELECT max_seq, op_count, latest_time_str FROM device_heads WHERE device = ?", dev).Scan(&curMaxSeq, &curOps, &curTimeStr)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	newMaxSeq := max(curMaxSeq, maxSeq)
	newOps := curOps + addOps
	newTime := parseTimeStr(curTimeStr)
	if latestTime.After(newTime) {
		newTime = latestTime
	}
	_, err = tx.Exec(`INSERT OR REPLACE INTO device_heads(device, max_seq, op_count, latest_time_str) VALUES (?, ?, ?, ?)`,
		dev, newMaxSeq, newOps, formatTimeStr(newTime))
	return err
}

func writeFoldMetaTx(tx *sql.Tx, meta FoldMeta) error {
	var ignPutJSON, ignWinJSON string
	hasIgnPut, hasIgnWin := 0, 0
	if meta.HasIgnorePut {
		if b, err := json.Marshal(meta.LatestIgnorePut); err == nil {
			ignPutJSON = string(b)
			hasIgnPut = 1
		}
	}
	if meta.HasIgnoreWinner {
		if b, err := json.Marshal(meta.IgnoreWinner); err == nil {
			ignWinJSON = string(b)
			hasIgnWin = 1
		}
	}
	_, err := tx.Exec(`INSERT OR REPLACE INTO fold_meta(
		id, total_ops, max_lamport, has_ignore_put, ignore_put_json,
		has_ignore_winner, ignore_winner_json, fold_gen
	) VALUES (1, ?, ?, ?, ?, ?, ?, COALESCE((SELECT fold_gen FROM fold_meta WHERE id = 1), 0) + 1)`,
		meta.TotalOps, meta.MaxLamport, hasIgnPut, ignPutJSON, hasIgnWin, ignWinJSON,
	)
	return err
}

// RebaseUnpushedOpsForSeq renumbers local unpushed ops (is_remote = 0 AND
// seq > pushedSeq) above max(seqBase, max(pushed.Seq)). Returns changed=false
// with zero DB writes when all unpushed ops are already strictly above floor.
func (s *Store) RebaseUnpushedOpsForSeq(device string, pushedSeq, seqBase int64) (int64, bool, error) {
	if err := s.EnsureMigrated(); err != nil {
		return 0, false, err
	}

	// Read-only check first to avoid acquiring write lock on no-op cycles.
	need, maxSeq, err := s.checkRebaseNeeded(s.db.r, device, pushedSeq, seqBase)
	if err != nil {
		return 0, false, err
	}
	if !need {
		return maxSeq, false, nil
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	need, maxSeq, err = s.checkRebaseNeeded(tx, device, pushedSeq, seqBase)
	if err != nil {
		return 0, false, err
	}
	if !need {
		return maxSeq, false, nil
	}

	var maxPushedSeq sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(seq) FROM ops WHERE device = ? AND (is_remote = 1 OR seq <= ?)`, device, pushedSeq).Scan(&maxPushedSeq); err != nil {
		return 0, false, err
	}
	floor := seqBase
	if maxPushedSeq.Valid && maxPushedSeq.Int64 > floor {
		floor = maxPushedSeq.Int64
	}
	if pushedSeq > floor {
		floor = pushedSeq
	}

	rows, err := tx.Query(`SELECT seq FROM ops WHERE is_remote = 0 AND device = ? AND seq > ? ORDER BY seq ASC`, device, pushedSeq)
	if err != nil {
		return 0, false, err
	}
	var oldSeqs []int64
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			_ = rows.Close()
			return 0, false, err
		}
		oldSeqs = append(oldSeqs, seq)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, false, err
	}
	_ = rows.Close()

	if len(oldSeqs) == 0 {
		return maxSeq, false, nil
	}

	var minAnySeq sql.NullInt64
	if err := tx.QueryRow(`SELECT MIN(seq) FROM ops WHERE device = ?`, device).Scan(&minAnySeq); err != nil {
		return 0, false, err
	}
	tempBase := int64(-1000)
	if minAnySeq.Valid && minAnySeq.Int64 <= 0 {
		tempBase = minAnySeq.Int64 - 1000
	}

	updOp, err := tx.Prepare(`UPDATE ops SET seq = ? WHERE is_remote = 0 AND device = ? AND seq = ?`)
	if err != nil {
		return 0, false, err
	}
	defer updOp.Close()

	type seqMap struct {
		oldSeq  int64
		tempSeq int64
		newSeq  int64
	}
	mappings := make([]seqMap, len(oldSeqs))
	for i, oldSeq := range oldSeqs {
		mappings[i] = seqMap{
			oldSeq:  oldSeq,
			tempSeq: tempBase - int64(i) - 1,
			newSeq:  floor + int64(i) + 1,
		}
		if _, err := updOp.Exec(mappings[i].tempSeq, device, oldSeq); err != nil {
			return 0, false, err
		}
	}
	for _, m := range mappings {
		if _, err := updOp.Exec(m.newSeq, device, m.tempSeq); err != nil {
			return 0, false, err
		}
	}

	updWinner, err := tx.Prepare(`UPDATE fold_winners SET seq = ? WHERE device = ? AND seq = ?`)
	if err != nil {
		return 0, false, err
	}
	defer updWinner.Close()

	for _, m := range mappings {
		if _, err := updWinner.Exec(m.tempSeq, device, m.oldSeq); err != nil {
			return 0, false, err
		}
	}
	for _, m := range mappings {
		if _, err := updWinner.Exec(m.newSeq, device, m.tempSeq); err != nil {
			return 0, false, err
		}
	}

	newMaxSeq := mappings[len(mappings)-1].newSeq
	if _, err := tx.Exec(`UPDATE device_heads SET max_seq = MAX(max_seq, ?) WHERE device = ?`, newMaxSeq, device); err != nil {
		return 0, false, err
	}
	if _, err := tx.Exec(`UPDATE fold_meta SET fold_gen = fold_gen + 1 WHERE id = 1`); err != nil {
		return 0, false, err
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	chmodDBSidecars(s.dbDir())
	s.invalidateFoldCache()
	return newMaxSeq, true, nil
}

type queryRunner interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

func (s *Store) checkRebaseNeeded(q queryRunner, device string, pushedSeq, seqBase int64) (bool, int64, error) {
	var maxPushedSeq sql.NullInt64
	if err := q.QueryRow(`SELECT MAX(seq) FROM ops WHERE device = ? AND (is_remote = 1 OR seq <= ?)`, device, pushedSeq).Scan(&maxPushedSeq); err != nil {
		return false, 0, err
	}
	floor := seqBase
	if maxPushedSeq.Valid && maxPushedSeq.Int64 > floor {
		floor = maxPushedSeq.Int64
	}
	if pushedSeq > floor {
		floor = pushedSeq
	}

	rows, err := q.Query(`SELECT seq FROM ops WHERE is_remote = 0 AND device = ? AND seq > ? ORDER BY seq ASC`, device, pushedSeq)
	if err != nil {
		return false, 0, err
	}
	defer rows.Close()

	cur := floor
	maxSeq := floor
	hasUnpushed := false
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return false, 0, err
		}
		hasUnpushed = true
		if seq <= cur {
			return true, 0, nil
		}
		cur = seq
		if seq > maxSeq {
			maxSeq = seq
		}
	}
	if err := rows.Err(); err != nil {
		return false, 0, err
	}
	if !hasUnpushed {
		var maxExisting sql.NullInt64
		if err := q.QueryRow(`SELECT MAX(seq) FROM ops WHERE device = ?`, device).Scan(&maxExisting); err != nil {
			return false, 0, err
		}
		if maxExisting.Valid {
			return false, maxExisting.Int64, nil
		}
		return false, 0, nil
	}
	return false, maxSeq, nil
}

// RebaseUnpushedOps preserves the v0.20 count-based signature, resolving the
// pushedOps-th op's Seq to call RebaseUnpushedOpsForSeq.
func (s *Store) RebaseUnpushedOps(device string, pushedOps, seqBase int64) (int64, bool, error) {
	if err := s.EnsureMigrated(); err != nil {
		return 0, false, err
	}
	var pushedSeq int64
	if pushedOps > 0 {
		rows, err := s.db.r.Query(`SELECT seq FROM ops WHERE device = ? ORDER BY seq ASC, id ASC LIMIT ?`, device, pushedOps)
		if err != nil {
			return 0, false, err
		}
		var count int64
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				_ = rows.Close()
				return 0, false, err
			}
			pushedSeq = seq
			count++
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return 0, false, err
		}
		_ = rows.Close()
		if count < pushedOps {
			return pushedSeq, false, nil
		}
	}
	return s.RebaseUnpushedOpsForSeq(device, pushedSeq, seqBase)
}

// ApplySnapshotOps atomically seeds a cold-joining client from a hub
// /sync/snapshot response.
func (s *Store) ApplySnapshotOps(ops []journal.Op, anchorSeq, maxLamport int64, ownDevice string, ownMaxSeq int64, scopeTag string) error {
	if err := s.EnsureMigrated(); err != nil {
		return err
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(ops) > 0 {
		if err := s.insertOpsInTx(tx, "hub", ops, 1, true); err != nil {
			return err
		}
	}
	if ownDevice != "" && ownMaxSeq > 0 {
		if err := upsertDeviceHeadTx(tx, ownDevice, ownMaxSeq, 0, time.Time{}); err != nil {
			return err
		}
	}

	clampedLamport := maxLamport
	if clampedLamport < 0 || clampedLamport > journal.MaxValidLamport {
		clampedLamport = 0
	}
	meta, err := s.readFoldMeta(tx)
	if err != nil {
		return err
	}
	if clampedLamport > meta.MaxLamport {
		meta.MaxLamport = clampedLamport
	}
	if err := writeFoldMetaTx(tx, meta); err != nil {
		return err
	}

	if _, err := tx.Exec(`UPDATE sync_state SET
		after_seq = ?,
		scope_tag = ?,
		snapshot_seeded = 1,
		pushed_seq = MAX(pushed_seq, ?),
		own_max_seq = MAX(own_max_seq, ?),
		lamport = MAX(lamport, ?)
		WHERE id = 1`,
		anchorSeq, scopeTag, ownMaxSeq, ownMaxSeq, clampedLamport,
	); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	s.invalidateFoldCache()
	return nil
}

func (s *Store) Devices() ([]string, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT device FROM device_heads WHERE op_count > 0 ORDER BY device`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var dev string
		if err := rows.Scan(&dev); err != nil {
			return nil, err
		}
		out = append(out, dev)
	}
	return out, rows.Err()
}

func (s *Store) DeviceOps(device string) ([]journal.Op, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT `+opSelectCols+` FROM ops WHERE device = ? ORDER BY seq ASC, id ASC`, device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []journal.Op
	for rows.Next() {
		op, err := scanOpRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

func (s *Store) AllOps() ([]journal.Op, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT ` + opSelectCols + ` FROM ops ORDER BY device ASC, seq ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []journal.Op
	for rows.Next() {
		op, err := scanOpRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

func (s *Store) OwnOpCount(device string) (int, error) {
	if err := s.EnsureMigrated(); err != nil {
		return 0, err
	}
	var cnt int
	err := s.db.r.QueryRow(`SELECT op_count FROM device_heads WHERE device = ?`, device).Scan(&cnt)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return cnt, err
}

func (s *Store) OwnMaxSeq(device string) (int64, error) {
	if err := s.EnsureMigrated(); err != nil {
		return 0, err
	}
	var maxSeq int64
	err := s.db.r.QueryRow(`SELECT max_seq FROM device_heads WHERE device = ?`, device).Scan(&maxSeq)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return maxSeq, err
}

func (s *Store) OwnOpsFrom(device string, startIdx int64) ([]journal.Op, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	if startIdx < 0 {
		startIdx = 0
	}
	rows, err := s.db.r.Query(`SELECT `+opSelectCols+` FROM ops WHERE device = ? ORDER BY seq ASC, id ASC LIMIT -1 OFFSET ?`, device, startIdx)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []journal.Op
	for rows.Next() {
		op, err := scanOpRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// OwnUnpushedOps returns locally minted ops for device with seq > pushedSeq.
func (s *Store) OwnUnpushedOps(device string, pushedSeq int64) ([]journal.Op, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT `+opSelectCols+` FROM ops WHERE is_remote = 0 AND device = ? AND seq > ? ORDER BY seq ASC, id ASC`, device, pushedSeq)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []journal.Op
	for rows.Next() {
		op, err := scanOpRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// OwnUnpushedCount returns the count of locally minted ops for device with seq > pushedSeq.
func (s *Store) OwnUnpushedCount(device string, pushedSeq int64) (int64, error) {
	if err := s.EnsureMigrated(); err != nil {
		return 0, err
	}
	var cnt int64
	err := s.db.r.QueryRow(`SELECT COUNT(*) FROM ops WHERE is_remote = 0 AND device = ? AND seq > ?`, device, pushedSeq).Scan(&cnt)
	return cnt, err
}

// UnpushedLocalOps returns locally minted ops not yet confirmed pushed to the hub.
func (s *Store) UnpushedLocalOps() ([]journal.Op, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	st, err := s.LoadSync()
	if err != nil {
		return nil, err
	}
	if st.Device != "" {
		pushedSeq := s.effectivePushedSeq(st.Device, st)
		return s.OwnUnpushedOps(st.Device, pushedSeq)
	}
	rows, err := s.db.r.Query(`SELECT ` + opSelectCols + ` FROM ops WHERE is_remote = 0 ORDER BY seq ASC, id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []journal.Op
	for rows.Next() {
		op, err := scanOpRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// OpsForPaths returns all local/retained ops touching any path in paths via idx_ops_path.
func (s *Store) OpsForPaths(paths []string) ([]journal.Op, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(paths))
	uniq := make([]string, 0, len(paths))
	for _, p := range paths {
		if !seen[p] {
			seen[p] = true
			uniq = append(uniq, p)
		}
	}

	var out []journal.Op
	const chunkSize = 500
	for start := 0; start < len(uniq); start += chunkSize {
		end := min(start+chunkSize, len(uniq))
		chunk := uniq[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, p := range chunk {
			args[i] = p
		}
		rows, err := s.db.r.Query(`SELECT `+opSelectCols+` FROM ops WHERE path IN (`+placeholders+`) ORDER BY lamport ASC, seq ASC, id ASC`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			op, err := scanOpRow(rows)
			if err != nil {
				_ = rows.Close()
				return nil, err
			}
			out = append(out, op)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	journal.Sort(out)
	return out, nil
}

// PruneOldOps deletes up to batchLimit oldest pushed ops exceeding keepRecent,
// while preserving fold_winners ops, LatestIgnorePut, monotonic
// device_heads.max_seq, and every op on a path that still has an unpushed own
// op: a pending edit merges against that path's history, so its common base
// and every peer revision since must outlive the push. While the persisted
// pruneCursor holds it searches only paths touched since the last pass plus
// the paths a push released, and a pass with nothing new reads a few rows and
// writes nothing. It never changes a winner, so it leaves fold_gen and the
// fold cache alone.
func (s *Store) PruneOldOps(ownDevice string, pushedSeq int64, keepRecent, batchLimit int) (int64, error) {
	if err := s.EnsureMigrated(); err != nil {
		return 0, err
	}
	plan, err := s.planPrune(ownDevice, pushedSeq, keepRecent, batchLimit)
	if err != nil || plan == nil {
		return 0, err
	}
	return s.applyPrune(plan)
}

// pruneVictim is one op a prunePlan deletes.
type pruneVictim struct {
	id     int64
	device string
}

// prunePlan is a prune pass chosen on a read snapshot. applyPrune executes it
// only if fold_meta and the op id high-water mark still read exactly as they
// did then; every writer of ops or fold_winners moves one of them.
type prunePlan struct {
	state     pruneState
	ownDevice string
	pushedSeq int64
	limit     int64
	victims   []pruneVictim
}

// planPrune selects what PruneOldOps would delete without taking the write
// lock, so the search never holds up writers. It returns nil when the cursor
// proves there is nothing to do.
func (s *Store) planPrune(ownDevice string, pushedSeq int64, keepRecent, batchLimit int) (*prunePlan, error) {
	keepRecent = max(keepRecent, 0)
	if batchLimit <= 0 {
		batchLimit = 5000
	}
	rtx, err := s.db.r.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = rtx.Rollback() }()

	st, err := readPruneState(rtx)
	if err != nil {
		return nil, err
	}
	if st.nothingToPrune(ownDevice, pushedSeq, keepRecent, batchLimit) {
		return nil, nil
	}
	plan := &prunePlan{state: st, ownDevice: ownDevice, pushedSeq: pushedSeq, limit: st.limit(keepRecent, batchLimit)}
	ignDev, ignSeq := st.ignoreGuard()

	// An op is the only one on its path only as that path's winner, so the
	// full search streams just the paths with history rather than every op.
	// An incremental pass narrows further to what the cursor has not proven:
	// paths written since it, and whole paths whose pending own op was pushed.
	from := `(SELECT path AS repeated_path FROM ops GROUP BY path HAVING COUNT(*) > 1) AS repeated
		CROSS JOIN ops ON ops.path = repeated.repeated_path`
	scope := ""
	args := make([]any, 0, 10)
	if st.incremental(ownDevice, pushedSeq) {
		from = `ops`
		scope = `(ops.path IN (SELECT path FROM ops WHERE id > ?)
		     OR ops.path IN (SELECT path FROM ops WHERE is_remote = 0 AND device = ? AND seq > ? AND seq <= ?)) AND `
		args = append(args, st.cursor.drainedID, ownDevice, st.cursor.pushedSeq, pushedSeq)
	}
	args = append(args, ownDevice, pushedSeq, ignDev, ignSeq, plan.limit)

	rows, err := rtx.Query(`SELECT ops.id, ops.device FROM `+from+`
		WHERE `+scope+`ops.path NOT IN (SELECT path FROM ops WHERE is_remote = 0 AND device = ? AND seq > ?)
		  AND NOT (ops.device = ? AND ops.seq = ?)
		  AND NOT EXISTS (
			SELECT 1 FROM fold_winners fw
			WHERE fw.path = ops.path AND fw.device = ops.device AND fw.seq = ops.seq
		  )
		ORDER BY ops.lamport ASC, ops.seq ASC, ops.id ASC
		LIMIT ?`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var v pruneVictim
		if err := rows.Scan(&v.id, &v.device); err != nil {
			return nil, err
		}
		plan.victims = append(plan.victims, v)
	}
	return plan, rows.Err()
}

// applyPrune deletes plan's victims and records the cursor under the write
// lock. If anything wrote since the plan's snapshot it does nothing: the next
// cycle plans again from the new state.
func (s *Store) applyPrune(plan *prunePlan) (int64, error) {
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	st, err := readPruneState(tx)
	if err != nil {
		return 0, err
	}
	if st != plan.state {
		return 0, nil
	}
	ownDevice, pushedSeq := plan.ownDevice, plan.pushedSeq

	if len(plan.victims) == 0 {
		next := pruneCursor{drainedID: st.maxID, device: ownDevice, pushedSeq: pushedSeq, gen: st.gen}
		if next == st.cursor {
			return 0, nil
		}
		if _, err := tx.Exec(`UPDATE fold_meta SET drained_id = ?, drained_device = ?, drained_seq = ?, drained_gen = ? WHERE id = 1`,
			next.drainedID, next.device, next.pushedSeq, next.gen); err != nil {
			return 0, err
		}
		if err := tx.Commit(); err != nil {
			return 0, err
		}
		chmodDBSidecars(s.dbDir())
		return 0, nil
	}

	delStmt, err := tx.Prepare(`DELETE FROM ops WHERE id = ?`)
	if err != nil {
		return 0, err
	}
	defer delStmt.Close()

	var deleted int64
	touchedDevs := make(map[string]int64)
	for _, v := range plan.victims {
		res, err := delStmt.Exec(v.id)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		deleted += n
		touchedDevs[v.device] += n
	}

	for dev, n := range touchedDevs {
		if _, err := tx.Exec(`UPDATE device_heads SET op_count = op_count - ? WHERE device = ?`, n, dev); err != nil {
			return 0, err
		}
	}

	// A full batch proves nothing about eligible rows past its LIMIT, so it
	// leaves the cursor invalid and the next pass searches in full. A short
	// batch drained everything up to the highest surviving id.
	gen := st.gen
	if int64(len(plan.victims)) == plan.limit {
		gen = -1
	}
	if _, err := tx.Exec(`UPDATE fold_meta SET total_ops = total_ops - ?,
		drained_id = (SELECT COALESCE(MAX(id), 0) FROM ops), drained_device = ?, drained_seq = ?, drained_gen = ?
		WHERE id = 1`, deleted, ownDevice, pushedSeq, gen); err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	chmodDBSidecars(s.dbDir())
	return deleted, nil
}

// EvictPeerJournals deletes all peer ops/heads/cursors and rebuilds
// fold_winners and fold_meta from remaining ownDevice ops.
func (s *Store) EvictPeerJournals(ownDevice string) {
	if err := s.EnsureMigrated(); err != nil {
		return
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM ops WHERE device != ?`, ownDevice); err != nil {
		return
	}
	if _, err := tx.Exec(`DELETE FROM device_heads WHERE device != ?`, ownDevice); err != nil {
		return
	}
	if _, err := tx.Exec(`DELETE FROM peer_cursors WHERE device != ?`, ownDevice); err != nil {
		return
	}
	if _, err := tx.Exec(`DELETE FROM fold_winners`); err != nil {
		return
	}

	rows, err := tx.Query(`SELECT `+opSelectCols+` FROM ops WHERE device = ? ORDER BY seq ASC, id ASC`, ownDevice)
	if err != nil {
		return
	}
	winners := make(map[string]journal.Op)
	var totalOps int
	var maxLamport int64
	var hasIgnPut bool
	var bestIgnPut journal.Op
	for rows.Next() {
		op, err := scanOpRow(rows)
		if err != nil {
			_ = rows.Close()
			return
		}
		totalOps++
		if op.Lamport > 0 && op.Lamport <= journal.MaxValidLamport && op.Lamport > maxLamport {
			maxLamport = op.Lamport
		}
		if op.Path == ".bdriveignore" && op.Kind == journal.KindPut && (!hasIgnPut || journal.Less(bestIgnPut, op)) {
			hasIgnPut = true
			bestIgnPut = op
		}
		if cur, ok := winners[op.Path]; !ok || !journal.Less(op, cur) {
			winners[op.Path] = op
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return
	}
	_ = rows.Close()

	if len(winners) > 0 {
		winStmt, err := tx.Prepare(`INSERT INTO fold_winners(
			path, kind, blob, base, size, mode, link, lamport, op_time_str, device, seq, mtime_str
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return
		}
		for rel, op := range winners {
			if _, err := winStmt.Exec(
				rel, op.Kind, op.Blob, op.Base, op.Size, int64(op.Mode),
				op.Link, op.Lamport, formatTimeStr(op.Time), op.Device, op.Seq,
				formatTimeStr(op.Mtime),
			); err != nil {
				_ = winStmt.Close()
				return
			}
		}
		_ = winStmt.Close()
	}

	meta := FoldMeta{
		TotalOps:        totalOps,
		MaxLamport:      maxLamport,
		HasIgnorePut:    hasIgnPut,
		LatestIgnorePut: bestIgnPut,
	}
	if win, ok := winners[".bdriveignore"]; ok {
		meta.HasIgnoreWinner = true
		meta.IgnoreWinner = win
	}
	if err := writeFoldMetaTx(tx, meta); err != nil {
		return
	}

	if err := tx.Commit(); err != nil {
		return
	}
	chmodDBSidecars(s.dbDir())
	s.invalidateFoldCache()
}

// PathDisplayTimes computes the latest valid DisplayTime per path across live
// fold_winners and retained put ops.
func (s *Store) PathDisplayTimes() (map[string]time.Time, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	now := time.Now()
	written := make(map[string]time.Time)
	record := func(p, opTimeStr, mtimeStr string) {
		opTime := parseTimeStr(opTimeStr)
		mtime := parseTimeStr(mtimeStr)
		var dt time.Time
		if !mtime.IsZero() && !mtime.After(opTime) && !mtime.After(now) {
			dt = mtime
		} else if !opTime.After(now) {
			dt = opTime
		}
		if dt.IsZero() {
			return
		}
		if cur, ok := written[p]; !ok || dt.After(cur) {
			written[p] = dt
		}
	}

	rows, err := s.db.r.Query(`SELECT path, op_time_str, mtime_str FROM fold_winners WHERE kind = 'put'
		UNION ALL
		SELECT path, op_time_str, mtime_str FROM ops WHERE kind = 'put'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p, opT, mT string
		if err := rows.Scan(&p, &opT, &mT); err != nil {
			return nil, err
		}
		record(p, opT, mT)
	}
	return written, rows.Err()
}

func (s *Store) LoadPeerCursor(device string) (PeerCursor, bool, error) {
	if err := s.EnsureMigrated(); err != nil {
		return PeerCursor{}, false, err
	}
	var c PeerCursor
	var endsNL int
	err := s.db.r.QueryRow(`SELECT device, remote_size, remote_mod_ns, byte_offset, sha_state, prefix_sha, ends_newline
		FROM peer_cursors WHERE device = ?`, device).Scan(
		&c.Device, &c.RemoteSize, &c.RemoteModNS, &c.ByteOffset, &c.SHAState, &c.PrefixSHA, &endsNL,
	)
	if err == sql.ErrNoRows {
		return PeerCursor{}, false, nil
	}
	if err != nil {
		return PeerCursor{}, false, err
	}
	c.EndsNewline = endsNL != 0
	return c, true, nil
}

func (s *Store) SavePeerCursor(c PeerCursor) error {
	if err := s.EnsureMigrated(); err != nil {
		return err
	}
	endsNL := 0
	if c.EndsNewline {
		endsNL = 1
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`INSERT OR REPLACE INTO peer_cursors(
		device, remote_size, remote_mod_ns, byte_offset, sha_state, prefix_sha, ends_newline
	) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.Device, c.RemoteSize, c.RemoteModNS, c.ByteOffset, c.SHAState, c.PrefixSHA, endsNL,
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}

func (s *Store) DeletePeerCursor(device string) error {
	if err := s.EnsureMigrated(); err != nil {
		return err
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM peer_cursors WHERE device = ?`, device); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}

// DeviceJournalBytes encodes device's ops deterministically as JSONL and
// returns its bytes and latest Op.Time.
func (s *Store) DeviceJournalBytes(device string) ([]byte, time.Time, error) {
	ops, err := s.DeviceOps(device)
	if err != nil {
		return nil, time.Time{}, err
	}
	data, err := journal.Marshal(ops)
	if err != nil {
		return nil, time.Time{}, err
	}
	var latest time.Time
	for _, op := range ops {
		if op.Time.After(latest) {
			latest = op.Time
		}
	}
	return data, latest, nil
}

// JournalStats returns per-device journal metadata including deterministic JSONL
// byte size and latest Op.Time.
func (s *Store) JournalStats() ([]DeviceJournalStat, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT device, max_seq, op_count, latest_time_str FROM device_heads WHERE op_count > 0 ORDER BY device`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var heads []DeviceJournalStat
	for rows.Next() {
		var st DeviceJournalStat
		var latestStr string
		if err := rows.Scan(&st.Device, &st.MaxSeq, &st.OpCount, &latestStr); err != nil {
			return nil, err
		}
		st.LatestTime = parseTimeStr(latestStr)
		heads = append(heads, st)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]DeviceJournalStat, 0, len(heads))
	for _, h := range heads {
		s.mu.Lock()
		cached, ok := s.journalStatCache[h.Device]
		s.mu.Unlock()
		if ok && cached.opCount == h.OpCount && cached.maxSeq == h.MaxSeq {
			h.Size = cached.size
			if h.LatestTime.IsZero() {
				h.LatestTime = cached.latestTime
			}
			out = append(out, h)
			continue
		}
		data, latest, err := s.DeviceJournalBytes(h.Device)
		if err != nil {
			return nil, err
		}
		h.Size = int64(len(data))
		if h.LatestTime.IsZero() {
			h.LatestTime = latest
		}
		s.mu.Lock()
		if s.journalStatCache == nil {
			s.journalStatCache = make(map[string]journalStatCacheEntry)
		}
		s.journalStatCache[h.Device] = journalStatCacheEntry{
			opCount:    h.OpCount,
			maxSeq:     h.MaxSeq,
			size:       h.Size,
			latestTime: h.LatestTime,
		}
		s.mu.Unlock()
		out = append(out, h)
	}
	return out, nil
}

// ---- Compatibility helpers for Wave 1 before syncer Wave 2 migration ----

func (s *Store) JournalPrefixAt(device string, opCount int64) (byteOffset int64, prefixSHA256 string, ok bool) {
	if opCount < 0 {
		return 0, "", false
	}
	if opCount == 0 {
		sum := sha256.Sum256(nil)
		return 0, hex.EncodeToString(sum[:]), true
	}
	ops, err := s.DeviceOps(device)
	if err != nil || int64(len(ops)) < opCount {
		return 0, "", false
	}
	data, err := journal.Marshal(ops[:opCount])
	if err != nil {
		return 0, "", false
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:]), true
}

func (s *Store) JournalPrefixStat(device string) (size int64, shaHex string, endsNewline bool, ok bool) {
	data, _, err := s.DeviceJournalBytes(device)
	if err != nil || len(data) == 0 {
		return 0, "", false, false
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:]), data[len(data)-1] == '\n', true
}

func (s *Store) PeerRemoteUnchanged(device string, localSize, remoteSize int64, remoteMod time.Time) bool {
	if localSize <= 0 || remoteSize != localSize || remoteMod.IsZero() {
		return false
	}
	cur, ok, err := s.LoadPeerCursor(device)
	if err != nil || !ok {
		return false
	}
	return cur.RemoteSize == localSize && cur.RemoteModNS == remoteMod.UnixNano()
}

func (s *Store) RecordPeerRemoteMod(device string, localSize int64, remoteMod time.Time) {
	if localSize <= 0 || remoteMod.IsZero() {
		return
	}
	cur, ok, _ := s.LoadPeerCursor(device)
	if !ok {
		cur = PeerCursor{Device: device}
	}
	cur.RemoteSize = localSize
	cur.RemoteModNS = remoteMod.UnixNano()
	_ = s.SavePeerCursor(cur)
}

func (s *Store) AppendValidatedPeerTail(device string, prevStat os.FileInfo, localSize int64, tailData []byte, fresh []journal.Op) bool {
	if prevStat == nil || localSize <= 0 || len(tailData) == 0 {
		return false
	}
	if err := s.AppendRemoteOps(device, fresh); err != nil {
		return false
	}
	return true
}

func (s *Store) CanFastAppendPeer(device string, prevStat os.FileInfo, localBytes []byte, fresh []journal.Op) bool {
	return false
}

func (s *Store) FoldPeerAppend(device string, prevStat os.FileInfo, localBytes, newData []byte, fresh []journal.Op, newStat os.FileInfo) {
	_ = s.AppendRemoteOps(device, fresh)
}

func (s *Store) InvalidateJournal(device string) {
	s.invalidateFoldCache()
}

func (s *Store) SaveChangedFoldsLocked() {
	// Fold state is persisted transactionally in SQLite.
}

func SyncStateEqual(a, b SyncState) bool {
	return a.Remote == b.Remote &&
		a.Device == b.Device &&
		a.Lamport == b.Lamport &&
		a.PushedOps == b.PushedOps &&
		a.PushedSeq == b.PushedSeq &&
		a.AfterSeq == b.AfterSeq &&
		a.OwnMaxSeq == b.OwnMaxSeq &&
		a.ConflictOpCount == b.ConflictOpCount &&
		a.Access == b.Access &&
		a.AccessReason == b.AccessReason &&
		a.IgnoreAccepted == b.IgnoreAccepted &&
		a.IgnorePulled == b.IgnorePulled &&
		a.ScopeTag == b.ScopeTag &&
		a.SnapshotSeeded == b.SnapshotSeeded &&
		slices.Equal(a.ReadOnly, b.ReadOnly) &&
		slices.Equal(a.Denied, b.Denied) &&
		maps.Equal(a.HeldDeletes, b.HeldDeletes) &&
		maps.EqualFunc(a.RecentDeletes, b.RecentDeletes, slices.Equal)
}

func CloneSyncState(st SyncState) SyncState {
	st.ReadOnly = slices.Clone(st.ReadOnly)
	st.Denied = slices.Clone(st.Denied)
	st.HeldDeletes = maps.Clone(st.HeldDeletes)
	if st.RecentDeletes != nil {
		rd := make(map[string][]DeleteBatch, len(st.RecentDeletes))
		for k, v := range st.RecentDeletes {
			rd[k] = slices.Clone(v)
		}
		st.RecentDeletes = rd
	}
	return st
}

// sortStringsCopy returns a sorted copy of in (helper for deterministic query order).
func sortStringsCopy(in []string) []string {
	out := slices.Clone(in)
	sort.Strings(out)
	return out
}
