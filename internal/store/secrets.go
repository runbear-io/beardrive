package store

import (
	"context"
	"encoding/json"

	"github.com/runbear-io/beardrive/internal/secrets"
)

// The secrets record is what a cycle's credential findings survive in. The scan
// flags a file the moment it changes; the two surfaces that report it —
// `bdrive status` and the agent hook — run minutes later, long after that file
// stopped changing and the cheap size+mtime path stopped reading it.

// LoadSecrets returns the findings recorded for each mount-relative path.
func (s *Store) LoadSecrets(mountID string) (map[string][]secrets.Finding, error) {
	if err := validMountID(mountID); err != nil {
		return nil, err
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT path, findings_json FROM secrets WHERE mount_id = ?`, mountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string][]secrets.Finding{}
	for rows.Next() {
		var rel, raw string
		if err := rows.Scan(&rel, &raw); err != nil {
			return nil, err
		}
		if !cleanRel(rel) {
			continue
		}
		var findings []secrets.Finding
		if err := json.Unmarshal([]byte(raw), &findings); err != nil {
			return nil, err
		}
		if len(findings) == 0 {
			continue
		}
		out[rel] = findings
	}
	return out, rows.Err()
}

func (s *Store) SaveSecrets(mountID string, f map[string][]secrets.Finding) error {
	if err := validMountID(mountID); err != nil {
		return err
	}
	if err := s.EnsureMigrated(); err != nil {
		return err
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`DELETE FROM secrets WHERE mount_id = ?`, mountID); err != nil {
		return err
	}
	if len(f) > 0 {
		stmt, err := tx.Prepare(`INSERT INTO secrets(mount_id, path, findings_json) VALUES (?, ?, ?)`)
		if err != nil {
			return err
		}
		for rel, findings := range f {
			if !cleanRel(rel) || len(findings) == 0 {
				continue
			}
			raw, err := json.Marshal(findings)
			if err != nil {
				_ = stmt.Close()
				return err
			}
			if _, err := stmt.Exec(mountID, rel, string(raw)); err != nil {
				_ = stmt.Close()
				return err
			}
		}
		_ = stmt.Close()
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}
