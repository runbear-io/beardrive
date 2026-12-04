package webapp

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

// handleEvents blocks until the connection goes away, so the one thing it must
// never do is outlive it. A ResponseRecorder never disconnects, which is what
// makes this worth pinning: a future test poking the route with the ordinary
// do() helper would otherwise hang the whole package until its timeout.
func TestEventStreamReturnsWhenTheClientGoesAway(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest("GET", "/api/events", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handleEvents(nil, httptest.NewRecorder(), r)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handleEvents did not return after the request context was cancelled")
	}
	// And it let go of its slot on the way out.
	if n := s.events().total; n != 0 {
		t.Fatalf("subscriber count = %d after the stream ended, want 0", n)
	}
}

// The other half of the loop: the sync client's Watcher capability against a
// real hub. This is what replaces the daemon's 10s remote gate, so it is worth
// exercising over a real connection rather than trusting the two halves apart.
func TestRemoteWatchReceivesAPush(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	be, err := remote.Open(context.Background(), ts.URL+"/p/"+p.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	w, ok := be.(remote.Watcher)
	if !ok {
		t.Fatal("the https backend must implement remote.Watcher")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := w.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.After(5 * time.Second)
	for {
		req, _ := http.NewRequest("PUT", ts.URL+"/api/p/"+p.ID+"/upload/content?path=note.md",
			strings.NewReader("hello"))
		wr, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		wr.Body.Close()
		select {
		case _, open := <-ch:
			if !open {
				t.Fatal("watch channel closed instead of signalling")
			}
			return
		case <-deadline:
			t.Fatal("no wakeup within 5s")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Cancelling the context must end the stream and close the channel, so the
// daemon's stopWatch actually stops it rather than leaking a goroutine per
// backend it drops.
func TestRemoteWatchClosesOnCancel(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	be, err := remote.Open(context.Background(), ts.URL+"/p/"+p.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := be.(remote.Watcher).Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case _, open := <-ch:
		if open {
			t.Fatal("expected a closed channel, got a signal")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("channel still open 5s after cancel")
	}
}

func TestEventHubFanOut(t *testing.T) {
	h := &eventHub{subs: map[string]map[*subscriber]struct{}{}}
	a, ok := h.subscribe("p1", "")
	if !ok {
		t.Fatal("subscribe a")
	}
	b, ok := h.subscribe("p1", "")
	if !ok {
		t.Fatal("subscribe b")
	}
	other, ok := h.subscribe("p2", "")
	if !ok {
		t.Fatal("subscribe other")
	}

	h.publish("p1", changeEvent{Type: "change", Paths: []string{"a.md"}})

	for name, sub := range map[string]*subscriber{"a": a, "b": b} {
		select {
		case frame := <-sub.ch:
			if !strings.Contains(string(frame), "a.md") {
				t.Errorf("%s: frame = %s", name, frame)
			}
		default:
			t.Errorf("%s: no frame", name)
		}
	}
	// A project's changes are that project's business: p2 subscribed to a
	// different id and must not learn a path from p1.
	select {
	case frame := <-other.ch:
		t.Fatalf("p2 subscriber got a p1 frame: %s", frame)
	default:
	}

	h.unsubscribe("p1", a)
	h.publish("p1", changeEvent{Type: "change", Paths: []string{"b.md"}})
	select {
	case <-a.ch:
		t.Fatal("unsubscribed listener still received")
	default:
	}
	if len(h.subs["p1"]) != 1 || h.total != 2 {
		t.Fatalf("after unsubscribe: subs=%d total=%d", len(h.subs["p1"]), h.total)
	}
}

// A listener that stops reading must not be able to slow a writer down, and
// must not silently miss changes either: it is told to resync instead.
func TestEventHubSlowSubscriberIsToldToResync(t *testing.T) {
	h := &eventHub{subs: map[string]map[*subscriber]struct{}{}}
	sub, _ := h.subscribe("p1", "")

	for i := 0; i < subBuffer+10; i++ {
		h.publish("p1", changeEvent{Type: "change", Paths: []string{"a.md"}})
	}
	if !sub.lost.Load() {
		t.Fatal("overflow did not mark the subscriber lost")
	}
	if got := len(sub.ch); got != subBuffer {
		t.Fatalf("queued %d frames, want the buffer's %d", got, subBuffer)
	}
}

func TestEventHubBounds(t *testing.T) {
	h := &eventHub{subs: map[string]map[*subscriber]struct{}{}}
	for i := 0; i < maxSubsPerProject; i++ {
		if _, ok := h.subscribe("p1", ""); !ok {
			t.Fatalf("refused subscriber %d, under the cap", i)
		}
	}
	if _, ok := h.subscribe("p1", ""); ok {
		t.Fatal("accepted a subscriber past maxSubsPerProject")
	}
	// The cap is per project, not global, until the global one is reached.
	if _, ok := h.subscribe("p2", ""); !ok {
		t.Fatal("a different project should still be able to subscribe")
	}
}

func TestPublishChangeTruncatesLongPathLists(t *testing.T) {
	s := &Server{}
	sub, _ := s.events().subscribe("", "")

	paths := make([]string, eventPathLimit+5)
	for i := range paths {
		paths[i] = "f.md"
	}
	s.publishChange(httptest.NewRequest("POST", "/", nil), "browser", paths, len(paths), 0)

	var ev changeEvent
	select {
	case frame := <-sub.ch:
		if err := json.Unmarshal(frame, &ev); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("no frame")
	}
	if len(ev.Paths) != eventPathLimit || !ev.More {
		t.Fatalf("paths=%d more=%v, want %d and more=true", len(ev.Paths), ev.More, eventPathLimit)
	}
}

// publishChange must stay silent for a write that changed nothing, so an
// idle push does not wake every client in the project.
func TestPublishChangeIgnoresEmptyWrites(t *testing.T) {
	s := &Server{}
	sub, _ := s.events().subscribe("", "")

	s.publishChange(httptest.NewRequest("POST", "/", nil), "sync", nil, 0, 0)
	select {
	case frame := <-sub.ch:
		t.Fatalf("published for a no-op write: %s", frame)
	default:
	}
}

func TestNewOpPaths(t *testing.T) {
	ops := []journal.Op{
		{Seq: 1, Path: "old.md"},
		{Seq: 2, Path: "a.md"},
		{Seq: 3, Path: "b.md"},
		{Seq: 4, Path: "a.md"}, // same file twice in one push is one path
	}
	got := newOpPaths(ops, 1)
	want := []string{"a.md", "b.md"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// End to end over real HTTP: a browser write reaches a listener's stream.
// httptest.NewServer, not a ResponseRecorder — the handler only returns when
// the connection does, so this needs a real one.
func TestEventStreamDeliversAWrite(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/p/" + p.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("events: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}

	frames := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if line := sc.Text(); strings.HasPrefix(line, "data: ") {
				frames <- strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	// The subscriber registers when the handler runs, which races this write.
	// Retry rather than sleep: the write is idempotent at the same path.
	deadline := time.After(5 * time.Second)
	for {
		req, _ := http.NewRequest("PUT", ts.URL+"/api/p/"+p.ID+"/upload/content?path=note.md",
			strings.NewReader("hello"))
		wr, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		wr.Body.Close()
		if wr.StatusCode != 200 {
			t.Fatalf("upload: %d", wr.StatusCode)
		}
		select {
		case frame := <-frames:
			var ev changeEvent
			if err := json.Unmarshal([]byte(frame), &ev); err != nil {
				t.Fatal(err)
			}
			if ev.Type != "change" || ev.Source != "browser" || len(ev.Paths) != 1 || ev.Paths[0] != "note.md" {
				t.Fatalf("event = %+v", ev)
			}
			return
		case <-deadline:
			t.Fatal("no change event within 5s")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func TestEventStreamCompositeCursorCatchup(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())

	readInitialCursor := func(url string, lastID string) (cursorID string, dataFrames []string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if lastID != "" {
			req.Header.Set("Last-Event-ID", lastID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			sc := bufio.NewScanner(resp.Body)
			var curEvent, curID string
			for sc.Scan() {
				line := sc.Text()
				switch {
				case line == "":
					curEvent, curID = "", ""
				case strings.HasPrefix(line, "event: "):
					curEvent = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "id: "):
					curID = strings.TrimPrefix(line, "id: ")
				case strings.HasPrefix(line, "data: "):
					data := strings.TrimPrefix(line, "data: ")
					if curEvent == "cursor" {
						cursorID = curID
						cancel()
						return
					}
					dataFrames = append(dataFrames, data)
				}
			}
		}()
		<-done
		return cursorID, dataFrames
	}

	// 1. Connect with ?cursor=1 -> receives event: cursor id cleanly.
	curID, frames := readInitialCursor(ts.URL+"/api/p/"+p.ID+"/events?cursor=1", "")
	if curID == "" {
		t.Fatal("expected initial cursor id from ?cursor=1")
	}
	if len(frames) != 0 {
		t.Fatalf("unexpected data frames on initial connect: %v", frames)
	}

	// 2. Reconnect with unchanged cursor -> 0 catch-up data frames.
	curID2, frames2 := readInitialCursor(ts.URL+"/api/p/"+p.ID+"/events?cursor=1", curID)
	if curID2 != curID {
		t.Fatalf("cursor moved unexpectedly: %q -> %q", curID, curID2)
	}
	if len(frames2) != 0 {
		t.Fatalf("expected 0 catch-up frames when unchanged, got %v", frames2)
	}

	// 3. Advance comment_rev -> reconnect receives {"type":"comments"}.
	if _, err := srv.opStore().BumpCommentRev(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	curID3, frames3 := readInitialCursor(ts.URL+"/api/p/"+p.ID+"/events?cursor=1", curID)
	if curID3 == curID {
		t.Fatal("expected cursor id to advance after comment_rev bump")
	}
	if len(frames3) != 1 || !strings.Contains(frames3[0], `"comments"`) {
		t.Fatalf("expected comments catch-up frame, got %v", frames3)
	}
}

func TestEventStreamCursorDoesNotSkipQueuedCommits(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())

	ops := srv.opStore()
	ctx := context.Background()
	sub, ok := srv.events().subscribe(p.ID, "alice@x.io")
	if !ok {
		t.Fatal("subscribe failed")
	}
	srv.events().unsubscribe(p.ID, sub)

	// Open an active stream before committing two rapid writes A and B.
	streamCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	type sseFrame struct {
		event string
		id    string
		data  string
	}
	frames := make(chan sseFrame, 16)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var f sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if f.data != "" || f.event != "" {
					frames <- f
				}
				f = sseFrame{}
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				f.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	// Wait for initial cursor event so the stream is subscribed at seq=0.
	first := <-frames
	if first.event != "cursor" {
		t.Fatalf("expected initial cursor frame, got %+v", first)
	}

	// Commit A and B directly to opstore before delivering A's frame so the DB
	// cursor is already at B's seq when handleEvents writes A.
	resA, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:     p.ID,
		StampDevice: Identity{ID: "dev1", Author: "alice@x.io"},
		Ops:         []journal.Op{{Kind: journal.KindPut, Path: "a.md", Blob: "aa", Size: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:     p.ID,
		StampDevice: Identity{ID: "dev1", Author: "alice@x.io"},
		Ops:         []journal.Op{{Kind: journal.KindPut, Path: "b.md", Blob: "bb", Size: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resB.Seq <= resA.Seq {
		t.Fatalf("expected B seq > A seq (%d <= %d)", resB.Seq, resA.Seq)
	}

	srv.events().publish(p.ID, changeEvent{
		Type: "change", Paths: []string{"a.md"}, Puts: 1,
		Seq: resA.Seq, Rev: resA.Rev,
	})
	srv.events().publish(p.ID, changeEvent{
		Type: "change", Paths: []string{"b.md"}, Puts: 1,
		Seq: resB.Seq, Rev: resB.Rev,
	})

	// Read frame A and disconnect immediately (simulating drop before frame B).
	var frameA sseFrame
	for frameA.data == "" || strings.Contains(frameA.data, `"presence"`) {
		frameA = <-frames
	}
	cancel()

	seqA, _, _, _, ok := parseEventCursor(frameA.id)
	if !ok {
		t.Fatalf("unparseable frameA cursor %q", frameA.id)
	}
	if seqA != resA.Seq {
		t.Fatalf("frameA cursor seq = %d, want %d (must not skip ahead to B seq %d)", seqA, resA.Seq, resB.Seq)
	}

	// Reconnecting with frameA's Last-Event-ID must trigger resync because B was not confirmed.
	rCtx, rCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer rCancel()
	req2, err := http.NewRequestWithContext(rCtx, http.MethodGet, ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Last-Event-ID", frameA.id)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	var reconnectFrames []string
	sc2 := bufio.NewScanner(resp2.Body)
	var evType string
	for sc2.Scan() {
		line := sc2.Text()
		if strings.HasPrefix(line, "event: ") {
			evType = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			d := strings.TrimPrefix(line, "data: ")
			if evType == "cursor" {
				break
			}
			reconnectFrames = append(reconnectFrames, d)
			evType = ""
		} else if line == "" {
			evType = ""
		}
	}
	if len(reconnectFrames) == 0 || !strings.Contains(reconnectFrames[0], `"resync"`) {
		t.Fatalf("expected resync on reconnect after frameA drop, got %v", reconnectFrames)
	}
}

func TestEventStreamOutOfOrderRevTriggersResync(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())

	ops := srv.opStore()
	ctx := context.Background()

	streamCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	type sseFrame struct {
		event string
		id    string
		data  string
	}
	frames := make(chan sseFrame, 16)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var f sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if f.data != "" || f.event != "" {
					frames <- f
				}
				f = sseFrame{}
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				f.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	first := <-frames
	if first.event != "cursor" {
		t.Fatalf("expected initial cursor frame, got %+v", first)
	}

	_, err = ops.CommitOps(ctx, CommitOpsRequest{
		Project:     p.ID,
		StampDevice: Identity{ID: "dev1", Author: "alice@x.io"},
		Ops:         []journal.Op{{Kind: journal.KindPut, Path: "a.md", Blob: "aa", Size: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	resB, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:     p.ID,
		StampDevice: Identity{ID: "dev1", Author: "alice@x.io"},
		Ops:         []journal.Op{{Kind: journal.KindPut, Path: "b.md", Blob: "bb", Size: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate commit B arriving at publish() before commit A (gap: curRev=0 -> Rev=2).
	srv.events().publish(p.ID, changeEvent{
		Type: "change", Paths: []string{"b.md"}, Puts: 1,
		Seq: resB.Seq, Rev: resB.Rev,
	})

	var got []sseFrame
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case f := <-frames:
			if strings.Contains(f.data, `"presence"`) {
				continue
			}
			got = append(got, f)
		case <-deadline:
			t.Fatalf("timed out waiting for resync+change frames, got %+v", got)
		}
	}
	cancel()

	if !strings.Contains(got[0].data, `"resync"`) {
		t.Fatalf("expected resync before out-of-order change B, got %+v", got[0])
	}
	if !strings.Contains(got[1].data, `"b.md"`) {
		t.Fatalf("expected change frame for b.md second, got %+v", got[1])
	}
}

func TestEventStreamCatchupAdvancesCursorPerStage(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())

	ctx := context.Background()
	initialID := formatEventCursor(0, 0, 0, "stale-scope")
	if _, err := srv.opStore().BumpCommentRev(ctx, p.ID); err != nil {
		t.Fatal(err)
	}

	rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rCtx, http.MethodGet, ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", initialID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	type sseFrame struct {
		event string
		id    string
		data  string
	}
	var got []sseFrame
	sc := bufio.NewScanner(resp.Body)
	var cur sseFrame
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if cur.event == "cursor" {
				cancel()
				goto done
			}
			if cur.data != "" {
				got = append(got, cur)
			}
			cur = sseFrame{}
		case strings.HasPrefix(line, "event: "):
			cur.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "id: "):
			cur.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		}
	}
done:
	if len(got) < 3 {
		t.Fatalf("expected scope + presence + comments catch-up frames, got %+v", got)
	}
	if !strings.Contains(got[0].data, `"scope"`) {
		t.Fatalf("first catch-up frame = %+v, want scope", got[0])
	}
	_, _, scopeFrameCRev, _, ok := parseEventCursor(got[0].id)
	if !ok || scopeFrameCRev != 0 {
		t.Fatalf("scope catch-up frame prematurely advanced comment_rev: id=%q comment_rev=%d", got[0].id, scopeFrameCRev)
	}
	last := got[len(got)-1]
	if !strings.Contains(last.data, `"comments"`) {
		t.Fatalf("expected trailing comments catch-up frame, got %+v", last)
	}
	_, _, commentFrameCRev, _, ok := parseEventCursor(last.id)
	if !ok || commentFrameCRev != 1 {
		t.Fatalf("comments catch-up frame comment_rev = %d, want 1 (id=%q)", commentFrameCRev, last.id)
	}
}

func TestEventStreamScopeCursorWaitsForScopeFrame(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())

	ctx := context.Background()
	streamCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	type sseFrame struct {
		event string
		id    string
		data  string
	}
	frames := make(chan sseFrame, 16)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		var f sseFrame
		for sc.Scan() {
			line := sc.Text()
			switch {
			case line == "":
				if f.data != "" || f.event != "" {
					frames <- f
				}
				f = sseFrame{}
			case strings.HasPrefix(line, "event: "):
				f.event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "id: "):
				f.id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				f.data = strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	initCursor := <-frames
	if initCursor.event != "cursor" {
		t.Fatalf("expected initial cursor frame, got %+v", initCursor)
	}
	_, _, _, initialScopeKey, ok := parseEventCursor(initCursor.id)
	if !ok {
		t.Fatalf("unparseable initCursor %q", initCursor.id)
	}

	// Change folder scope in the store without publishing scopeFrame yet.
	if err := srv.Projects.SetFolder(p.ID, FolderRule{Prefix: "secret/", Default: PermRead}); err != nil {
		t.Fatal(err)
	}
	res, err := srv.opStore().CommitOps(ctx, CommitOpsRequest{
		Project:     p.ID,
		StampDevice: Identity{ID: "dev1", Author: "alice@x.io"},
		Ops:         []journal.Op{{Kind: journal.KindPut, Path: "open.md", Blob: "oo", Size: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.events().publish(p.ID, changeEvent{
		Type: "change", Paths: []string{"open.md"}, Puts: 1,
		Seq: res.Seq, Rev: res.Rev,
	})

	var changeF sseFrame
	for changeF.data == "" || strings.Contains(changeF.data, `"presence"`) {
		changeF = <-frames
	}
	cancel()

	_, _, _, changeScopeKey, ok := parseEventCursor(changeF.id)
	if !ok || changeScopeKey != initialScopeKey {
		t.Fatalf("non-scope change frame prematurely advanced scopeKey: got %q, want %q", changeScopeKey, initialScopeKey)
	}

	// Reconnecting with changeF's ID must emit scope catch-up because scopeFrame was not sent yet.
	rCtx, rCancel := context.WithTimeout(ctx, 2*time.Second)
	defer rCancel()
	req2, err := http.NewRequestWithContext(rCtx, http.MethodGet, ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Last-Event-ID", changeF.id)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()

	var recFrames []string
	sc2 := bufio.NewScanner(resp2.Body)
	var evType string
	for sc2.Scan() {
		line := sc2.Text()
		if strings.HasPrefix(line, "event: ") {
			evType = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			d := strings.TrimPrefix(line, "data: ")
			if evType == "cursor" {
				break
			}
			recFrames = append(recFrames, d)
			evType = ""
		} else if line == "" {
			evType = ""
		}
	}
	if len(recFrames) == 0 || !strings.Contains(recFrames[0], `"scope"`) {
		t.Fatalf("expected scope catch-up after non-scope frame disconnect, got %v", recFrames)
	}
}

func TestEventStreamCommentDirtyForcesReconnectResync(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	defer srv.Close(context.Background())

	ops := srv.opStore()
	ctx := context.Background()
	staleID := formatEventCursor(0, 0, 0, "")
	if err := ops.BeginCommentWrite(ctx, p.ID, "w1"); err != nil {
		t.Fatal(err)
	}

	rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rCtx, http.MethodGet, ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", staleID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var recFrames []string
	sc := bufio.NewScanner(resp.Body)
	var evType string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			evType = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			d := strings.TrimPrefix(line, "data: ")
			if evType == "cursor" {
				break
			}
			recFrames = append(recFrames, d)
			evType = ""
		} else if line == "" {
			evType = ""
		}
	}
	hasComments := false
	for _, f := range recFrames {
		if strings.Contains(f, `"comments"`) {
			hasComments = true
			break
		}
	}
	if !hasComments {
		t.Fatalf("expected comments resync when CommentDirty is set, got %v", recFrames)
	}
	if _, _, err := ops.CompleteCommentWrite(ctx, p.ID, "w1"); err != nil {
		t.Fatal(err)
	}
	if ops.CommentDirty(ctx, p.ID) {
		t.Fatal("expected CompleteCommentWrite to clear CommentDirty")
	}
}

func TestEventStreamResyncPreservesScopeAndEmitsTrailingComments(t *testing.T) {
	h, srv, c, p, _ := permHubAt(t)
	ts := httptest.NewServer(h)
	defer ts.Close()

	type sseFrame struct {
		id         string
		typ        string
		seq, rev   int64
		commentRev int64
		scopeKey   string
	}
	startReader := func(resp *http.Response) <-chan sseFrame {
		ch := make(chan sseFrame, 16)
		go func() {
			sc := bufio.NewScanner(resp.Body)
			var curID, curData string
			for sc.Scan() {
				line := sc.Text()
				if strings.HasPrefix(line, "id: ") {
					curID = strings.TrimPrefix(line, "id: ")
				} else if strings.HasPrefix(line, "data: ") {
					curData = strings.TrimPrefix(line, "data: ")
				} else if line == "" && curData != "" {
					var ev struct {
						Type string `json:"type"`
					}
					if err := json.Unmarshal([]byte(curData), &ev); err == nil {
						seq, rev, cRev, sKey, ok := parseEventCursor(curID)
						if ok {
							ch <- sseFrame{id: curID, typ: ev.Type, seq: seq, rev: rev, commentRev: cRev, scopeKey: sKey}
						}
					}
					curID, curData = "", ""
				}
			}
			close(ch)
		}()
		return ch
	}
	readFrames := func(ch <-chan sseFrame, want int) []sseFrame {
		t.Helper()
		var out []sseFrame
		deadline := time.After(5 * time.Second)
		for len(out) < want {
			select {
			case f, ok := <-ch:
				if !ok {
					t.Fatalf("SSE stream closed early after %d/%d frames: %+v", len(out), want, out)
				}
				out = append(out, f)
			case <-deadline:
				t.Fatalf("timed out waiting for %d SSE frames, got %+v", want, out)
			}
		}
		return out
	}

	// Capture Bob's initial cursor while seq/rev/comment_rev are at baseline and
	// publish one resync while CommentRev is bumped in OpStore.
	ctx := context.Background()
	ops := srv.opStore()
	initSeq, initRev, initCRev, _, err := ops.EventCursor(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	req0, _ := http.NewRequest("GET", ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	req0.AddCookie(c["bob"])
	resp0, err := http.DefaultClient.Do(req0)
	if err != nil {
		t.Fatal(err)
	}
	ch0 := startReader(resp0)
	// Wait for the subscriber to register on the hub before bumping/publishing once.
	regDeadline := time.After(5 * time.Second)
	for {
		srv.events().mu.Lock()
		n := len(srv.events().subs[p.ID])
		srv.events().mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-regDeadline:
			resp0.Body.Close()
			t.Fatal("timed out waiting for subscriber registration")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := ops.BumpCommentRev(ctx, p.ID); err != nil {
		resp0.Body.Close()
		t.Fatal(err)
	}
	srv.events().publish(p.ID, changeEvent{Type: "resync"})
	liveFrames := readFrames(ch0, 2)
	resp0.Body.Close()
	if liveFrames[0].typ != "resync" || liveFrames[0].commentRev != initCRev {
		t.Fatalf("live resync frame = %+v, want commentRev=%d before trailing comments", liveFrames[0], initCRev)
	}
	if liveFrames[1].typ != "comments" || liveFrames[1].commentRev != initCRev+1 {
		t.Fatalf("live trailing frame = %+v, want comments commentRev=%d", liveFrames[1], initCRev+1)
	}
	oldScopeKey := liveFrames[0].scopeKey

	// Now advance ALL three axes while disconnected: scope (folder rule),
	// seq/rev (RecordPush / upload), and comment_rev (BumpCommentRev).
	if rec := doAs(t, h, "PUT", "/api/p/"+p.ID+"/upload/content?path=wiki/new.md", []byte("hi"), c["alice"]); rec.Code != 200 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if _, err := ops.BumpCommentRev(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	rule := map[string]any{"prefix": "secret", "default": PermNone}
	if rec := doAs(t, h, "PUT", "/api/p/"+p.ID+"/folders", rule, c["alice"]); rec.Code != 200 {
		t.Fatalf("set rule: %d %s", rec.Code, rec.Body)
	}
	newSeq, newRev, newCRev, _, err := ops.EventCursor(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}

	lastID := formatEventCursor(initSeq, initRev, initCRev, oldScopeKey)
	req1, _ := http.NewRequest("GET", ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	req1.AddCookie(c["bob"])
	req1.Header.Set("Last-Event-ID", lastID)
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	defer resp1.Body.Close()

	// Catch-up must emit: scope (old seq/rev/cRev, new scopeKey) -> presence -> resync (new seq/rev, old cRev) -> comments (new cRev).
	got := readFrames(startReader(resp1), 4)
	if got[0].typ != "scope" || got[0].seq != initSeq || got[0].rev != initRev || got[0].commentRev != initCRev || got[0].scopeKey == oldScopeKey {
		t.Fatalf("step 0 (scope) = %+v, want old (%d,%d,%d) and new scopeKey != %q", got[0], initSeq, initRev, initCRev, oldScopeKey)
	}
	if got[1].typ != "presence" || got[1].id != got[0].id {
		t.Fatalf("step 1 (presence) = %+v, want same cursor as scope %q", got[1], got[0].id)
	}
	if got[2].typ != "resync" || got[2].seq != newSeq || got[2].rev != newRev || got[2].commentRev != initCRev || got[2].scopeKey != got[0].scopeKey {
		t.Fatalf("step 2 (resync) = %+v, want (%d,%d,commentRev=%d,%q)", got[2], newSeq, newRev, initCRev, got[0].scopeKey)
	}
	if got[3].typ != "comments" || got[3].seq != newSeq || got[3].rev != newRev || got[3].commentRev != newCRev || got[3].scopeKey != got[0].scopeKey {
		t.Fatalf("step 3 (comments) = %+v, want (%d,%d,%d,%q)", got[3], newSeq, newRev, newCRev, got[0].scopeKey)
	}
}

func TestEvents_StreamMaxAgeBoundedBelowCloudRunLimit(t *testing.T) {
	if streamMaxAge >= 55*time.Minute {
		t.Fatalf("streamMaxAge = %v, want < 55m (safety margin below Cloud Run 3600s)", streamMaxAge)
	}
	const cloudRunTimeout = time.Hour
	for i := 0; i < 1000; i++ {
		d := jitteredStreamMaxAge(streamMaxAge)
		if d >= cloudRunTimeout-5*time.Minute {
			t.Fatalf("jitteredStreamMaxAge(%v) = %v, leaves <5m margin below Cloud Run 1h limit", streamMaxAge, d)
		}
		if d < 35*time.Minute {
			t.Fatalf("jitteredStreamMaxAge(%v) = %v unexpectedly short", streamMaxAge, d)
		}
	}
}

func TestEvents_PerActorCapEvictsOldestWithoutStarvingOtherActor(t *testing.T) {
	h, srv, cookies, p := permHub(t)
	ts := httptest.NewServer(h)
	defer ts.Close()

	// Open more than maxSubsPerActorPerProject streams as alice.
	totalAlice := maxSubsPerActorPerProject + 6
	resps := make([]*http.Response, 0, totalAlice)
	eofs := make([]chan struct{}, 0, totalAlice)
	defer func() {
		for _, r := range resps {
			r.Body.Close()
		}
	}()
	for i := 0; i < totalAlice; i++ {
		req, _ := http.NewRequest("GET", ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
		req.AddCookie(cookies["alice"])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("alice stream %d: %v", i, err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("alice stream %d status = %d, want 200", i, resp.StatusCode)
		}
		resps = append(resps, resp)
		ch := make(chan struct{})
		eofs = append(eofs, ch)
		go func(r *http.Response, done chan struct{}) {
			defer close(done)
			buf := make([]byte, 256)
			for {
				if _, err := r.Body.Read(buf); err != nil {
					return
				}
			}
		}(resp, ch)
	}

	// Oldest streams (0..5) must be evicted promptly, while alice holds <= maxSubsPerActorPerProject.
	for i := 0; i < totalAlice-maxSubsPerActorPerProject; i++ {
		select {
		case <-eofs[i]:
		case <-time.After(3 * time.Second):
			t.Fatalf("oldest stream %d for alice was not evicted", i)
		}
	}
	srv.events().mu.Lock()
	aliceCount := 0
	for sub := range srv.events().subs[p.ID] {
		if sub.actor == "alice@x.io" {
			aliceCount++
		}
	}
	srv.events().mu.Unlock()
	if aliceCount != maxSubsPerActorPerProject {
		t.Fatalf("alice active streams = %d, want %d", aliceCount, maxSubsPerActorPerProject)
	}

	// Bob must still connect cleanly with 200 and receive retry: 5000.
	reqB, _ := http.NewRequest("GET", ts.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	reqB.AddCookie(cookies["bob"])
	respB, err := http.DefaultClient.Do(reqB)
	if err != nil {
		t.Fatal(err)
	}
	defer respB.Body.Close()
	if respB.StatusCode != http.StatusOK {
		t.Fatalf("bob status = %d, want 200", respB.StatusCode)
	}
	buf := make([]byte, 512)
	n, _ := respB.Body.Read(buf)
	if !strings.Contains(string(buf[:n]), "retry: 5000\n\n") {
		t.Fatalf("initial SSE chunk = %q, want retry: 5000", string(buf[:n]))
	}
}

func TestEvents_ServerCloseEndsActiveStreamsPromptly(t *testing.T) {
	h, srv, cookies, p := permHub(t)
	ts := httptest.NewServer(h)
	defer ts.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/api/p/"+p.ID+"/events", nil)
	req.AddCookie(cookies["alice"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 256)
		for {
			if _, rerr := resp.Body.Read(buf); rerr != nil {
				return
			}
		}
	}()

	// Wait for stream registration, then close server and confirm prompt exit.
	deadline := time.After(3 * time.Second)
	for {
		srv.events().mu.Lock()
		n := len(srv.events().subs[p.ID])
		srv.events().mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for stream registration")
		case <-time.After(10 * time.Millisecond):
		}
	}
	t0 := time.Now()
	if err := srv.Close(context.Background()); err != nil {
		t.Fatalf("srv.Close: %v", err)
	}
	select {
	case <-done:
	case <-time.After(1 * time.Second):
		t.Fatalf("active /events stream did not close cleanly after srv.Close (waited %v)", time.Since(t0))
	}
}
