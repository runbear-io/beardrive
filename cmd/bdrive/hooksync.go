package main

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/runbear-io/beardrive/internal/daemon"
	"github.com/runbear-io/beardrive/internal/secrets"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/syncer"
)

// `bdrive sync --hook <label>` is the agent-hook flavor of sync, run by the
// Claude Code UserPromptSubmit hook at every turn start. It does three
// things: pulls (a normal cycle, or nothing when the mount's daemon is
// running and already keeping it current), stamps the session note so every
// change this turn is attributed to the agent session, and — the part that keeps
// agents current no matter how stale their skill copy is — emits the
// project's gated-link formula as additionalContext, so the agent can
// append a hub link to any synced file path it mentions.
//
// One run can cover several mounts (a repo root whose wiki/ and docs/ are
// separate projects, see syncTargets), and the hook's stdout contract is a
// single JSON object — so every mount's link goes into one context, keyed
// by the path prefix an agent sees. Emitting only the first mount's URL
// made agents hang one project's base URL on another project's paths.
//
// Everything is best-effort: a hook must never fail the turn, so every
// error path is a silent, successful exit.

// hookNoteTTL mirrors `bdrive sync --note-ttl`'s default: the daemon's own
// scans keep stamping this session's changes for a while.
const hookNoteTTL = 30 * time.Minute

// hookLink pairs the path prefix an agent writes with the hub URL that
// prefix maps to, and carries what this mount pulled in since the last turn.
type hookLink struct {
	prefix string // "wiki/", or "" when the hook ran at or inside the mount
	base   string // https://hub/<project-id>[/<the run folder's subpath>]
	sub    string // the run folder's mount-relative path, "" at or above the mount
	paths  []store.InboundEvent
	// secrets is what the last cycle that read these files found in them.
	// Read from the store rather than the Result for the same reason paths
	// is: the daemon usually scanned the agent's write seconds ago, so this
	// cycle's own scan sees an unchanged file and finds nothing.
	secrets map[string][]secrets.Finding
	// lazy names where lazy mode keeps files on the hub (see lazyFolders).
	lazy lazySummary
	held int // deletes the large-delete hold is keeping back
}

// hookChangedMax caps the changed-file list the turn pays for. Past it the
// tail is a count — the first cycle on a fresh mount materializes the whole
// project, and no turn should carry that.
const hookChangedMax = 20

// hookSessionID reads the platform's event JSON from stdin — once per run,
// since stdin can only be consumed once and the sync loop may cover several
// mounts.
func hookSessionID(cmd *cobra.Command) string {
	data, _ := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 1<<20))
	return eventSessionID(data)
}

// eventSessionID is that parse over an already-read payload — `bdrive
// read-log` consumes the same stdin for its own reasons and tags every read
// it spools with the same id, which is what lets the hub join a run's reads
// to its writes.
func eventSessionID(data []byte) string {
	var event struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(data, &event) // malformed input: just sync
	return event.SessionID
}

// hookPullFresh is how recent the daemon's pulled marker must be for a hook
// to leave the sync to it. The daemon renews the marker every 5 s while its
// change stream is alive (daemon.vouchRefresh), so this is two missed renewals.
const hookPullFresh = 15 * time.Second

// hookReadSeam, when set by a test, runs between the hook's read of the store
// and its second look at the marker.
var hookReadSeam func()

// hookCycleWait bounds how long a hook waits for a daemon cycle in flight
// before running its own cycle, which waits on the same lock unbounded.
var hookCycleWait = 5 * time.Second

// daemonCurrent reports whether this volume's daemon can stand in for a
// hook's own cycle on mountID: the daemon holding the lock now is the one
// whose pulled marker lists the mount, renewed within hookPullFresh. The check
// runs under the volume lock, taken once any cycle in flight has finished, and
// on true the caller keeps holding it (release) while it reads the store: no
// daemon cycle can start between the check and the read, so the files, the
// inbound spool and the marker the hook sees are one finished pass's result.
func daemonCurrent(st *store.Store, mountID string) (release func(), ok bool) {
	if _, running := daemon.Running(st.Dir()); !running {
		return nil, false
	}
	unlock, locked := st.LockWithin(hookCycleWait)
	if !locked {
		return nil, false
	}
	if !vouched(st, mountID) {
		unlock()
		return nil, false
	}
	return unlock, true
}

// vouched reports whether the daemon holding the lock now vouches for mountID.
// Asked again by a caller still holding the volume lock from daemonCurrent, it
// is also whether a peer's announcement arrived since: hearing one clears the
// marker, and only a daemon cycle, which needs that lock, can write it again.
func vouched(st *store.Store, mountID string) bool {
	pid, running := daemon.Running(st.Dir())
	p := store.LoadPulled(st.Dir())
	return running && pid > 0 && p.PID == pid && p.Covers(mountID) && p.FreshWithin(hookPullFresh)
}

// hookSync is one mount's contribution to the turn: where its files live on
// the hub, and which of them moved since the last turn.
type hookSync struct {
	base    string
	paths   []store.InboundEvent
	secrets map[string][]secrets.Finding
	lazy    lazySummary
	held    int
}

// lazySummary is what the turn is told about files lazy mode keeps on the
// hub: how many, and the top-level folders holding the most of them.
type lazySummary struct {
	files   int
	folders []string // mount-relative, "" for the root, most files first
}

// lazyFoldersShown caps the folders the hint names; it is paid every turn.
const lazyFoldersShown = 5

func lazyFolders(ix *syncer.Index) lazySummary {
	var sum lazySummary
	count := map[string]int{}
	for rel, fs := range ix.Files {
		if ix.Materialized(rel) || !ix.Lazy.Applies(rel, fs.Size) {
			continue
		}
		sum.files++
		top := ""
		if i := strings.IndexByte(rel, '/'); i >= 0 {
			top = rel[:i+1]
		}
		count[top]++
	}
	for f := range count {
		sum.folders = append(sum.folders, f)
	}
	sort.Slice(sum.folders, func(i, j int) bool {
		a, b := sum.folders[i], sum.folders[j]
		return count[a] > count[b] || count[a] == count[b] && a < b
	})
	return sum
}

// hookLazy is the one line that tells an agent its own file tools cannot see
// some of the project, and what to use instead.
func hookLazy(links []hookLink) string {
	var n int
	var where []string
	for _, l := range links {
		n += l.lazy.files
		for _, f := range l.lazy.folders {
			if len(where) == lazyFoldersShown {
				break
			}
			p := l.prefix + f
			if p == "" {
				p = "./"
			}
			where = append(where, "`"+p+"`")
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("Lazy mode keeps %s on the hub, not on disk (mostly in %s): your own Read/Grep tools cannot see them — read and search them with `bdrive cat <path>`, `bdrive ls <folder>` and `bdrive grep <pattern>`, or the `bdrive mcp` tools (`read`); `bdrive open --no-launch <path>` puts one on disk.",
		plural(n, "large file"), strings.Join(where, ", "))
}

// runHookSync syncs one mount and reports its hub base URL, if it has one,
// plus the peer changes waiting for this turn. With cycle false it never runs
// a cycle of its own: it reports what the mount's daemon has recorded so far.
func runHookSync(cmd *cobra.Command, target, sessionID, label string, cycle bool) (hookSync, bool) {
	sess, proj, err := openSession(cmd.Context(), target, false)
	if err != nil {
		return hookSync{}, false // not a mount / no session: fast no-op
	}
	defer closeSession(sess)

	if sessionID != "" {
		note := label + " session " + sessionID
		if err := sess.Store.SaveNoteForMount(sess.MountID, note, hookNoteTTL); err == nil {
			sess.Note = note
		}
		// The hook is the ONLY writer of Op.Session — `bdrive sync --note`
		// cannot reach it, which is what makes a run card's identity
		// un-forgeable. Unlike the note it is not persisted with a TTL: a
		// later daemon scan should not credit its own changes to a session
		// that has moved on.
		sess.SessionID = sessionID
	}

	// The pull — unless this mount's daemon is running and pulled from the
	// hub moments ago, in which case it has already journaled the tree and
	// the files on disk are current, and a cycle here would only walk every
	// file again on every turn. What the turn needs from that
	// work (the inbound spool, the secret findings, the note it stamps) is
	// all in the store. Offline is fine — the link formula below is still
	// valid for teammates who are online.
	//
	// Drained after the cycle, not from its Result: in the ordinary case the
	// daemon materialized the peer's change seconds ago, so this cycle saw
	// nothing and the spool is where the record is. Errors are ignored — the
	// links matter more than the list.
	//
	// Secret findings are not drained: they are state, not events. They stand
	// until the file changes without them, so every turn sees the ones still
	// true.
	var paths []store.InboundEvent
	var found map[string][]secrets.Finding
	// Without a cycle to skip there is no reason to wait up to hookCycleWait
	// on the volume lock, once per mount: a home folder sits above many.
	var release func()
	current := false
	if cycle {
		release, current = daemonCurrent(sess.Store, sess.MountID)
	}
	if current {
		paths, _ = sess.Store.DrainInboundForMount(sess.MountID)
		found, _ = sess.Store.LoadSecrets(sess.MountID)
		if hookReadSeam != nil {
			hookReadSeam()
		}
		// Asked once every read is done: an announcement heard before then
		// names a push the files may not hold yet, and the turn pulls it
		// itself, keeping what it drained. One heard after it is a push that
		// landed after this turn read, as it would be after a pull here.
		if vouched(sess.Store, sess.MountID) {
			defer release()
		} else {
			release()
			current = false
		}
	}
	if !current {
		if cycle {
			attachRemote(cmd.Context(), sess, proj)
			if _, err := sess.Cycle(cmd.Context()); err != nil {
				return hookSync{}, false // never break the turn
			}
		}
		more, _ := sess.Store.DrainInboundForMount(sess.MountID)
		paths = append(paths, more...)
		found, _ = sess.Store.LoadSecrets(sess.MountID)
	}

	server, projectID, err := splitHubRemote(proj.Remote)
	if err != nil {
		return hookSync{}, false // non-hub remote: nothing to link to
	}
	h := hookSync{base: server + "/" + projectID, paths: paths, secrets: found}
	if st, err := sess.Store.LoadSync(); err == nil {
		h.held = st.HeldDeletes[sess.MountID]
	}
	if proj.Lazy.Enabled {
		if ix, err := sess.LoadIndex(); err == nil {
			h.lazy = lazyFolders(ix)
		}
	}
	return h, true
}

// hookLinkFor places one mount relative to the folder the hook ran in.
// Agents write paths as they see them from that folder, so the mount's
// position there is what turns a path into a URL: a mount BELOW the folder
// contributes a prefix to strip, while a run INSIDE a mount contributes a
// subpath that belongs in the base instead (there is no prefix to strip —
// every path the agent writes is already inside the mount).
func hookLinkFor(folder, target, base string) hookLink {
	// resolvePath: registry paths and the run folder can name the same
	// directory through different symlinks (macOS /tmp).
	rel, err := filepath.Rel(resolvePath(folder), resolvePath(target))
	if err != nil {
		return hookLink{base: base}
	}
	rel = filepath.ToSlash(rel)
	switch {
	case rel == ".":
		return hookLink{base: base}
	case rel == ".." || strings.HasPrefix(rel, "../"):
		sub, err := filepath.Rel(resolvePath(target), resolvePath(folder))
		if err != nil {
			return hookLink{base: base}
		}
		return hookLink{
			base: base + "/" + encodePathSegments(filepath.ToSlash(sub)),
			sub:  filepath.ToSlash(sub),
		}
	default:
		return hookLink{prefix: rel + "/", base: base}
	}
}

// emitHookContext writes the turn's additionalContext — one JSON object, no
// matter how many mounts the run covered.
func emitHookContext(cmd *cobra.Command, links []hookLink) {
	if len(links) == 0 {
		return
	}

	// Shared tail: what the links mean and when NOT to use them.
	const tail = "These links require hub sign-in + project membership, so they are safe to paste anywhere internal. " +
		"Only link files that actually sync (inside the shared scope, not ignored); keep paths inside code blocks or commands plain; give a raw URL only when the user needs to paste it outside this conversation. " +
		"`bdrive share <file>` mints PUBLIC no-account links — use it only when the user explicitly asks for a public link."

	var context string
	if len(links) == 1 && links[0].prefix == "" {
		// The common case: one project, paths already relative to its root.
		// Kept as short as possible — this is paid on every turn.
		b := links[0].base
		context = fmt.Sprintf(
			"beardrive: this folder syncs to %s (the project's hub page; files are at %s/<url-encoded path>). "+
				"Link convention: whenever you mention a synced file's path in prose, append its gated hub link on an emoji, formatted exactly as: `<path>` [🔗](%s/<url-encoded path>) — the path stays plain text, the hyperlink goes on the emoji only. "+
				"The URL path is the file's path relative to this folder, with each segment percent-encoded and the `/` separators left literal. "+
				tail, b, b, b)
	} else {
		parts := make([]string, len(links))
		for i, l := range links {
			p := l.prefix
			if p == "" {
				p = "./"
			}
			parts[i] = fmt.Sprintf("`%s` → %s", p, l.base)
		}
		context = fmt.Sprintf(
			"beardrive: hub URLs for the synced folders here — %s. "+
				"Link convention: whenever you mention a synced file's path in prose, append its gated hub link on an emoji, formatted exactly as: `<path>` [🔗](<that folder's URL>/<url-encoded path within it>) — the path stays plain text, the hyperlink goes on the emoji only. "+
				"Pick the folder whose prefix above matches the path longest, strip that prefix, then percent-encode each remaining segment and leave the `/` separators literal. A path matching none of these folders is not synced — do not link it, and never hang one folder's path on another folder's URL. "+
				tail, strings.Join(parts, ", "))
	}

	if changed := hookChanged(links); changed != "" {
		context += " " + changed
	}
	if lazy := hookLazy(links); lazy != "" {
		context += " " + lazy
	}
	if found := hookSecrets(links); found != "" {
		context += " " + found
	}
	if held := hookHeld(links); held != "" {
		context += " " + held
	}

	out := map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "UserPromptSubmit",
			"additionalContext": context,
		},
	}
	enc, err := json.Marshal(out)
	if err != nil {
		return
	}
	fmt.Fprintln(cmd.OutOrStdout(), string(enc))
}

// hookChanged renders what teammates' devices pulled in since the last turn:
// the whole point of the spool, and the only defense an agent has against
// rewriting a file that moved underneath it. Advisory — nothing blocks.
//
// Each path is translated into what the agent sees from the folder the hook
// ran in, using the same placement hookLinkFor computed for the links: a
// mount below that folder prepends its prefix, a run inside a mount strips
// its own subpath (and paths outside it are not the agent's to re-read).
func hookChanged(links []hookLink) string {
	var paths []string
	over := 0
	for _, l := range links {
		for _, e := range l.paths {
			p, ok := hookAgentPath(l, e.Path)
			if !ok {
				continue
			}
			if len(paths) >= hookChangedMax {
				over++
				continue
			}
			if e.Deleted {
				p += " (deleted)"
			}
			paths = append(paths, "`"+p+"`")
		}
	}
	if len(paths) == 0 {
		return ""
	}
	s := "Changed since your last turn by a teammate or another device — re-read before editing: " + strings.Join(paths, ", ")
	if over > 0 {
		s += fmt.Sprintf(", +%d more", over)
	}
	return s + "."
}

// hookAgentPath maps one mount-relative spool path to the path an agent
// writes, reporting false for paths the agent cannot reach from here.
func hookAgentPath(l hookLink, path string) (string, bool) {
	switch {
	case l.prefix != "":
		return l.prefix + path, true
	case l.sub != "":
		// The session runs inside the mount: its own subpath is implicit in
		// every path it writes, so strip it — and a sibling folder's file is
		// outside this session's view entirely.
		rest, ok := strings.CutPrefix(path, l.sub+"/")
		return rest, ok
	default:
		return path, true
	}
}

// hookHeld tells the turn that the large-delete hold is keeping deletes back,
// so an agent that just deleted files does not assume they synced.
func hookHeld(links []hookLink) string {
	var parts []string
	for _, l := range links {
		if l.held > 0 {
			p := l.prefix
			if p == "" {
				p = "./"
			}
			parts = append(parts, fmt.Sprintf("%s in `%s`", plural(l.held, "delete"), p))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "BearDrive is holding " + strings.Join(parts, ", ") + " (too many deletes in a short time): they have NOT synced. Ask the user before running `bdrive sync --confirm-deletes`; restoring the files releases the hold."
}

// hookSecrets tells the turn which synced files looked like they hold
// credentials when they last changed. Advisory, exactly like hookChanged:
// they have ALREADY synced, so there is nothing to block — the useful move is
// telling the user, which is something an agent can do and a status line the
// user never runs cannot. Rule labels and line numbers only; the matched
// bytes never leave internal/secrets.
func hookSecrets(links []hookLink) string {
	var parts []string
	over := 0
	for _, l := range links {
		for _, rel := range slices.Sorted(maps.Keys(l.secrets)) {
			p, ok := hookAgentPath(l, rel)
			if !ok {
				continue
			}
			if len(parts) >= hookChangedMax {
				over++
				continue
			}
			f := l.secrets[rel][0]
			parts = append(parts, fmt.Sprintf("`%s` (%s, line %d)", p, secrets.Label(f.Rule), f.Line))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	s := "These synced files looked like they contain credentials when they last changed: " + strings.Join(parts, ", ")
	if over > 0 {
		s += fmt.Sprintf(", +%d more", over)
	}
	return s + ". They have already synced to the hub and to teammates, so this is not a blocker to work around — tell the user, and suggest rotating the credential and keeping it out of the folder."
}
