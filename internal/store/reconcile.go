package store

import (
	"context"
	"database/sql"

	"github.com/runbear-io/beardrive/internal/journal"
)

// A stamp belongs to this open Store and one mount. A sibling can change the
// fold without changing our mount; another process can change either one.
type reconcileStamp struct {
	fold, cache int64
	policy      string
}

func (s *Store) reconcileStamp(mountID, policy string) (reconcileStamp, error) {
	stamp := reconcileStamp{policy: policy}
	err := s.db.r.QueryRow(`SELECT fold_gen, cache_gen FROM fold_meta CROSS JOIN mount_meta
		WHERE fold_meta.id = 1 AND mount_id = ? AND has_cache = 1`, mountID).Scan(&stamp.fold, &stamp.cache)
	return stamp, err
}

// BeginReconcile consumes the last successful cycle's stamp under the volume
// lock. A failed or interrupted cycle therefore forces a full comparison next
// time, including work left over from a partial pull or materialization.
func (s *Store) BeginReconcile(mountID, policy string, allowPartial bool) bool {
	s.mu.Lock()
	previous, ok := s.reconciled[mountID]
	delete(s.reconciled, mountID)
	s.mu.Unlock()
	if !allowPartial || !ok || previous.policy != policy {
		return false
	}
	current, err := s.reconcileStamp(mountID, policy)
	if err != nil || previous != current {
		return false
	}
	// Point reads no longer need the full maps. Drop our references before
	// applying the delta so it cannot clone the entire published snapshot.
	s.mu.Lock()
	delete(s.stateCaches, mountID)
	// A sibling doing full comparisons (e.g. a lazy mount) still uses the
	// shared fold. Release it only when no full mount views remain.
	if len(s.stateCaches) == 0 {
		s.cachedFold = FoldResult{}
		s.cachedFoldOK = false
	}
	s.mu.Unlock()
	return true
}

// MarkReconciled records convergence after the mount cache has committed,
// while the caller still holds the volume lock. Restarting drops every stamp.
func (s *Store) MarkReconciled(mountID, policy string) error {
	stamp, err := s.reconcileStamp(mountID, policy)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reconciled == nil {
		s.reconciled = make(map[string]reconcileStamp)
	}
	s.reconciled[mountID] = stamp
	return nil
}

func (m FoldMeta) result(target map[string]journal.FileState) FoldResult {
	return FoldResult{
		Target: target, TotalOps: m.TotalOps, MaxLamport: m.MaxLamport,
		LatestIgnorePut: m.LatestIgnorePut, HasIgnorePut: m.HasIgnorePut,
		IgnoreWinner: m.IgnoreWinner, HasIgnoreWinner: m.HasIgnoreWinner,
	}
}

func readFoldRows(rows *sql.Rows, target map[string]journal.FileState) error {
	defer rows.Close()
	var rel string
	var fs journal.FileState
	var mode int64
	for rows.Next() {
		if err := rows.Scan(&rel, &fs.Blob, &fs.Size, &mode, &fs.Link); err != nil {
			return err
		}
		fs.Mode = uint32(mode)
		target[rel] = fs
	}
	return rows.Err()
}

// ReplayPaths reads a consistent fold restricted to paths. A nil set requests
// the full read-only fold. An empty set requests just the metadata.
func (s *Store) ReplayPaths(paths map[string]bool) (FoldResult, error) {
	if paths == nil {
		return s.ReplayFoldReadOnly()
	}
	if len(paths) == 0 {
		meta, err := s.FoldMeta()
		return meta.result(nil), err
	}
	if err := s.EnsureMigrated(); err != nil {
		return FoldResult{}, err
	}
	tx, err := s.db.r.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return FoldResult{}, err
	}
	defer tx.Rollback()
	meta, err := s.readFoldMeta(tx)
	if err != nil {
		return FoldResult{}, err
	}
	target := make(map[string]journal.FileState, len(paths))
	args := make([]any, 0, min(len(paths), 500))
	remaining := len(paths)
	for path := range paths {
		args = append(args, path)
		remaining--
		if remaining > 0 && len(args) < cap(args) {
			continue
		}
		rows, err := tx.Query(`SELECT path, blob, size, mode, link FROM fold_winners
			WHERE kind = 'put' AND path IN (`+placeholders(len(args))+`)`, args...)
		if err != nil {
			return FoldResult{}, err
		}
		if err := readFoldRows(rows, target); err != nil {
			return FoldResult{}, err
		}
		args = args[:0]
	}
	return meta.result(target), nil
}

// ExistingSlots returns the device sequence numbers already stored for this
// pull page. The caller deduplicates the rest across still-uncommitted pages.
func (s *Store) ExistingSlots(device string, ops []journal.Op) (map[int64]bool, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	var seen map[int64]bool
	for len(ops) > 0 {
		n := min(500, len(ops))
		args := make([]any, n+1)
		args[0] = device
		for i, op := range ops[:n] {
			args[i+1] = op.Seq
		}
		rows, err := s.db.r.Query(`SELECT DISTINCT seq FROM ops WHERE device = ? AND seq IN (`+placeholders(n)+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var seq int64
			if err := rows.Scan(&seq); err != nil {
				rows.Close()
				return nil, err
			}
			if seen == nil {
				seen = make(map[int64]bool)
			}
			seen[seq] = true
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		ops = ops[n:]
	}
	return seen, nil
}
