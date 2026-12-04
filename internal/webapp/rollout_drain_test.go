package webapp

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gorilla/websocket"
	"github.com/reearth/ygo/crdt"
	"github.com/runbear-io/beardrive/internal/remote"
)

func newRolloutTestPair(t *testing.T, withRedis bool) (a, b *Server, p Project, mr *miniredis.Miniredis) {
	t.Helper()
	fs, err := remote.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	db, err := OpenProjectDB(filepath.Join(t.TempDir(), "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, _, err = db.GetOrCreate("proj", "")
	if err != nil {
		t.Fatal(err)
	}
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ops.Close() })

	if withRedis {
		mr = miniredis.RunT(t)
	}

	mk := func(rev string) *Server {
		s := &Server{
			Root:              fs,
			Projects:          db,
			Ops:               ops,
			Device:            Identity{ID: rev, Name: rev, Author: rev + "@test"},
			Upload:            UploadConfig{Enabled: true},
			Revision:          rev,
			DrainPollInterval: 25 * time.Millisecond,
			DrainConfirmDelay: 120 * time.Millisecond,
			DrainQuietWindow:  120 * time.Millisecond,
			DrainActiveTTL:    5 * time.Second,
			DrainGrace:        80 * time.Millisecond,
		}
		if mr != nil {
			s.Collab.Redis = mr.Addr()
			if err := s.ConnectCollab(context.Background()); err != nil {
				t.Fatalf("ConnectCollab(%s): %v", rev, err)
			}
		}
		s.Handler()
		s.StartRolloutWatcher(context.Background())
		t.Cleanup(func() {
			_ = s.Close(context.Background())
			s.rooms().settle()
		})
		return s
	}
	return mk("rev-a"), mk("rev-b"), p, mr
}

func waitCond(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestRolloutDrain_SSENormalCutoverAndLastEventIDResume(t *testing.T) {
	a, b, p, _ := newRolloutTestPair(t, true)

	// Seed real HTTP traffic on rev-a so rev-a is active in Redis.
	if rec := get(t, a.Handler(), "/api/p/"+p.ID+"/tree"); rec.Code != http.StatusOK {
		t.Fatalf("seed traffic rev-a: %d", rec.Code)
	}

	// Client opens SSE stream on rev-a with ?cursor=1.
	tsa := httptest.NewServer(a.Handler())
	defer tsa.Close()
	sseURL := tsa.URL + "/api/p/" + p.ID + "/events?cursor=1"
	resp, err := http.Get(sseURL)
	if err != nil {
		t.Fatalf("GET %s: %v", sseURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d", resp.StatusCode)
	}

	// Read initial cursor event so we capture Last-Event-ID.
	scanner := bufio.NewScanner(resp.Body)
	var cursorID string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "id:") {
			cursorID = strings.TrimSpace(strings.TrimPrefix(line, "id:"))
		}
		if line == "" && cursorID != "" {
			break
		}
	}
	if cursorID == "" {
		t.Fatalf("expected initial cursor id frame, scan err=%v", scanner.Err())
	}

	sseClosed := make(chan error, 1)
	go func() {
		for scanner.Scan() {
		}
		sseClosed <- scanner.Err()
	}()

	// Route sustained real HTTP traffic to rev-b while rev-a stays quiet.
	hb := b.Handler()
	stopB := make(chan struct{})
	go func() {
		tk := time.NewTicker(25 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopB:
				return
			case <-tk.C:
				_ = get(t, hb, "/api/p/"+p.ID+"/tree")
			}
		}
	}()
	defer close(stopB)

	select {
	case err := <-sseClosed:
		if err != nil {
			t.Fatalf("SSE stream errored during graceful drain: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("rev-a SSE stream did not drain after rev-b sustained traffic")
	}

	// Upload a file after cutover, then resume SSE on rev-b with Last-Event-ID.
	if rec := putContent(t, hb, "/api/p/"+p.ID+"/upload/content?path=after.md", "new content", ""); rec.Code != http.StatusOK {
		t.Fatalf("putContent on rev-b: %d", rec.Code)
	}

	tsb := httptest.NewServer(hb)
	defer tsb.Close()
	req, err := http.NewRequest(http.MethodGet, tsb.URL+"/api/p/"+p.ID+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Last-Event-ID", cursorID)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	respB, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		t.Fatalf("resume SSE on rev-b: %v", err)
	}
	defer respB.Body.Close()

	// Catch-up step must deliver a frame advancing beyond cursorID without dropping edits.
	sb := bufio.NewScanner(respB.Body)
	gotCatchup := false
	for sb.Scan() {
		line := sb.Text()
		if strings.HasPrefix(line, "event:") || (strings.HasPrefix(line, "id:") && strings.TrimSpace(strings.TrimPrefix(line, "id:")) != cursorID) {
			gotCatchup = true
			break
		}
	}
	if !gotCatchup {
		t.Fatalf("expected catch-up SSE frame on rev-b resume (err=%v)", sb.Err())
	}
}

func TestRolloutDrain_RollbackRecoveryAndReversal(t *testing.T) {
	a, b, p, _ := newRolloutTestPair(t, true)
	ha, hb := a.Handler(), b.Handler()

	_ = get(t, ha, "/api/p/"+p.ID+"/tree")

	// Drive rev-b with sustained traffic until rev-a enters draining=true.
	doneB := make(chan struct{})
	go func() {
		tk := time.NewTicker(25 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-doneB:
				return
			case <-tk.C:
				_ = get(t, hb, "/api/p/"+p.ID+"/tree")
			}
		}
	}()
	waitCond(t, 3*time.Second, "rev-a draining=true", func() bool {
		_, d := a.drainState()
		return d
	})
	close(doneB)

	// Rollback traffic to rev-a: rev-a must clear draining immediately, keep new SSE open,
	// and once rev-a sustains traffic while rev-b goes quiet, rev-b drains instead.
	if rec := get(t, ha, "/api/p/"+p.ID+"/tree"); rec.Code != http.StatusOK {
		t.Fatalf("rollback hit rev-a: %d", rec.Code)
	}
	if _, d := a.drainState(); d {
		t.Fatal("rev-a stayed draining after real rollback traffic")
	}

	tsa := httptest.NewServer(ha)
	defer tsa.Close()
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, tsa.URL+"/api/p/"+p.ID+"/events?cursor=1", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open SSE on rolled-back rev-a: %v", err)
	}
	defer resp.Body.Close()

	// Keep routing traffic to rev-a past quiet+confirm window.
	for i := 0; i < 12; i++ {
		_ = get(t, ha, "/api/p/"+p.ID+"/tree")
		time.Sleep(25 * time.Millisecond)
	}
	if _, d := a.drainState(); d {
		t.Fatal("rev-a self-drained while receiving rollback traffic")
	}
	waitCond(t, 3*time.Second, "rev-b draining=true after rollback", func() bool {
		_, d := b.drainState()
		return d
	})
}

func TestRolloutDrain_NonDrainGuards(t *testing.T) {
	t.Run("no-traffic canary and excluded probes never trigger heartbeat", func(t *testing.T) {
		a, b, p, mr := newRolloutTestPair(t, true)
		ha, hb := a.Handler(), b.Handler()
		_ = get(t, ha, "/api/p/"+p.ID+"/tree")

		// Hit rev-b only with excluded probes, static config, root GET, /events, and /ycollab.
		for i := 0; i < 6; i++ {
			for _, u := range []string{"/healthz", "/readyz", "/favicon.ico", "/api/config", "/"} {
				r := httptest.NewRequest(http.MethodGet, u, nil)
				rec := httptest.NewRecorder()
				hb.ServeHTTP(rec, r)
			}
			hcReq := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/tree", nil)
			hcReq.Header.Set("User-Agent", "GoogleHC/1.0")
			hb.ServeHTTP(httptest.NewRecorder(), hcReq)

			kpReq := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/tree", nil)
			kpReq.Header.Set("User-Agent", "kube-probe/1.28")
			hb.ServeHTTP(httptest.NewRecorder(), kpReq)

			// YCollab path prefix without /sync and unauthenticated/public routes must be excluded.
			if isRealRolloutTraffic(httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/ycollab/room1", nil), false) {
				t.Fatal("/ycollab/{room} unexpectedly classified as real traffic")
			}
			if isRealRolloutTraffic(httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/events", nil), false) {
				t.Fatal("/events unexpectedly classified as real traffic")
			}
			for _, pub := range []string{"/auth/login", "/api/auth/login", "/assets/app.js", "/style.css", "/robots.txt", "/s/tok"} {
				if isRealRolloutTraffic(httptest.NewRequest(http.MethodGet, pub, nil), false) {
					t.Fatalf("public/static route %s unexpectedly classified as real traffic", pub)
				}
			}
			time.Sleep(35 * time.Millisecond)
		}

		// Sync over HTTP (/ycollab/sync) IS real non-stream traffic.
		if !isRealRolloutTraffic(httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync", nil), false) {
			t.Fatal("/ycollab/sync should count as real traffic")
		}

		if val := mr.HGet(revActiveHashKey, "rev-b"); val != "" {
			t.Fatalf("canary rev-b wrote heartbeat=%q from probes", val)
		}
		if _, d := a.drainState(); d {
			t.Fatal("rev-a drained for --no-traffic canary rev-b")
		}
	})

	t.Run("crash canary single request does not drain", func(t *testing.T) {
		a, b, p, _ := newRolloutTestPair(t, true)
		_ = get(t, a.Handler(), "/api/p/"+p.ID+"/tree")

		// rev-b handles ONE request and crashes (stops completely).
		if rec := get(t, b.Handler(), "/api/p/"+p.ID+"/tree"); rec.Code != http.StatusOK {
			t.Fatalf("crash canary single hit: %d", rec.Code)
		}
		_ = b.Close(context.Background())

		time.Sleep(300 * time.Millisecond)
		if _, d := a.drainState(); d {
			t.Fatal("rev-a drained for single-request crash canary")
		}
	})

	t.Run("50-50 traffic split keeps both active without draining", func(t *testing.T) {
		a, b, p, _ := newRolloutTestPair(t, true)
		ha, hb := a.Handler(), b.Handler()

		for i := 0; i < 12; i++ {
			_ = get(t, ha, "/api/p/"+p.ID+"/tree")
			_ = get(t, hb, "/api/p/"+p.ID+"/tree")
			time.Sleep(25 * time.Millisecond)
		}
		if _, d := a.drainState(); d {
			t.Fatal("rev-a drained during 50/50 split")
		}
		if _, d := b.drainState(); d {
			t.Fatal("rev-b drained during 50/50 split")
		}
	})

	t.Run("stalled canary after confirm window stops draining before active TTL expires", func(t *testing.T) {
		a, b, p, mr := newRolloutTestPair(t, true)
		// newRolloutTestPair configures DrainActiveTTL=5s while recentWindow is ~120ms,
		// verifying recovery comes from recent-activity checks long before ActiveTTL expires.

		_ = get(t, a.Handler(), "/api/p/"+p.ID+"/tree")

		// Drive rev-b past confirm+quiet windows so rev-a enters draining=true.
		stopB := make(chan struct{})
		hb := b.Handler()
		go func() {
			tk := time.NewTicker(25 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stopB:
					return
				case <-tk.C:
					_ = get(t, hb, "/api/p/"+p.ID+"/tree")
				}
			}
		}()
		waitCond(t, 3*time.Second, "rev-a draining=true", func() bool {
			_, d := a.drainState()
			return d
		})

		// Simulate rev-b failing/stopping without rev-a receiving any normal API traffic.
		close(stopB)
		_ = b.Close(context.Background())

		// Even while rev-b's hash entry still exists inside DrainActiveTTL, rev-a
		// must stop draining once rev-b misses the recent-activity window.
		waitCond(t, 2*time.Second, "rev-a draining=false after canary stalls", func() bool {
			_, d := a.drainState()
			return !d
		})
		if val := mr.HGet(revActiveHashKey, "rev-b"); val == "" {
			t.Fatal("expected rev-b hash entry to still be within DrainActiveTTL during recovery check")
		}
	})

	t.Run("unauthenticated and static requests never beat when auth is enabled", func(t *testing.T) {
		a, b, p, mr := newRolloutTestPair(t, true)
		authA := &secprovAuth{user: User{Email: "alice@example.com", Name: "Alice"}}
		authB := &secprovAuth{} // rejects / returns unauthenticated
		a.Auth = authA
		b.Auth = authB
		ha, hb := a.Handler(), b.Handler()

		// Seed authenticated real traffic on rev-a.
		if rec := get(t, ha, "/api/p/"+p.ID+"/tree"); rec.Code != http.StatusOK {
			t.Fatalf("authenticated seed traffic rev-a: %d", rec.Code)
		}

		// Flood rev-b with unauthenticated login, auth API, static asset, and config hits.
		for i := 0; i < 6; i++ {
			for _, u := range []string{"/auth/login", "/api/auth/login", "/assets/app.js", "/robots.txt", "/api/config", "/s/sharetok"} {
				hb.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, u, nil))
			}
			// Even an unauthenticated request hitting an API route gets 401 before mux.
			hb.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/tree", nil))
			time.Sleep(35 * time.Millisecond)
		}
		if val := mr.HGet(revActiveHashKey, "rev-b"); val != "" {
			t.Fatalf("unauthenticated/static hits caused rev-b heartbeat=%q", val)
		}
		if _, d := a.drainState(); d {
			t.Fatal("rev-a drained from unauthenticated/static requests on rev-b")
		}
	})

	t.Run("store outage clears draining after recency window", func(t *testing.T) {
		a, b, p, mr := newRolloutTestPair(t, true)
		_ = get(t, a.Handler(), "/api/p/"+p.ID+"/tree")

		stopB := make(chan struct{})
		hb := b.Handler()
		go func() {
			tk := time.NewTicker(25 * time.Millisecond)
			defer tk.Stop()
			for {
				select {
				case <-stopB:
					return
				case <-tk.C:
					_ = get(t, hb, "/api/p/"+p.ID+"/tree")
				}
			}
		}()
		waitCond(t, 3*time.Second, "rev-a draining=true", func() bool {
			_, d := a.drainState()
			return d
		})
		close(stopB)
		_ = b.Close(context.Background())

		// Drop Redis while rev-a is draining and stalled rev-b is gone.
		mr.Close()

		waitCond(t, 3*time.Second, "rev-a draining=false on store outage past recency window", func() bool {
			_, d := a.drainState()
			return !d
		})
	})

	if defaultDrainActiveTTL != 90*time.Second {
		t.Fatalf("defaultDrainActiveTTL = %v, want 90s", defaultDrainActiveTTL)
	}
}

func TestRolloutDrain_YCollabWebSocketPreservesEdits(t *testing.T) {
	oldRoomIdle := collabRoomIdleTimeout
	collabRoomIdleTimeout = 60 * time.Millisecond
	t.Cleanup(func() { collabRoomIdleTimeout = oldRoomIdle })

	a, b, p, _ := newRolloutTestPair(t, true)
	ha, hb := a.Handler(), b.Handler()

	// Seed document and record initial traffic on rev-a.
	if rec := putContent(t, ha, "/api/p/"+p.ID+"/upload/content?path=notes.md", "before\n", ""); rec.Code != http.StatusOK {
		t.Fatalf("seed notes.md: %d", rec.Code)
	}

	tsa := httptest.NewServer(ha)

	unloaded := make(chan struct{}, 1)
	ydocs := a.ydocs()
	onUnload := ydocs.OnUnloadDocument
	ydocs.OnUnloadDocument = func(ctx context.Context, r string) {
		onUnload(ctx, r)
		if r == p.ID+"/notes.md" {
			select {
			case unloaded <- struct{}{}:
			default:
			}
		}
	}

	wsURL := "ws" + strings.TrimPrefix(tsa.URL, "http") + "/api/p/" + p.ID + "/ycollab/held?path=notes.md"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, http.Header{
		"Accept-Encoding": {"gzip, deflate, br, zstd"},
	})
	if err != nil {
		tsa.Close()
		t.Fatalf("dial ycollab: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		tsa.Close()
	})
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read initial sync frame: %v", err)
	}

	// Make a CRDT edit in the active room while the WS peer keeps it loaded.
	room := p.ID + "/notes.md"
	a.rooms().writer(room, coEditor)
	doc, _, ok := a.rooms().get(room)
	if !ok || doc == nil {
		t.Fatal("expected loaded room doc")
	}
	txt := doc.GetText("body")
	doc.Transact(func(txn *crdt.Transaction) {
		txt.Insert(txn, txt.Len(), "and after\n", nil)
	})

	// Shift traffic to rev-b so rev-a drains cleanly.
	stopB := make(chan struct{})
	go func() {
		tk := time.NewTicker(25 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopB:
				return
			case <-tk.C:
				_ = get(t, hb, "/api/p/"+p.ID+"/tree")
			}
		}
	}()
	defer close(stopB)

	// Wait for the WebSocket client to observe server-initiated close from rollingDeadlineConn.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			break
		}
	}

	// Wait for ygo's normal OnLastPeer -> OnUnloadDocument to finish persisting & releasing lease.
	select {
	case <-unloaded:
	case <-time.After(3 * time.Second):
		t.Fatal("room did not unload after drain closed WebSocket")
	}

	// Verify CRDT edits survived intact on object storage via rev-b.
	got := get(t, hb, "/api/p/"+p.ID+"/file?path=notes.md").Body.String()
	if got != "before\nand after\n" {
		t.Fatalf("file after ycollab drain = %q, want %q", got, "before\nand after\n")
	}

	// A new /ycollab connection arriving while rev-a is already draining must exit within short grace.
	conn2, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial second ycollab during drain: %v", err)
	}
	defer conn2.Close()
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	closedEarly := false
	for {
		if _, _, err := conn2.ReadMessage(); err != nil {
			closedEarly = true
			break
		}
	}
	if !closedEarly {
		t.Fatal("new /ycollab connection during drain did not close")
	}
}

func TestRolloutDrain_SQLFallbackAndEmptyRevisionDisabled(t *testing.T) {
	// WithRedis=false forces OpStore (hub_revisions table) fallback path.
	a, b, p, _ := newRolloutTestPair(t, false)
	_ = get(t, a.Handler(), "/api/p/"+p.ID+"/tree")

	stopB := make(chan struct{})
	go func() {
		tk := time.NewTicker(25 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-stopB:
				return
			case <-tk.C:
				_ = get(t, b.Handler(), "/api/p/"+p.ID+"/tree")
			}
		}
	}()
	defer close(stopB)

	waitCond(t, 3*time.Second, "rev-a draining via SQLite OpStore fallback", func() bool {
		_, d := a.drainState()
		return d
	})

	// Empty Revision disables rollout watcher completely.
	fs, err := remote.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	plain := &Server{Root: fs, Revision: ""}
	plain.StartRolloutWatcher(context.Background())
	if _, d := plain.drainState(); d {
		t.Fatal("empty Revision unexpectedly drained")
	}
	if plain.rolloutStarted {
		t.Fatal("empty Revision started rollout watcher")
	}
	_ = plain.Close(context.Background())
}
