package webapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// Live change notification: the hub tells its clients what changed instead of
// making them ask.
//
// Without this a teammate's edit surfaces only on the frontend's 15s tree poll
// — and an OPEN file body never refreshes at all, because file content has no
// refetch interval (hooks/useBlob.ts). A device is worse off still: it waits
// out the daemon's 10s remote gate, so an edit takes ~10s to cross two
// machines in the typical case.
//
// The transport is server-sent events, not a websocket: the traffic is
// one-directional (the hub talks, clients listen), SSE needs no new dependency
// and no upgrade handshake, and browsers reconnect on their own. Clients that
// want to talk back use ordinary POSTs.
//
// Delivery is best-effort by construction. publish() sits on the sync push
// path, so it must never block and never fail a write: a subscriber that
// cannot keep up is marked lost and told to resync rather than waited for.
// The frontend keeps its 15s tree poll as the floor under all of this.

const (
	// subBuffer is how many frames a slow client may fall behind before it is
	// told to resync instead. Small on purpose: the resync is one refetch, and
	// holding a long queue for a tab that has stopped reading buys nothing.
	subBuffer = 32
	// maxSubsPerProject bounds one project's fan-out, maxSubsTotal the hub's.
	// A browser holds ONE project stream however many tabs are open — the
	// tabs elect a leader over a Web Lock and the others read its frames off
	// a BroadcastChannel (useProjectEvents.ts) — plus one collab stream per
	// open editor, which is not shared. A device holds one per mount. So
	// these are far above any real deployment and exist only so an
	// unauthenticated-adjacent surface cannot be made to allocate without end.
	maxSubsPerProject         = 256
	maxSubsPerActorPerProject = 16
	maxSubsTotal              = 4096
	// eventPathLimit caps how many paths one frame names. A sync push can
	// carry thousands of ops; past this the frame says "more" and the client
	// refetches wholesale, which is cheaper than the frame would have been.
	eventPathLimit = 64
	// keepalive keeps intermediaries from reaping an idle stream. A comment
	// line is not an event, so clients never see it.
	keepalive = 20 * time.Second
	// streamMaxAge ends a stream cleanly before platform proxy deadlines (Cloud
	// Run caps requests at 3600s). With ±1/9 jitter (~±5m), lifetimes stay in
	// [40m, 50m] so Cloud Run never force-truncates live streams at 3600s.
	streamMaxAge   = 45 * time.Minute
	sseWriteBudget = 10 * time.Second
)

// changeFileDelta is the current metadata for one path named by a change
// frame. It lets a browser patch its already-loaded tree without asking for
// the whole listing again.
type changeFileDelta struct {
	Path     string    `json:"path"`
	Op       string    `json:"op"` // "put" | "delete"
	Sha      string    `json:"sha,omitempty"`
	Seq      int64     `json:"seq,omitempty"`
	Size     int64     `json:"size,omitempty"`
	Time     time.Time `json:"time,omitzero"`
	User     string    `json:"user,omitempty"`
	UserName string    `json:"user_name,omitempty"`
	Author   string    `json:"author,omitempty"`
	Device   string    `json:"device,omitempty"`
	Link     string    `json:"link,omitempty"`
}

// changeEvent is one "something changed" frame. Paths are relative to the
// project root, exactly as the journal spells them.
type changeEvent struct {
	Type string `json:"type"` // "change" | "resync" | "presence"
	// People is the project's roster, on a "presence" frame only. Display
	// names and paths — never the account key they are stored under.
	People     []person          `json:"people,omitempty"`
	Paths      []string          `json:"paths,omitempty"`
	Files      []changeFileDelta `json:"files,omitempty"`
	More       bool              `json:"more,omitempty"` // paths were truncated; refetch everything
	Puts       int               `json:"puts,omitempty"`
	Deletes    int               `json:"deletes,omitempty"`
	Source     string            `json:"source,omitempty"` // "sync" | "browser"
	Agent      bool              `json:"agent,omitempty"`
	DeviceName string            `json:"device_name,omitempty"`
	// Device is the device that pushed the change, so a client can tell its
	// own writes from a peer's. It is the id the pusher named in its own
	// header — display-grade, exactly like the one History already shows
	// every project member — never an authorization input.
	Device   string `json:"device,omitempty"`
	User       string `json:"user,omitempty"`
	UserName   string `json:"user_name,omitempty"`
	Kind       string `json:"kind,omitempty"`    // "put" | "delete" for single-kind frames
	Receipt    string `json:"receipt,omitempty"` // "<device>:<seq>" so SSE refetches fence sibling hubs
	Seq        int64  `json:"seq,omitempty"`
	Rev        int64  `json:"rev,omitempty"`
	CommentRev int64  `json:"comment_rev,omitempty"`
}

type subscriber struct {
	id      uint64
	ch      chan []byte
	evicted chan struct{}
	// lost is set when a frame could not be queued. The writer turns it into
	// a single resync frame: a client that missed one change and a client
	// that missed fifty need the same thing, which is to refetch.
	lost atomic.Bool

	// Who this stream belongs to. Set at subscribe and never mutated.
	actor subscriberActor
}

// actor is who holds this stream — an account email, or a device id on an
// auth-less hub. It is what makes presence a property of the connection
// (presence.go): the hub does not need to be told someone is still here by a
// timer when it is holding their socket. Never serialized; a map key and a
// comparison, exactly like the presence actor key it matches.
type subscriberActor = string

type eventHub struct {
	mu        sync.Mutex
	subs      map[string]map[*subscriber]struct{} // project id ("" in single-volume mode)
	total     int
	nextSubID uint64
	// enrich fills small local change frames with the current file metadata.
	// It is nil on hand-built test hubs and on servers without a volume.
	enrich func(project string, ev *changeEvent)
	// relay carries frames to the hub's OTHER processes, and delivers theirs
	// back into fanout. Nil on a single-instance hub, which is the default
	// and costs nothing (relay.go).
	relay eventRelay
}

// events returns the hub's fan-out, built on first use. Servers are assembled
// field by field (fixtures, a hub rebuilt from its repos), so there is no
// constructor to do this in.
func (s *Server) events() *eventHub {
	s.evOnce.Do(func() {
		s.ev = &eventHub{
			subs: map[string]map[*subscriber]struct{}{},
			enrich: func(project string, ev *changeEvent) {
				s.enrichChange(project, ev)
			},
		}
	})
	return s.ev
}

// enrichChange adds the current snapshot metadata only to small, complete
// change frames. A large frame is still a resync candidate and must stay small
// enough for every relay transport.
func (s *Server) enrichChange(project string, ev *changeEvent) {
	if ev.Type != "change" || ev.More || len(ev.Paths) == 0 || len(ev.Paths) > 16 || len(ev.Files) != 0 {
		return
	}
	if s.Root == nil && s.vol == nil {
		return
	}
	var files map[string]FileInfo
	var ok bool
	if ops := s.opStore(); ops != nil && project != "" {
		files = make(map[string]FileInfo, len(ev.Paths))
		for _, p := range ev.Paths {
			if fi, found, err := ops.LiveFile(context.Background(), project, p); err == nil && found {
				files[p] = fi
			}
		}
		ok = true
	} else {
		var v *volume
		if project == "" {
			v = s.vol
		} else {
			_, v, _ = s.projectVolume(project)
		}
		if v == nil {
			return
		}
		snap, err := v.current(context.Background())
		if err != nil {
			return
		}
		files = snap.files
		ok = true
	}
	if !ok {
		return
	}
	if ev.Receipt == "" {
		var rcs []string
		seenDev := map[string]int{}
		bestSeq := map[string]int64{}
		allCovered := true
		for _, p := range ev.Paths {
			fi, ok := files[p]
			if !ok || fi.DeviceID == "" || fi.Seq <= 0 {
				allCovered = false
				break
			}
			if idx, dup := seenDev[fi.DeviceID]; dup {
				if fi.Seq > bestSeq[fi.DeviceID] {
					bestSeq[fi.DeviceID] = fi.Seq
					rcs[idx] = fileReceipt(fi)
				}
			} else if len(rcs) < maxReceipts {
				seenDev[fi.DeviceID] = len(rcs)
				bestSeq[fi.DeviceID] = fi.Seq
				rcs = append(rcs, fileReceipt(fi))
			} else {
				allCovered = false
				break
			}
		}
		if allCovered && len(rcs) > 0 {
			ev.Receipt = strings.Join(rcs, ",")
		}
	}
	ev.Files = make([]changeFileDelta, 0, len(ev.Paths))
	for _, p := range ev.Paths {
		if fi, ok := files[p]; ok {
			ev.Files = append(ev.Files, changeFileDelta{
				Path: p, Op: "put", Sha: fi.Blob, Seq: fi.Seq, Size: fi.Size, Time: fi.Time,
				User: fi.User, UserName: fi.UserName, Author: fi.Author,
				Device: fi.Device, Link: fi.Link,
			})
		} else {
			ev.Files = append(ev.Files, changeFileDelta{
				Path: p, Op: "delete", Time: time.Now().UTC(),
				User: ev.User, UserName: ev.UserName, Device: ev.DeviceName,
			})
		}
	}
	if frame, err := json.Marshal(ev); err != nil || len(frame) > maxRelayFrame {
		ev.Files = nil
	}
}

// subscribe registers a listener for one project. If an authenticated actor
// already holds maxSubsPerActorPerProject streams on that project, the oldest
// stream for that actor is evicted cleanly instead of allowing one half-open
// browser loop to exhaust the shared project quota and 503 other members.
func (h *eventHub) subscribe(project string, actor subscriberActor) (*subscriber, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m := h.subs[project]
	if actor != "" && maxSubsPerActorPerProject > 0 && len(m) > 0 {
		for {
			actorCount := 0
			var oldest *subscriber
			for s := range m {
				if s.actor == actor {
					actorCount++
					if oldest == nil || s.id < oldest.id {
						oldest = s
					}
				}
			}
			if actorCount < maxSubsPerActorPerProject || oldest == nil {
				break
			}
			delete(m, oldest)
			h.total--
			close(oldest.evicted)
		}
	}
	if h.total >= maxSubsTotal || len(m) >= maxSubsPerProject {
		return nil, false
	}
	h.nextSubID++
	sub := &subscriber{
		id:      h.nextSubID,
		ch:      make(chan []byte, subBuffer),
		evicted: make(chan struct{}),
		actor:   actor,
	}
	if m == nil {
		m = map[*subscriber]struct{}{}
		h.subs[project] = m
	}
	m[sub] = struct{}{}
	h.total++
	return sub, true
}

// hasActor reports whether this actor still holds at least one stream on this
// project. Two tabs of one browser, or a laptop and a phone, are two streams
// and one person: presence must not end while any of them is still open.
func (h *eventHub) hasActor(project string, actor subscriberActor) bool {
	if actor == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for sub := range h.subs[project] {
		if sub.actor == actor {
			return true
		}
	}
	return false
}

func (h *eventHub) unsubscribe(project string, sub *subscriber) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.subs[project]; m != nil {
		if _, ok := m[sub]; ok {
			delete(m, sub)
			h.total--
		}
		if len(m) == 0 {
			delete(h.subs, project)
		}
	}
}

// publish fans one frame out to a project's listeners. It never blocks and
// never returns an error: it is called from write handlers, and a client that
// has stopped reading is not a reason to fail somebody's sync push.
func (h *eventHub) publish(project string, ev changeEvent) {
	if h.enrich != nil {
		h.enrich(project, &ev)
	}
	frame, err := json.Marshal(ev)
	if err != nil {
		return // a struct of strings and ints; unreachable, and not worth a log
	}
	h.fanout(project, frame)
	// And to the processes this one is not. Deliberately AFTER the local
	// fan-out: a relay that is slow or broken must not delay the clients this
	// process is already holding, and it must never fail a write — publish
	// sits on the sync push path.
	h.mu.Lock()
	relay := h.relay
	h.mu.Unlock()
	if relay != nil {
		if err := relay.publish(project, frame); err != nil {
			log.Printf("beardrive: a change frame did not reach the hub's other "+
				"processes; their clients will notice on their next poll: %v", err)
		}
	}
}

// fanout delivers one already-encoded frame to this process's subscribers. It
// is the half that a relay re-enters with a frame from somewhere else, which
// is why it takes bytes rather than a changeEvent: what arrives from another
// process is the JSON that process marshalled, and re-decoding it here would
// only create a way for the two paths to disagree.
func (h *eventHub) fanout(project string, frame []byte) {
	h.mu.Lock()
	subs := make([]*subscriber, 0, len(h.subs[project]))
	for sub := range h.subs[project] {
		subs = append(subs, sub)
	}
	h.mu.Unlock()
	// Sending outside the lock: a full channel is handled by the default arm,
	// but holding the hub lock across a fan-out to thousands of listeners
	// would put every writer behind the slowest one.
	for _, sub := range subs {
		select {
		case sub.ch <- frame:
		default:
			sub.lost.Store(true)
		}
	}
}

func (h *eventHub) fanoutAll(frame []byte) {
	h.mu.Lock()
	var subs []*subscriber
	for _, m := range h.subs {
		for sub := range m {
			subs = append(subs, sub)
		}
	}
	h.mu.Unlock()
	for _, sub := range subs {
		select {
		case sub.ch <- frame:
		default:
			sub.lost.Store(true)
		}
	}
}

// publishChange announces a write to a project's listeners.
//
// Deliberately NOT folded into captureChange, which is the analytics path:
// that function's contract is that "nothing here carries a path or a file
// name" (it feeds PostHog), and its signature is counts-only. The two want
// the same call sites and nothing else.
func (s *Server) publishChange(r *http.Request, source string, paths []string, puts, deletes int) {
	if ev, ok := changeEventFor(r, source, paths, puts, deletes); ok {
		u := s.requestUser(r)
		ev.User, ev.UserName = u.Email, u.Name
		s.events().publish(projectID(r), ev)
	}
}

// changeEventFor builds the frame publishChange sends, from everything it
// needs out of the request — so a caller can publish it after the request is
// done. False when nothing changed.
func changeEventFor(r *http.Request, source string, paths []string, puts, deletes int) (changeEvent, bool) {
	if puts+deletes == 0 {
		return changeEvent{}, false
	}
	seq, rev := contextEventCursor(r.Context())
	ev := changeEvent{
		Type: "change", Puts: puts, Deletes: deletes,
		Source: source, Agent: source == "sync",
		Device: deviceID(r), DeviceName: r.Header.Get("X-Bdrive-Device-Name"),
		Receipt: contextReceipt(r.Context()),
		Seq:     seq, Rev: rev,
	}
	if deletes > 0 && puts == 0 {
		ev.Kind = "delete"
	} else if puts > 0 && deletes == 0 {
		ev.Kind = "put"
	}
	if len(paths) > eventPathLimit {
		paths, ev.More = paths[:eventPathLimit], true
	}
	ev.Paths = paths
	return ev, true
}

// publishScope announces that a project's folder rules moved.
//
// Not a file change — no path was written, and the frame deliberately carries
// no prefix. What a rule change is, to each listener, is different for each
// listener: the same rule hides a subtree from one account, widens it for
// another, and means nothing to a third. Naming the prefix here would leak a
// folder NAME to every member of the project, including the ones the rule
// exists to keep out. Everyone is told only that scope moved; each device then
// asks /scope, which answers per reader, and each browser refetches a listing
// that is already filtered for it.
//
// This exists because the daemon stands down beside a healthy change stream
// (watchedPollFactor). Without a push, a narrowing rule would wait out the
// watched poll — and loadScope runs before the scan specifically so a scan
// cannot mint an op the hub would refuse with a 403 that wedges the journal.
//
// Every stream re-checks its reader's access at this frame (streamVisibility),
// so a revoked reader's stream ends at it, and follows it with its own
// process's roster (handleEvents) — on every process, since the relay carries
// the frame to all of them.
func (s *Server) publishScope(project string) {
	s.events().publish(project, changeEvent{Type: "scope"})
}

// publishComments tells a project's listeners that a file's comments moved. The
// frame names the file, so a reader who cannot see it is not told that
// something happened there (frameFor); a viewer that is told refetches its own
// comment list, which is filtered.
func (s *Server) publishComments(project, path string, commentRev int64) {
	ev := changeEvent{Type: "comments", CommentRev: commentRev}
	if path != "" {
		ev.Paths = []string{path}
	}
	s.events().publish(project, ev)
}

// scopeFrame is the frame publishScope sends, byte for byte: what a stream
// receives for it, whether it was published here or relayed from elsewhere.
var scopeFrame, _ = json.Marshal(changeEvent{Type: "scope"})

// publishOrgScope is publishScope for every project of an organization: a
// member's role or membership is part of every project-level permission there.
// In the background: the change has committed, and with a relay each project
// is a round trip that an owner's request should not wait on.
func (s *Server) publishOrgScope(org string) {
	if s.Projects == nil {
		return
	}
	var ids []string
	for _, p := range s.Projects.List() {
		if p.Org == org {
			ids = append(ids, p.ID)
		}
	}
	go func() {
		for _, id := range ids {
			s.publishScope(id)
		}
	}()
}

// frameFor is the frame one subscriber may see, and whether it may see one at
// all.
//
// A frame is marshalled once and fanned out to every listener on the project,
// including ones relayed from another process, so it carries every path the
// write touched. Sent as is, a member denied a folder learned the name of every
// file changed inside it — and, from presence, every file a teammate opened
// there — although the tree, history and the sync wire all hide those paths.
//
// A change frame keeps only the paths this reader can read, and is not sent
// once none are left: a frame naming nothing would still say "something you
// cannot see just changed". The one exception is a truncated frame (More),
// whose remaining paths are unknown here; it goes out with no paths, which
// asks the client to refetch its own filtered view and names nothing. Its
// counts are dropped whenever a path was, or may have been past the truncation,
// because they were counts of what was hidden too. A comments frame is not sent
// when the file it names is hidden. A presence frame keeps every person and
// blanks the path of anyone on a hidden one. Anything that does not decode is
// not sent.
func frameFor(frame []byte, vis pathFilter) ([]byte, bool) {
	if !vis.hides() {
		return frame, true
	}
	var ev changeEvent
	if err := json.Unmarshal(frame, &ev); err != nil {
		return nil, false
	}
	switch ev.Type {
	case "change":
		kept := make([]string, 0, len(ev.Paths))
		for _, p := range ev.Paths {
			if vis.canRead(p) {
				kept = append(kept, p)
			}
		}
		hidden := len(kept) != len(ev.Paths)
		// A truncated frame (More) loses its counts even when every path it
		// names is visible: the paths it does not name may not be.
		if !hidden && !ev.More {
			return frame, true
		}
		if len(kept) == 0 && !ev.More {
			return nil, false
		}
		files := make([]changeFileDelta, 0, len(ev.Files))
		for _, f := range ev.Files {
			if vis.canRead(f.Path) {
				files = append(files, f)
			}
		}
		ev.Paths, ev.Puts, ev.Deletes = kept, 0, 0
		if len(kept) == 0 {
			ev.Receipt = ""
		}
		if hidden {
			ev.Files = nil
		} else {
			ev.Files = files
		}
	case "comments":
		for _, p := range ev.Paths {
			if !vis.canRead(p) {
				return nil, false
			}
		}
		return frame, true
	case "presence":
		people, changed := visiblePeople(ev.People, vis)
		if !changed {
			return frame, true
		}
		ev.People = people
	default:
		return frame, true
	}
	out, err := json.Marshal(ev)
	if err != nil {
		return nil, false
	}
	return out, true
}

// streamVisibility resolves a stream's access from the registry as it stands,
// for one frame: whether its reader may still read the project at all, and if
// so which paths. proj() checked the permission once, when the stream opened,
// and a stream lives for streamMaxAge; a member whose grant or membership was
// taken away since must stop hearing about the project, not only about a
// folder. Re-reading is the registry's change-token check, not a load. False
// when the project is gone or its reader may no longer read it.
func (s *Server) streamVisibility(r *http.Request, project string) (pathFilter, bool) {
	vis, _, ok := s.streamVisibilityWithTag(r, project)
	return vis, ok
}

func (s *Server) streamVisibilityWithTag(r *http.Request, project string) (pathFilter, string, bool) {
	if s.Projects == nil {
		return pathFilter{}, "", true
	}
	p, ok := s.Projects.Get(project)
	if !ok {
		return pathFilter{}, "", false
	}
	base := s.projectPermOf(r, p)
	if !atLeast(base, PermRead) {
		return pathFilter{}, "", false
	}
	email := normEmail(s.requestUser(r).Email)
	if isAppPrincipal(email) {
		p = s.honoredGrants(p, email)
	}
	tag := base + "." + scopeTag(p, email, base)
	return s.visibilityAt(r, p, base), tag, true
}

func formatEventCursor(seq, rev, commentRev int64, scopeKey string) string {
	return fmt.Sprintf("v1:%d:%d:%d:%s", seq, rev, commentRev, scopeKey)
}

func parseEventCursor(raw string) (seq, rev, commentRev int64, scopeKey string, ok bool) {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 5)
	if len(parts) != 5 || parts[0] != "v1" {
		return 0, 0, 0, "", false
	}
	var err error
	if seq, err = strconv.ParseInt(parts[1], 10, 64); err != nil {
		return 0, 0, 0, "", false
	}
	if rev, err = strconv.ParseInt(parts[2], 10, 64); err != nil {
		return 0, 0, 0, "", false
	}
	if commentRev, err = strconv.ParseInt(parts[3], 10, 64); err != nil {
		return 0, 0, 0, "", false
	}
	return seq, rev, commentRev, parts[4], true
}

func jitteredStreamMaxAge(base time.Duration) time.Duration {
	if base <= 0 {
		return base
	}
	spread := base / 9
	if spread <= 0 {
		return base
	}
	offset := time.Duration(rand.Int64N(int64(2*spread)+1)) - spread
	return base + offset
}

func writeSSE(rc *http.ResponseController, fn func() error) bool {
	if err := rc.SetWriteDeadline(time.Now().Add(sseWriteBudget)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return false
	}
	err := fn()
	if err == nil {
		err = rc.Flush()
	}
	_ = rc.SetWriteDeadline(time.Time{})
	return err == nil
}

type eventFrameMeta struct {
	Type       string `json:"type"`
	Seq        int64  `json:"seq"`
	Rev        int64  `json:"rev"`
	CommentRev int64  `json:"comment_rev"`
}

func parseEventFrameMeta(frame []byte) eventFrameMeta {
	var meta eventFrameMeta
	_ = json.Unmarshal(frame, &meta)
	return meta
}

// newOpPaths is countOps' sibling: the paths of the ops this push actually
// added, in journal order. Same storedMax filter — an op the hub already had
// is not news. Deduped, because a push that rewrote one file ten times is one
// path as far as a client refetch is concerned.
func newOpPaths(ops []journal.Op, storedMax int64) []string {
	seen := map[string]bool{}
	var out []string
	for _, op := range ops {
		if op.Seq <= storedMax || seen[op.Path] {
			continue
		}
		seen[op.Path] = true
		out = append(out, op.Path)
	}
	return out
}

// refuseUnstreamable answers a stream the connection cannot actually carry,
// and reports whether it did.
//
// http.ResponseController finds a Flusher by walking Unwrap(), so a middleware
// that wraps http.ResponseWriter and implements neither leaves every stream
// unflushable. A handler that discovers this only AFTER WriteHeader can do
// nothing but hang up, and what reaches the browser then is a valid, empty,
// closed 200 that EventSource retries forever — live updates and co-editing
// both dead, with no error anywhere to say so. That shipped to production
// once, behind an analytics middleware; the point of checking before a byte
// is written is that the next one is a 500 in the log instead.
func refuseUnstreamable(w http.ResponseWriter, r *http.Request) bool {
	for rw := w; ; {
		if _, ok := rw.(http.Flusher); ok {
			return false
		}
		u, ok := rw.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			break
		}
		rw = u.Unwrap()
	}
	log.Printf("bdrive: cannot stream %s — an http.ResponseWriter in the "+
		"middleware chain implements neither Flush nor Unwrap, so live "+
		"updates and collaborative editing cannot work", r.URL.Path)
	http.Error(w, "this server cannot stream events", http.StatusInternalServerError)
	return true
}

func (s *Server) handleEvents(v *volume, w http.ResponseWriter, r *http.Request) {
	if refuseUnstreamable(w, r) {
		return
	}
	rc := http.NewResponseController(w)
	project := projectID(r)
	// The stream now carries who opened it, because presence is a property of
	// this connection rather than of a timer (presence.go). Same fallback the
	// presence handler uses: an account email, else the device, else nobody.
	actor := presenceActor(s, r)
	ops := s.opStore()
	var preSeq, preRev, preCommentRev int64
	if ops != nil {
		preSeq, preRev, preCommentRev, _, _ = ops.EventCursor(r.Context(), project)
	}
	preVis, preScopeKey, visOK := s.streamVisibilityWithTag(r, project)
	if !visOK {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// Subscribe AFTER sampling the pre-subscribe cursor so postSeq/postScopeKey
	// below detects any commit that raced between sampling and subscription.
	sub, ok := s.events().subscribe(project, actor)
	if !ok {
		http.Error(w, "too many event streams open; try again shortly", http.StatusServiceUnavailable)
		return
	}
	defer func() {
		s.events().unsubscribe(project, sub)
		s.streamGone(project, actor)
	}()
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	// The frames are small and the stream is long-lived: gzip here buffers
	// and defeats the entire point of pushing.
	h.Set("Content-Encoding", "identity")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // nginx and friends
	w.WriteHeader(http.StatusOK)
	if !writeSSE(rc, func() error {
		_, err := w.Write([]byte("retry: 5000\n\n"))
		return err
	}) {
		return // the client hung up between the header and the first flush
	}

	curSeq, curRev, curCommentRev := preSeq, preRev, preCommentRev
	curVis, curScopeKey := preVis, preScopeKey
	postCommentDirty := false
	if ops != nil {
		if nSeq, nRev, nCRev, dirty, err := ops.EventCursor(r.Context(), project); err == nil {
			curSeq, curRev, curCommentRev, postCommentDirty = nSeq, nRev, nCRev, dirty
		} else {
			postCommentDirty = true
		}
	}
	if nVis, nScopeKey, ok := s.streamVisibilityWithTag(r, project); !ok {
		return
	} else {
		curVis, curScopeKey = nVis, nScopeKey
	}

	// Reconnect catch-up when Last-Event-ID (or query ?last_event_id=) is provided.
	if lastID := r.Header.Get("Last-Event-ID"); lastID != "" || r.URL.Query().Get("last_event_id") != "" {
		if lastID == "" {
			lastID = r.URL.Query().Get("last_event_id")
		}
		pSeq, pRev, pCommentRev, pScopeKey, parsed := parseEventCursor(lastID)
		if !parsed || ops == nil {
			sentSeq, sentRev, sentCRev, sentScopeKey := curSeq, curRev, curCommentRev, curScopeKey
			if !s.writeCatchupSteps(w, rc, project, curVis, &sentSeq, &sentRev, &sentCRev, &sentScopeKey,
				curSeq, curRev, curCommentRev, curScopeKey, true, postCommentDirty || curCommentRev > 0) {
				return
			}
		} else {
			sentSeq, sentRev, sentCRev, sentScopeKey := pSeq, pRev, pCommentRev, pScopeKey
			if !s.writeCatchupSteps(w, rc, project, curVis, &sentSeq, &sentRev, &sentCRev, &sentScopeKey,
				curSeq, curRev, curCommentRev, curScopeKey, false, postCommentDirty) {
				return
			}
		}
	} else if curSeq != preSeq || curRev != preRev || curCommentRev != preCommentRev || curScopeKey != preScopeKey || postCommentDirty {
		// Something changed between pre-subscribe sampling and finishing subscribe;
		// emit step-by-step catch-up frames before advertising curID.
		sentSeq, sentRev, sentCRev, sentScopeKey := preSeq, preRev, preCommentRev, preScopeKey
		if !s.writeCatchupSteps(w, rc, project, curVis, &sentSeq, &sentRev, &sentCRev, &sentScopeKey,
			curSeq, curRev, curCommentRev, curScopeKey, false, postCommentDirty) {
			return
		}
	}
	curID := formatEventCursor(curSeq, curRev, curCommentRev, curScopeKey)

	if r.URL.Query().Get("cursor") == "1" {
		if !writeCursorEvent(w, rc, curID) {
			return
		}
	}

	maxAge := s.StreamMaxAge
	if maxAge <= 0 {
		maxAge = streamMaxAge
	}
	shutdownDone := s.collabContext().Done()
	tick := time.NewTicker(keepalive)
	defer tick.Stop()
	old := time.NewTimer(jitteredStreamMaxAge(maxAge))
	defer old.Stop()
	drainCh, isDraining := s.drainState()
	var drainTimer *time.Timer
	var drainC <-chan time.Time
	defer func() {
		if drainTimer != nil {
			drainTimer.Stop()
		}
	}()
	if isDraining {
		d := min(drainJitter(s.drainGrace()), 2*time.Second)
		drainTimer = time.NewTimer(d)
		drainC = drainTimer.C
		drainCh = nil
	}
	keepaliveCount := 0
	pendingCommentRevs := map[int64]struct{}{}
	for {
		select {
		case <-r.Context().Done():
			return
		case <-shutdownDone:
			return
		case <-sub.evicted:
			return
		case <-old.C:
			return
		case <-drainCh:
			drainCh = nil
			d := drainJitter(s.drainGrace())
			if drainTimer == nil {
				drainTimer = time.NewTimer(d)
			} else {
				drainTimer.Reset(d)
			}
			drainC = drainTimer.C
		case <-drainC:
			_, stillDraining := s.drainState()
			if stillDraining {
				return
			}
			drainC = nil
			drainCh, isDraining = s.drainState()
			if isDraining {
				d := min(drainJitter(s.drainGrace()), 2*time.Second)
				drainTimer.Reset(d)
				drainC = drainTimer.C
			}
		case frame := <-sub.ch:
			meta := parseEventFrameMeta(frame)
			vis, scopeKey, ok := s.streamVisibilityWithTag(r, project)
			if !ok {
				return // the project is gone, or this reader may no longer read it
			}
			if sub.lost.Swap(false) {
				// Frames were dropped between this one and the last: emit step-by-step
				// invalidations (scope -> resync -> comments) so each frame ID reflects only
				// what that frame invalidated.
				nSeq, nRev, nCRev, forceC := curSeq, curRev, curCommentRev, false
				if ops != nil {
					if qSeq, qRev, qCRev, dirty, qerr := ops.EventCursor(r.Context(), project); qerr == nil {
						nSeq, nRev, nCRev, forceC = qSeq, qRev, qCRev, dirty
					} else {
						forceC = true
					}
					clear(pendingCommentRevs)
				}
				if !s.writeCatchupSteps(w, rc, project, vis, &curSeq, &curRev, &curCommentRev, &curScopeKey,
					nSeq, nRev, nCRev, scopeKey, true, forceC) {
					return
				}
			}
			// Frames are published once for every listener, so what this one
			// may see is decided here, on the way out, from the project as it
			// stands NOW.
			out, ok := frameFor(frame, vis)
			if !ok {
				continue
			}
			// Advance each cursor component only when its own invalidation/commit
			// frame is delivered (never jump curScopeKey on non-scope change frames,
			// and never advance curCommentRev on resync without also emitting comments).
			emitTrailingComments := false
			targetCRev := curCommentRev
			switch meta.Type {
			case "presence":
			case "scope":
				curScopeKey = scopeKey
			case "resync":
				// Step 1: if scope moved, advance curScopeKey FIRST with old file/comment cursors.
				if scopeKey != curScopeKey {
					if !s.writeCatchupSteps(w, rc, project, vis, &curSeq, &curRev, &curCommentRev, &curScopeKey,
						curSeq, curRev, curCommentRev, scopeKey, false, false) {
						return
					}
				}
				if ops != nil {
					nSeq, nRev, nCRev, dirty, qerr := ops.EventCursor(r.Context(), project)
					if qerr == nil {
						curSeq, curRev = nSeq, nRev
						if nCRev != curCommentRev || dirty {
							emitTrailingComments = true
							targetCRev = nCRev
						}
					} else {
						emitTrailingComments = true
					}
					clear(pendingCommentRevs)
				}
			case "comments":
				if meta.CommentRev > 0 {
					// Advance curCommentRev strictly along contiguous revs without mutating
					// out, so withheld comments on hidden files or out-of-order deliveries
					// neither strip visible Paths nor mark an unconfirmed gap as delivered.
					if ops != nil && meta.CommentRev > curCommentRev {
						pendingCommentRevs[meta.CommentRev] = struct{}{}
						for {
							if _, ok := pendingCommentRevs[curCommentRev+1]; !ok {
								break
							}
							curCommentRev++
							delete(pendingCommentRevs, curCommentRev)
						}
					} else if meta.CommentRev > curCommentRev {
						curCommentRev = meta.CommentRev
					}
				} else if ops != nil {
					if _, _, nCRev, nCDirty, cerr := ops.EventCursor(r.Context(), project); cerr == nil && (nCRev != curCommentRev || nCDirty) {
						curCommentRev = nCRev
						clear(pendingCommentRevs)
						out = []byte(`{"type":"comments"}`)
					}
				}
			default:
				if meta.Seq > 0 || meta.Rev > 0 {
					// If commits arrived out of order (meta.Rev skipped curRev+1),
					// emit resync first (preserving curCommentRev and curScopeKey).
					if ops != nil && meta.Rev > 0 && meta.Rev > curRev+1 {
						nSeq := curSeq
						if meta.Seq > nSeq {
							nSeq = meta.Seq
						}
						if !s.writeCatchupSteps(w, rc, project, vis, &curSeq, &curRev, &curCommentRev, &curScopeKey,
							nSeq, meta.Rev, curCommentRev, curScopeKey, true, false) {
							return
						}
					} else {
						if meta.Seq > curSeq {
							curSeq = meta.Seq
						}
						if meta.Rev > curRev {
							curRev = meta.Rev
						}
					}
				} else if ops != nil {
					if nSeq, nRev, nCRev, nCDirty, cerr := ops.EventCursor(r.Context(), project); cerr == nil && (nSeq != curSeq || nRev != curRev || nCDirty) {
						clear(pendingCommentRevs)
						if !s.writeCatchupSteps(w, rc, project, vis, &curSeq, &curRev, &curCommentRev, &curScopeKey,
							nSeq, nRev, curCommentRev, scopeKey, true, false) {
							return
						}
						if nCRev != curCommentRev || nCDirty {
							emitTrailingComments = true
							targetCRev = nCRev
						}
					}
				}
			}
			curID = formatEventCursor(curSeq, curRev, curCommentRev, curScopeKey)
			if !writeFrameWithID(w, rc, curID, out) {
				return
			}
			if emitTrailingComments {
				curCommentRev = targetCRev
				curID = formatEventCursor(curSeq, curRev, curCommentRev, curScopeKey)
				if !writeFrameWithID(w, rc, curID, []byte(`{"type":"comments"}`)) {
					return
				}
			}
			// A browser keeps the last roster it was sent, so after a scope
			// change a teammate on a file that just became hidden would stay
			// on screen until somebody moved.
			if bytes.Equal(frame, scopeFrame) {
				people, _ := visiblePeople(s.presence().roster(project), vis)
				roster, err := json.Marshal(changeEvent{Type: "presence", People: people})
				if err != nil || !writeFrameWithID(w, rc, curID, roster) {
					return
				}
			}
		case <-tick.C:
			keepaliveCount++
			if keepaliveCount%3 == 0 {
				if _, _, ok := s.streamVisibilityWithTag(r, project); !ok {
					return
				}
			}
			if sub.lost.Swap(false) {
				vis, scopeKey, ok := s.streamVisibilityWithTag(r, project)
				if !ok {
					return
				}
				nSeq, nRev, nCRev, forceC := curSeq, curRev, curCommentRev, false
				if ops != nil {
					if qSeq, qRev, qCRev, dirty, qerr := ops.EventCursor(r.Context(), project); qerr == nil {
						nSeq, nRev, nCRev, forceC = qSeq, qRev, qCRev, dirty
					} else {
						forceC = true
					}
					clear(pendingCommentRevs)
				}
				if !s.writeCatchupSteps(w, rc, project, vis, &curSeq, &curRev, &curCommentRev, &curScopeKey,
					nSeq, nRev, nCRev, scopeKey, true, forceC) {
					return
				}
				curID = formatEventCursor(curSeq, curRev, curCommentRev, curScopeKey)
				continue
			}
			if !writeSSE(rc, func() error {
				_, err := w.Write([]byte(": keepalive\n\n"))
				return err
			}) {
				return
			}
		}
	}
}

func (s *Server) writeCatchupSteps(
	w http.ResponseWriter,
	rc *http.ResponseController,
	project string,
	vis pathFilter,
	sentSeq, sentRev, sentCRev *int64,
	sentScopeKey *string,
	tgtSeq, tgtRev, tgtCRev int64,
	tgtScopeKey string,
	forceResync, forceComments bool,
) bool {
	if *sentScopeKey != tgtScopeKey {
		*sentScopeKey = tgtScopeKey
		scopeID := formatEventCursor(*sentSeq, *sentRev, *sentCRev, *sentScopeKey)
		if !writeFrameWithID(w, rc, scopeID, scopeFrame) {
			return false
		}
		people, _ := visiblePeople(s.presence().roster(project), vis)
		roster, rerr := json.Marshal(changeEvent{Type: "presence", People: people})
		if rerr != nil || !writeFrameWithID(w, rc, scopeID, roster) {
			return false
		}
	}
	if forceResync || *sentSeq != tgtSeq || *sentRev != tgtRev {
		*sentSeq, *sentRev = tgtSeq, tgtRev
		resyncID := formatEventCursor(*sentSeq, *sentRev, *sentCRev, *sentScopeKey)
		if !writeFrameWithID(w, rc, resyncID, []byte(`{"type":"resync"}`)) {
			return false
		}
	}
	if forceComments || *sentCRev != tgtCRev {
		*sentCRev = tgtCRev
		commentID := formatEventCursor(*sentSeq, *sentRev, *sentCRev, *sentScopeKey)
		if !writeFrameWithID(w, rc, commentID, []byte(`{"type":"comments"}`)) {
			return false
		}
	}
	return true
}

func writeFrame(w http.ResponseWriter, rc *http.ResponseController, frame []byte) bool {
	return writeFrameWithID(w, rc, "", frame)
}

func writeFrameWithID(w http.ResponseWriter, rc *http.ResponseController, id string, frame []byte) bool {
	return writeSSE(rc, func() error {
		if id != "" {
			if _, err := fmt.Fprintf(w, "id: %s\n", id); err != nil {
				return err
			}
		}
		if _, err := w.Write([]byte("data: ")); err != nil {
			return err
		}
		if _, err := w.Write(frame); err != nil {
			return err
		}
		_, err := w.Write([]byte("\n\n"))
		return err
	})
}

func writeCursorEvent(w http.ResponseWriter, rc *http.ResponseController, id string) bool {
	if id == "" {
		return true
	}
	return writeSSE(rc, func() error {
		_, err := fmt.Fprintf(w, "event: cursor\nid: %s\ndata: 1\n\n", id)
		return err
	})
}
