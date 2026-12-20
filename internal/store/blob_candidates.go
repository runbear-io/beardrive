package store

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// Blob GC starts from what is actually in blobs/, not from the volume. A
// worktree-as-store volume usually holds few or no local blobs, so every
// question below is asked only about those candidates, through the partial
// blob indexes (idx_fold_winners_blob, idx_mount_files_blob) and the
// mount_files primary key. Only when the candidates outnumber what a full
// pass would read does a pass read the tables end to end. Both answer the
// same keep rule.

// blobQueryChunk bounds the number of bound parameters in one IN (...) list,
// well under SQLite's host-parameter limit.
const blobQueryChunk = 500

// BlobInventory is one walk of blobs/: every content file present, with the
// size and modification time the walk saw. Building it once lets a GC pass
// skip every database read when the directory is empty and reuse the same
// listing for pruning and for the lazy-cache cap. It belongs to the store
// that took it: no other store will prune from it.
type BlobInventory struct {
	dir   string
	files []blobFile
}

var errForeignInventory = errors.New("blob inventory was taken from a different store")

type blobFile struct {
	name    string
	path    string
	size    int64
	modTime time.Time
}

// Len is the number of files in the inventory.
func (inv BlobInventory) Len() int { return len(inv.files) }

// SHAs returns the well-formed content hashes in the inventory. Each blob
// lives at one path, so they are distinct.
func (inv BlobInventory) SHAs() []string {
	out := make([]string, 0, len(inv.files))
	for _, f := range inv.files {
		if blobSumRe.MatchString(f.name) {
			out = append(out, f.name)
		}
	}
	return out
}

// ScanBlobs lists blobs/ once, after any pending v0.20 migration has moved
// legacy state into place. In-flight temp files are skipped, and a file that
// vanishes mid-walk is simply absent.
func (s *Store) ScanBlobs() (BlobInventory, error) {
	if err := s.EnsureMigrated(); err != nil {
		return BlobInventory{}, err
	}
	inv := BlobInventory{dir: s.dir}
	err := filepath.WalkDir(filepath.Join(s.dir, "blobs"), func(p string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".bdrive-tmp-") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		inv.files = append(inv.files, blobFile{name: entry.Name(), path: p, size: info.Size(), modTime: info.ModTime()})
		return nil
	})
	return inv, err
}

// PruneBlobsWithPolicy prunes blobs under Worktree-as-Store rules: blobs already
// materialized in every active policy-matching mount are not retained in
// .bdrive/blobs/, while unpushed own ops (and their path histories), unmaterialized
// active mount needs, extraKeep, .bdriveignore winners, and blobs younger than
// minAge are preserved. When !dryRun && minAge > 0, cleans old legacy-v020.bak/.
func (s *Store) PruneBlobsWithPolicy(ownDevice string, policies []MountPolicy, extraKeep map[string]bool, minAge time.Duration, dryRun bool) (removed int, freedBytes int64, err error) {
	inv, err := s.ScanBlobs()
	if err != nil {
		return 0, 0, err
	}
	return s.PruneBlobInventory(inv, ownDevice, policies, extraKeep, minAge, dryRun)
}

// PruneBlobInventory is PruneBlobsWithPolicy over an inventory the caller
// already took from this store. Only files in inv that are at least minAge
// old and not in extraKeep are candidates; with none, it reads nothing from
// the database.
func (s *Store) PruneBlobInventory(inv BlobInventory, ownDevice string, policies []MountPolicy, extraKeep map[string]bool, minAge time.Duration, dryRun bool) (removed int, freedBytes int64, err error) {
	if inv.dir != s.dir {
		return 0, 0, errForeignInventory
	}
	if err := s.EnsureMigrated(); err != nil {
		return 0, 0, err
	}
	now := time.Now()
	due := func(f blobFile) bool {
		return (minAge <= 0 || now.Sub(f.modTime) >= minAge) && !extraKeep[f.name]
	}
	var shas []string
	for _, f := range inv.files {
		if !due(f) {
			continue
		}
		if blobSumRe.MatchString(f.name) {
			shas = append(shas, f.name)
		}
	}
	var keep map[string]bool
	if len(shas) > 0 {
		if keep, err = s.pruneKeepSet(shas, ownDevice, policies); err != nil {
			return 0, 0, err
		}
	}
	for _, f := range inv.files {
		if !due(f) || keep[f.name] {
			continue
		}
		// The keep set was read after the walk. A file restaged since then
		// is not the file the walk saw, whatever minAge is; the next pass
		// judges it.
		info, err := os.Lstat(f.path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, freedBytes, err
		}
		if !info.ModTime().Equal(f.modTime) || info.Size() != f.size {
			continue
		}
		if !dryRun {
			if err := os.Remove(f.path); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return removed, freedBytes, err
			}
		}
		removed++
		freedBytes += info.Size()
	}
	if !dryRun && minAge > 0 {
		_ = s.CleanOldBackup(7 * 24 * time.Hour)
	}
	return removed, freedBytes, nil
}

// pruneKeepSet answers, for the candidate shas only, the keep rule of the
// policy prune: .bdriveignore winners, every blob and base of this device's
// unpushed ops and of all ops at their paths (all ops when ownership is not
// yet known), and every current winner an active mount wants but has not
// materialized. The result may hold blobs outside shas.
func (s *Store) pruneKeepSet(shas []string, ownDevice string, policies []MountPolicy) (map[string]bool, error) {
	ownDevice, pushedSeq, allOps, err := s.unpushedScope(ownDevice)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.r.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	keep := make(map[string]bool)
	meta, err := s.readFoldMeta(tx)
	if err != nil {
		return nil, err
	}
	keepIgnoreBlobs(keep, meta)
	if err := keepOpBlobsTx(tx, keep, ownDevice, pushedSeq, allOps); err != nil {
		return nil, err
	}
	if err := keepPolicyNeedsTx(tx, shas, policies, scanWinners(len(shas), meta.TotalOps), keep, nil); err != nil {
		return nil, err
	}
	return keep, nil
}

// unpushedScope resolves whose unpushed ops a prune must keep: ownDevice (or
// the device recorded in sync state) past its effective pushed seq, or every
// op when there is no device or the volume has never synced.
func (s *Store) unpushedScope(ownDevice string) (string, int64, bool, error) {
	st, err := s.LoadSync()
	if err != nil {
		return "", 0, false, err
	}
	if ownDevice == "" {
		ownDevice = st.Device
	}
	if ownDevice == "" || (st.Lamport == 0 && st.PushedOps == 0 && st.PushedSeq == 0 && !st.SnapshotSeeded) {
		return ownDevice, 0, true, nil
	}
	return ownDevice, s.effectivePushedSeq(ownDevice, st), false, nil
}

// WinnersForBlobs returns the current put winners (path → state) whose blob
// is one of shas.
func (s *Store) WinnersForBlobs(shas []string) (map[string]journal.FileState, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	tx, err := s.db.r.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	out := make(map[string]journal.FileState)
	if len(shas) <= blobQueryChunk {
		// One indexed lookup: too few rows for their order to matter.
		err = forEachChunk(shas, func(chunk []string, args []any) error {
			rows, err := tx.Query(`SELECT path, blob, size, mode, link FROM fold_winners
				WHERE kind = 'put' AND blob != '' AND blob IN (`+placeholders(len(chunk))+`)`, args...)
			if err != nil {
				return err
			}
			return readFoldRows(rows, out)
		})
		if err != nil {
			return nil, err
		}
		return out, nil
	}
	paths, err := winnerPathsTx(tx, shas)
	if err != nil {
		return nil, err
	}
	err = forEachChunk(paths, func(chunk []string, args []any) error {
		rows, err := tx.Query(`SELECT path, blob, size, mode, link FROM fold_winners
			WHERE kind = 'put' AND path IN (`+placeholders(len(chunk))+`) ORDER BY path`, args...)
		if err != nil {
			return err
		}
		return readFoldRows(rows, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// winnerPathsTx returns, sorted and distinct, every path whose current winner
// has one of shas as its blob. idx_fold_winners_blob covers path (fold_winners
// is keyed by it), so this touches only the index. Rows are then read back by
// path in key order, never in the random order of their content hashes.
func winnerPathsTx(tx *sql.Tx, shas []string) ([]string, error) {
	var paths []string
	err := forEachChunk(shas, func(chunk []string, args []any) error {
		rows, err := tx.Query(`SELECT path FROM fold_winners
			WHERE blob != '' AND blob IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				return err
			}
			paths = append(paths, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

// UnevictableBlobsAmong reports which of shas the lazy-cache cap must never
// evict: extraKeep, any blob recorded in mount_files, the .bdriveignore
// winners, and every blob and base of this device's unpushed ops and of all
// ops at their paths. The result may hold blobs outside shas.
func (s *Store) UnevictableBlobsAmong(shas []string, ownDevice string, extraKeep map[string]bool) (map[string]bool, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	ownDevice, pushedSeq, allOps, err := s.unpushedScope(ownDevice)
	if err != nil {
		return nil, err
	}
	tx, err := s.db.r.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	keep := make(map[string]bool, len(extraKeep))
	for blob := range extraKeep {
		keep[blob] = true
	}
	err = forEachChunk(shas, func(chunk []string, args []any) error {
		rows, err := tx.Query(`SELECT DISTINCT blob FROM mount_files
			WHERE blob != '' AND blob IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var blob string
			if err := rows.Scan(&blob); err != nil {
				return err
			}
			keep[blob] = true
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	meta, err := s.readFoldMeta(tx)
	if err != nil {
		return nil, err
	}
	keepIgnoreBlobs(keep, meta)
	if err := keepOpBlobsTx(tx, keep, ownDevice, pushedSeq, allOps); err != nil {
		return nil, err
	}
	return keep, nil
}

// Each winner has at least one op. When there are as many candidates as
// operations, probing the blob index individually costs at least one lookup
// per winner. A sequential scan also avoids visiting rows in hash order.
func scanWinners(candidates, totalOps int) bool {
	return candidates >= totalOps
}

func keepIgnoreBlobs(keep map[string]bool, meta FoldMeta) {
	if meta.HasIgnorePut && meta.LatestIgnorePut.Blob != "" {
		keep[meta.LatestIgnorePut.Blob] = true
	}
	if meta.HasIgnoreWinner && meta.IgnoreWinner.Blob != "" {
		keep[meta.IgnoreWinner.Blob] = true
	}
}

// keepOpBlobsTx adds every blob and base of ownDevice's local ops past
// pushedSeq, and of every op at the paths they touch: a conflict on push
// needs that history. With allOps it keeps every blob and base in ops
// instead, since ownership is not yet known.
func keepOpBlobsTx(tx *sql.Tx, keep map[string]bool, ownDevice string, pushedSeq int64, allOps bool) error {
	addRows := func(rows *sql.Rows, paths *[]string, seen map[string]bool) error {
		defer rows.Close()
		for rows.Next() {
			var p, blob, base string
			dest := []any{&blob, &base}
			if paths != nil {
				dest = []any{&p, &blob, &base}
			}
			if err := rows.Scan(dest...); err != nil {
				return err
			}
			if blob != "" {
				keep[blob] = true
			}
			if base != "" {
				keep[base] = true
			}
			if paths != nil && !seen[p] {
				seen[p] = true
				*paths = append(*paths, p)
			}
		}
		return rows.Err()
	}
	if allOps {
		rows, err := tx.Query(`SELECT blob, base FROM ops WHERE blob != '' OR base != ''`)
		if err != nil {
			return err
		}
		return addRows(rows, nil, nil)
	}
	rows, err := tx.Query(`SELECT path, blob, base FROM ops
		WHERE is_remote = 0 AND device = ? AND seq > ?`, ownDevice, pushedSeq)
	if err != nil {
		return err
	}
	var paths []string
	if err := addRows(rows, &paths, map[string]bool{}); err != nil {
		return err
	}
	return forEachChunk(paths, func(chunk []string, args []any) error {
		rows, err := tx.Query(`SELECT blob, base FROM ops
			WHERE path IN (`+placeholders(len(chunk))+`) AND (blob != '' OR base != '')`, args...)
		if err != nil {
			return err
		}
		return addRows(rows, nil, nil)
	})
}

// keepPolicyNeedsTx keeps every candidate that is the current winner at some
// path an active (unpaused) mount wants but has not materialized with that
// blob. A winner at a path some active mount does not want (lazy, ignored,
// denied) is recorded in lazyGrace when lazyGrace is non-nil; that mark only
// matters for a blob left unkept, so the order mounts and winners are judged
// in does not change the answer. With scan, fold_winners and each mount's
// cache are read end to end; otherwise only the candidates' winners are, by
// blob when they fit one query and else by path in key order.
func keepPolicyNeedsTx(tx *sql.Tx, candidates []string, policies []MountPolicy, scan bool, keep, lazyGrace map[string]bool) error {
	var active []MountPolicy
	for _, p := range policies {
		if !p.Paused && p.MountID != "" {
			active = append(active, p)
		}
	}
	if len(active) == 0 {
		return nil
	}
	remaining := make(map[string]bool, len(candidates))
	lookup := make([]string, 0, len(candidates))
	for _, sha := range candidates {
		if !keep[sha] && !remaining[sha] {
			remaining[sha] = true
			lookup = append(lookup, sha)
		}
	}
	if len(lookup) == 0 {
		return nil
	}
	judge := func(p MountPolicy, path, blob string, size int64, materialized bool) {
		switch {
		case keep[blob]:
		case !p.wants(path, size):
			if lazyGrace != nil {
				lazyGrace[blob] = true
			}
		case !materialized:
			keep[blob] = true
		}
	}
	if scan {
		return keepNeedsByScanTx(tx, active, remaining, judge)
	}
	return keepNeedsByPathTx(tx, active, lookup, judge)
}

type winnerJudge func(p MountPolicy, path, blob string, size int64, materialized bool)

// keepNeedsByPathTx judges the candidates' winners per mount, each checked
// against the mount's cache by primary key in the same query. Candidates that
// fit one query are looked up by blob directly. More are first resolved to
// their sorted winner paths (held in full, a string per winner), then read in
// chunks in primary-key order; rows are streamed, never collected.
func keepNeedsByPathTx(tx *sql.Tx, active []MountPolicy, lookup []string, judge winnerJudge) error {
	filter, order, keys := `w.blob != '' AND w.blob IN `, ``, lookup
	if len(lookup) > blobQueryChunk {
		paths, err := winnerPathsTx(tx, lookup)
		if err != nil {
			return err
		}
		filter, order, keys = `w.path IN `, ` ORDER BY w.path`, paths
	}
	var path, blob string
	var size int64
	var materialized bool
	return forEachChunk(keys, func(chunk []string, args []any) error {
		query := `SELECT w.path, w.blob, w.size, EXISTS(
				SELECT 1 FROM mount_files m WHERE m.mount_id = ? AND m.path = w.path AND m.blob = w.blob)
			FROM fold_winners w WHERE w.kind = 'put' AND ` + filter + `(` + placeholders(len(chunk)) + `)` + order
		bound := make([]any, 0, len(args)+1)
		for _, p := range active {
			bound = append(append(bound[:0], p.MountID), args...)
			rows, err := tx.Query(query, bound...)
			if err != nil {
				return err
			}
			for rows.Next() {
				if err := rows.Scan(&path, &blob, &size, &materialized); err != nil {
					_ = rows.Close()
					return err
				}
				judge(p, path, blob, size, materialized)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()
		}
		return nil
	})
}

// keepNeedsByScanTx reads fold_winners and each mount's cache sequentially,
// for when the candidates are as many as the volume's ops and per-candidate
// lookups could only cost more.
func keepNeedsByScanTx(tx *sql.Tx, active []MountPolicy, remaining map[string]bool, judge winnerJudge) error {
	type winner struct {
		path, blob string
		size       int64
	}
	var winners []winner
	// +blob keeps the planner off the partial blob index, which would turn a
	// sequential pass into one table lookup per row.
	rows, err := tx.Query(`SELECT path, blob, size FROM fold_winners WHERE kind = 'put' AND +blob != ''`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var w winner
		if err := rows.Scan(&w.path, &w.blob, &w.size); err != nil {
			_ = rows.Close()
			return err
		}
		if remaining[w.blob] {
			winners = append(winners, w)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if len(winners) == 0 {
		return nil
	}
	type matKey struct{ path, blob string }
	for _, p := range active {
		has := make(map[matKey]bool)
		rows, err := tx.Query(`SELECT path, blob FROM mount_files WHERE mount_id = ? AND +blob != ''`, p.MountID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k matKey
			if err := rows.Scan(&k.path, &k.blob); err != nil {
				_ = rows.Close()
				return err
			}
			if remaining[k.blob] {
				has[k] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		for _, w := range winners {
			judge(p, w.path, w.blob, w.size, has[matKey{w.path, w.blob}])
		}
	}
	return nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// forEachChunk calls fn with consecutive slices of at most blobQueryChunk
// values and their bound-parameter form.
func forEachChunk(values []string, fn func(chunk []string, args []any) error) error {
	for start := 0; start < len(values); start += blobQueryChunk {
		chunk := values[start:min(start+blobQueryChunk, len(values))]
		args := make([]any, len(chunk))
		for i, v := range chunk {
			args[i] = v
		}
		if err := fn(chunk, args); err != nil {
			return err
		}
	}
	return nil
}
