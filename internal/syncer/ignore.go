package syncer

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/store"
)

// IgnoreFile is the per-folder opt-out list at the mount root. It uses a
// gitignore-style syntax and, unlike the .bdrive settings file, syncs like any
// other file so every device shares the same rules.
const IgnoreFile = ".bdriveignore"

// Filter decides which paths sync. A path syncs when it is not ignored and,
// if an include list is set, matches at least one include pattern.
//
// Pattern syntax (a practical gitignore subset): one pattern per line,
// blank lines and #-comments skipped, `!` re-includes, a trailing `/`
// matches directories only, a `/` anywhere else anchors the pattern to the
// mount root (otherwise it matches at any depth), `*` matches within a path
// segment, `**` across segments, `?` a single character.
type Filter struct {
	ignore  []pattern
	include []pattern
	negated bool // any `!` rules → directory pruning is unsafe
	rawText string

	// nested holds subdirectories that are BearDrive mounts of their own
	// (they contain .bdrive/config.json), discovered during the scan walk.
	// A nested mount syncs through its own project: the parent never scans
	// into it, never materializes over it, and drops cached paths under it
	// without a delete op (same posture as newly ignored paths).
	nested []string
	// root is the mount folder, so the boundary can be resolved ON DISK
	// rather than only from what the scan walk happened to discover. The
	// walk stops at a pruned directory, so a nested mount inside one was
	// never discovered — and one pulled .bdriveignore that un-ignores that
	// directory then let this project write into another project's folder,
	// whose own daemon pushes the file on to ITS members. A project boundary
	// cannot depend on the ignore rules that were in force during the scan.
	root string
	// nestedMiss memoizes directories already checked and found not to be
	// mounts, so the disk check costs one stat per directory per cycle.
	nestedMiss map[string]bool

	// upGuard is the ignore rules this device has ACCEPTED, and it only ever
	// applies to what leaves the machine (SkipUp, i.e. the scan walk). See
	// SkipUp for why the upload direction needs a second opinion.
	upGuard []pattern
}

// AcceptRules installs the rules this device has accepted as the floor on what
// may be uploaded. Passing "" installs no floor.
func (f *Filter) AcceptRules(text string) { f.upGuard = compileRules(text) }

func (f *Filter) RawIgnoreText() string { return f.rawText }
func (f *Filter) HasUpGuard() bool      { return len(f.upGuard) > 0 }

// addNestedMount records a nested mount root (slash-relative to the parent
// mount) so Skip excludes everything under it for the rest of the cycle.
func (f *Filter) addNestedMount(rel string) {
	f.nested = append(f.nested, rel+"/")
}

func (f *Filter) underNestedMount(rel string) bool {
	for _, root := range f.nested {
		if strings.HasPrefix(rel, root) {
			return true
		}
	}
	return f.underMountOnDisk(rel)
}

// underMountOnDisk asks the filesystem whether any ancestor directory of rel
// is a mount of its own. This is the authoritative form of the question: the
// nested list is only what a walk under one particular set of rules found.
func (f *Filter) underMountOnDisk(rel string) bool {
	if f.root == "" {
		return false
	}
	dir := path.Dir(rel)
	for dir != "." && dir != "/" && dir != "" {
		if f.nestedMiss[dir] {
			dir = path.Dir(dir)
			continue
		}
		if config.IsMount(filepath.Join(f.root, filepath.FromSlash(dir))) {
			f.addNestedMount(dir) // remembered for the rest of the cycle
			return true
		}
		if f.nestedMiss == nil {
			f.nestedMiss = map[string]bool{}
		}
		f.nestedMiss[dir] = true
		dir = path.Dir(dir)
	}
	return false
}

type pattern struct {
	re        *regexp.Regexp
	negate    bool
	lit       string
	slashLit  string
	exactSeg  string
	segPrefix string
	segSuffix string
	segInfix  string
	anchored  bool
	dirOnly   bool
}

// LoadFilter builds the filter for a folder from its .bdriveignore (if any)
// plus the include list from the .bdrive settings file — the exact rules the
// sync cycle applies, for callers outside the cycle (e.g. `bdrive read-log`
// deciding whether an agent-read path is part of the project).
func LoadFilter(folder string, include []string) (*Filter, error) {
	return loadFilter(folder, include)
}

// readRegularIgnoreFile treats sync policy as regular-file content, never as
// the target of a symlink. Only a missing entry means no local rules; a
// non-regular policy fails closed so exclusions cannot silently disappear.
func readRegularIgnoreFile(folder string) ([]byte, error) {
	abs := filepath.Join(folder, IgnoreFile)
	f, _, err := store.OpenRegularUnderRoot(folder, abs)
	if errors.Is(err, store.ErrNotRegular) {
		return nil, fmt.Errorf("%s must be a regular file: %w", IgnoreFile, err)
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(f)
}

// loadFilter builds the filter for a folder from its .bdriveignore (if any)
// plus the include list from the .bdrive settings file.
func loadFilter(folder string, include []string) (*Filter, error) {
	f := &Filter{root: folder}
	for _, line := range include {
		if p, ok := compile(line); ok {
			f.include = append(f.include, p)
		}
	}
	data, err := readRegularIgnoreFile(folder)
	if err != nil {
		if os.IsNotExist(err) {
			return f, nil
		}
		return nil, err
	}
	f.rawText = string(data)
	for _, p := range compileRules(f.rawText) {
		f.ignore = append(f.ignore, p)
		if p.negate {
			f.negated = true
		}
	}
	return f, nil
}

// compileRules parses the ignore dialect out of a whole file's text. Split out
// so the accepted-rules floor (SkipUp) is parsed by the same code as the live
// rules rather than by a second copy of the dialect.
func compileRules(text string) []pattern {
	var out []pattern
	for _, line := range strings.Split(text, "\n") {
		if p, ok := compile(line); ok {
			out = append(out, p)
		}
	}
	return out
}

// vouchedFloor is the accepted-rules floor for a device whose store.SyncState
// predates the IgnoreAccepted/IgnorePulled pair — an upgrade, where the
// provenance of the rules on disk is genuinely unknown and the pair cannot say.
//
// It keeps every exclusion (an exclusion can only narrow, which is always safe)
// and judges each widening — each `!` line — against what this mount is ALREADY
// syncing:
//
//   - a negation that re-includes a path already in the materialization cache is
//     kept. This device is demonstrably syncing that path already, so the rule
//     exposes nothing that has not left this machine before. That is the
//     `bdrive init --only` / `bdrive scope add` case: the managed block is `/*`
//     plus one `!dir/` per synced folder, and dropping those would have stopped
//     an upgraded device uploading anything at all.
//   - a negation that re-includes a path this device has never synced is
//     dropped. That is round 13's attack exactly — a teammate's `!.env` reaching
//     a file that has never been shared — and it is the one shape an upgraded
//     device would otherwise adopt as its own.
//
// A `!` line the local user wrote themselves for a path they have not yet synced
// comes back the next time they save the file (that save is the authorship
// gesture the whole design rests on).
func vouchedFloor(text string, synced []string) string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		p, ok := compile(line)
		if ok && p.negate && !matchesAny(p, synced) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func matchesAny(p pattern, paths []string) bool {
	for _, rel := range paths {
		if p.match(rel) {
			return true
		}
	}
	return false
}

func (p pattern) match(rel string) bool {
	if p.exactSeg != "" {
		if p.anchored {
			if p.dirOnly {
				return strings.HasPrefix(rel, p.segPrefix)
			}
			return rel == p.exactSeg || strings.HasPrefix(rel, p.segPrefix)
		}
		if p.dirOnly {
			return strings.HasPrefix(rel, p.segPrefix) || strings.Contains(rel, p.segInfix)
		}
		return rel == p.exactSeg ||
			strings.HasPrefix(rel, p.segPrefix) ||
			strings.HasSuffix(rel, p.segSuffix) ||
			strings.Contains(rel, p.segInfix)
	}
	if p.lit != "" {
		if p.slashLit != "" {
			if !strings.HasPrefix(rel, p.lit) && !strings.Contains(rel, p.slashLit) {
				return false
			}
		} else if !strings.Contains(rel, p.lit) {
			return false
		}
	}
	return p.re.MatchString(rel)
}

// EscapeIgnore turns a literal project-relative path into a rule line that
// matches that path and nothing else. It is compile's inverse and lives beside
// it on purpose: a caller that spells the escaping itself is a second
// definition of the dialect, which is how `bdrive forget <name>` came to write
// a glob, a negation or a comment depending on what a teammate had named a
// file.
func EscapeIgnore(rel string) string {
	var b strings.Builder
	for i := 0; i < len(rel); i++ {
		switch c := rel[i]; c {
		case '\\', '*', '?':
			b.WriteByte('\\')
			b.WriteByte(c)
		case '!', '#':
			// Only meaningful at the start of a line, but escaping them
			// everywhere costs nothing and needs no positional reasoning.
			b.WriteByte('\\')
			b.WriteByte(c)
		case ' ', '\t', '\r', '\n', '\v', '\f':
			// Whitespace is a metacharacter here too: compile trims it off
			// both ends, so "notes/a " unescaped is the rule for "notes/a" —
			// a DIFFERENT file, a sibling, which `bdrive forget` then prunes
			// from the hub. A trailing space is a legal filename everywhere
			// beardrive runs, and filenames in a synced project are chosen by
			// whoever syncs into it. Escaping it everywhere keeps the same
			// no-positional-reasoning rule as `!` and `#`.
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// trimRuleSpace strips the padding around a rule line, EXCEPT whitespace a
// backslash protects — the dialect's own escape, and the only way EscapeIgnore
// can write a filename that legally ends in a space. Trimming it anyway made
// the rule name the sibling one character shorter.
func trimRuleSpace(line string) string {
	line = strings.TrimLeft(line, " \t\r\n\v\f")
	for len(line) > 0 && strings.ContainsRune(" \t\r\n\v\f", rune(line[len(line)-1])) {
		// An odd run of backslashes before the byte escapes it.
		n := 0
		for n < len(line)-1 && line[len(line)-2-n] == '\\' {
			n++
		}
		if n%2 == 1 {
			break
		}
		line = line[:len(line)-1]
	}
	return line
}

// compile turns one pattern line into a regexp over slash-separated paths.
// The regexp also matches everything under a matched directory. Returns
// ok=false for blanks, comments, and invalid patterns.
func compile(line string) (pattern, bool) {
	line = trimRuleSpace(line)
	if line == "" || strings.HasPrefix(line, "#") {
		return pattern{}, false
	}
	var p pattern
	if strings.HasPrefix(line, "!") {
		p.negate = true
		line = trimRuleSpace(line[1:])
	}
	if line == "" {
		return pattern{}, false
	}
	body := line
	for len(body) > 0 && body[0] == '/' {
		p.anchored = true
		body = body[1:]
	}
	for len(body) > 0 && body[len(body)-1] == '/' {
		n := 0
		for i := len(body) - 2; i >= 0 && body[i] == '\\'; i-- {
			n++
		}
		if n%2 == 1 {
			break
		}
		p.dirOnly = true
		body = body[:len(body)-1]
	}
	if body == "" {
		return pattern{}, false
	}
	for i := 0; i < len(body); i++ {
		if body[i] == '\\' {
			i++
		} else if body[i] == '/' {
			p.anchored = true
		}
	}

	var b strings.Builder
	if p.anchored {
		b.WriteString("^")
	} else {
		b.WriteString("(?:^|/)")
	}
	var literal, unescaped strings.Builder
	litStart, litEnd := -1, -1
	flushLiteral := func(end int) {
		if literal.Len() == 0 {
			return
		}
		start := end - literal.Len()
		if litStart < 0 || literal.Len() > litEnd-litStart {
			litStart, litEnd = start, end
			p.lit = literal.String()
		}
		literal.Reset()
	}
	wildcard := false
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '\\':
			if i+1 < len(body) {
				i++
			}
			literal.WriteByte(body[i])
			unescaped.WriteByte(body[i])
			b.WriteString(regexp.QuoteMeta(body[i : i+1]))
		case '*':
			flushLiteral(i)
			wildcard = true
			if i+1 < len(body) && body[i+1] == '*' {
				b.WriteString(".*")
				i++
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			flushLiteral(i)
			wildcard = true
			b.WriteString("[^/]")
		default:
			literal.WriteByte(body[i])
			unescaped.WriteByte(body[i])
			b.WriteString(regexp.QuoteMeta(body[i : i+1]))
		}
	}
	flushLiteral(len(body))
	if p.dirOnly && p.lit != "" && litEnd == len(body) {
		p.lit += "/"
	}
	if !p.anchored && litStart == 0 && p.lit != "" {
		p.slashLit = "/" + p.lit
	}
	if !wildcard {
		p.exactSeg = unescaped.String()
		p.segPrefix = p.exactSeg + "/"
		if !p.anchored {
			p.segSuffix = "/" + p.exactSeg
			p.segInfix = "/" + p.exactSeg + "/"
		}
	}
	if p.dirOnly {
		b.WriteString("/.*$") // must match something *inside* the directory
	} else {
		b.WriteString("(?:/.*)?$")
	}
	re, err := regexp.Compile(b.String())
	if err != nil {
		return pattern{}, false
	}
	p.re = re
	return p, true
}

// Skip reports whether a file path should not sync.
func (f *Filter) Skip(rel string) bool {
	if rel == IgnoreFile {
		return false // the ignore file itself always syncs so devices share rules
	}
	return f.underNestedMount(rel) || f.excludedByRules(rel)
}

// excludedByRules depends only on the include and ignore patterns. A nested
// mount, in contrast, can disappear between two otherwise identical cycles.
func (f *Filter) excludedByRules(rel string) bool {
	if f.ignoredFile(rel) {
		return true
	}
	if len(f.include) == 0 {
		return false
	}
	for _, p := range f.include {
		if p.match(rel) {
			return false
		}
	}
	return true
}

// SkipUp is Skip for the UPLOAD direction: a path syncs out of this machine
// only if neither the live rules nor the rules this device has ACCEPTED
// exclude it.
//
// .bdriveignore syncs, deliberately — scope is team-wide, and round 4 made
// `sync --prune` refuse when `!` rules are present precisely because of that.
// That reasoning covered DELETION. Nobody asked what a pulled negation does to
// the SCAN, and the answer was that one member adding `!.env` to the shared
// file uploaded every other member's local .env on their next cycle: a file
// that had never been shared, with no prompt and no local change. The runbook
// recommends `bdrive init . --only docs,notes` for a repository, which puts the
// WHOLE repo under the mount with only this synced, teammate-writable file
// holding the rest of it back.
//
// The asymmetry is the fix, not a ban on shared rules:
//
//   - Pulled rules that NARROW apply immediately, both directions. A teammate
//     excluding something takes effect everywhere, as designed.
//   - Pulled rules that WIDEN apply to materialize (a peer's scope decision
//     still delivers their files down) but not to scan. Widening what leaves
//     your disk is a local decision.
//   - A device ACCEPTS the current rules the moment it authors them itself —
//     `bdrive init --only`, `bdrive scope add/rm`, or editing the file by hand.
//     That is the acknowledgement, and it is the same act in every case: this
//     machine's user changed the shared rules.
//
// A device joining a project has accepted nothing, so the floor excludes
// nothing and the pulled rules stand on their own — team-wide scope still
// works for a new member, which is what a blanket "ignore pulled negations"
// would have broken.
func (f *Filter) SkipUp(rel string) bool {
	if f.Skip(rel) {
		return true
	}
	if rel == IgnoreFile || len(f.upGuard) == 0 {
		return false
	}
	return ignoredBy(f.upGuard, rel)
}

// Negated reports whether any `!` rule is in play. Scope narrowing is
// written as negation rules, so this is how callers tell "these rules
// exclude a few things" from "these rules exclude everything but a few
// things" — the difference between a safe prune and a destructive one.
func (f *Filter) Negated() bool { return f.negated }

// PruneDir reports whether a whole directory can be skipped during the
// scan walk. Pruning is conservative: never with `!` rules (a child could
// be re-included) or an include list (a deep child could match).
func (f *Filter) PruneDir(rel string) bool {
	if f.negated || len(f.include) > 0 {
		return false
	}
	return f.ignoredFile(rel + "/")
}

// ignoredFile applies the ignore rules in order; the last match wins, so
// `!` patterns can re-include what an earlier pattern excluded.
func (f *Filter) ignoredFile(rel string) bool { return ignoredBy(f.ignore, rel) }

func ignoredBy(pats []pattern, rel string) bool {
	for i := len(pats) - 1; i >= 0; i-- {
		if pats[i].match(rel) {
			return !pats[i].negate
		}
	}
	return false
}
