package webapp

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// errRoomStateChanged reports that a claim named a version of a file that is
// no longer the one the project's fold resolves the path to: the file moved
// on (or was removed) between the caller reading it and claiming its state.
var errRoomStateChanged = errors.New("room state changed")

// A room state binding ties one committed version of a file — (project,
// path, win), win being the hex winKey of the op that wrote it — to the
// digest of the Yjs state that produced those bytes. Keying on the version
// rather than on the blob is the point: two paths holding the same bytes
// with different histories, or one path returning to earlier bytes, must
// never share a state, or a room seeded from one replays it into the other
// and the merge keeps both copies of the text.
//
// A binding is written in the same transaction that commits the version
// (snapshot publication, bindRoomPublicationTx) or, for a version committed
// without one, by the first process to claim it (claimRoomState). Either
// way it is written once per version and never replaced, and ydoc_heads
// advances to it only forward in replay order.

// roomStateDigest returns the digest bound to (project, path, win) when the
// binding's blob is sha. An empty win selects the newest binding of sha at
// path. ("", nil) means the version is unbound.
func (s *OpStore) roomStateDigest(ctx context.Context, project, path, sha, win string) (string, error) {
	var digest string
	var err error
	if win != "" {
		err = s.r.QueryRowContext(ctx,
			s.q(`SELECT digest FROM ydoc_states WHERE project = ? AND path = ? AND win = ? AND sha = ?`),
			project, sqlPathKey(path), win, sha,
		).Scan(&digest)
	} else {
		err = s.r.QueryRowContext(ctx,
			s.q(`SELECT digest FROM ydoc_states WHERE project = ? AND path = ? AND sha = ? ORDER BY win DESC LIMIT 1`),
			project, sqlPathKey(path), sha,
		).Scan(&digest)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return digest, err
}

// roomHeadDigest returns the room head recorded for (project, path) and the
// digest bound to exactly that head's version, "" when the head predates
// bindings (or there is no head at all, a zero record).
func (s *OpStore) roomHeadDigest(ctx context.Context, project, path string) (roomHeadRec, string, error) {
	var head roomHeadRec
	var digest string
	err := s.r.QueryRowContext(ctx, s.q(`SELECT h.sha, h.win, COALESCE(d.digest, '')
		FROM ydoc_heads h
		LEFT JOIN ydoc_states d ON d.project = h.project AND d.path = h.path AND d.win = h.win AND d.sha = h.sha
		WHERE h.project = ? AND h.path = ?`),
		project, sqlPathKey(path),
	).Scan(&head.SHA, &head.Win, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return roomHeadRec{}, "", nil
	}
	if err != nil {
		return roomHeadRec{}, "", err
	}
	return head, digest, nil
}

// claimRoomState binds digest to (project, path, win) unless that version
// is bound already, and returns the digest that holds the binding: the
// proposed one when this call wrote it, the existing one otherwise. The
// claim is refused with errRoomStateChanged unless (sha, win) is the version
// the project's fold resolves path to inside the same transaction, so no
// caller can bind a state to a version it only believes is current.
func (s *OpStore) claimRoomState(ctx context.Context, project, path, sha, win, digest string) (string, error) {
	if sha == "" || win == "" || digest == "" {
		return "", fmt.Errorf("claim room state %s: incomplete version", path)
	}
	tx, err := s.w.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	lock := ""
	if s.d == dialectPostgres {
		// Serialize with a commit refolding the same path, which updates
		// this row: without the lock a newer version could land between
		// the check and the head advance below.
		lock = ` FOR UPDATE`
	}
	var fi FileInfo
	var opTime string
	var mode int64
	err = tx.QueryRowContext(ctx, s.q(`SELECT blob, size, mode, op_time, device_id, lamport, dev_seq
		FROM project_files WHERE project = ? AND path = ? AND deleted = 0`+lock),
		project, sqlPathKey(path),
	).Scan(&fi.Blob, &fi.Size, &mode, &opTime, &fi.DeviceID, &fi.Lamport, &fi.Seq)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errRoomStateChanged
	}
	if err != nil {
		return "", err
	}
	if opTime != "" {
		if fi.Time, err = time.Parse(time.RFC3339Nano, opTime); err != nil {
			return "", fmt.Errorf("claim room state %s: op time: %w", path, err)
		}
	}
	fi.Mode = uint32(mode)
	if fi.Blob != sha || fileWin(fi, path) != win {
		return "", errRoomStateChanged
	}

	bound, err := s.bindRoomStateTx(ctx, tx, project, path, sha, win, digest)
	if err != nil {
		return "", err
	}
	if bound == digest {
		if err := mirrorBeforeCommit(ctx); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return bound, nil
}

// Mirroring is the last fallible action before commit, after CAS, binding,
// and head checks. Only rolling upgrades perform object I/O under this lock.
func mirrorBeforeCommit(ctx context.Context) error {
	snap, _ := ctx.Value(snapshotPutStateKey{}).(*snapshotPutState)
	if snap == nil || snap.mirror == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return snap.mirror(ctx)
}

// bindRoomPublicationTx binds the state a snapshot published with its write
// to the version that write committed, inside the commit's own transaction,
// so the file and its state become visible together. A publication that
// does not describe exactly the one put this commit made refuses the whole
// commit: binding it anyway would attach a state to bytes it did not write.
func (s *OpStore) bindRoomPublicationTx(ctx context.Context, tx *sql.Tx, project string, committed []journal.Op) error {
	snap, _ := ctx.Value(snapshotPutStateKey{}).(*snapshotPutState)
	if snap == nil || snap.publication == nil {
		return nil
	}
	pub := snap.publication
	if pub.digest == "" || pub.project != project || len(committed) != 1 {
		return fmt.Errorf("room publication for %s does not match the commit", pub.path)
	}
	op := committed[0]
	if op.Kind != journal.KindPut || op.Path != pub.path || op.Blob != pub.sha {
		return fmt.Errorf("room publication for %s does not match the commit", pub.path)
	}
	_, err := s.bindRoomStateTx(ctx, tx, project, pub.path, pub.sha, hex.EncodeToString(winKey(op)), pub.digest)
	return err
}

// bindRoomStateTx returns the digest already bound to (project, path, win),
// or else consumes digest's stage and binds it; either way it advances
// ydoc_heads to the version when that is newer in replay order. The stage is
// consumed BEFORE the row is written, so consumeRoomStage judges the digest
// without seeing this binding (a stage that expired must not pass on the
// strength of its own new row), and a losing digest is never consumed.
// Claims are serialized on the project_files row (claimRoomState), and a
// publication binds a win its own commit just created, so the row cannot
// appear between the check and the insert; if it does anyway, the conflict
// surfaces as errRoomStateChanged and the caller retries.
func (s *OpStore) bindRoomStateTx(ctx context.Context, tx *sql.Tx, project, path, sha, win, digest string) (string, error) {
	key := sqlPathKey(path)
	var boundSHA, boundDigest string
	err := tx.QueryRowContext(ctx,
		s.q(`SELECT sha, digest FROM ydoc_states WHERE project = ? AND path = ? AND win = ?`),
		project, key, win,
	).Scan(&boundSHA, &boundDigest)
	switch {
	case err == nil:
		// One win names one op, and one op writes one blob.
		if boundSHA != sha {
			return "", fmt.Errorf("room state for %s at %s is bound to blob %s, not %s", path, win, boundSHA, sha)
		}
		digest = boundDigest
	case errors.Is(err, sql.ErrNoRows):
		if err := s.consumeRoomStage(ctx, tx, project, digest); err != nil {
			return "", err
		}
		res, err := tx.ExecContext(ctx,
			s.q(`INSERT INTO ydoc_states (project, path, win, sha, digest) VALUES (?, ?, ?, ?, ?) ON CONFLICT (project, path, win) DO NOTHING`),
			project, key, win, sha, digest,
		)
		if err != nil {
			return "", err
		}
		if n, err := res.RowsAffected(); err != nil {
			return "", err
		} else if n == 0 {
			return "", errRoomStateChanged
		}
	default:
		return "", err
	}
	// A legacy head carries win "", which sorts below every key.
	if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO ydoc_heads (project, path, sha, win, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (project, path) DO UPDATE
		SET sha = excluded.sha, win = excluded.win, updated_at = excluded.updated_at
		WHERE excluded.win > ydoc_heads.win`),
		project, key, sha, win, time.Now().UTC().Format(time.RFC3339Nano),
	); err != nil {
		return "", err
	}
	return digest, nil
}
