package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/runbear-io/beardrive/internal/config"
)

// UX round 3 (#483): a conflict resolved in the Mac app is a hub write, but
// the window reads the LOCAL volume, which caught up only at the worker's
// next remote contact — the banner stayed until a reload. A proxied write
// that succeeds now wakes the sync engine so the pull runs at once; a refused
// one does not.
func TestDesktopProxiedWriteWakesSync(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID, hubID = "m-1a2b3c4d", "7c1a3b5d-9e2f-4a6b-8c0d-1e3f5a7b9c21"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.RawQuery, "stale") {
			http.Error(w, "if_match mismatch", http.StatusConflict)
			return
		}
		w.Write([]byte(`{}`))
	}))
	defer hub.Close()
	remote := hub.URL + "/p/" + hubID
	folder := t.TempDir()
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: remote}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: remote}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok123"}); err != nil {
		t.Fatal(err)
	}
	var wakes atomic.Int32
	old := wakeSync
	wakeSync = func() { wakes.Add(1) }
	defer func() { wakeSync = old }()

	ts := httptest.NewServer(desktopHandler())
	defer ts.Close()
	do := func(method, path string) int {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(`{"path":"a.bdrive-conflict-x.md"}`))
		req.Header.Set("Origin", ts.URL)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := do("POST", "/api/p/"+hubID+"/remove?stale=1"); code != http.StatusConflict || wakes.Load() != 0 {
		t.Fatalf("refused remove: %d, wakes %d (want 409, 0)", code, wakes.Load())
	}
	if code := do("POST", "/api/p/"+hubID+"/remove"); code != 200 || wakes.Load() != 1 {
		t.Fatalf("remove: %d, wakes %d (want 200, 1)", code, wakes.Load())
	}
	if code := do("PUT", "/api/p/"+hubID+"/upload/content?path=a.md"); code != 200 || wakes.Load() != 2 {
		t.Fatalf("upload/content: %d, wakes %d (want 200, 2)", code, wakes.Load())
	}
	if code := do("GET", "/api/p/"+hubID+"/history"); wakes.Load() != 2 {
		t.Fatalf("a read woke the sync engine (%d)", code)
	}
	// A wake forces a full rescan and a hub contact on EVERY mount, so only a
	// content write may cause one: presence (every navigation), searches,
	// data queries, the co-editing room's sync and comments must not.
	for _, rt := range []struct{ method, path string }{
		{"POST", "/presence"}, {"POST", "/grep"}, {"POST", "/data/query"}, {"POST", "/data/describe"},
		{"POST", "/ycollab/sync"}, {"POST", "/comments"}, {"POST", "/comments/t1"},
	} {
		if code := do(rt.method, "/api/p/"+hubID+rt.path); wakes.Load() != 2 {
			t.Fatalf("%s %s (%d) woke the sync engine", rt.method, rt.path, code)
		}
	}
	for i, path := range []string{"/restore", "/move", "/undo-run", "/upload/commit"} {
		if code := do("POST", "/api/p/"+hubID+path); code != 200 || wakes.Load() != int32(3+i) {
			t.Fatalf("POST %s: %d, wakes %d (want 200, %d)", path, code, wakes.Load(), 3+i)
		}
	}
}

// A typo in contentWrites would silently stop a route from waking.
func TestContentWritesAreProxiedRoutes(t *testing.T) {
	proxied := map[string]bool{}
	for _, rt := range desktopRoutes {
		proxied[rt.pattern] = rt.mode == routeProxy
	}
	for p := range contentWrites {
		if !proxied[p] {
			t.Errorf("contentWrites names %q, which is not a proxied desktop route", p)
		}
	}
}
