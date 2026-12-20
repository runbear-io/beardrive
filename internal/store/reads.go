package store

import (
	"context"
	"database/sql"
	"time"
)

// The read spool queues agent tool reads observed by `bdrive read-log` (the
// agent read hook) until a sync cycle drains it to the hub, where they count
// as agent traffic in the read heatmap. Hooks only append locally — no
// network on the hook path — and the flush is best-effort: offline, the
// spool just waits.

// ReadEvent is one observed read of a synced file (mount-relative path).
type ReadEvent struct {
	Path string `json:"path"`
	// Session is the agent session the read happened in, from the same hook
	// payload the sync hook stamps journal.Op.Session from. Empty for reads
	// with no session (a platform that reports none, or an older client).
	Session string    `json:"session,omitempty"`
	Time    time.Time `json:"time"`
}

// readReportMax bounds one drained batch and caps undrained rows in read_spool.
const readReportMax = 4096

// LogRead appends one read event to read_spool.
func (s *Store) LogRead(rel, session string) error {
	if rel == "" {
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

	var exists int
	err = tx.QueryRow(`SELECT 1 FROM read_spool WHERE path = ? AND session = ? AND draining = 0`, rel, session).Scan(&exists)
	if err == sql.ErrNoRows {
		var count int
		if cerr := tx.QueryRow(`SELECT COUNT(*) FROM read_spool WHERE draining = 0`).Scan(&count); cerr != nil {
			return cerr
		}
		if count >= readReportMax {
			return nil
		}
	} else if err != nil {
		return err
	}

	if _, err := tx.Exec(
		`INSERT INTO read_spool(path, session, ts_ns, draining) VALUES (?, ?, ?, 0)
		 ON CONFLICT(path, session, draining) DO UPDATE SET ts_ns = MAX(read_spool.ts_ns, excluded.ts_ns)`,
		rel, session, time.Now().UTC().UnixNano(),
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}

// PendingReads returns the queued batch awaiting report, deduplicated by
// (path, session) — latest time wins. Reuses existing draining=1 rows if
// present, else promotes draining=0 rows to draining=1 atomically.
func (s *Store) PendingReads() ([]ReadEvent, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var drainingCount int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM read_spool WHERE draining = 1`).Scan(&drainingCount); err != nil {
		return nil, err
	}
	if drainingCount == 0 {
		if _, err := tx.Exec(`INSERT INTO read_spool(path, session, ts_ns, draining)
			SELECT path, session, ts_ns, 1 FROM read_spool WHERE draining = 0
			ON CONFLICT(path, session, draining) DO UPDATE SET ts_ns = MAX(read_spool.ts_ns, excluded.ts_ns)`); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM read_spool WHERE draining = 0`); err != nil {
			return nil, err
		}
	}

	rows, err := tx.Query(`SELECT path, session, ts_ns FROM read_spool
		WHERE draining = 1
		ORDER BY ts_ns ASC, path ASC, session ASC
		LIMIT ?`, readReportMax)
	if err != nil {
		return nil, err
	}
	var out []ReadEvent
	for rows.Next() {
		var p, sess string
		var tsNS int64
		if err := rows.Scan(&p, &sess, &tsNS); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if p == "" {
			continue
		}
		out = append(out, ReadEvent{
			Path:    p,
			Session: sess,
			Time:    time.Unix(0, tsNS).UTC(),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	chmodDBSidecars(s.dbDir())
	return out, nil
}

// ClearPendingReads drops the batch PendingReads returned, after a
// successful report.
func (s *Store) ClearPendingReads() error {
	if err := s.EnsureMigrated(); err != nil {
		return err
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM read_spool WHERE draining = 1`); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}
