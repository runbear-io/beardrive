package store

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// The inbound spool queues the paths a cycle materialized from peers, until
// the agent hook (`bdrive sync --hook`) drains it into the turn's context —
// "these changed since your last turn, re-read before editing".

// InboundEvent is one path a cycle wrote or removed on a peer's behalf
// (mount-relative).
type InboundEvent struct {
	Path    string    `json:"path"`
	Deleted bool      `json:"deleted,omitempty"`
	Time    time.Time `json:"time"`
}

// inboundDrainMax bounds one drained batch and caps undrained rows per mount.
const inboundDrainMax = 4096

// inboundBatchSize bounds one SQLite drain promotion batch.
const inboundBatchSize = 1024

// lockSpool is used during legacy migration to synchronize against any older
// process holding a legacy spool lock.
func lockSpool(spool string) (func(), error) {
	f, err := os.OpenFile(spool+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}

func validateOptionalMountID(mountID string) error {
	if mountID == "" {
		return nil
	}
	return validMountID(mountID)
}

func (s *Store) logInboundMount(mountID, rel string, deleted bool) error {
	if err := validateOptionalMountID(mountID); err != nil {
		return err
	}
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

	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM inbound_spool WHERE mount_id = ? AND draining = 0`, mountID).Scan(&count); err != nil {
		return err
	}
	if count >= inboundDrainMax {
		return nil
	}
	delInt := 0
	if deleted {
		delInt = 1
	}
	if _, err := tx.Exec(
		`INSERT INTO inbound_spool(mount_id, path, deleted, ts_ns, draining) VALUES (?, ?, ?, ?, 0)`,
		mountID, rel, delInt, time.Now().UTC().UnixNano(),
	); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}

// LogInbound appends one materialized path to the legacy spool for backward
// compatibility with callers and installations that do not have a mount id.
func (s *Store) LogInbound(rel string, deleted bool) error {
	return s.logInboundMount("", rel, deleted)
}

// LogInboundForMount appends one materialized path to the mount's spool.
func (s *Store) LogInboundForMount(mountID, rel string, deleted bool) error {
	return s.logInboundMount(mountID, rel, deleted)
}

func (s *Store) drainInboundMount(mountID string) ([]InboundEvent, error) {
	if err := validateOptionalMountID(mountID); err != nil {
		return nil, err
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}

	var raw []InboundEvent
	for len(raw) < inboundDrainMax {
		batch, err := s.drainInboundBatch(mountID, min(inboundBatchSize, inboundDrainMax-len(raw)))
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		raw = append(raw, batch...)
		if len(batch) < inboundBatchSize {
			break
		}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	return mergeInboundEvents(raw), nil
}

func (s *Store) drainInboundBatch(mountID string, limit int) ([]InboundEvent, error) {
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Promote up to limit undrained rows into draining=1 (while also draining
	// any pre-existing draining=1 rows from an interrupted migration/drain).
	if _, err := tx.Exec(`UPDATE inbound_spool SET draining = 1
		WHERE id IN (
			SELECT id FROM inbound_spool
			WHERE mount_id = ? AND draining = 0
			ORDER BY id ASC
			LIMIT ?
		)`, mountID, limit); err != nil {
		return nil, err
	}

	rows, err := tx.Query(`SELECT id, path, deleted, ts_ns FROM inbound_spool
		WHERE mount_id = ? AND draining = 1
		ORDER BY id ASC
		LIMIT ?`, mountID, limit)
	if err != nil {
		return nil, err
	}

	var ids []int64
	var events []InboundEvent
	for rows.Next() {
		var id, tsNS int64
		var p string
		var del int
		if err := rows.Scan(&id, &p, &del, &tsNS); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
		if p != "" {
			events = append(events, InboundEvent{
				Path:    p,
				Deleted: del != 0,
				Time:    time.Unix(0, tsNS).UTC(),
			})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	if len(ids) > 0 {
		delStmt, err := tx.Prepare(`DELETE FROM inbound_spool WHERE id = ?`)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			if _, err := delStmt.Exec(id); err != nil {
				_ = delStmt.Close()
				return nil, err
			}
		}
		_ = delStmt.Close()
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	chmodDBSidecars(s.dbDir())
	return events, nil
}

func mergeInboundEvents(groups ...[]InboundEvent) []InboundEvent {
	latest := map[string]InboundEvent{}
	var order []string
	for _, events := range groups {
		for _, e := range events {
			if _, ok := latest[e.Path]; !ok {
				order = append(order, e.Path)
			}
			if prev, ok := latest[e.Path]; !ok || !e.Time.Before(prev.Time) {
				latest[e.Path] = e
			}
		}
	}
	if len(order) > inboundDrainMax {
		order = order[len(order)-inboundDrainMax:]
	}
	out := make([]InboundEvent, 0, len(order))
	for _, p := range order {
		out = append(out, latest[p])
	}
	return out
}

func (s *Store) legacyOwnerForgotten(mountID string) bool {
	if mountID == "" {
		return false
	}
	mountsPath := filepath.Join(filepath.Dir(filepath.Dir(s.dir)), "mounts.json")
	data, err := os.ReadFile(mountsPath)
	if err != nil {
		return false
	}
	var mounts map[string]struct {
		Path     string `json:"path"`
		VolumeID string `json:"volume_id"`
	}
	if err := json.Unmarshal(data, &mounts); err != nil {
		return false
	}
	ownerID := filepath.Base(s.dir)
	mi, enrolled := mounts[mountID]
	if !enrolled {
		return false
	}
	resolvedVol := mi.VolumeID
	if resolvedVol == "" {
		resolvedVol = mountID
	}
	if resolvedVol != ownerID {
		return false
	}
	ownerMI, ownerPresent := mounts[ownerID]
	if !ownerPresent {
		return true
	}
	data, err = os.ReadFile(filepath.Join(ownerMI.Path, ".bdrive", "config.json"))
	if err != nil {
		return true
	}
	var cfg struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return true
	}
	return cfg.ID != ownerID
}

// DrainInbound returns the queued batch from the legacy spool.
func (s *Store) DrainInbound() ([]InboundEvent, error) {
	return s.drainInboundMount("")
}

// DrainInboundForMount drains a mount-specific spool. Legacy spool events are
// also drained when present so older callers remain visible to the hook.
func (s *Store) DrainInboundForMount(mountID string) ([]InboundEvent, error) {
	if mountID == "" {
		return s.DrainInbound()
	}
	if err := validMountID(mountID); err != nil {
		return nil, err
	}
	mountEvents, err := s.drainInboundMount(mountID)
	if err != nil {
		return nil, err
	}
	var legacyEvents []InboundEvent
	if mountID == filepath.Base(s.dir) || s.legacyOwnerForgotten(mountID) {
		legacyEvents, err = s.drainInboundMount("")
		if err != nil {
			return nil, err
		}
	}
	return mergeInboundEvents(mountEvents, legacyEvents), nil
}
