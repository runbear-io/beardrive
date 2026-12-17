package store

import "context"

// Quarantine is the per-mount list of local contents the scan must never
// journal: path → sha256 of bytes a local writer refused to commit (the
// local MCP's compare-and-swap, when it could not put the other version
// back). It lives in the volume store, not in file permissions, so it holds
// across restarts and for any user, root included. The scan skips a path
// only while its content still hashes to the recorded sha; any other content
// is ordinary local work and syncs, which also ends the entry.

// LoadQuarantine reads the mount's quarantine: path → the set of refused
// shas at that path.
func (s *Store) LoadQuarantine(mountID string) (map[string][]string, error) {
	if err := validMountID(mountID); err != nil {
		return nil, err
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	rows, err := s.db.r.Query(`SELECT path, sha FROM quarantine WHERE mount_id = ? ORDER BY path, sha`, mountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var p, sha string
		if err := rows.Scan(&p, &sha); err != nil {
			return nil, err
		}
		out[p] = append(out[p], sha)
	}
	return out, rows.Err()
}

// SaveQuarantine writes it atomically. Callers hold the volume flock, which
// is what orders it against a scan.
func (s *Store) SaveQuarantine(mountID string, q map[string][]string) error {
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

	if _, err := tx.Exec(`DELETE FROM quarantine WHERE mount_id = ?`, mountID); err != nil {
		return err
	}
	if len(q) > 0 {
		stmt, err := tx.Prepare(`INSERT OR IGNORE INTO quarantine(mount_id, path, sha) VALUES (?, ?, ?)`)
		if err != nil {
			return err
		}
		for p, shas := range q {
			for _, sha := range shas {
				if _, err := stmt.Exec(mountID, p, sha); err != nil {
					_ = stmt.Close()
					return err
				}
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
