package journal

import "strings"

// ConflictSlug is the <who> in a conflict copy's name
// (<path>.bdrive-conflict-<who>-<utc>): per rune, everything outside
// [A-Za-z0-9_-] becomes '-', then clipped to 32 bytes. The ONE rule: the sync
// engine's copies (syncer.conflictName) and the hub's parked ones
// (webapp.conflictPath) both use it, and the browser mirrors it (frontend
// lib/conflict.ts conflictSlug). All three are pinned by
// testdata/conflict_slugs.json.
func ConflictSlug(name string) string {
	s := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		}
		return '-'
	}, name)
	if len(s) > 32 {
		s = s[:32] // all ASCII after the map, so bytes are characters
	}
	return s
}
