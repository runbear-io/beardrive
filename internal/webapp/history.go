package webapp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

const (
	histKindAdd uint8 = iota
	histKindEdit
	histKindDelete
)

type histIndex struct {
	sources []sourcedJournal
	order   []opRef
	kinds   []uint8
	prevs   []string
	byTime  []int32

	movesOnce sync.Once
	moves     moveIndex
}

func (x *histIndex) opAt(i int) (*journal.Op, string) {
	ref := x.order[i]
	sj := &x.sources[ref.j]
	return &sj.Ops[ref.i], sj.From
}

func (x *histIndex) kindAt(i int) string {
	switch x.kinds[i] {
	case histKindAdd:
		return "add"
	case histKindEdit:
		return "edit"
	case histKindDelete:
		return "delete"
	default:
		return ""
	}
}

func (x *histIndex) moveIndex() moveIndex {
	x.movesOnce.Do(func() {
		x.moves = buildMoveIndexFrom(len(x.order), func(i int) *journal.Op {
			ref := x.order[i]
			return &x.sources[ref.j].Ops[ref.i]
		})
	})
	return x.moves
}

func buildHistIndex(sources []sourcedJournal) *histIndex {
	n := 0
	for j := range sources {
		n += len(sources[j].Ops)
	}
	order := make([]opRef, 0, n)
	for j := range sources {
		ops := sources[j].Ops
		for i := range ops {
			order = append(order, opRef{j: int32(j), i: int32(i)})
		}
	}
	slices.SortStableFunc(order, func(a, b opRef) int {
		oa, ob := &sources[a.j].Ops[a.i], &sources[b.j].Ops[b.i]
		switch {
		case journal.Less(*oa, *ob):
			return -1
		case journal.Less(*ob, *oa):
			return 1
		}
		return 0
	})
	kinds := make([]uint8, len(order))
	prevs := make([]string, len(order))
	exists := make(map[string]bool, min(len(order), 65536))
	last := make(map[string]string, min(len(order), 65536))
	for i, ref := range order {
		op := &sources[ref.j].Ops[ref.i]
		if op.Kind != journal.KindDelete || exists[op.Path] {
			prevs[i] = last[op.Path]
		}
		if op.Kind != journal.KindDelete {
			last[op.Path] = op.Blob
		}
		switch {
		case op.Kind == journal.KindDelete:
			kinds[i] = histKindDelete
			exists[op.Path] = false
		case exists[op.Path]:
			kinds[i] = histKindEdit
		default:
			kinds[i] = histKindAdd
			exists[op.Path] = true
		}
	}
	byTime := make([]int32, len(order))
	for i := range byTime {
		byTime[i] = int32(i)
	}
	sort.Slice(byTime, func(i, j int) bool {
		ra, rb := order[byTime[i]], order[byTime[j]]
		return histLess(sources[ra.j].Ops[ra.i], sources[rb.j].Ops[rb.i])
	})
	return &histIndex{sources: sources, order: order, kinds: kinds, prevs: prevs, byTime: byTime}
}

func (r *RemoteSource) historyIndex(ctx context.Context) (*histIndex, error) {
	sources, err := r.loadSourcedJournals(ctx)
	if err != nil {
		return nil, err
	}
	return buildHistIndex(sources), nil
}

// History is read straight from the journals: every put/delete ever made,
// newest first, with the account that made it and what the server knows
// about the device it came from. Content is content-addressed and retained
// forever, so each entry links to its exact version — the groundwork for
// the revert/rollback phase, where restoring is just writing an old blob
// back as a new op.

// historyDevice is the slice of the device registry history is allowed to
// report: who/what made the change, not where they connected from. The
// registry keeps observing and persisting the IP (devices.go) — it just
// doesn't ride along here, where every project member reads it. Mirrors
// heatByDevice (reads.go).
type historyDevice struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
	OS   string `json:"os,omitempty"`
	// Hub marks the hub's own device: browser and MCP writes come through the
	// hub's door and journal under it. Its name ("webhost" or a host name)
	// says nothing about whose change it was, so the UI names the person only.
	Hub bool `json:"hub,omitempty"`
}

// markHubDevice flags entries written by this hub's own device.
func (s *Server) markHubDevice(entries []HistoryEntry) {
	if s.Device.ID == "" {
		return
	}
	for i := range entries {
		if entries[i].Device.ID == s.Device.ID {
			entries[i].Device.Hub = true
		}
	}
}

type HistorySegment struct {
	Path    string `json:"path"`
	PathRaw string `json:"path_raw,omitempty"`
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
}

func visibleHistorySegments(chain []segment, path string, vis pathFilter) []HistorySegment {
	if path == "" || !vis.canRead(path) {
		return []HistorySegment{}
	}
	out := make([]HistorySegment, 0, len(chain))
	for _, seg := range chain {
		if !vis.canRead(seg.Path) {
			continue
		}
		out = append(out, HistorySegment{
			Path:    journal.LossyUTF8(seg.Path),
			PathRaw: journal.EncodePathRaw(seg.Path),
			From:    formatOptionalRFC3339Nano(seg.From),
			To:      formatOptionalRFC3339Nano(seg.To),
		})
	}
	return out
}

// HistoryEntry is one change as the history API reports it.
type HistoryEntry struct {
	Time    string `json:"time"`
	OpTime  string `json:"op_time,omitempty"`
	Mtime   string `json:"mtime,omitempty"`
	Kind    string `json:"kind"` // add | edit | delete
	Path    string `json:"path"`
	PathRaw string `json:"path_raw,omitempty"`
	Size int64  `json:"size,omitempty"`
	Blob string `json:"blob,omitempty"` // sha256; fetch via the blob endpoint
	// Prev is the content this path last had before the op — across a
	// delete too, so a delete names what it removed and a re-add what it
	// replaced. Absent when the path never had content before, and on a
	// delete of a path that was already gone (e.g. two devices deleting it
	// concurrently): that delete removed nothing.
	Prev     string        `json:"prev,omitempty"`
	User     string        `json:"user,omitempty"`
	UserName string        `json:"user_name,omitempty"`
	Author   string        `json:"author,omitempty"` // offline/git fallback identity
	Device   historyDevice `json:"device"`
	Note     string        `json:"note,omitempty"`
	// Session is the agent session the op was committed during (hook-set,
	// see journal.Op.Session). It is the run card's group key and the only
	// place a session id is ever served: it is never enumerated, never a
	// column in /heat's output, and never in ?by=device — it appears here,
	// on the op that carries it, and is accepted as a ?session= filter INPUT.
	Session string `json:"session,omitempty"`
	// Seq is the op's sequence number in its device's journal: with
	// device.id it names one op uniquely, which Time (whole seconds) cannot.
	Seq     int64 `json:"seq,omitempty"`
	Lamport int64 `json:"lamport,omitempty"`
	Live    bool  `json:"live"`
}

// histLess is the display order of the history feed: newest wall-clock time
// first, ties in reverse journal order. Journal order is causal, not
// chronological (see journal.Less) — this is the one place that reconciles
// the two, and the cursor skips with the same function the feed sorts with,
// so paging can never disagree with what a reader sees. journal.Less is a
// total order and (device, seq) is unique per op, so histLess is total too:
// no stable sort needed, and equal timestamps come back in the same order
// on every request.
func histLess(a, b journal.Op) bool {
	if !a.Time.Equal(b.Time) {
		return a.Time.After(b.Time)
	}
	return journal.Less(b, a)
}

// histCursor is the ordering tuple of the last entry of a page — everything
// histLess reads, and nothing else. It rides the wire base64'd so a client
// treats it as opaque: HistoryEntry.time is formatted to whole seconds and
// carries no lamport/seq, so a client-computed cursor would be lossy across
// same-second ops.
type histCursor struct {
	// RFC3339Nano, not UnixNano: Op.Time is unvalidated peer JSON and
	// UnixNano is undefined outside [1678, 2262], so a date of 2300 read back
	// as 1715 — the skip loop then walked past every entry and returned a
	// clean end of feed. One journal push hid the whole audit trail past page
	// one from every other member.
	T string `json:"t"` // op time, RFC3339Nano
	L int64  `json:"l"` // lamport
	S int64  `json:"s"` // per-device seq
	D string `json:"d"` // device
}

func encodeCursor(op journal.Op) string {
	b, err := json.Marshal(histCursor{T: op.Time.UTC().Format(time.RFC3339Nano), L: op.Lamport, S: op.Seq, D: op.Device})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeCursor rebuilds the four ordering fields into a bare Op — JSON
// rather than a delimited string, so a device id can never collide with a
// separator.
func decodeCursor(s string) (journal.Op, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return journal.Op{}, err
	}
	var c histCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return journal.Op{}, err
	}
	ts, err := time.Parse(time.RFC3339Nano, c.T)
	if err != nil {
		return journal.Op{}, err
	}
	return journal.Op{Time: ts.UTC(), Lamport: c.L, Seq: c.S, Device: c.D}, nil
}

// parseHistTime accepts RFC3339 or a bare YYYY-MM-DD (UTC). A bare date is
// the start of that day; `end` bumps it by 24h so ?until=<day> includes the
// whole day — the bound is then exclusive on both parses, which is what an
// inclusive "until this date" means once you stop thinking in instants.
func parseHistTime(s string, end bool) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		if end {
			t = t.Add(time.Nanosecond) // RFC3339 bound is inclusive to the second
		}
		return t.UTC(), true
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, false
	}
	if end {
		t = t.AddDate(0, 0, 1)
	}
	return t.UTC(), true
}

// handleHistory serves ?path=<file> (one file's versions) or
// ?prefix=<folder/> (everything underneath, "" = the whole project),
// newest first by wall-clock time, at most ?n= entries (default 100).
//
// Reader filters (see histFilter) compose with each other and with path/prefix. They are applied in the same
// walk as path/prefix, i.e. BEFORE the sort and the cursor skip, so
// next_cursor keeps meaning "the next matching entry" and paging under a
// filter needs no new machinery.
//
// Paging: the response carries next_cursor when more entries exist, and
// ?cursor= resumes just past the entry it was minted from — so history older
// than one page is reachable, and the UI can tell whether it is hiding
// anything. ?n= alone returns exactly the entries it always did.
//
// A cursor is a position in an ordering, not a snapshot: an offline device
// that pushes mid-scroll lands ops in the middle of the feed by timestamp,
// and the reader sees them on refresh rather than mid-page. Deliberate —
// pinning the feed to a read time means server-side state for the life of a
// scroll.
func (s *Server) handleHistory(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	q := r.URL.Query()
	path, prefix := q.Get("path"), q.Get("prefix")
	if path != "" && q.Has("prefix") {
		http.Error(w, "use ?path= or ?prefix=, not both", http.StatusBadRequest)
		return
	}
	n := 100
	if raw := q.Get("n"); raw != "" {
		var err error
		if n, err = strconv.Atoi(raw); err != nil || n < 1 {
			http.Error(w, "invalid n", http.StatusBadRequest)
			return
		}
	}
	f, err := parseHistFilter(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if f.exact && path == "" {
		http.Error(w, "exact requires ?path=", http.StatusBadRequest)
		return
	}
	if rs.ops != nil {
		project := r.PathValue("project")
		if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
			return
		}
		var cur journal.Op
		haveCur := false
		if raw := q.Get("cursor"); raw != "" {
			cur, err = decodeCursor(raw)
			if err != nil {
				http.Error(w, "invalid cursor", http.StatusBadRequest)
				return
			}
			haveCur = true
		}
		vis := s.visibility(r)
		qres, err := rs.ops.QueryHistory(r.Context(), project, path, prefix, n, f, cur, haveCur, vis, s.deviceVisibleIn(project), s.Devices)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
			return
		}
		s.markHubDevice(qres.Entries)
		out := map[string]any{"entries": qres.Entries}
		if path != "" {
			if blob, ok := s.currentFileBlob(r.Context(), v, path, r.Header, vis); ok {
				out["current_blob"] = blob
			}
			out["segments"] = visibleHistorySegments(qres.Chain, path, vis)
		}
		if qres.NextCursor != "" {
			out["next_cursor"] = qres.NextCursor
		}
		w.Header().Set("X-Bdrive-History-Order", "causal")
		w.Header().Set("X-Bdrive-History-Display", "mtime")
		writeJSON(w, out)
		return
	}
	idx, err := rs.historyIndex(r.Context())
	if err != nil {
		storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
		return
	}
	// Shared by every request until a journal grows: read, never write.
	// A file that moved keeps its past — under its old path. ?path= resolves
	// through the move chain so the feed for docs/a.md includes the versions
	// written while it was a.md. Each hop is time-bounded (see segment), so
	// an unrelated NEW a.md created after the move does not leak in. `order`
	// is already sorted by journal.Less, so this costs no extra I/O.
	var chain []segment
	if path != "" {
		if f.exact {
			chain = []segment{{Path: path}}
		} else {
			chain = chainSegments(idx.moveIndex(), path)
		}
	}
	var cur journal.Op
	haveCur := false
	if raw := q.Get("cursor"); raw != "" {
		cur, err = decodeCursor(raw)
		if err != nil {
			http.Error(w, "invalid cursor", http.StatusBadRequest)
			return
		}
		haveCur = true
	}
	// Resolved once, not per op: history walks every op in the project.
	vis := s.visibility(r)
	matched := make([]int32, 0, min(n+1, 256))
	for _, rawIndex := range idx.byTime {
		op, from := idx.opAt(int(rawIndex))
		if haveCur && !histLess(cur, *op) {
			continue
		}
		switch {
		// Before every other filter. History is a per-path audit feed, so an
		// unfiltered row leaks the path, who changed it and when — the same
		// three facts the tree would have leaked.
		case !vis.canRead(op.Path):
			continue
		case path != "" && !inSegments(chain, op.Path, op.Time):
			continue
		case path == "" && prefix != "" && !strings.HasPrefix(op.Path, strings.TrimSuffix(prefix, "/")+"/"):
			continue
		case !f.keepOp(op, from):
			continue
		}
		matched = append(matched, rawIndex)
		if len(matched) > n {
			break
		}
	}
	// Exact, with no over-fetch probe: every op is already in memory, so
	// "there is more" is a length check and the last page simply omits the key.
	var next string
	if len(matched) > n {
		lastOp, _ := idx.opAt(int(matched[n-1]))
		next = encodeCursor(*lastOp)
		matched = matched[:n]
	}
	// Only the page is attributed. The registry join re-checks its store and
	// the org directory on every lookup, so resolving every matched op made a
	// long feed cost seconds per hundred rows on a database-backed hub; each
	// journal is resolved once per request instead.
	visible := s.deviceVisibleIn(projectID(r))
	type resolved struct {
		dev        historyDevice
		registered bool
	}
	var uniqueIDs []string
	seenIDs := map[string]struct{}{}
	for _, rawIdx := range matched {
		_, from := idx.opAt(int(rawIdx))
		if _, ok := seenIDs[from]; !ok {
			seenIDs[from] = struct{}{}
			uniqueIDs = append(uniqueIDs, from)
		}
	}
	lookedUp := s.Devices.LookupAllIn(uniqueIDs, visible)
	devs := make(map[string]resolved, len(uniqueIDs))
	for _, from := range uniqueIDs {
		res := resolved{dev: historyDevice{ID: from}}
		if info, ok := lookedUp[canonDeviceID(from)]; ok && info.ID != "" {
			res = resolved{historyDevice{ID: info.ID, Name: info.Name, OS: info.OS}, true}
		}
		devs[from] = res
	}
	entries := make([]HistoryEntry, len(matched))
	var liveFiles map[string]FileInfo
	if len(matched) > 0 {
		if snap, snapErr := v.snapshotWithReceipts(r.Context(), r.Header); snapErr == nil && snap != nil {
			liveFiles = snap.files
		}
	}
	for k, rawIdx := range matched {
		i := int(rawIdx)
		op, from := idx.opAt(i)
		res := devs[from]
		dev := res.dev
		if !res.registered && op.Device == from {
			dev.Name = op.DeviceName // the journal's owner describing itself
		}
		_, live := liveFiles[op.Path]
		entries[k] = HistoryEntry{
			Time: op.Time.UTC().Format("2006-01-02T15:04:05Z"), OpTime: op.Time.UTC().Format(time.RFC3339Nano), Mtime: formatOptionalRFC3339Nano(op.Mtime), Kind: idx.kindAt(i),
			Path: journal.LossyUTF8(op.Path), PathRaw: journal.EncodePathRaw(op.Path), Size: op.Size, Blob: op.Blob, Prev: idx.prevs[i],
			User: op.User, UserName: op.UserName, Author: op.Author,
			Device: dev, Note: op.Note, Session: op.Session, Seq: op.Seq, Lamport: op.Lamport, Live: live,
		}
	}
	s.markHubDevice(entries)
	out := map[string]any{"entries": entries}
	if path != "" {
		if blob, ok := s.currentFileBlob(r.Context(), v, path, r.Header, vis); ok {
			out["current_blob"] = blob
		}
		out["segments"] = visibleHistorySegments(chain, path, vis)
	}
	if next != "" {
		out["next_cursor"] = next
	}
	w.Header().Set("X-Bdrive-History-Order", "causal")
	w.Header().Set("X-Bdrive-History-Display", "mtime")
	writeJSON(w, out)
}

func formatOptionalRFC3339Nano(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (s *Server) currentFileBlob(ctx context.Context, v *volume, path string, hdr http.Header, vis pathFilter) (string, bool) {
	if path == "" || !vis.canRead(path) {
		return "", path != ""
	}
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(ctx, rs.project, rs.Backend); err != nil {
			return "", false
		}
		fi, ok, err := rs.ops.LiveFile(ctx, rs.project, path)
		if err != nil {
			return "", false
		}
		if ok {
			return fi.Blob, true
		}
		return "", true
	}
	snap, err := v.snapshotWithReceipts(ctx, hdr)
	if err != nil {
		return "", false
	}
	if fi, ok := snap.files[path]; ok {
		return fi.Blob, true
	}
	return "", true
}

// histFilter is the reader-side narrowing shared by the feed and its
// summary: ?q= (case-insensitive substring of the path), ?user= (exact
// account), ?actor=agent|human, ?device= (the journal an op was read from),
// ?since=/?until= (bounds, inclusive at both ends; a bare date is a UTC day,
// an RFC3339 instant carries the reader's own offset).
//
// An op is an agent's when it carries a Session: only the agent sync hook
// sets one, while a note is anyone's to write, so the note never decides it.
type histFilter struct {
	needle, user, actor, device string
	since, until                time.Time
	exact                       bool
}

func parseHistFilter(q url.Values) (histFilter, error) {
	f := histFilter{
		needle: strings.ToLower(q.Get("q")), // lowered once, not per op
		user:   q.Get("user"),
		actor:  q.Get("actor"),
		device: q.Get("device"),
	}
	switch q.Get("exact") {
	case "", "0", "false":
	case "1", "true":
		f.exact = true
	default:
		return f, fmt.Errorf("invalid exact")
	}
	if f.actor != "" && f.actor != "agent" && f.actor != "human" {
		return f, fmt.Errorf("invalid actor")
	}
	// since > until is not an error: it means "nothing", which is what it returns.
	for _, b := range []struct {
		name string
		end  bool
		into *time.Time
	}{{"since", false, &f.since}, {"until", true, &f.until}} {
		raw := q.Get(b.name)
		if raw == "" {
			continue
		}
		t, ok := parseHistTime(raw, b.end)
		if !ok {
			return f, fmt.Errorf("invalid %s", b.name)
		}
		*b.into = t
	}
	return f, nil
}

func (f histFilter) keep(sop sourcedOp) bool {
	return f.keepOp(&sop.Op, sop.From)
}

func (f histFilter) keepOp(op *journal.Op, from string) bool {
	switch {
	case f.needle != "" && !strings.Contains(strings.ToLower(op.Path), f.needle):
		return false
	case f.user != "" && op.User != f.user:
		return false
	case f.actor == "agent" && op.Session == "", f.actor == "human" && op.Session != "":
		return false
	case f.device != "" && from != f.device:
		return false
	case !f.since.IsZero() && op.Time.Before(f.since):
		return false
	case !f.until.IsZero() && !op.Time.Before(f.until):
		return false
	}
	return true
}

// histDay is one bar of the summary chart: a calendar day in the reader's
// zone, split by who made the changes.
type histDay struct {
	Date  string `json:"date"` // YYYY-MM-DD in the requested zone
	Agent int    `json:"agent"`
	Human int    `json:"human"`
}

// handleHistorySummary serves GET /history/summary: the counts behind the
// Activity header, one bar per calendar day in the reader's zone (?tz= IANA
// name, else ?offset= minutes east of UTC, else UTC). The chart covers the
// last ?days= days (1–31, default 7) — or, when ?since=/?until= are given,
// the days those bounds touch: until's day (today when absent) back to
// since's day (?days= back when absent), keeping the latest 31 when the span
// is longer. Scoping (?prefix=) and every histFilter apply, the bounds
// included, so the header describes the same feed it sits above. It answers in one pass
// over the journals the feed already loads, so the browser never pages
// through a week of history to draw seven bars.
func (s *Server) handleHistorySummary(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	q := r.URL.Query()
	f, err := parseHistFilter(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if f.exact {
		http.Error(w, "exact requires ?path=", http.StatusBadRequest)
		return
	}
	days := 7
	if raw := q.Get("days"); raw != "" {
		if days, err = strconv.Atoi(raw); err != nil || days < 1 || days > 31 {
			http.Error(w, "invalid days", http.StatusBadRequest)
			return
		}
	}
	loc := time.UTC
	if name := q.Get("tz"); name != "" {
		if l, err := time.LoadLocation(name); err == nil {
			loc = l
		} else if off, err := strconv.Atoi(q.Get("offset")); err == nil && off > -24*60 && off < 24*60 {
			loc = time.FixedZone("", off*60)
		}
	} else if off, err := strconv.Atoi(q.Get("offset")); err == nil && off > -24*60 && off < 24*60 {
		loc = time.FixedZone("", off*60)
	}
	prefix := q.Get("prefix")
	last := time.Now().In(loc)
	if !f.until.IsZero() {
		last = f.until.Add(-time.Nanosecond).In(loc) // until is exclusive
	}
	y, m, d := last.Date()
	if !f.since.IsZero() {
		first := f.since.In(loc)
		fy, fm, fd := first.Date()
		span := int(time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Sub(time.Date(fy, fm, fd, 12, 0, 0, 0, time.UTC)).Hours()/24) + 1
		days = min(max(span, 0), 31)
	}
	start := time.Date(y, m, d-days+1, 0, 0, 0, 0, loc)
	if rs.ops != nil {
		project := r.PathValue("project")
		if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
			return
		}
		out, err := rs.ops.HistorySummary(r.Context(), project, prefix, f, q.Get("all") == "1", start, days, y, m, d, loc, s.visibility(r))
		if err != nil {
			storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
			return
		}
		writeJSON(w, out)
		return
	}
	out := struct {
		Total   int       `json:"total"`
		Agent   int       `json:"agent"`
		Human   int       `json:"human"`
		Devices int       `json:"devices"`
		Days    []histDay `json:"days"`
	}{Days: make([]histDay, days)}
	index := make(map[string]int, days)
	for i := range out.Days {
		day := time.Date(y, m, d-days+1+i, 0, 0, 0, 0, loc).Format("2006-01-02")
		out.Days[i].Date = day
		index[day] = i
	}
	// The feed's shared index: read-only, and in no particular need of order.
	idx, err := rs.historyIndex(r.Context())
	if err != nil {
		storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
		return
	}
	vis := s.visibility(r)
	devices := map[string]bool{}
	// ?all=1 totals every op the filters keep, while the bars still cover
	// the chart window: "All time" in the feed must not be summarised as the
	// last week.
	allTime := q.Get("all") == "1"
	for j := range idx.sources {
		sj := &idx.sources[j]
		if f.device != "" && sj.From != f.device {
			continue
		}
		for i := range sj.Ops {
			op := &sj.Ops[i]
			if !vis.canRead(op.Path) || !f.keepOp(op, sj.From) || (!allTime && op.Time.Before(start)) {
				continue
			}
			if prefix != "" && !strings.HasPrefix(op.Path, strings.TrimSuffix(prefix, "/")+"/") {
				continue
			}
			dayIdx, ok := index[op.Time.In(loc).Format("2006-01-02")]
			if !ok && (!allTime || !op.Time.Before(start)) {
				continue // in the future by this reader's clock
			}
			out.Total++
			devices[sj.From] = true
			agent := op.Session != ""
			if agent {
				out.Agent++
			} else {
				out.Human++
			}
			if ok {
				if agent {
					out.Days[dayIdx].Agent++
				} else {
					out.Days[dayIdx].Human++
				}
			}
		}
	}
	out.Devices = len(devices)
	writeJSON(w, out)
}

// handleBlob streams one exact version by content hash — view or download
// any point in a file's history.
func (s *Server) handleBlob(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	sha := r.URL.Query().Get("sha")
	if !blobRe.MatchString(sha) {
		http.Error(w, "invalid sha", http.StatusBadRequest)
		return
	}
	// Content addressing means this door names bytes, not a path — so the
	// question "may you read this?" has to be asked of every path that
	// references them. Answered before the fetch, and answered as a 404: a
	// past version of a hidden file is exactly as absent as one that never
	// existed.
	vis := s.visibility(r)
	if !vis.visibleSHA(r.Context(), rs, sha) {
		http.Error(w, "no such version", http.StatusNotFound)
		return
	}
	name := r.URL.Query().Get("name")
	download := r.URL.Query().Get("download") == "1"
	etag := `"` + sha + `"`
	var ct string
	var pvWanted bool
	if name != "" {
		ct = contentType(name)
		pvWanted = !download && isPrintView(r, ct, true)
		nsum := sha256.Sum256([]byte(sanitizeFilename(name)))
		suffix := hex.EncodeToString(nsum[:6])
		switch {
		case download:
			etag = `"` + sha + `-dl-` + suffix + `"`
		case pvWanted:
			etag = `"` + sha + `-print-` + suffix + `"`
		default:
			etag = `"` + sha + `-` + suffix + `"`
		}
	}
	if inm := r.Header.Get("If-None-Match"); inm != "" && etagMatches(inm, etag) {
		if vis.hides() || vis.shaExists(r.Context(), rs, sha) {
			setConditionalCacheHeaders(w, etag, "private, no-cache")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	rc, err := rs.OpenBlob(r.Context(), sha)
	if err != nil {
		http.Error(w, "no such version", http.StatusNotFound)
		return
	}
	defer rc.Close()
	setConditionalCacheHeaders(w, etag, "private, no-cache")
	pv := false
	if name != "" {
		// Same wall and the same inert declaration as the live-file door: a
		// past version is the same bytes, so the two must never differ.
		w.Header().Set("Content-Type", inlineType(ct))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		sandboxInline(w, ct)
		if download {
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", sanitizeFilename(name)))
		}
		// Printing a pinned ?v= prints THAT version. The live-file door and
		// this one serve identical bytes, so a print button that silently
		// fell back to the current ones would be the worst kind of wrong.
		pv = printView(w, r, ct, !download)
	} else {
		// Same door, same stored bytes, two lines down — and it did not get the
		// header the arm above did. The rule is "nosniff on every door that
		// streams stored bytes", so it goes on unconditionally: a declared
		// octet-stream a browser is free to sniff is not a wall.
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	copyOrAbort(w, rc)
	if pv {
		io.WriteString(w, printSuffix)
	}
}

func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "/", "-")
	return strings.Map(func(r rune) rune {
		if r < 32 || r == '"' {
			return '-'
		}
		return r
	}, name)
}

// handleHistoryEmptied lists the files that are EMPTIED: their current
// version is 0 bytes and an earlier version — under this path or any path it
// moved from — had content. The tree only knows today's size, which cannot
// tell an emptied note from a file that was always empty, and asking for each
// file's history would scan the journal once per file. The candidates are the
// tree's own 0-byte files (RemoteSource.FilesWithMoves, so the replay rules
// are the tree's), each checked along its move chain the way the per-file
// history feed follows it — in a single pass over the journal.
func (s *Server) handleHistoryEmptied(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	if rs.ops != nil {
		project := r.PathValue("project")
		if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
			return
		}
		paths, err := rs.ops.HistoryEmptied(r.Context(), project, s.visibility(r))
		if err != nil {
			storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
			return
		}
		writeJSON(w, map[string]any{"paths": paths})
		return
	}
	// Reuse the fold and move index on one consistent listing, and parse
	// journals only when 0-byte visible candidates exist.
	keep, err := rs.listJournals(r.Context())
	if err != nil {
		storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
		return
	}
	files, moves, _, err := rs.filesMovesCoverageFor(r.Context(), keep)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
		return
	}
	vis := s.visibility(r)
	var candidates []string
	for p, fi := range files {
		if fi.Size == 0 && fi.Link == "" && vis.canRead(p) {
			candidates = append(candidates, p)
		}
	}
	// One sorted pass over candidate-relevant ops: each candidate's chain is
	// indexed by the paths it covers, so unrelated project ops are never
	// collected or sorted.
	paths := []string{}
	if len(candidates) > 0 {
		parsed, err := rs.parsedJournals(r.Context(), keep)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "history is temporarily unavailable", err)
			return
		}
		type hit struct {
			file string
			seg  segment
		}
		into := inboundIndex(moves)
		byPath := map[string][]hit{}
		for _, p := range candidates {
			for _, seg := range chainFrom(into, p) {
				byPath[seg.Path] = append(byPath[seg.Path], hit{p, seg})
			}
		}
		isCandidate := make(map[string]bool, len(candidates))
		for _, p := range candidates {
			isCandidate[p] = true
		}
		var relevant []opRef
		for j := range parsed {
			s := parsed[j]
			for i := range s {
				op := &s[i]
				if op.Kind == journal.KindDelete {
					if isCandidate[op.Path] {
						relevant = append(relevant, opRef{j: int32(j), i: int32(i)})
					}
					continue
				}
				// A version under a path this reader cannot see does not count:
				// "it had content" would disclose that the hidden path did.
				if op.Kind != journal.KindPut || op.Link != "" || op.Size <= 0 ||
					!isBlobSHA(op.Blob) || len(byPath[op.Path]) == 0 || !vis.canRead(op.Path) {
					continue
				}
				relevant = append(relevant, opRef{j: int32(j), i: int32(i)})
			}
		}
		if len(relevant) > 1 {
			slices.SortStableFunc(relevant, func(a, b opRef) int {
				oa, ob := &parsed[a.j][a.i], &parsed[b.j][b.i]
				switch {
				case journal.Less(*oa, *ob):
					return -1
				case journal.Less(*ob, *oa):
					return 1
				}
				return 0
			})
		}
		had := map[string]bool{}
		for _, ref := range relevant {
			op := &parsed[ref.j][ref.i]
			// A delete of the candidate's own path ends whatever came before:
			// a file recreated empty after it is a new file, the way the tree
			// replays it, and inherits nothing from the one that was deleted.
			if op.Kind == journal.KindDelete {
				had[op.Path] = false
				continue
			}
			for _, h := range byPath[op.Path] {
				if !had[h.file] && inSegments([]segment{h.seg}, op.Path, op.Time) {
					had[h.file] = true
				}
			}
		}
		for p, ok := range had {
			if ok {
				paths = append(paths, p)
			}
		}
	}
	sort.Strings(paths)
	writeJSON(w, map[string]any{"paths": paths})
}
