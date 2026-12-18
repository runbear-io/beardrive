package webapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reearth/ygo/crdt"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

/* Issue #403, the binding itself: every co-edited version is bound, in the
   commit that makes it the winner, to the exact Yjs state that spells it,
   and a room is rebuilt from that state or not at all. */

// boundRef is the state reference committed for path's current winner, ""
// when the winner has none.
func boundRef(t *testing.T, s *Server, p Project, path string) (string, FileInfo) {
	t.Helper()
	ctx := context.Background()
	_, fi, found, err := s.roomFile(ctx, p.ID+"/"+path)
	if err != nil || !found {
		t.Fatalf("%s: found=%v err=%v", path, found, err)
	}
	ref, err := s.Ops.roomStateDigest(ctx, p.ID, path, fi.Blob, fileWin(fi, path))
	if err != nil {
		t.Fatal(err)
	}
	return ref, fi
}

// assertBound checks that path's winner spells want, has a committed state,
// and that a room another process builds from it merges the writer's items
// without doubling them.
func assertBound(t *testing.T, a, b *Server, p Project, path string, writer *crdt.Doc, want string) {
	t.Helper()
	ref, fi := boundRef(t, a, p, path)
	if fi.Blob != shaOf(want) {
		t.Fatalf("%s: winner %s, want the blob of %q", path, fi.Blob, want)
	}
	if ref == "" {
		t.Fatalf("%s: the winner has no committed Yjs state", path)
	}
	if got := replayOnto(t, b, p.ID+"/"+path, writer.EncodeStateAsUpdate()); got != want {
		t.Fatalf("%s: replay = %q, want %q", path, got, want)
	}
}

func objectKey(t *testing.T, ref string, part int) string {
	t.Helper()
	obj, err := parseRoomObject(ref)
	if err != nil {
		t.Fatal(err)
	}
	return obj.key(part)
}

// hiddenObjects makes chosen state objects read as missing, standing in for
// an object lost from the bucket.
type hiddenObjects struct {
	remote.Backend
	mu     sync.Mutex
	suffix map[string]bool
}

func hideObjects(s *Server) *hiddenObjects {
	c := s.Root.(*casBackend)
	h := &hiddenObjects{Backend: c.Backend, suffix: map[string]bool{}}
	c.Backend = h
	return h
}

func (h *hiddenObjects) set(key string, hidden bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.suffix[key] = hidden
}

func (h *hiddenObjects) hidden(key string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, on := range h.suffix {
		if on && strings.HasSuffix(key, k) {
			return true
		}
	}
	return false
}

func (h *hiddenObjects) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if h.hidden(key) {
		return nil, fmt.Errorf("%s: %w", key, os.ErrNotExist)
	}
	return h.Backend.Get(ctx, key)
}

func (h *hiddenObjects) Exists(ctx context.Context, key string) (bool, error) {
	if h.hidden(key) {
		return false, nil
	}
	return h.Backend.Exists(ctx, key)
}

func readObject(t *testing.T, s *Server, p Project, key string) []byte {
	t.Helper()
	be, _ := s.projectBackend(p.ID)
	rc, err := be.Get(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeObject(t *testing.T, s *Server, p Project, key string, data []byte) {
	t.Helper()
	be, _ := s.projectBackend(p.ID)
	if err := be.Put(context.Background(), key, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
}

// A state write or a binding that fails must leave the previous version
// visible, and the next snapshot must still publish the edit.
func TestAtomicFailedPublicationLeavesFileAndRetries(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	for _, mode := range []string{"state-write", "binding"} {
		t.Run(mode, func(t *testing.T) {
			a, b, p := newHubPair(t)
			ctx := context.Background()
			room := p.ID + "/a.md"
			gate := gateHistory(a)
			putFile(t, a, p, "a.md", "base\n")
			d := openRoom(t, a, room)
			typeInto(d, "more\n")
			switch mode {
			case "state-write":
				gate.once(func(string) error { return errors.New("injected state write failure") })
			case "binding":
				if _, err := a.Ops.w.Exec(`CREATE TRIGGER refuse_binding BEFORE INSERT ON ydoc_states BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
					t.Fatal(err)
				}
			}
			_, _, ok, failed := a.snapshotWithProof(ctx, room, false)
			if body, _, _, _ := b.roomBytes(ctx, room); ok || failed == nil || string(body) != "base\n" {
				t.Fatalf("failed publication: confirmed=%v failure=%v file=%q", ok, failed, body)
			}
			if mode == "binding" {
				if _, err := a.Ops.w.Exec(`DROP TRIGGER refuse_binding`); err != nil {
					t.Fatal(err)
				}
			}
			a.snapshotRoom(ctx, room)
			assertBound(t, a, b, p, "a.md", d, "base\nmore\n")
		})
	}
}

type unavailableMirror struct {
	remote.Backend
	key string
}

func (u *unavailableMirror) Put(ctx context.Context, key string, r io.Reader, n int64) error {
	if key == u.key {
		return errors.New("legacy mirror unavailable")
	}
	return u.Backend.Put(ctx, key, r, n)
}

func TestAtomicMirrorFailurePreventsPublication(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	ctx := context.Background()
	room := p.ID + "/a.md"
	a.Collab.LegacyHistory = true
	c := a.Root.(*casBackend)
	deny := &unavailableMirror{Backend: c.Backend, key: p.ID + "/" + historyKey(shaOf("base\nedit\n"))}
	c.Backend = deny
	putFile(t, a, p, "a.md", "base\n")
	d := openRoom(t, a, room)
	typeInto(d, "edit\n")
	_, _, ok, failure := a.snapshotWithProof(ctx, room, false)
	body, _, _, err := b.roomBytes(ctx, room)
	if ok || failure == nil || err != nil || string(body) != "base\n" {
		t.Fatalf("mirror failure published %q, ok=%v err=%v", body, ok, err)
	}
	deny.key = ""
	a.snapshotRoom(ctx, room)
	assertBound(t, a, b, p, "a.md", d, "base\nedit\n")
	legacy := b.roomHistory(ctx, p.ID, shaOf("base\nedit\n"))
	if legacy == nil || !knows(legacy, d.EncodeStateAsUpdate()) {
		t.Fatal("retry did not publish the matching mirror")
	}
}

func TestAtomicLegacyMirrorUndoKeepsHistory(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, _, p := newHubPair(t)
	a.Collab.LegacyHistory = true
	room := p.ID + "/notes.md"
	ctx := context.Background()
	putFile(t, a, p, "notes.md", "initial paragraph\n")
	d := openRoom(t, a, room)
	x := d.GetText("body")
	end := x.Len()
	typeInto(d, "z")
	a.snapshotRoom(ctx, room)
	beforeUndo := d.EncodeStateAsUpdate()
	d.Transact(func(tx *crdt.Transaction) { x.Delete(tx, end, 1) })
	a.snapshotRoom(ctx, room)
	mirror := a.roomHistory(ctx, p.ID, shaOf("initial paragraph\n"))
	if !knows(mirror, beforeUndo) || !knows(mirror, d.EncodeStateAsUpdate()) {
		t.Fatal("undo did not advance the mirror for the original content")
	}
}

func TestAtomicLegacyMirrorRetryAfterBindingRollback(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	a.Collab.LegacyHistory, b.Collab.LegacyHistory = true, true
	ctx := context.Background()
	room := p.ID + "/notes.md"
	putFile(t, a, p, "notes.md", "first\n")
	if _, err := a.Ops.w.Exec(`CREATE TRIGGER reject_seed BEFORE INSERT ON ydoc_states BEGIN SELECT RAISE(ABORT,'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := a.seedDoc(ctx, room, crdt.New()); err == nil {
		t.Fatal("accepted failed seed")
	}
	if _, err := a.Ops.w.Exec(`DROP TRIGGER reject_seed`); err != nil {
		t.Fatal(err)
	}
	d := crdt.New()
	if err := b.seedDoc(ctx, room, d); err != nil {
		t.Fatalf("failed seed poisoned retry: %v", err)
	}
	assertBound(t, a, b, p, "notes.md", d, "first\n")
}

func TestAtomicLegacyRetryAfterMirrorBeforeCommit(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	room := p.ID + "/notes.md"
	b.Collab.LegacyHistory = true
	putFile(t, a, p, "notes.md", "seed")
	fi, _ := liveWin(t, a.Ops, p.ID, "notes.md")
	// Simulate a crash between the conditional object put and SQL commit.
	first := legacySeedDoc(p.ID, "notes.md", fi.Blob, nil)
	typeInto(first, "seed")
	state := first.EncodeStateAsUpdate()
	writeObject(t, a, p, historyKey(fi.Blob), state)
	if got := replayOnto(t, b, room, state); got != "seed" {
		t.Fatalf("retry=%q", got)
	}
	assertBound(t, a, b, p, "notes.md", first, "seed")
}

func TestAtomicLegacyRetryAfterIdenticalNewVersion(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	ctx := context.Background()
	b.Collab.LegacyHistory = true
	path := "notes.md"
	putFile(t, a, p, path, "seed")
	fi, win := liveWin(t, a.Ops, p.ID, path)
	first := legacySeedDoc(p.ID, path, fi.Blob, nil)
	typeInto(first, "seed")
	state := first.EncodeStateAsUpdate()
	writeObject(t, a, p, historyKey(fi.Blob), state)
	// A different device publishes the same bytes before the opener retries.
	_, err := a.Ops.CommitOps(ctx, CommitOpsRequest{Project: p.ID, StampDevice: Identity{ID: "other"}, Ops: []journal.Op{{Kind: journal.KindPut, Path: path, Blob: fi.Blob, Size: fi.Size}}})
	if err != nil {
		t.Fatal(err)
	}
	_, next := liveWin(t, b.Ops, p.ID, path)
	if next == win {
		t.Fatal("the second operation did not advance the version")
	}
	if got := replayOnto(t, b, p.ID+"/"+path, state); got != "seed" {
		t.Fatalf("retry = %q", got)
	}
	assertBound(t, a, b, p, path, first, "seed")
}

func TestAtomicMirrorCollisionLeavesFirstHistoryIntact(t *testing.T) {
	a, _, p := newHubPair(t)
	a.Collab.LegacyHistory = true
	ctx := context.Background()
	one, two := crdt.New(), crdt.New()
	typeInto(one, "same")
	typeInto(two, "same")
	sha := shaOf("same")
	for range 2 {
		if err := a.legacyMirror(p.ID, sha, one.EncodeStateAsUpdate())(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.legacyMirror(p.ID, sha, two.EncodeStateAsUpdate())(ctx); err == nil {
		t.Fatal("overwrote independent legacy history")
	}
	if !bytes.Equal(a.roomHistory(ctx, p.ID, sha), one.EncodeStateAsUpdate()) {
		t.Fatal("legacy history changed on conflict")
	}
}

func TestAtomicOversizeLegacyMirrorRefusesPublication(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	a.Collab.LegacyHistory = true
	ctx := context.Background()
	room := p.ID + "/a.md"
	putFile(t, a, p, "a.md", "base\n")
	d := openRoom(t, a, room)
	typeInto(d, "edit\n")
	aux := d.GetText("aux")
	d.Transact(func(txn *crdt.Transaction) { aux.Insert(txn, 0, strings.Repeat("z", maxHistoryBytes+64), nil) })
	_, _, ok, failed := a.snapshotWithProof(ctx, room, false)
	body, _, found, err := b.roomBytes(ctx, room)
	if ok || failed == nil || failed.code != 413 || err != nil || !found || string(body) != "base\n" {
		t.Fatalf("incompatible history published: ok=%v failure=%+v file=%q err=%v", ok, failed, body, err)
	}
	a.Collab.LegacyHistory = false
	a.snapshotRoom(ctx, room)
	assertBound(t, a, b, p, "a.md", d, "base\nedit\n")
}

func TestAtomicHistoryLimitPreservesSave(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	a.Collab.HistoryReadLimit = maxHistoryBytes
	b.Collab.HistoryReadLimit = maxHistoryBytes
	ctx := context.Background()
	room := p.ID + "/a.md"
	putFile(t, a, p, "a.md", "base\n")
	d := openRoom(t, a, room)
	typeInto(d, "edit\n")
	aux := d.GetText("aux")
	d.Transact(func(txn *crdt.Transaction) { aux.Insert(txn, 0, strings.Repeat("z", maxHistoryBytes+64), nil) })
	a.snapshotRoom(ctx, room)
	body, _, found, err := b.roomBytes(ctx, room)
	if err != nil || !found || string(body) != "base\nedit\n" {
		t.Fatalf("large history prevented saving: %q, %v", body, err)
	}
	// Without a relay B can reopen only after A releases its write lease.
	a.dropRoom(room)
	rec := syncAs(t, b.Handler(), p.ID, "a.md", map[string]any{"peek": true})
	if rec.Code != 413 || !strings.Contains(rec.Body.String(), "history_read_limit") {
		t.Fatalf("over-limit cold open: %d %s", rec.Code, rec.Body.String())
	}
	b.Collab.HistoryReadLimit = 2 * maxHistoryBytes
	if got := replayOnto(t, b, room, d.EncodeStateAsUpdate()); got != string(body) {
		t.Fatalf("reopen after raising limit: %q", got)
	}
}

// A committed state that cannot be read back exactly refuses the room: a
// seed from the bytes would duplicate the text the writer's items carry.
func TestAtomicCommittedStateMustBeIntact(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	for _, mode := range []string{"overwritten", "missing", "large-missing-part", "large-short-part"} {
		t.Run(mode, func(t *testing.T) {
			a, b, p := newHubPair(t)
			ctx := context.Background()
			room := p.ID + "/a.md"
			hide := hideObjects(a)
			putFile(t, a, p, "a.md", "base\n")
			d := openRoom(t, a, room)
			typeInto(d, "edit\n")
			large := strings.HasPrefix(mode, "large")
			if large {
				aux := d.GetText("aux")
				d.Transact(func(txn *crdt.Transaction) { aux.Insert(txn, 0, strings.Repeat("z", maxHistoryBytes+64), nil) })
			}
			a.snapshotRoom(ctx, room)
			ref, _ := boundRef(t, a, p, "a.md")
			if large != strings.Contains(ref, ":") {
				t.Fatalf("reference %q for a large=%v state", ref, large)
			}
			part := 0
			if large {
				part = 1
			}
			key := objectKey(t, ref, part)
			saved := readObject(t, a, p, key)
			switch mode {
			case "overwritten":
				writeObject(t, a, p, key, append(bytes.Clone(saved[:len(saved)-1]), saved[len(saved)-1]^1))
			case "large-short-part":
				writeObject(t, a, p, key, saved[:len(saved)-1])
			default:
				hide.set(key, true)
			}
			if err := b.seedDoc(ctx, room, crdt.New()); err == nil {
				t.Fatal("seeded a room from a damaged committed state")
			}
			writeObject(t, a, p, key, saved)
			hide.set(key, false)
			if got := replayOnto(t, b, room, d.EncodeStateAsUpdate()); got != "base\nedit\n" {
				t.Fatalf("replay after repair = %q", got)
			}
		})
	}
}

// Writes that reach a room from outside it, on each path that moves the
// live document, are bound to the state the room ends up holding.
func TestAtomicOutsideWritesBindTheRoomState(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	for _, mode := range []string{"fold", "fold-local", "move", "final-move", "adopt"} {
		t.Run(mode, func(t *testing.T) {
			a, b, p := newHubPair(t)
			if mode == "adopt" {
				_, a, b, p = connectTestRedisPair(t)
			}
			ctx := context.Background()
			room := p.ID + "/notes.md"
			want := "base\noutside\n"
			putFile(t, a, p, "notes.md", "base\n")
			d := liveRoom(t, a, room, true)
			defer a.rooms().drop(room)
			if mode == "adopt" {
				// The room already spells the write it is about to adopt.
				typeInto(d, "outside\n")
				if !a.holdLease(ctx, room) {
					t.Fatal("A did not take the lease")
				}
			}
			putFile(t, b, p, "notes.md", want)
			switch mode {
			case "fold":
				if !a.foldRoomWrite(ctx, p.ID, "notes.md", shaOf(want), func(*crdt.Doc) bool { return true }) {
					t.Fatal("not folded")
				}
			case "fold-local":
				if !a.foldIntoRoomLocal(ctx, p.ID, "notes.md", shaOf(want)) {
					t.Fatal("not folded")
				}
			case "move":
				a.moveDoc(ctx, room, "base\n", want, shaOf(want), true, false)
			case "final-move":
				a.moveDoc(ctx, room, "base\n", want, shaOf(want), true, true)
			case "adopt":
				a.adoptRoomWrite(ctx, p.ID, "notes.md", shaOf(want), strings.NewReader(want))
			}
			if got := d.GetText("body").ToString(); got != want {
				t.Fatalf("room = %q", got)
			}
			assertBound(t, a, b, p, "notes.md", d, want)
		})
	}
}

func TestAtomicFoldPreservesTypingAfterCleanCheck(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	room := p.ID + "/notes.md"
	putFile(t, a, p, "notes.md", "base\n")
	doc := liveRoom(t, a, room, true)
	putFile(t, b, p, "notes.md", "outside\n")
	checked := false
	a.foldRoomWrite(context.Background(), p.ID, "notes.md", shaOf("outside\n"), func(current *crdt.Doc) bool {
		clean := current == doc && current.GetText("body").ToString() == "base\n"
		if clean && !checked {
			checked = true
			typeInto(doc, "typed after check\n")
		}
		return clean
	})
	if got := doc.GetText("body").ToString(); !checked || strings.Count(got, "typed after check\n") != 1 {
		t.Fatalf("concurrent edit lost or duplicated: %q", got)
	}
}

func TestAtomicFirstExternalVersionWithLiveHolder(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	_, a, b, p := connectTestRedisPair(t)
	room := p.ID + "/empty.md"
	ctx := context.Background()
	putFile(t, a, p, "empty.md", "")
	d := liveRoom(t, a, room, true)
	if !a.holdLease(ctx, room) {
		t.Fatal("missing lease")
	}
	typeInto(d, "first edit\n")
	putFile(t, b, p, "empty.md", "first edit\n")
	if got := replayOnto(t, b, room, d.EncodeStateAsUpdate()); got != "first edit\n" {
		t.Fatalf("first external version replayed as %q", got)
	}
}

// While another process holds the room, a newer unbound version is the
// holder's to bind: a second process is sent there instead of splicing its
// own copy, and builds on the holder's items once the room has ended.
func TestAtomicUnboundVersionWaitsForTheHolder(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	_, a, b, p := connectTestRedisPair(t)
	ctx := context.Background()
	room := p.ID + "/a.md"
	putFile(t, a, p, "a.md", "base\n")
	d := liveRoom(t, a, room, true)
	if !a.holdLease(ctx, room) {
		t.Fatal("A did not take the lease")
	}
	prior := d.EncodeStateAsUpdate()
	putFile(t, b, p, "a.md", "base\nexternal\n")
	start := time.Now()
	if err := b.seedDoc(ctx, room, crdt.New()); !errors.Is(err, errRoomElsewhere) {
		t.Fatalf("seed behind an active holder: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("the refusal waited instead of answering")
	}
	a.dropRoom(room)
	if got := replayOnto(t, b, room, prior); got != "base\nexternal\n" {
		t.Fatalf("replay = %q", got)
	}
}

// Versions a room does not write itself still get exactly one state, and a
// room rebuilt on any of them takes the writer's items once.
func TestAtomicVersionsBeyondTheSnapshot(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	for _, mode := range []string{"first-seed", "final-merge", "revert", "emptied", "delayed"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "delayed" {
				old := parkBackoff
				parkBackoff = 10 * time.Millisecond
				t.Cleanup(func() { parkBackoff = old })
			}
			a, b, p := newHubPair(t)
			ctx := context.Background()
			room := p.ID + "/notes.md"
			base := "a\nb\nc\n"
			putFile(t, a, p, "notes.md", base)
			d := openRoom(t, a, room)
			defer a.rooms().drop(room)
			want := base + "edit\n"
			switch mode {
			case "first-seed":
				want = base
			case "final-merge":
				putFile(t, a, p, "notes.md", base+"outside\n")
				txt := d.GetText("body")
				d.Transact(func(txn *crdt.Transaction) { txt.Insert(txn, 0, "mine\n", nil) })
				a.finalSnapshot(ctx, room)
				want = "mine\n" + base + "outside\n"
			case "revert", "emptied":
				typeInto(d, "edit\n")
				a.snapshotRoom(ctx, room)
				a.rooms().drop(room)
				want = base
				if mode == "emptied" {
					want = ""
				}
				putFile(t, a, p, "notes.md", want)
				if err := b.seedDoc(ctx, room, crdt.New()); err != nil {
					t.Fatal(err)
				}
			case "delayed":
				typeInto(d, "edit\n")
				a.rooms().drop(room)
				a.finishLater(ctx, room, coEditor, want, shaOf(base), d.EncodeStateAsUpdate())
				if !waitFile(t, a.Handler(), "/api/p/"+p.ID+"/file?path=notes.md", want, 5*time.Second) {
					t.Fatal("the delayed writer did not publish")
				}
				a.rooms().lockSnapshots(room)()
			}
			assertBound(t, a, b, p, "notes.md", d, want)
		})
	}
}

// A file written before this change has only the legacy object for its blob.
// A room still rebuilds from it, and with LegacyHistory on, every published
// state is mirrored there for older hub processes.
func TestAtomicLegacyHistory(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	t.Run("read", func(t *testing.T) {
		a, b, p := newHubPair(t)
		ctx := context.Background()
		base := "a\nb\n"
		putFile(t, a, p, "notes.md", base)
		old := crdt.New()
		typeInto(old, base)
		state := old.EncodeStateAsUpdate()
		writeObject(t, a, p, historyKey(shaOf(base)), state)
		a.storeRoomHead(ctx, p.ID, "notes.md", shaOf(base), state)
		if got := replayOnto(t, b, p.ID+"/notes.md", state); got != base {
			t.Fatalf("replay = %q", got)
		}
		assertBound(t, a, b, p, "notes.md", old, base)
	})
	for _, mirror := range []bool{false, true} {
		t.Run(fmt.Sprintf("mirror=%v", mirror), func(t *testing.T) {
			a, _, p := newHubPair(t)
			a.Collab.LegacyHistory = mirror
			ctx := context.Background()
			room := p.ID + "/notes.md"
			putFile(t, a, p, "notes.md", "base\n")
			d := openRoom(t, a, room)
			typeInto(d, "edit\n")
			a.snapshotRoom(ctx, room)
			legacy := a.roomHistory(ctx, p.ID, shaOf("base\nedit\n"))
			if mirror != (legacy != nil && knows(legacy, d.EncodeStateAsUpdate())) {
				t.Fatalf("legacy mirror present=%v with LegacyHistory=%v", legacy != nil, mirror)
			}
		})
	}
	t.Run("cannot-replace-binding", func(t *testing.T) {
		a, b, p := newHubPair(t)
		ctx := context.Background()
		room := p.ID + "/notes.md"
		putFile(t, a, p, "notes.md", "base\n")
		d := openRoom(t, a, room)
		typeInto(d, "edit\n")
		a.snapshotRoom(ctx, room)
		other := crdt.New()
		typeInto(other, "base\nedit\n")
		a.storeRoomHistory(ctx, p.ID, "notes.md", shaOf("base\nedit\n"), other.EncodeStateAsUpdate())
		assertBound(t, a, b, p, "notes.md", d, "base\nedit\n")
	})
}
