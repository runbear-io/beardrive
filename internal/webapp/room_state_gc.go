package webapp

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"time"

	"github.com/runbear-io/beardrive/internal/remote"
)

// A staged object cannot be published once its pin expires. Zero means a
// collector started deleting parts. After a crash it must finish deleting
// the partial object before the same digest can be staged again.
const roomStageLifetime = 24 * time.Hour

func (o *OpStore) roomClock() string {
	if o.d == dialectPostgres {
		return `CAST(EXTRACT(EPOCH FROM clock_timestamp()) AS BIGINT)`
	}
	return `unixepoch()`
}

func (o *OpStore) pinRoomState(ctx context.Context, project, digest string) error {
	res, err := o.w.ExecContext(ctx, o.q(`INSERT INTO ydoc_pending(project,digest,expires) VALUES(?,?,`+o.roomClock()+`+?)
		ON CONFLICT(project,digest) DO UPDATE SET expires=excluded.expires WHERE ydoc_pending.expires>0`), project, digest, int64(roomStageLifetime/time.Second))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.New("room state cleanup in progress")
	}
	return nil
}

// A concurrent publisher may already have consumed a shared pin. An
// existing binding protects the same immutable object in that case.
func (o *OpStore) consumeRoomStage(ctx context.Context, tx *sql.Tx, project, digest string) error {
	res, err := tx.ExecContext(ctx, o.q(`DELETE FROM ydoc_pending WHERE project=? AND digest=? AND expires>`+o.roomClock()), project, digest)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	var bound bool
	if err := tx.QueryRowContext(ctx, o.q(`SELECT EXISTS(SELECT 1 FROM ydoc_states WHERE project=? AND digest=?)`), project, digest).Scan(&bound); err != nil {
		return err
	}
	if !bound {
		return errors.New("room state staging expired")
	}
	return nil
}

func (s *Server) sweepRoomStates(ctx context.Context) error {
	o := s.Ops
	if o == nil || s.Root == nil {
		return nil
	}
	rows, err := o.r.QueryContext(ctx, `SELECT project,digest FROM ydoc_pending WHERE expires<=`+o.roomClock()+` ORDER BY expires LIMIT 64`)
	if err != nil {
		return err
	}
	var batch []struct{ project, digest string }
	for rows.Next() {
		var row struct{ project, digest string }
		if err := rows.Scan(&row.project, &row.digest); err != nil {
			rows.Close()
			return err
		}
		batch = append(batch, row)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var first error
	for _, row := range batch {
		if err := s.cleanRoomStage(ctx, row.project, row.digest); err != nil && first == nil {
			first = err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return first
}

func (s *Server) cleanRoomStage(ctx context.Context, project, digest string) error {
	o := s.Ops
	obj, err := parseRoomObject(digest)
	if err != nil {
		return err
	}
	// Fence new pins outside the deletion transaction. If an object-store
	// request fails after deleting only part of a state, the fence survives.
	res, err := o.w.ExecContext(ctx, o.q(`UPDATE ydoc_pending SET expires=0 WHERE project=? AND digest=? AND expires<=`+o.roomClock()), project, digest)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	for {
		done, err := s.cleanRoomPart(ctx, project, digest, obj)
		if done || err != nil {
			return err
		}
	}
}

// Each part gets its own time budget and commits its own progress. Lock
// the pending row before touching storage, so two collectors cannot delete
// the same part on opposite sides of a subsequent restage.
func (s *Server) cleanRoomPart(ctx context.Context, project, digest string, obj roomObject) (bool, error) {
	o := s.Ops
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := o.w.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var part int
	err = tx.QueryRowContext(ctx, o.q(`UPDATE ydoc_pending SET next_part=next_part+1
		WHERE project=? AND digest=? AND expires=0 RETURNING next_part-1`), project, digest).Scan(&part)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var bound bool
	if err := tx.QueryRowContext(ctx, o.q(`SELECT EXISTS(SELECT 1 FROM ydoc_states WHERE project=? AND digest=?)`), project, digest).Scan(&bound); err != nil {
		return false, err
	}
	if !bound {
		if err := remote.DeleteRoomState(ctx, s.Root, project, obj.key(part)); err != nil {
			return false, err
		}
	}
	done := bound || part+1 == obj.parts()
	if done {
		if _, err := tx.ExecContext(ctx, o.q(`DELETE FROM ydoc_pending WHERE project=? AND digest=? AND expires=0`), project, digest); err != nil {
			return false, err
		}
	}
	return done, tx.Commit()
}

func (s *Server) startRoomStateGC() {
	if s.Ops == nil || s.Root == nil {
		return
	}
	s.roomGCOnce.Do(func() {
		ctx := s.collabContext()
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if err := s.sweepRoomStates(ctx); err != nil && ctx.Err() == nil {
						log.Printf("beardrive: collect staged room histories: %v", err)
					}
				}
			}
		}()
	})
}
