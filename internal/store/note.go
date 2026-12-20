package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"time"
)

// Note is the shape of a transient per-volume/per-mount session note.
type Note struct {
	Text    string    `json:"text"`
	Expires time.Time `json:"expires,omitzero"` // zero = never expires
}

// SaveNote sets the session note. ttl > 0 bounds its life; empty text clears.
func (s *Store) SaveNote(text string, ttl time.Duration) error {
	return s.SaveNoteForMount("", text, ttl)
}

// ClearNote removes the session note.
func (s *Store) ClearNote() error {
	return s.ClearNoteForMount("")
}

// LoadNote returns the live session note, or "" if none is set or it has
// expired. Never errors: a missing or unreadable note is just no note.
func (s *Store) LoadNote() string {
	return s.LoadNoteForMount("")
}

// SaveNoteForMount sets a mount's session note without labeling sibling edits.
// The primary mount also keeps the legacy note visible to older callers.
func (s *Store) SaveNoteForMount(mountID, text string, ttl time.Duration) error {
	if err := validateOptionalMountID(mountID); err != nil {
		return err
	}
	if text == "" {
		return s.ClearNoteForMount(mountID)
	}
	if err := s.EnsureMigrated(); err != nil {
		return err
	}
	var expiresNS int64
	if ttl > 0 {
		expiresNS = time.Now().Add(ttl).UnixNano()
	}

	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen, note_text, note_expires_ns)
		VALUES (?, 0, 0, ?, ?)
		ON CONFLICT(mount_id) DO UPDATE SET note_text = excluded.note_text, note_expires_ns = excluded.note_expires_ns`,
		mountID, text, expiresNS,
	); err != nil {
		return err
	}
	if mountID != "" && mountID == filepath.Base(s.dir) {
		if _, err := tx.Exec(`INSERT INTO mount_meta(mount_id, has_cache, cache_gen, note_text, note_expires_ns)
			VALUES ('', 0, 0, ?, ?)
			ON CONFLICT(mount_id) DO UPDATE SET note_text = excluded.note_text, note_expires_ns = excluded.note_expires_ns`,
			text, expiresNS,
		); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}

// ClearNoteForMount removes a mount's note and its primary-mount legacy copy.
func (s *Store) ClearNoteForMount(mountID string) error {
	if err := validateOptionalMountID(mountID); err != nil {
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
	if _, err := tx.Exec(`UPDATE mount_meta SET note_text = '', note_expires_ns = 0 WHERE mount_id = ?`, mountID); err != nil {
		return err
	}
	if mountID != "" && mountID == filepath.Base(s.dir) {
		if _, err := tx.Exec(`UPDATE mount_meta SET note_text = '', note_expires_ns = 0 WHERE mount_id = ''`); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	chmodDBSidecars(s.dbDir())
	return nil
}

// LoadNoteForMount returns a live mount note. Only the primary mount may fall
// back to a legacy note, and only when its mount-specific note is absent.
func (s *Store) LoadNoteForMount(mountID string) string {
	if err := validateOptionalMountID(mountID); err != nil {
		return ""
	}
	if err := s.EnsureMigrated(); err != nil {
		return ""
	}
	loadOne := func(id string) (string, bool) {
		var text string
		var expNS int64
		err := s.db.r.QueryRow(`SELECT note_text, note_expires_ns FROM mount_meta WHERE mount_id = ?`, id).Scan(&text, &expNS)
		if err == sql.ErrNoRows || err != nil || text == "" {
			return "", false
		}
		if expNS != 0 && time.Now().UnixNano() > expNS {
			return "", false
		}
		return text, true
	}
	if text, ok := loadOne(mountID); ok {
		return text
	}
	if mountID != "" && mountID == filepath.Base(s.dir) {
		if text, ok := loadOne(""); ok {
			return text
		}
	}
	return ""
}
