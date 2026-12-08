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
