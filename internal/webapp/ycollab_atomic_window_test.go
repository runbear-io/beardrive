package webapp

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/reearth/ygo/crdt"
	"github.com/runbear-io/beardrive/internal/remote"
)

/* Issue #403: a co-edited file must never be visible to another hub process
   before the Yjs state that spells it. A process that seeds a room in that
   window builds the text again under its own client id, and when the
   writer's items reach it (the Redis relay, a reconnecting browser) the CRDT
   keeps both copies.

   These tests only use what the pre-fix hub already had, so they run against
   it and fail there: each one stops the writer at its first Yjs-state write
   and lets the other process look at the file at exactly that point. */

// historyGate runs a hook once, at the next write of a Yjs state object
// (anything under ydoc/ except the legacy head pointer), before the write
// lands. It catches plain Puts on the inner backend and conditional ones
// through casBackend's beforePut, which runs outside its lock so the hook may
// use the same storage.
type historyGate struct {
	remote.Backend
	cas  *casBackend
	mu   sync.Mutex
	next func(key string) error
}

func isStateKey(key string) bool {
	return strings.Contains(key, "ydoc/") && !strings.Contains(key, "ydoc/head/")
}

func gateHistory(s *Server) *historyGate {
	c := s.Root.(*casBackend)
	g := &historyGate{Backend: c.Backend, cas: c}
	c.Backend = g
	return g
}

// once arms the gate for the next state write by any process on the root.
func (g *historyGate) once(fn func(key string) error) {
	g.mu.Lock()
	g.next = fn
	g.mu.Unlock()
	g.armConditional()
}

func (g *historyGate) take(key string) func(string) error {
	if !isStateKey(key) {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	fn := g.next
	g.next = nil
	return fn
}

func (g *historyGate) armConditional() {
	g.cas.mu.Lock()
	defer g.cas.mu.Unlock()
	g.cas.beforePut = func(key string) {
		if fn := g.take(key); fn != nil {
			_ = fn(key) // a conditional write cannot be failed from here; tests that fail writes use Put
			return
		}
		g.mu.Lock()
		armed := g.next != nil
		g.mu.Unlock()
		if armed {
			g.armConditional() // consumed by an unrelated key: keep waiting
		}
	}
}

func (g *historyGate) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if fn := g.take(key); fn != nil {
		if err := fn(key); err != nil {
			return err
		}
	}
	return g.Backend.Put(ctx, key, r, size)
}

// blockAt arms the gate to park the writer until release is closed, and
// returns a channel closed once it is parked.
func (g *historyGate) blockAt(release <-chan struct{}) <-chan struct{} {
	entered := make(chan struct{})
	g.once(func(string) error {
		close(entered)
		<-release
		return nil
	})
	return entered
}

func putFile(t *testing.T, s *Server, p Project, path, body string) {
	t.Helper()
	if r := putContent(t, s.Handler(), "/api/p/"+p.ID+"/upload/content?path="+path, body, ""); r.Code != 200 {
		t.Fatalf("put %s: %d %s", path, r.Code, r.Body)
	}
}

// replayOnto seeds a fresh document from s, as a process opening the room
// would, then merges the writer's state into it, as the relay or a returning
// browser would. The text must be the file once, never twice.
func replayOnto(t *testing.T, s *Server, room string, writer []byte) string {
	t.Helper()
	doc := crdt.New()
	if err := s.seedDoc(context.Background(), room, doc); err != nil {
		t.Fatalf("seed %s: %v", room, err)
	}
	if err := doc.ApplyUpdate(writer); err != nil {
		t.Fatal(err)
	}
	return doc.GetText("body").ToString()
}

func TestAtomicWindowSeedDuringSnapshot(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	gate := gateHistory(a)
	ctx := context.Background()
	room := p.ID + "/notes.md"
	putFile(t, a, p, "notes.md", "base\n")
	d := openRoom(t, a, room)
	typeInto(d, "from A\n")
	writer := d.EncodeStateAsUpdate()

	peer := crdt.New()
	seeded := false
	gate.once(func(string) error {
		if err := b.seedDoc(ctx, room, peer); err != nil {
			t.Errorf("seed during the write: %v", err)
		}
		seeded = true
		return nil
	})
	a.snapshotRoom(ctx, room)
	if !seeded {
		t.Fatal("the snapshot stored no Yjs state")
	}
	if err := peer.ApplyUpdate(writer); err != nil {
		t.Fatal(err)
	}
	if got := peer.GetText("body").ToString(); got != "base\nfrom A\n" {
		t.Fatalf("a room seeded mid-snapshot doubled the edit: %q", got)
	}
	if body, _, _, _ := b.roomBytes(ctx, room); string(body) != "base\nfrom A\n" {
		t.Fatalf("file = %q", body)
	}
}

func TestAtomicWindowRedisPeerJoinsDuringSnapshot(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	_, a, b, p := connectTestRedisPair(t)
	gate := gateHistory(a)
	ctx := context.Background()
	room := p.ID + "/notes.md"
	putFile(t, a, p, "notes.md", "base\n")
	for _, s := range []*Server{a, b} {
		s.rooms().writer(room, coEditor)
	}
	apply := func(s *Server, text string) {
		t.Helper()
		err := s.ydocs().Apply(ctx, room, func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
			txt := doc.GetText("body")
			transact(func(txn *crdt.Transaction) { txt.Insert(txn, txt.Len(), text, nil) })
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	textOf := func(s *Server) string {
		if doc := s.ydocs().GetDoc(room); doc != nil {
			return doc.GetText("body").ToString()
		}
		return ""
	}
	waitFor := func(what string, cond func() bool) {
		t.Helper()
		for end := time.Now().Add(3 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: a=%q b=%q", what, textOf(a), textOf(b))
			}
		}
	}

	apply(a, "from A\n")
	release := make(chan struct{})
	entered := gate.blockAt(release)
	done := make(chan struct{})
	go func() { defer close(done); a.snapshotRoom(ctx, room) }()
	select {
	case <-entered:
	case <-done:
		t.Fatal("the snapshot stored no Yjs state")
	case <-time.After(3 * time.Second):
		close(release)
		<-done
		t.Fatal("the snapshot never reached its state write")
	}
	apply(b, "") // B opens the room while A's write is parked
	close(release)
	<-done

	waitFor("A's edit reaching B", func() bool { return strings.Contains(textOf(b), "from A") })
	apply(b, "from B\n")
	waitFor("B's edit reaching A", func() bool { return strings.Contains(textOf(a), "from B") })
	a.snapshotRoom(ctx, room)
	want := "base\nfrom A\nfrom B\n"
	file, _, _, _ := a.roomBytes(ctx, room)
	if textOf(a) != want || textOf(b) != want || string(file) != want {
		t.Fatalf("a=%q b=%q file=%q, want %q", textOf(a), textOf(b), file, want)
	}
}

func TestAtomicWindowEqualBytesOnTwoPaths(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	a, b, p := newHubPair(t)
	ctx := context.Background()
	var one []byte
	for _, path := range []string{"one.md", "two.md"} {
		putFile(t, a, p, path, path+"\n")
		room := p.ID + "/" + path
		d := openRoom(t, a, room)
		txt := d.GetText("body")
		d.Transact(func(txn *crdt.Transaction) {
			txt.Delete(txn, 0, txt.Len())
			txt.Insert(txn, 0, "same\n", nil)
		})
		if path == "one.md" {
			one = d.EncodeStateAsUpdate()
		}
		a.snapshotRoom(ctx, room)
		a.rooms().drop(room)
		if body, _, _, err := a.roomBytes(ctx, room); err != nil || string(body) != "same\n" {
			t.Fatalf("%s = %q, %v", path, body, err)
		}
	}
	if got := replayOnto(t, b, p.ID+"/one.md", one); got != "same\n" {
		t.Fatalf("one.md rebuilt from two.md's history: %q", got)
	}
}

func TestAtomicWindowNewFile(t *testing.T) {
	fastRoom(t, time.Hour, time.Hour)
	for _, mode := range []string{"snapshot", "create-only"} {
		t.Run(mode, func(t *testing.T) {
			a, b, p := newHubPair(t)
			ctx := context.Background()
			room := p.ID + "/new.md"
			gate := gateHistory(a)
			d := openRoom(t, a, room)
			typeInto(d, "first\n")
			visible, stored := false, false
			gate.once(func(string) error {
				_, _, visible, _ = b.roomBytes(ctx, room)
				stored = true
				return nil
			})
			if mode == "snapshot" {
				a.snapshotRoom(ctx, room)
			} else if w := a.putVia(ctx, coEditor, p.ID, "new.md", "first\n", "", true); w.code != 200 {
				t.Fatalf("create: %d", w.code)
			}
			if !stored {
				t.Fatal("the new file was written without its Yjs state")
			}
			if visible {
				t.Fatal("the new file was visible before its Yjs state")
			}
			if got := replayOnto(t, b, room, d.EncodeStateAsUpdate()); got != "first\n" {
				t.Fatalf("replay = %q", got)
			}
		})
	}
}
