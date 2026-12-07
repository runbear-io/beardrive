package webapp

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// Moves. There is no rename in beardrive: the scanner emits a put for the
// path it has never seen and a delete for the cache key it no longer sees,
// both in the same cycle, from the same device, carrying the same blob
// (internal/syncer/syncer.go). journal.Op has put and delete and nothing
// else, so a move is only ever inferred — never recorded.
//
// Everything keyed on a path therefore breaks the moment a file moves: the
// viewer 404s, history loses the file's own past versions, restore refuses
// them, and a share link either 404s or — worse — silently serves whatever
// unrelated file later lands on the address it was minted for.
//
// This file derives the pairing from the ops the replay already walks. It
// deliberately does NOT add a rename op: journal.Less and Replay are what
// every device converges to, and every already-shipped journal would still
// need the heuristic to read its own history. Derivation is reversible; a
// new op kind is not.
//
// Everything here is read-side. Nothing in this file writes an op.

// moveWindow is how far apart the two halves of a move may land. Wider than
// one daemon cycle (--scan-interval 3s, so a move split across two cycles
// still pairs), narrower than a person's editing session. It is the one
// number worth revisiting under real journals.
const moveWindow = 30 * time.Second

// maxChain bounds every walk in this file. Op.Time and Op.Path are peer JSON,
// so a journal can describe a cycle (A→B→A); a visited set alone stops the
// loop, and this stops a pathological chain from making one request walk a
// journal-sized graph.
const maxChain = 64

// pathEvent is one moment a path stopped being the file it was.
type pathEvent struct {
	At   time.Time // the delete that ended it
	To   string    // where the content went; "" = deleted, not moved
	ToAt time.Time // when the destination was created (move only)
}

// hop is the instant the file changed address. The two halves of a move
// arrive in either order (an in-cycle move is put-then-delete; one split
// across cycles is delete-then-put), so the boundary between the old path's
// window and the new one's is the earlier of the two — otherwise the
// destination's own creating op falls outside its own history.
func (e pathEvent) hop() time.Time {
	if e.To != "" && !e.ToAt.IsZero() && e.ToAt.Before(e.At) {
		return e.ToAt
	}
	return e.At
}

// moveIndex is, per path, the events that ended it — in time order.
//
// One time-stamped list rather than two flat maps (movedTo + deletedAt): a
// path that is deleted, recreated and then moved has an entry under the same
// key in both maps and nothing left to say which came first, so a share
// minted before the delete would follow the move and serve the file that
// REPLACED its own.
type moveIndex map[string][]pathEvent

// moveHalf is one side (a first-ever put or a delete) of a candidate move.
type moveHalf struct {
	path, blob, dev string
	at              time.Time
}

// buildMoveIndex pairs deletes with creates. Each path's ops must be in
// journal.Less order; the order ACROSS paths does not matter, since the walk
// below tracks state per path and the pairing only counts candidates. Both
// foldParsedJournals and the history feed qualify, and the index costs no
// extra pass over storage.
//
// A delete of A pairs with the first-ever put of B when all hold: same
// Op.Device (one device's scan produces both halves), |Δt| ≤ moveWindow,
// B's blob is the blob A held immediately before its delete (content
// identity is the only link the journal gives us), and the pairing is
// one-to-one in both directions. Anything ambiguous — duplicated content,
// empty files — stays unpaired and becomes a plain deletion. Silence beats
// a wrong destination.
func buildMoveIndex(ops []journal.Op) moveIndex {
	return buildMoveIndexFrom(len(ops), func(i int) *journal.Op { return &ops[i] })
}

// buildMoveIndexFrom pairs deletes with creates without copying ops out of
// caller-owned storage.
func buildMoveIndexFrom(n int, at func(int) *journal.Op) moveIndex {
	var creates, deletes []moveHalf
	live := map[string]string{} // path -> the blob it currently holds
	ever := map[string]bool{}   // path has ever been put
	for i := range n {
		op := at(i)
		switch op.Kind {
		case journal.KindPut:
			// Files ignores a put whose Blob is not a bare sha256 (it is a
			// storage key suffix, so anything else is a path the writer
			// chose). The index has to agree, or it would pair against a
			// version the viewer never shows.
			if !isBlobSHA(op.Blob) {
				continue
			}
			if !ever[op.Path] {
				ever[op.Path] = true
				creates = append(creates, moveHalf{op.Path, op.Blob, op.Device, op.Time})
			}
			live[op.Path] = op.Blob
		case journal.KindDelete:
			blob, ok := live[op.Path]
			if !ok {
				continue // deleting nothing
			}
			delete(live, op.Path)
			deletes = append(deletes, moveHalf{op.Path, blob, op.Device, op.Time})
		}
	}
	return pairMoves(creates, deletes)
}

func pairMoves(creates, deletes []moveHalf) moveIndex {
	key := func(h moveHalf) string { return h.dev + "\x00" + h.blob }
	byKey := map[string][]int{}
	for i, c := range creates {
		byKey[key(c)] = append(byKey[key(c)], i)
	}
	// Deletes bucketed the same way, for the reverse one-to-one check below:
	// that check used to rescan EVERY delete and rebuild key(d2) per step, so
	// a volume with n moves paid n^2 string builds — 168M of them, ~8s, on
	// every viewer request. Same buckets, same answer, one map earlier.
	byKeyDel := map[string][]int{}
	for i, d := range deletes {
		byKeyDel[key(d)] = append(byKeyDel[key(d)], i)
	}
	pairs := func(a, b moveHalf) bool {
		return a.path != b.path && abs(a.at.Sub(b.at)) <= moveWindow
	}
	// ponytail: O(n²) inside one (device, blob) bucket. A bucket is the
	// identical copies of ONE file, not the volume — bucket by time too if
	// a duplicate-heavy volume ever shows up in a profile.
	idx := moveIndex{}
	for _, d := range deletes {
		ev := pathEvent{At: d.at}
		var only int = -1
		for _, i := range byKey[key(d)] {
			if !pairs(creates[i], d) {
				continue
			}
			if only >= 0 {
				only = -1 // two candidates: ambiguous, decline
				break
			}
			only = i
		}
		if only >= 0 {
			// ...and one-to-one the other way: two deletes claiming one
			// create is the same ambiguity seen from the other side.
			c, n := creates[only], 0
			for _, j := range byKeyDel[key(c)] {
				if pairs(c, deletes[j]) {
					n++
				}
			}
			if n == 1 {
				ev.To, ev.ToAt = c.path, c.at
			}
		}
		idx[d.path] = append(idx[d.path], ev)
	}
	for p := range idx {
		evs := idx[p]
		sort.SliceStable(evs, func(i, j int) bool { return evs[i].At.Before(evs[j].At) })
	}
	return idx
}

func abs(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// resolveForward answers "this address is empty — where did the file go?".
// It follows the LAST event of each path (the most recent move wins) until
// it lands somewhere live. Used by the viewer, where a live path always
// wins: the caller only reaches here on a snapshot miss.
func resolveForward(idx moveIndex, files map[string]FileInfo, p string) (string, bool) {
	seen := map[string]bool{p: true}
	for i := 0; i < maxChain; i++ {
		evs := idx[p]
		if len(evs) == 0 {
			return "", false
		}
		to := evs[len(evs)-1].To
		if to == "" || seen[to] {
			return "", false // deleted, or a cycle a journal described
		}
		seen[to] = true
		if _, ok := files[to]; ok {
			return to, true
		}
		p = to
	}
	return "", false
}

// resolveShare answers the opposite question: "where is the file this token
// was minted for?" — following the file even when a new one has taken its
// old address. A viewer URL is an address; a share token is a promise about
// one file, and must never resolve to a file it wasn't minted for.
//
// since is the share's creation time: only what happened AFTER the link was
// minted can move it. A path that was deleted rather than moved is gone,
// even if something now occupies the address.
func resolveShare(idx moveIndex, files map[string]FileInfo, p string, since time.Time) (string, bool) {
	if last, _, live := followFile(idx, files, p, since); live {
		return last, true
	}
	return "", false
}

// followFile is resolveShare's walk, reporting everything it saw: every path
// the file has held since `since` (starting with p), the last one, and
// whether the file is still there. A caller that must decide who may see
// something ABOUT the file — not just open it — needs the whole chain,
// because the file being gone now does not make what was said about it while
// it sat in a restricted folder any less restricted.
func followFile(idx moveIndex, files map[string]FileInfo, p string, since time.Time) (last string, chain []string, live bool) {
	seen := map[string]bool{p: true}
	chain = []string{p}
	for i := 0; i < maxChain; i++ {
		var next *pathEvent
		for j := range idx[p] {
			if idx[p][j].At.After(since) {
				next = &idx[p][j]
				break
			}
		}
		if next == nil {
			// Nothing happened to this path since: it is still the file.
			_, ok := files[p]
			return p, chain, ok
		}
		if next.To == "" || seen[next.To] {
			return p, chain, false
		}
		seen[next.To] = true
		p, since = next.To, next.At
		chain = append(chain, p)
	}
	return p, chain, false
}

// segment is one path plus the window during which it WAS the file being
// asked about. Time-bounded on purpose: a bare set of paths would make
// history?path=docs/a.md show the ops of the new a.md that took the old
// address. A zero From/To is open at that end.
type segment struct {
	Path     string
	From, To time.Time
}

// chainSegments walks backwards: p's own window plus each ancestor's,
// ending at the hop that carried the file out of it. Used by history and
// restore, so a moved file keeps reaching its own past versions.
func chainSegments(idx moveIndex, p string) []segment {
	return chainFrom(inboundIndex(idx), p)
}

// inbound is one hop into a path: where the file came from, and when.
type inbound struct {
	from string
	hop  time.Time
}

// inboundIndex inverts a move index into "who moved INTO this path". Built
// once, it lets many chains be walked without re-scanning the index.
func inboundIndex(idx moveIndex) map[string][]inbound {
	into := map[string][]inbound{}
	for src, evs := range idx {
		for _, e := range evs {
			if e.To != "" {
				into[e.To] = append(into[e.To], inbound{src, e.hop()})
			}
		}
	}
	return into
}

func chainFrom(into map[string][]inbound, p string) []segment {
	var segs []segment
	seen := map[string]bool{p: true}
	cur, upper := p, time.Time{}
	for i := 0; i < maxChain; i++ {
		anc := into[cur]
		// No ancestor, or more than one claiming to be it: stop, leaving
		// this segment open at the start rather than guessing.
		if len(anc) != 1 || seen[anc[0].from] {
			return append(segs, segment{Path: cur, To: upper})
		}
		segs = append(segs, segment{Path: cur, From: anc[0].hop, To: upper})
		seen[anc[0].from] = true
		cur, upper = anc[0].from, anc[0].hop
	}
	return segs
}

// inSegments reports whether an op at path p, time at, belongs to the chain.
func inSegments(segs []segment, p string, at time.Time) bool {
	for _, s := range segs {
		switch {
		case s.Path != p:
		case !s.From.IsZero() && at.Before(s.From):
		case !s.To.IsZero() && !at.Before(s.To):
		default:
			return true
		}
	}
	return false
}

// resolveFolder derives a folder redirect from the file mappings — there are
// no folder ops, so a folder move is N file moves. All-or-nothing: every
// file that was under dir/ must land on the same newdir/<same suffix>, with
// nothing under dir/ still live and no non-move delete in the way. A partial
// match gets no folder redirect; the individual files still redirect on
// their own.
func resolveFolder(idx moveIndex, files map[string]FileInfo, dir string) (string, bool) {
	dir = strings.Trim(dir, "/")
	if dir == "" {
		return "", false
	}
	prefix := dir + "/"
	for p := range files {
		if strings.HasPrefix(p, prefix) {
			return "", false // the folder still exists; nothing to redirect
		}
	}
	dest := ""
	for src := range idx {
		if !strings.HasPrefix(src, prefix) {
			continue
		}
		to, ok := resolveForward(idx, files, src)
		if !ok {
			return "", false // deleted, or ambiguous: no honest destination
		}
		suffix := strings.TrimPrefix(src, prefix)
		if !strings.HasSuffix(to, "/"+suffix) {
			return "", false
		}
		nd := strings.TrimSuffix(to, "/"+suffix)
		if nd == "" || (dest != "" && nd != dest) {
			return "", false
		}
		dest = nd
	}
	return dest, dest != ""
}

// handleResolve serves GET .../resolve?path= — "this address is empty, where
// did it go?". The SPA calls it only on a miss (it decides a path is missing
// from /tree alone and never fetches the file, so the canonical header on
// /file would never reach the browser) and it is the only shape that covers
// a moved folder, which has no content fetch to hang a header on.
func (s *Server) handleResolve(v *volume, w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("stat") == "1" {
		s.handleResolveStat(v, w, r)
		return
	}
	p := r.URL.Query().Get("path")
	if p == "" {
		http.Error(w, "missing ?path=", http.StatusBadRequest)
		return
	}
	// Receipt-checked like lookup: a rename made through another hub process
	// must resolve here before this process's refresh catches up.
	w.Header().Add("Vary", receiptHeader)
	// This door does not go through lookup, so it needs the folder filter
	// itself. A live path inside a hidden folder happens to 404 here already
	// (this handler only answers about paths that MOVED), but a moved one does
	// not: /resolve?path=vault/old.md would answer "vault/new.md" and hand a
	// denied member a file name from inside the folder — and, via
	// resolveFolder, the folder's new name too.
	//
	// Both ends are checked. The source, because answering at all confirms
	// that path once existed; the target, because it is what the answer names.
	vis := s.visibility(r)
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		_, live, err := rs.ops.LiveFile(r.Context(), rs.project, p)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		if !live && vis.canRead(p) {
			if to, ok, err := rs.ops.ResolveForward(r.Context(), rs.project, p); err != nil {
				storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
				return
			} else if ok && vis.canRead(to) {
				writeJSON(w, map[string]string{"to": to, "kind": "file"})
				return
			}
			if vis.canRead(strings.TrimSuffix(p, "/") + "/") {
				if to, ok, err := rs.ops.ResolveFolder(r.Context(), rs.project, p); err != nil {
					storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
					return
				} else if ok && vis.canRead(strings.TrimSuffix(to, "/")+"/") {
					writeJSON(w, map[string]string{"to": to, "kind": "folder"})
					return
				}
			}
		}
		http.Error(w, "no such file: "+p, http.StatusNotFound)
		return
	}
	snap, err := v.snapshotWithReceipts(r.Context(), r.Header)
	if err != nil {
		snapshotErr(w, err)
		return
	}
	if _, live := snap.files[p]; !live && vis.canRead(p) {
		moves, err := snap.moveIndex(r.Context())
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		if to, ok := resolveForward(moves, snap.files, p); ok && vis.canRead(to) {
			writeJSON(w, map[string]string{"to": to, "kind": "file"})
			return
		}
		if vis.canRead(strings.TrimSuffix(p, "/") + "/") {
			if to, ok := resolveFolder(moves, snap.files, p); ok && vis.canRead(strings.TrimSuffix(to, "/")+"/") {
				writeJSON(w, map[string]string{"to": to, "kind": "folder"})
				return
			}
		}
	}
	http.Error(w, "no such file: "+p, http.StatusNotFound)
}

// setCanonical tells the caller the path moved. The value is the path that
// answered; a client that cares rewrites its URL to it.
func setCanonical(w http.ResponseWriter, r *http.Request, p string) {
	if p != r.URL.Query().Get("path") {
		w.Header().Set("X-Bdrive-Canonical-Path", p)
	}
}
