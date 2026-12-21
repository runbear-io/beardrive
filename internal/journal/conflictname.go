package journal

import (
	"path"
	"regexp"
	"strings"
	"time"
)

// A conflict copy's name keeps the file's ending last, so it still opens in
// the app the original does: plan.md → plan.bdrive-conflict-<who>-<utc>.md.
// Copies made before that (plan.md.bdrive-conflict-<who>-<utc>) are still
// recognized, everywhere. The name is never part of Replay or Less; it only
// names a new file, so changing it changes nothing any device converges to.
//
// The ONE rule: the sync engine (syncer.conflictName), the hub's parked
// copies (webapp.conflictPath) and the browser (frontend lib/conflict.ts)
// all build and parse through it, pinned by testdata/conflict_names.json.

// ConflictMarker is in the base name of every conflict copy, either shape.
const ConflictMarker = ".bdrive-conflict-"

// ConflictStampLayout is the second a conflict copy's <utc> names.
const ConflictStampLayout = "20060102T150405Z"

// maxConflictExt bounds the ending moved past the marker; a longer one (not
// really an ending) stays in the stem.
const maxConflictExt = 16

var conflictRe = regexp.MustCompile(`\.bdrive-conflict-([A-Za-z0-9_-]{0,32})-(\d{8}T\d{6}Z)(\.[^./]{1,15})?$`)

// conflictExt is the ending of base moved past the marker, "" for none.
// A dotfile's name (.env) is its stem, not an ending.
func conflictExt(base string) string {
	ext := path.Ext(base)
	if len(ext) < 2 || len(ext) > maxConflictExt || ext == base {
		return ""
	}
	return ext
}

// ConflictName is the name the version of p that who wrote at t is kept
// under. Every variable part is bounded so the base stays a name every
// filesystem accepts (NAME_MAX 255): who is slugged, the stem clipped.
func ConflictName(p, who string, t time.Time) string {
	dir, base := path.Split(p)
	ext := conflictExt(base)
	stem := strings.TrimSuffix(base, ext)
	suffix := ConflictMarker + ConflictSlug(who) + "-" + t.UTC().Format(ConflictStampLayout)
	if n := 255 - len(suffix) - len(ext); len(stem) > n {
		stem = stem[:max(n, 0)]
	}
	return dir + stem + suffix + ext
}

// LegacyConflictName is the shape copies had before the ending moved last
// (<path>.bdrive-conflict-<who>-<utc>), for a check that a copy already
// exists under it.
func LegacyConflictName(p, who string, t time.Time) string {
	suffix := ConflictMarker + ConflictSlug(who) + "-" + t.UTC().Format(ConflictStampLayout)
	dir, base := path.Split(p)
	if n := 255 - len(suffix); len(base) > n {
		base = base[:max(n, 0)]
	}
	return dir + base + suffix
}

// ParseConflictName reports whether p is a conflict copy, of either shape,
// and of which path, by whom and when.
func ParseConflictName(p string) (original, who string, at time.Time, ok bool) {
	loc := conflictRe.FindStringSubmatchIndex(p)
	if loc == nil || loc[0] == 0 {
		return "", "", time.Time{}, false
	}
	original = p[:loc[0]]
	if strings.HasSuffix(original, "/") {
		return "", "", time.Time{}, false
	}
	if loc[6] >= 0 {
		original += p[loc[6]:loc[7]]
	}
	at, err := time.Parse(ConflictStampLayout, p[loc[4]:loc[5]])
	if err != nil {
		return "", "", time.Time{}, false
	}
	return original, p[loc[2]:loc[3]], at.UTC(), true
}

// ConflictPrefixes are the prefixes every conflict copy of orig starts with,
// one per shape (one when orig has no ending). A prefix also matches copies
// of other paths (plan.bdrive-conflict- holds plan.txt's too), so a caller
// still checks ParseConflictName's original.
func ConflictPrefixes(orig string) []string {
	legacy := orig + ConflictMarker
	ext := conflictExt(path.Base(orig))
	if ext == "" {
		return []string{legacy}
	}
	return []string{strings.TrimSuffix(orig, ext) + ConflictMarker, legacy}
}

// ShiftConflictName is a conflict copy's name moved step seconds on, in its
// own shape, and whether name is one at all.
func ShiftConflictName(name string, step int) (string, bool) {
	loc := conflictRe.FindStringSubmatchIndex(name)
	if loc == nil || loc[0] == 0 {
		return "", false
	}
	at, err := time.Parse(ConflictStampLayout, name[loc[4]:loc[5]])
	if err != nil {
		return "", false
	}
	return name[:loc[4]] + at.Add(time.Duration(step)*time.Second).UTC().Format(ConflictStampLayout) + name[loc[5]:], true
}
