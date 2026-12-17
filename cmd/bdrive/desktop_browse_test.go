package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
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

func TestDesktopBrowseLocalAndProxy(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID = "m-browse01"
	const hubID = "11112222-3333-4444-8555-666677778888"

	var insightsSawAuth, insightsSawScope string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/p/"+hubID+"/insights":
			insightsSawAuth = r.Header.Get("Authorization")
			insightsSawScope = r.URL.Query().Get("scope")
			io.WriteString(w, `{"scope":"notes","days":30,"stale_hot":[],"reads_by_folder":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	folder := t.TempDir()
	files := map[string]string{
		"README.md":       "# Root\n[[plan]]\n",
		"notes/plan.md":   "# Plan\n",
		"notes/spec.md":   "# Spec\n",
		"archive/old.txt": "old",
	}
	for rel, body := range files {
		abs := filepath.Join(folder, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: hub.URL + "/p/" + hubID}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: hub.URL + "/p/" + hubID}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-browse"}); err != nil {
		t.Fatal(err)
	}

	// Seed local volume store with the local files + a moved path so /dir, /search,
	// /summary, /resolve?stat=1, and /render run offline against local state.
	volDir, err := config.VolumeDir(mountID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	blobFor := func(body string) string {
		b := []byte(body)
		sum := sha256.Sum256(b)
		if _, _, err := st.PutBlobBytes(b); err != nil {
			t.Fatal(err)
		}
		return hex.EncodeToString(sum[:])
	}
	now := time.Now().UTC()
	var ops []journal.Op
	var seq int64 = 1
	addPut := func(p, body string, at time.Time) {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: at, Kind: journal.KindPut,
			Path: p, Blob: blobFor(body), Size: int64(len(body)), Mode: 0o644,
		})
		seq++
	}
	addPut("notes/legacy.md", files["notes/plan.md"], now.Add(-2*time.Minute))
	addPut("README.md", files["README.md"], now.Add(-90*time.Second))
	addPut("notes/plan.md", files["notes/plan.md"], now.Add(-time.Minute))
	ops = append(ops, journal.Op{Seq: seq, Lamport: seq, Time: now.Add(-59 * time.Second), Kind: journal.KindDelete, Path: "notes/legacy.md"})
	seq++
	addPut("notes/spec.md", files["notes/spec.md"], now.Add(-50*time.Second))
	addPut("archive/old.txt", files["archive/old.txt"], now.Add(-40*time.Second))
	if err := st.AppendOps("dev-a", ops); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(desktopHandler())
	defer ts.Close()

	get := func(path string) (int, []byte) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	// 1. /dir serves local files offline from hub.
	code, body := get("/api/p/" + hubID + "/dir")
	if code != 200 {
		t.Fatalf("desktop /dir: %d %s", code, body)
	}
	var dirPage struct {
		DirCount  int                     `json:"dir_count"`
		FileCount int                     `json:"file_count"`
		Dirs      []struct{ Path string } `json:"dirs"`
		Files     []struct{ Path string } `json:"files"`
	}
	if err := json.Unmarshal(body, &dirPage); err != nil {
		t.Fatal(err)
	}
	if dirPage.DirCount != 2 || dirPage.FileCount != 1 || dirPage.Files[0].Path != "README.md" {
		t.Fatalf("unexpected desktop /dir payload: %s", body)
	}

	// 2. /search serves local files offline from hub.
	code, body = get("/api/p/" + hubID + "/search?q=plan")
	if code != 200 || !strings.Contains(string(body), "notes/plan.md") {
		t.Fatalf("desktop /search: %d %s", code, body)
	}

	// 3. /summary serves local file stats offline from hub.
	code, body = get("/api/p/" + hubID + "/summary?paths=README.md,notes")
	if code != 200 {
		t.Fatalf("desktop /summary: %d %s", code, body)
	}
	var sumOut struct {
		FileCount int64 `json:"file_count"`
		Files     map[string]struct {
			Live bool `json:"live"`
			Dir  bool `json:"dir"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &sumOut); err != nil {
		t.Fatal(err)
	}
	if sumOut.FileCount != 4 || !sumOut.Files["README.md"].Live || !sumOut.Files["notes"].Live || !sumOut.Files["notes"].Dir {
		t.Fatalf("unexpected desktop /summary: %s", body)
	}

	// 4. /resolve?stat=1 resolves live dir + moved path locally.
	code, body = get("/api/p/" + hubID + "/resolve?stat=1&path=notes&ancestors=1")
	if code != 200 || !strings.Contains(string(body), `"kind":"dir"`) || !strings.Contains(string(body), `"ancestors"`) {
		t.Fatalf("desktop /resolve?stat=1 live dir: %d %s", code, body)
	}
	code, body = get("/api/p/" + hubID + "/resolve?stat=1&path=notes/legacy.md")
	if code != 200 || !strings.Contains(string(body), `"kind":"moved"`) || !strings.Contains(string(body), `"moved_to":"notes/plan.md"`) {
		t.Fatalf("desktop /resolve?stat=1 moved: %d %s", code, body)
	}

	// 5. /render attaches local wikilinks.
	code, body = get("/api/p/" + hubID + "/render?path=README.md")
	if code != 200 || !strings.Contains(string(body), `"wikilinks"`) || !strings.Contains(string(body), `"notes/plan.md"`) {
		t.Fatalf("desktop /render wikilinks: %d %s", code, body)
	}

	// 6. /insights proxies to hub (routeProxy) with device auth.
	code, body = get("/api/p/" + hubID + "/insights?scope=notes")
	if code != 200 || insightsSawAuth != "Bearer tok-browse" || insightsSawScope != "notes" {
		t.Fatalf("desktop /insights proxy: code=%d auth=%q scope=%q body=%s", code, insightsSawAuth, insightsSawScope, body)
	}
}

func TestDesktopInsightsOfflineFallback(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID = "m-offline-insights"
	const hubID = "11112222-3333-4444-8555-666677779999"

	// Hub returns 502 Bad Gateway (or 503/500/404) simulating offline/unreachable hub.
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer hub.Close()

	folder := t.TempDir()
	abs := filepath.Join(folder, "notes", "plan.md")
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	bodyText := "# Plan offline\n"
	if err := os.WriteFile(abs, []byte(bodyText), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: hub.URL + "/p/" + hubID}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: hub.URL + "/p/" + hubID}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-offline"}); err != nil {
		t.Fatal(err)
	}
	volDir, err := config.VolumeDir(mountID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(bodyText))
	if _, _, err := st.PutBlobBytes([]byte(bodyText)); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("dev-a", []journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC().Add(-48 * time.Hour),
		Kind: journal.KindPut, Path: "notes/plan.md",
		Blob: hex.EncodeToString(sum[:]), Size: int64(len(bodyText)), Mode: 0o644,
	}}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(desktopHandler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/p/" + hubID + "/insights?mode=full")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("desktop /insights offline fallback status=%d body=%s", resp.StatusCode, raw)
	}
	var out struct {
		TotalFiles     int `json:"total_files"`
		TreemapFolders []struct {
			Key       string `json:"key"`
			FileCount int    `json:"file_count"`
		} `json:"treemap_folders"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal local insights: %v (%s)", err, raw)
	}
	if out.TotalFiles != 1 || len(out.TreemapFolders) != 1 || out.TreemapFolders[0].Key != "notes" || out.TreemapFolders[0].FileCount != 1 {
		t.Fatalf("unexpected local insights fallback payload: %+v (%s)", out, raw)
	}
}

func TestDesktopHistoryAndBlobHubFallback(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID = "m-hist-hub"
	const hubID = "22223333-4444-4555-8666-777788889999"

	oldHistBody := "# Historical Note\n\nRestored from hub on demand.\n"
	oldSum := sha256.Sum256([]byte(oldHistBody))
	histSHA := hex.EncodeToString(oldSum[:])

	tamperWantSum := sha256.Sum256([]byte("authentic bytes"))
	tamperSHA := hex.EncodeToString(tamperWantSum[:])

	var hubOffline bool
	var historySawAuth, summarySawAuth, emptiedSawAuth, blobSawAuth string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hubOffline {
			http.Error(w, "hub unavailable", http.StatusBadGateway)
			return
		}
		switch r.URL.Path {
		case "/api/p/" + hubID + "/history":
			historySawAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"entries":[{"path":"deleted.md","kind":"delete","blob":"`+histSHA+`","time":"2026-12-01T00:00:00Z"}]}`)
		case "/api/p/" + hubID + "/history/summary":
			summarySawAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"total":3,"hub":true}`)
		case "/api/p/" + hubID + "/history/emptied":
			emptiedSawAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"paths":["deleted.md"]}`)
		case "/api/p/" + hubID + "/blob":
			blobSawAuth = r.Header.Get("Authorization")
			switch r.URL.Query().Get("sha") {
			case histSHA:
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, oldHistBody)
			case tamperSHA:
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = io.WriteString(w, "tampered bytes")
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	folder := t.TempDir()
	curBody := "# Current Local File\n"
	if err := os.WriteFile(filepath.Join(folder, "current.md"), []byte(curBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: hub.URL + "/p/" + hubID}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: hub.URL + "/p/" + hubID}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-hist"}); err != nil {
		t.Fatal(err)
	}
	volDir, err := config.VolumeDir(mountID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	curSum := sha256.Sum256([]byte(curBody))
	if _, _, err := st.PutBlobBytes([]byte(curBody)); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("dev-a", []journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(),
		Kind: journal.KindPut, Path: "current.md",
		Blob: hex.EncodeToString(curSum[:]), Size: int64(len(curBody)), Mode: 0o644,
	}}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	ts := httptest.NewServer(desktopHandler())
	defer ts.Close()

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// 1. Online: /history, /history/summary, /history/emptied proxy to hub.
	code, body := get("/api/p/" + hubID + "/history")
	if code != 200 || !strings.Contains(body, `"deleted.md"`) || historySawAuth != "Bearer tok-hist" {
		t.Fatalf("online /history: code=%d auth=%q body=%s", code, historySawAuth, body)
	}
	code, body = get("/api/p/" + hubID + "/history/summary")
	if code != 200 || !strings.Contains(body, `"hub":true`) || summarySawAuth != "Bearer tok-hist" {
		t.Fatalf("online /history/summary: code=%d auth=%q body=%s", code, summarySawAuth, body)
	}
	code, body = get("/api/p/" + hubID + "/history/emptied")
	if code != 200 || !strings.Contains(body, `"deleted.md"`) || emptiedSawAuth != "Bearer tok-hist" {
		t.Fatalf("online /history/emptied: code=%d auth=%q body=%s", code, emptiedSawAuth, body)
	}

	// 2. Historical blob absent locally fetches on-demand from hub without mutating .bdrive/.
	code, body = get("/api/p/" + hubID + "/blob?sha=" + histSHA)
	if code != 200 || body != oldHistBody || blobSawAuth != "Bearer tok-hist" {
		t.Fatalf("online /blob fallback: code=%d auth=%q body=%q", code, blobSawAuth, body)
	}
	stCheck, err := store.Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	hasLocal := stCheck.HasBlob(histSHA)
	_ = stCheck.Close()
	if hasLocal {
		t.Fatalf("desktop /blob fallback must not write fetched blob into .bdrive/")
	}

	// 3. Historical /render?sha=... also serves through volumesBackend hub fallback.
	code, body = get("/api/p/" + hubID + "/render?sha=" + histSHA + "&path=deleted.md")
	if code != 200 || !strings.Contains(body, "Historical Note") {
		t.Fatalf("online /render?sha= fallback: code=%d body=%s", code, body)
	}

	// 4. Tampered hub blob is rejected via SHA-256 verification.
	code, body = get("/api/p/" + hubID + "/blob?sha=" + tamperSHA)
	if code != http.StatusNotFound {
		t.Fatalf("tampered hub blob should 404, got %d %q", code, body)
	}

	// 5. Offline (hub 502): /history, /history/summary, /history/emptied fall back locally.
	hubOffline = true
	code, body = get("/api/p/" + hubID + "/history")
	if code != 200 || !strings.Contains(body, `"current.md"`) {
		t.Fatalf("offline /history fallback: code=%d body=%s", code, body)
	}
	if code, body = get("/api/p/" + hubID + "/history/summary"); code != 200 {
		t.Fatalf("offline /history/summary fallback: code=%d body=%s", code, body)
	}
	if code, body = get("/api/p/" + hubID + "/history/emptied"); code != 200 {
		t.Fatalf("offline /history/emptied fallback: code=%d body=%s", code, body)
	}
}
