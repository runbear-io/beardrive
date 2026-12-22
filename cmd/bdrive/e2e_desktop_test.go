package main

// E2E desktop harness for the frontend's Playwright suite (frontend/e2e,
// desktop.spec.ts). Not part of the normal test suite: it only runs with
// BDRIVE_E2E_DESKTOP=1, where it serves the desktop sidecar handler on
// :8994 over a wiped, deterministically seeded BDRIVE_HOME — one mount
// ("wiki-local") whose volume store holds a few files with history — plus an
// in-process fake hub for the proxied surfaces (heat, shares, restore,
// permissions). Playwright starts it via its webServer config and tears it
// down after the run.

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

const (
	e2eDesktopAddr = "127.0.0.1:8994"
	// e2eDesktopHub is the mount's project id on its (fake) hub — the id the
	// desktop keys everything by, shared with desktop.spec.ts.
	e2eDesktopHub = "11111111-2222-4333-8444-555555555555"
)

func TestE2EDesktop(t *testing.T) {
	if os.Getenv("BDRIVE_E2E_DESKTOP") == "" {
		t.Skip("frontend e2e desktop harness; set BDRIVE_E2E_DESKTOP=1 to run")
	}
	// BDRIVE_E2E_DESKTOP_ADDR runs a second harness beside a live one (the
	// suite owns 8993-8996; pick a port outside it), with its own home.
	addr, home := e2eDesktopAddr, filepath.Join(os.TempDir(), "bdrive-e2e-desktop")
	if a := os.Getenv("BDRIVE_E2E_DESKTOP_ADDR"); a != "" {
		_, port, _ := net.SplitHostPort(a)
		addr, home = a, home+"-"+port
	}
	// Bind before wiping: a busy port must not cost a live harness its state.
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("cannot bind %s (is a desktop harness already running?): %v", addr, err)
	}
	defer ln.Close()

	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BDRIVE_HOME", home)

	// A file only the hub has the bytes of (a lazy join): journaled locally,
	// absent from disk and from the blob cache. desktop-open.spec.ts opens it,
	// which hydrates it from the fake hub below.
	onHubBody := []byte("kept on the hub until opened\n")
	onHubSum := sha256.Sum256(onHubBody)
	onHubSha := hex.EncodeToString(onHubSum[:])
	// desktop-keep.spec.ts keeps, frees and reopens this one.
	keepBody := []byte("keep me on this Mac, or free me\n")
	keepSum := sha256.Sum256(keepBody)
	keepSha := hex.EncodeToString(keepSum[:])
	hubBlobs := map[string][]byte{onHubSha: onHubBody, keepSha: keepBody}
	// Never launch a real app or Finder from the harness.
	openFile = func(string) error { return nil }
	revealFile = func(string) error { return nil }

	// The fake hub behind the proxied surfaces. Deterministic answers only.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		p := "/api/p/" + e2eDesktopHub
		switch {
		case r.Method == "GET" && (r.URL.Path == p+"/store/object" && hubBlobs[strings.TrimPrefix(r.URL.Query().Get("key"), "blobs/")] != nil ||
			r.URL.Path == p+"/blob" && hubBlobs[r.URL.Query().Get("sha")] != nil):
			w.Header().Set("Content-Type", "application/octet-stream")
			sha := r.URL.Query().Get("sha")
			if sha == "" {
				sha = strings.TrimPrefix(r.URL.Query().Get("key"), "blobs/")
			}
			w.Write(hubBlobs[sha])
		case r.URL.Path == p+"/heat":
			io.WriteString(w, `{"entries":{"index.md":{"human":5,"agent":2,"readers":2,"last_read":"2026-08-19T12:00:00Z"}},"since":"2026-08-01"}`)
		case r.Method == "GET" && r.URL.Path == p+"/shares":
			io.WriteString(w, `{"shares":[]}`)
		case r.Method == "POST" && r.URL.Path == p+"/shares":
			io.WriteString(w, `{"url":"https://hub.example/s/e2e-share","token":"e2e-share"}`)
		case r.Method == "POST" && r.URL.Path == p+"/restore":
			io.WriteString(w, `{"ok":true}`)
		// Folder rules live on the hub; answered from the local registry they
		// would come back empty and the lock would silently never render.
		case r.Method == "GET" && r.URL.Path == p+"/folders":
			io.WriteString(w, `{"folders":[{"prefix":"notes/","default":"read","grants":[],"me":"admin"}],"scope":"e2e-scope"}`)
		case r.Method == "GET" && r.URL.Path == p+"/scope":
			io.WriteString(w, `{"scope":"e2e-scope","readonly":["notes/"],"deny":[]}`)
		case r.Method == "GET" && r.URL.Path == p+"/permissions":
			io.WriteString(w, `{"default":"write","me":"admin","creator":"e2e@example.com","grants":[{"email":"reader@example.com","level":"read"}]}`)
		// The Home invite card mints through the sidecar's proxy to here;
		// desktop-invite.spec.ts supplies /api/orgs itself, so every other
		// desktop spec keeps seeing no org and no card.
		case r.Method == "POST" && r.URL.Path == "/api/orgs/o-e2e/invites":
			if r.Header.Get("Authorization") != "Bearer tok-e2e" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			io.WriteString(w, `{"url":"https://hub.example/join/e2einvite","token":"e2einvite","expires":"2026-12-31T00:00:00Z"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	// One mount: registry row + folder config + signed-in settings.
	const mountID = "m-e2e00001"
	folder := filepath.Join(home, "wiki-local")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	remoteURL := hub.URL + "/p/" + e2eDesktopHub
	// Lazy, as the Mac app's connect flow sets it (e5), with every file
	// over the threshold so Free has something to take.
	lazy := config.Lazy{Enabled: true, Threshold: 1}
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: remoteURL, Lazy: lazy}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: remoteURL}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-e2e", Email: "e2e@example.com", Name: "E2E"}); err != nil {
		t.Fatal(err)
	}

	// The volume store: index.md in two versions (so history has a restore
	// target) plus a linked page, journaled under one device with a signed-in
	// account for provenance.
	volDir, err := config.VolumeDir(mountID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	blob := func(s string) string {
		t.Helper()
		sha, _, err := st.PutBlobBytes([]byte(s))
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	indexV1 := blob("# Wiki-local\n\nfirst draft\n")
	indexV2 := blob("# Wiki-local\n\nStart at [the plan](notes/plan.md).\n")
	plan := blob("# Plan\n\nShip the desktop app.\n")
	todo := blob("# Todo\n\nfirst item\n")      // desktop-open.spec.ts edits it
	pageBody := "<h1>Page</h1>\n<p>first</p>\n" // desktop-open.spec.ts edits its markup
	page := blob(pageBody)
	// desktop-csp.spec.ts: a synced page whose image points at ANOTHER
	// loopback port. Cookies ignore ports, so without the desktop CSP the
	// web view would send the session cookie to whatever listens on :8979.
	probeBody := "# Probe\n\n![probe](http://127.0.0.1:8979/leak.png)\n"
	probe := blob(probeBody)
	linkNote := blob("# Link note\n\nfirst line\n") // desktop-deeplink.spec.ts edits it, then follows a link
	tiny := blob("x") // desktop-keep.spec.ts: at the 1-byte threshold, a "small" file Free refuses
	base := time.Date(2026, 8, 18, 10, 0, 0, 0, time.UTC)
	op := func(seq, lamport int64, at time.Time, path, sha string, size int64) journal.Op {
		return journal.Op{
			Seq: seq, Lamport: lamport, Time: at, Device: "dev-e2e", Kind: journal.KindPut,
			Path: path, Blob: sha, Size: size, User: "e2e@example.com", UserName: "E2E",
		}
	}
	err = st.AppendOps("dev-e2e", []journal.Op{
		op(1, 1, base, "index.md", indexV1, 25),
		op(2, 2, base.Add(30*time.Minute), "notes/plan.md", plan, 30),
		op(3, 3, base.Add(time.Hour), "index.md", indexV2, 48),
		op(4, 4, base.Add(2*time.Hour), "media/report.txt", onHubSha, int64(len(onHubBody))),
		op(5, 5, base.Add(3*time.Hour), "drafts/todo.md", todo, 22),
		op(6, 6, base.Add(4*time.Hour), "notes/probe.md", probe, int64(len(probeBody))),
		op(7, 7, base.Add(5*time.Hour), "archive/keep.txt", keepSha, int64(len(keepBody))),
		op(8, 8, base.Add(6*time.Hour), "drafts/page.html", page, int64(len(pageBody))),
		op(9, 9, base.Add(7*time.Hour), "drafts/tiny.txt", tiny, 1),
		op(10, 10, base.Add(8*time.Hour), "drafts/link-note.md", linkNote, 24),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Serve until Playwright kills the process (or the generous cap).
	errc := make(chan error, 1)
	go func() { errc <- http.Serve(ln, e2eDesktopHandler()) }()
	select {
	case err := <-errc:
		t.Fatalf("serve: %v", err)
	case <-time.After(3 * time.Hour):
	}
}
