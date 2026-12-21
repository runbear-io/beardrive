package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	if err := st.SaveSync(store.SyncState{Device: "dev-a", PushedSeq: 1, Lamport: 1, SnapshotSeeded: true}); err != nil {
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

func TestDesktopHistoryMergesUnpushedLocalOps(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID = "m-hist-merge"
	const hubID = "33334444-5555-4666-8777-888899990000"

	// A fixed noon, not the wall clock: every op sits minutes to hours before
	// `now`, and the summary buckets them by the dates the (fake) hub
	// answers, so a real clock just past UTC midnight moved "-5 min" into
	// yesterday's bar and failed the today check. Nothing here reads the
	// clock any more.
	now := time.Date(2026, 8, 19, 12, 0, 0, 0, time.UTC)
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	tHubNew := now.Add(-20 * time.Minute)
	tLocal := now.Add(-5 * time.Minute) // newest: local unpushed edit
	tHubOld := now.Add(-2 * time.Hour)  // older than tHubNew

	sumRemote := sha256.Sum256([]byte("remote body"))
	shaRemote := hex.EncodeToString(sumRemote[:])
	sumWasEmptied := sha256.Sum256([]byte("had content before"))
	shaWasEmptied := hex.EncodeToString(sumWasEmptied[:])
	sumRefilled := sha256.Sum256([]byte("refilled locally"))
	shaRefilled := hex.EncodeToString(sumRefilled[:])
	sumEmpty := sha256.Sum256(nil)
	shaEmpty := hex.EncodeToString(sumEmpty[:])
	rawPath := "raw-\xff-hubwins.md"

	hubEntries := []desktopHistoryEntry{
		{
			Time:    tHubNew.Format(time.RFC3339),
			OpTime:  tHubNew.Format(time.RFC3339Nano),
			Kind:    "edit",
			Path:    "shared.md",
			Size:    11,
			Blob:    shaRemote,
			Device:  desktopHistoryDevice{ID: "peer-1"},
			Seq:     2,
			Lamport: 4,
			Live:    true,
		},
		// Already pushed copy of local dev-a seq=2 (race dedup test: hub summary already counts it).
		{
			Time:    now.Add(-30 * time.Minute).Format(time.RFC3339),
			OpTime:  now.Add(-30 * time.Minute).Format(time.RFC3339Nano),
			Kind:    "add",
			Path:    "already-pushed.md",
			Size:    5,
			Blob:    shaRemote,
			Device:  desktopHistoryDevice{ID: "dev-a"},
			Seq:     2,
			Lamport: 2,
			Live:    true,
		},
		{
			Time:    tHubOld.Format(time.RFC3339),
			OpTime:  tHubOld.Format(time.RFC3339Nano),
			Kind:    "add",
			Path:    "old-hub.md",
			Size:    11,
			Blob:    shaRemote,
			Device:  desktopHistoryDevice{ID: "peer-1"},
			Seq:     1,
			Lamport: 1,
			Live:    true,
		},
	}

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/p/" + hubID + "/history":
			q := r.URL.Query()
			devFilter := q.Get("device")
			pathFilter := q.Get("path")
			if pathFilter != "legacy-hub.md" {
				w.Header().Set("X-Bdrive-History-Order", "causal")
			}
			cursor := q.Get("cursor")
			n := 100
			if rawN := q.Get("n"); rawN != "" {
				if parsed, err := strconv.Atoi(rawN); err == nil && parsed >= 1 {
					n = parsed
				}
			}
			var curEntry desktopHistoryEntry
			hasCur := false
			if cursor != "" {
				if rawCur, err := base64.RawURLEncoding.DecodeString(cursor); err == nil {
					var c struct {
						T string `json:"t"`
						L int64  `json:"l"`
						S int64  `json:"s"`
						D string `json:"d"`
					}
					if json.Unmarshal(rawCur, &c) == nil {
						curEntry = desktopHistoryEntry{
							OpTime:  c.T,
							Lamport: c.L,
							Seq:     c.S,
							Device:  desktopHistoryDevice{ID: c.D},
						}
						hasCur = true
					}
				}
			}
			var filtered []desktopHistoryEntry
			for _, e := range hubEntries {
				if devFilter != "" && e.Device.ID != devFilter {
					continue
				}
				if pathFilter != "" && e.Path != pathFilter {
					continue
				}
				if hasCur && histEntryCompare(curEntry, e) >= 0 {
					continue
				}
				filtered = append(filtered, e)
			}
			var next string
			if len(filtered) > n {
				next = encodeHistEntryCursor(filtered[n-1])
				filtered = filtered[:n]
			}
			out := map[string]any{"entries": filtered}
			if next != "" {
				out["next_cursor"] = next
			}
			if pathFilter == "local-emptied.md" {
				out["entries"] = []desktopHistoryEntry{{
					Time:    tHubOld.Format(time.RFC3339),
					OpTime:  tHubOld.Format(time.RFC3339Nano),
					Kind:    "add",
					Path:    "local-emptied.md",
					Size:    18,
					Blob:    shaWasEmptied,
					Device:  desktopHistoryDevice{ID: "peer-1"},
					Seq:     1,
					Lamport: 1,
				}}
			} else if pathFilter == "shared.md" {
				out["current_blob"] = shaRemote
			} else if pathFilter == "hub-wins.md" {
				out["current_blob"] = shaRemote
				if q.Get("actor") != "agent" {
					out["entries"] = []desktopHistoryEntry{{
						Time:    tHubOld.Format(time.RFC3339),
						OpTime:  tHubOld.Format(time.RFC3339Nano),
						Kind:    "put",
						Path:    "hub-wins.md",
						Size:    11,
						Blob:    shaRemote,
						Device:  desktopHistoryDevice{ID: "peer-2"},
						Seq:     1,
						Lamport: 20,
						Live:    true,
					}}
				} else {
					out["entries"] = []desktopHistoryEntry{}
				}
			} else if pathFilter == "skewed.md" {
				out["current_blob"] = shaRemote
				if cursor == "" {
					out["entries"] = []desktopHistoryEntry{{
						Time:    now.Add(-time.Minute).Format(time.RFC3339),
						OpTime:  now.Add(-time.Minute).Format(time.RFC3339Nano),
						Kind:    "put",
						Path:    "skewed.md",
						Size:    16,
						Blob:    shaRefilled,
						Device:  desktopHistoryDevice{ID: "peer-1"},
						Seq:     1,
						Lamport: 1,
						Live:    false,
					}}
					out["next_cursor"] = "skewed-p2"
				} else if cursor == "skewed-p2" {
					out["entries"] = []desktopHistoryEntry{{
						Time:    tHubOld.Format(time.RFC3339),
						OpTime:  tHubOld.Format(time.RFC3339Nano),
						Kind:    "put",
						Path:    "skewed.md",
						Size:    11,
						Blob:    shaRemote,
						Device:  desktopHistoryDevice{ID: "peer-2"},
						Seq:     1,
						Lamport: 50,
						Live:    true,
					}}
				}
			} else if pathFilter == "local-deleted.md" {
				out["current_blob"] = shaRemote
				out["entries"] = []desktopHistoryEntry{{
					Time:    tHubOld.Format(time.RFC3339),
					OpTime:  tHubOld.Format(time.RFC3339Nano),
					Kind:    "put",
					Path:    "local-deleted.md",
					Size:    11,
					Blob:    shaRemote,
					Device:  desktopHistoryDevice{ID: "peer-1"},
					Seq:     1,
					Lamport: 4,
					Live:    true,
				}}
			} else if pathFilter == rawPath {
				out["current_blob"] = shaRemote
				out["entries"] = []desktopHistoryEntry{{
					Time:    tHubOld.Format(time.RFC3339),
					OpTime:  tHubOld.Format(time.RFC3339Nano),
					Kind:    "put",
					Path:    journal.LossyUTF8(rawPath),
					PathRaw: journal.EncodePathRaw(rawPath),
					Size:    11,
					Blob:    shaRemote,
					Device:  desktopHistoryDevice{ID: "peer-2"},
					Seq:     1,
					Lamport: 40,
					Live:    true,
				}}
			} else if pathFilter == "legacy-hub.md" {
				// Legacy hub response: lacks X-Bdrive-History-Order header, op_time, and lamport.
				out["current_blob"] = shaRemote
				out["entries"] = []desktopHistoryEntry{{
					Time:   tHubOld.Format(time.RFC3339),
					Kind:   "put",
					Path:   "legacy-hub.md",
					Size:   11,
					Blob:   shaRemote,
					Device: desktopHistoryDevice{ID: "peer-legacy"},
					Seq:    1,
					Live:   true,
				}}
			} else if pathFilter == "recreated-after-delete.md" {
				// Hub has a delete at Lamport 2 after local's earlier put at Lamport 1.
				out["entries"] = []desktopHistoryEntry{{
					Time:    tHubOld.Add(time.Minute).Format(time.RFC3339),
					OpTime:  tHubOld.Add(time.Minute).Format(time.RFC3339Nano),
					Kind:    "delete",
					Path:    "recreated-after-delete.md",
					Device:  desktopHistoryDevice{ID: "peer-2"},
					Seq:     1,
					Lamport: 2,
					Live:    false,
				}}
			}
			_ = json.NewEncoder(w).Encode(out)
		case "/api/p/" + hubID + "/history/summary":
			_ = json.NewEncoder(w).Encode(desktopHistorySummary{
				Total:   3,
				Agent:   0,
				Human:   3,
				Devices: 2,
				Days: []desktopHistDay{
					{Date: yesterday, Agent: 0, Human: 1},
					{Date: today, Agent: 0, Human: 2},
				},
			})
		case "/api/p/" + hubID + "/history/emptied":
			_ = json.NewEncoder(w).Encode(desktopHistoryEmptied{
				Paths: []string{"hub-refilled.md"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	folder := t.TempDir()
	for name, content := range map[string]string{
		"shared.md":        "refilled locally",
		"hub-refilled.md":  "refilled locally",
		"local-emptied.md": "",
		"hub-wins.md":      "refilled locally",
		"skewed.md":        "refilled locally",
	} {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: hub.URL + "/p/" + hubID}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: hub.URL + "/p/" + hubID}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-merge"}); err != nil {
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
	if _, _, err := st.PutBlobBytes([]byte("refilled locally")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.PutBlobBytes(nil); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("dev-a", []journal.Op{
		// Seq 1: already pushed put (including recreated-after-delete.md prior content at Lamport 1).
		{Seq: 1, Lamport: 1, Time: now.Add(-time.Hour), Kind: journal.KindPut, Path: "recreated-after-delete.md", Blob: shaRemote, Size: 11, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: now.Add(-30 * time.Minute), Kind: journal.KindPut, Path: "already-pushed.md", Blob: shaRemote, Size: 5, Mode: 0o644},
		// Seq 3: unpushed local refill of hub-refilled.md (should remove from /history/emptied).
		{Seq: 3, Lamport: 5, Time: tLocal.Add(-2 * time.Minute), Kind: journal.KindPut, Path: "hub-refilled.md", Blob: shaRefilled, Size: 16, Mode: 0o644, Session: "sess-1"},
		// Seq 4: unpushed local emptying of pre-snapshot file local-emptied.md (should add to /history/emptied).
		{Seq: 4, Lamport: 6, Time: tLocal.Add(-time.Minute), Kind: journal.KindPut, Path: "local-emptied.md", Blob: shaEmpty, Size: 0, Mode: 0o644},
		// Seq 5: newest unpushed edit on shared.md (updates /history & current_blob).
		{Seq: 5, Lamport: 7, Time: tLocal, Kind: journal.KindPut, Path: "shared.md", Blob: shaRefilled, Size: 16, Mode: 0o644},
		// Seq 6: lower-Lamport unpushed edit on hub-wins.md (Lamport 3 < hub Lamport 20; placed older than page1).
		{Seq: 6, Lamport: 3, Time: now.Add(-15 * time.Minute), Kind: journal.KindPut, Path: "hub-wins.md", Blob: shaRefilled, Size: 16, Mode: 0o644, Session: "sess-1"},
		// Seq 7: unpushed edit on skewed.md (Lamport 10 < hub page-2 Lamport 50; placed older than page1).
		{Seq: 7, Lamport: 10, Time: now.Add(-12 * time.Minute), Kind: journal.KindPut, Path: "skewed.md", Blob: shaRefilled, Size: 16, Mode: 0o644},
		// Seq 8: unpushed delete on local-deleted.md (Lamport 30 > hub Lamport 4; placed older than page1).
		{Seq: 8, Lamport: 30, Time: now.Add(-11 * time.Minute), Kind: journal.KindDelete, Path: "local-deleted.md"},
		// Seq 9: lower-Lamport unpushed edit on non-UTF-8 rawPath (Lamport 12 < hub Lamport 40).
		{Seq: 9, Lamport: 12, Time: now.Add(-10 * time.Minute), Kind: journal.KindPut, Path: rawPath, Blob: shaRefilled, Size: 16, Mode: 0o644},
		// Seq 10: unpushed edit on legacy-hub.md where hub lacks causal order metadata; must preserve hub current_blob.
		{Seq: 10, Lamport: 99, Time: now.Add(-9 * time.Minute), Kind: journal.KindPut, Path: "legacy-hub.md", Blob: shaRefilled, Size: 16, Mode: 0o644},
		// Seq 11: unpushed empty recreation after hub delete@Lamport 2 (must NOT mark emptied despite local Seq 1 put@Lamport 1).
		{Seq: 11, Lamport: 8, Time: now.Add(-8 * time.Minute), Kind: journal.KindPut, Path: "recreated-after-delete.md", Blob: shaEmpty, Size: 0, Mode: 0o644},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSync(store.SyncState{Device: "dev-a", PushedSeq: 1, Lamport: 7, SnapshotSeeded: true}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	ts := httptest.NewServer(desktopHandler())
	defer ts.Close()

	getJSON := func(path string, dst any) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s = %d: %s", path, resp.StatusCode, raw)
		}
		if err := json.Unmarshal(raw, dst); err != nil {
			t.Fatalf("decode %s: %v (%s)", path, err, raw)
		}
	}

	// (a) Page 1 with n=2 merges newest unpushed ops first and sets next_cursor.
	var page1 desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?n=2", &page1)
	if len(page1.Entries) != 2 || page1.Entries[0].Path != "shared.md" || page1.Entries[0].Device.ID != "dev-a" ||
		page1.Entries[1].Path != "local-emptied.md" || page1.NextCursor == "" {
		t.Fatalf("merged page1 = %+v", page1)
	}

	// Page 2 with next_cursor seamlessly continues to seq=3, then hub entries, without duplicates.
	var page2 desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?n=3&cursor="+url.QueryEscape(page1.NextCursor), &page2)
	if len(page2.Entries) == 0 || page2.Entries[0].Path != "hub-refilled.md" {
		t.Fatalf("merged page2 = %+v", page2)
	}
	seenSeq := map[desktopOpKey]bool{}
	for _, e := range append(page1.Entries, page2.Entries...) {
		k := desktopOpKey{device: e.Device.ID, seq: e.Seq}
		if seenSeq[k] {
			t.Fatalf("duplicate op across paginated merge: %+v", k)
		}
		seenSeq[k] = true
	}

	// (b) ?path=shared.md updates current_blob from local unpushed state;
	// ?path=hub-wins.md preserves hub's causally higher Lamport winner (20 > 3), even under ?actor=agent.
	var pathHist desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?path=shared.md", &pathHist)
	if pathHist.CurrentBlob == nil || *pathHist.CurrentBlob != shaRefilled {
		t.Fatalf("path history current_blob = %v, want %s", pathHist.CurrentBlob, shaRefilled)
	}
	var hubWinsHist desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?path=hub-wins.md", &hubWinsHist)
	if hubWinsHist.CurrentBlob == nil || *hubWinsHist.CurrentBlob != shaRemote {
		t.Fatalf("hub-wins current_blob = %v, want hub winner %s", hubWinsHist.CurrentBlob, shaRemote)
	}
	var hubWinsFiltered desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?path=hub-wins.md&actor=agent", &hubWinsFiltered)
	if hubWinsFiltered.CurrentBlob == nil || *hubWinsFiltered.CurrentBlob != shaRemote {
		t.Fatalf("filtered hub-wins current_blob = %v, want hub winner %s", hubWinsFiltered.CurrentBlob, shaRemote)
	}
	var skewedHist desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?path=skewed.md", &skewedHist)
	if skewedHist.CurrentBlob == nil || *skewedHist.CurrentBlob != shaRemote {
		t.Fatalf("skewed current_blob = %v, want page-2 hub winner %s", skewedHist.CurrentBlob, shaRemote)
	}
	var deletedHist desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?path=local-deleted.md", &deletedHist)
	if deletedHist.CurrentBlob == nil || *deletedHist.CurrentBlob != "" {
		t.Fatalf("local-deleted current_blob = %v, want empty string", deletedHist.CurrentBlob)
	}
	var rawHist desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?path="+url.QueryEscape(rawPath), &rawHist)
	if rawHist.CurrentBlob == nil || *rawHist.CurrentBlob != shaRemote {
		t.Fatalf("non-UTF-8 path current_blob = %v, want hub winner %s", rawHist.CurrentBlob, shaRemote)
	}
	var legacyHist desktopHistoryResponse
	getJSON("/api/p/"+hubID+"/history?path=legacy-hub.md", &legacyHist)
	if legacyHist.CurrentBlob == nil || *legacyHist.CurrentBlob != shaRemote {
		t.Fatalf("legacy-hub current_blob = %v, want preserved hub %s", legacyHist.CurrentBlob, shaRemote)
	}

	// (c) /history/summary adds seq 3..11 (2 agent + 7 human = +9 total), deduping pushed seq=2.
	var sum desktopHistorySummary
	getJSON("/api/p/"+hubID+"/history/summary?tz=UTC", &sum)
	if sum.Total != 12 || sum.Agent != 2 || sum.Human != 10 || sum.Devices != 2 {
		t.Fatalf("merged summary = %+v, want Total=12 Agent=2 Human=10 Devices=2", sum)
	}
	if sum.Days[1].Agent != 2 || sum.Days[1].Human != 9 {
		t.Fatalf("today bar = %+v, want Agent=2 Human=9", sum.Days[1])
	}

	// (d) /history/emptied removes locally refilled hub-refilled.md and adds locally emptied local-emptied.md.
	var emptied desktopHistoryEmptied
	getJSON("/api/p/"+hubID+"/history/emptied", &emptied)
	if !slices.Equal(emptied.Paths, []string{"local-emptied.md"}) {
		t.Fatalf("merged emptied = %v, want [local-emptied.md]", emptied.Paths)
	}
}

func TestDesktopHistoryEmptiedFiltersPreMoveHistory(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID = "m-emptied-premove"
	const hubID = "33334444-5555-4666-8777-888899990002"

	now := time.Now().UTC().Truncate(time.Second)
	sumOld := sha256.Sum256([]byte("old content!"))
	shaOld := hex.EncodeToString(sumOld[:])
	sumEmpty := sha256.Sum256(nil)
	shaEmpty := hex.EncodeToString(sumEmpty[:])

	tHopSplit := now.Add(-20 * time.Minute)
	tCreateSplit := now.Add(-10 * time.Minute)

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/p/" + hubID + "/history":
			w.Header().Set("X-Bdrive-History-Order", "causal")
			switch r.URL.Query().Get("path") {
			case "moved-target.md":
				_ = json.NewEncoder(w).Encode(desktopHistoryResponse{
					Segments: &[]desktopHistorySegment{
						{Path: "moved-target.md", From: now.Add(-15 * time.Minute).Format(time.RFC3339Nano)},
						{Path: "other.md", To: now.Add(-15 * time.Minute).Format(time.RFC3339Nano)},
					},
					Entries: []desktopHistoryEntry{
						{
							Time:    now.Add(-10 * time.Minute).Format(time.RFC3339),
							OpTime:  now.Add(-10 * time.Minute).Format(time.RFC3339Nano),
							Kind:    "add",
							Path:    "moved-target.md",
							Size:    0,
							Blob:    shaEmpty,
							Device:  desktopHistoryDevice{ID: "peer-1"},
							Seq:     2,
							Lamport: 10,
							Live:    true,
						},
						{
							Time:    now.Add(-15 * time.Minute).Format(time.RFC3339),
							OpTime:  now.Add(-15 * time.Minute).Format(time.RFC3339Nano),
							Kind:    "add",
							Path:    "other.md",
							Size:    0,
							Blob:    shaEmpty,
							Device:  desktopHistoryDevice{ID: "peer-1"},
							Seq:     1,
							Lamport: 9,
						},
					},
				})
			case "moved-unpushed.md":
				_ = json.NewEncoder(w).Encode(desktopHistoryResponse{
					Segments: &[]desktopHistorySegment{
						{Path: "moved-unpushed.md", From: now.Add(-15 * time.Minute).Format(time.RFC3339Nano)},
						{Path: "other2.md", To: now.Add(-15 * time.Minute).Format(time.RFC3339Nano)},
					},
					Entries: []desktopHistoryEntry{
						{
							Time:    now.Add(-10 * time.Minute).Format(time.RFC3339),
							OpTime:  now.Add(-10 * time.Minute).Format(time.RFC3339Nano),
							Kind:    "add",
							Path:    "moved-unpushed.md",
							Size:    0,
							Blob:    shaEmpty,
							Device:  desktopHistoryDevice{ID: "peer-2"},
							Seq:     2,
							Lamport: 20,
							Live:    true,
						},
						{
							Time:    now.Add(-15 * time.Minute).Format(time.RFC3339),
							OpTime:  now.Add(-15 * time.Minute).Format(time.RFC3339Nano),
							Kind:    "add",
							Path:    "other2.md",
							Size:    0,
							Blob:    shaEmpty,
							Device:  desktopHistoryDevice{ID: "peer-2"},
							Seq:     1,
							Lamport: 19,
						},
					},
				})
			case "split-move.md":
				// Split-cycle move: DEL old @ t=-20m, PUT split-move.md @ t=-10m -> hop = -20m.
				_ = json.NewEncoder(w).Encode(desktopHistoryResponse{
					Segments: &[]desktopHistorySegment{
						{Path: "split-move.md", From: tHopSplit.Format(time.RFC3339Nano)},
						{Path: "split-old.md", To: tHopSplit.Format(time.RFC3339Nano)},
					},
					Entries: []desktopHistoryEntry{
						{
							Time:    tCreateSplit.Format(time.RFC3339),
							OpTime:  tCreateSplit.Format(time.RFC3339Nano),
							Kind:    "add",
							Path:    "split-move.md",
							Size:    0,
							Blob:    shaEmpty,
							Device:  desktopHistoryDevice{ID: "peer-3"},
							Seq:     2,
							Lamport: 30,
							Live:    true,
						},
						{
							Time:    tHopSplit.Format(time.RFC3339),
							OpTime:  tHopSplit.Format(time.RFC3339Nano),
							Kind:    "delete",
							Path:    "split-old.md",
							Device:  desktopHistoryDevice{ID: "peer-3"},
							Seq:     1,
							Lamport: 29,
						},
					},
				})
			case "legacy-ancestor.md":
				// Legacy hub without Segments, carrying an ancestor path -> fail closed.
				_ = json.NewEncoder(w).Encode(desktopHistoryResponse{
					Entries: []desktopHistoryEntry{
						{
							Time:    now.Add(-10 * time.Minute).Format(time.RFC3339),
							OpTime:  now.Add(-10 * time.Minute).Format(time.RFC3339Nano),
							Kind:    "add",
							Path:    "legacy-ancestor.md",
							Size:    0,
							Blob:    shaEmpty,
							Device:  desktopHistoryDevice{ID: "peer-4"},
							Seq:     2,
							Lamport: 40,
							Live:    true,
						},
						{
							Time:    now.Add(-15 * time.Minute).Format(time.RFC3339),
							OpTime:  now.Add(-15 * time.Minute).Format(time.RFC3339Nano),
							Kind:    "add",
							Path:    "legacy-old.md",
							Size:    0,
							Blob:    shaEmpty,
							Device:  desktopHistoryDevice{ID: "peer-4"},
							Seq:     1,
							Lamport: 39,
						},
					},
				})
			default:
				_ = json.NewEncoder(w).Encode(desktopHistoryResponse{Entries: []desktopHistoryEntry{}})
			}
		case "/api/p/" + hubID + "/history/emptied":
			_ = json.NewEncoder(w).Encode(desktopHistoryEmptied{Paths: []string{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	folder := t.TempDir()
	for _, name := range []string{"moved-target.md", "moved-unpushed.md", "split-move.md", "legacy-ancestor.md"} {
		if err := os.WriteFile(filepath.Join(folder, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: hub.URL + "/p/" + hubID}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: hub.URL + "/p/" + hubID}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-premove"}); err != nil {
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
	if err := st.AppendOps("dev-a", []journal.Op{
		// Case A: pushed earlier non-empty put on moved-target.md (excluded by hub's inSegments after move-in).
		{Seq: 1, Lamport: 1, Time: now.Add(-2 * time.Hour), Kind: journal.KindPut, Path: "moved-target.md", Blob: shaOld, Size: 12, Mode: 0o644},
		{Seq: 2, Lamport: 15, Time: now.Add(-time.Minute), Kind: journal.KindPut, Path: "moved-target.md", Blob: shaEmpty, Size: 0, Mode: 0o644},
		// Case B: unpushed pre-move non-empty put before hub segment From=-15m, plus unpushed empty put at -1m.
		{Seq: 3, Lamport: 2, Time: now.Add(-2 * time.Hour), Kind: journal.KindPut, Path: "moved-unpushed.md", Blob: shaOld, Size: 12, Mode: 0o644},
		{Seq: 4, Lamport: 25, Time: now.Add(-time.Minute), Kind: journal.KindPut, Path: "moved-unpushed.md", Blob: shaEmpty, Size: 0, Mode: 0o644},
		// Case C: split-cycle move (DEL old @ -20m, PUT split-move.md @ -10m): unpushed write at -15m IS within From=-20m segment, then emptied at -1m -> EMPTIED.
		{Seq: 5, Lamport: 31, Time: now.Add(-15 * time.Minute), Kind: journal.KindPut, Path: "split-move.md", Blob: shaOld, Size: 12, Mode: 0o644},
		{Seq: 6, Lamport: 32, Time: now.Add(-time.Minute), Kind: journal.KindPut, Path: "split-move.md", Blob: shaEmpty, Size: 0, Mode: 0o644},
		// Case D: legacy hub without Segments + ancestor in hubOps -> fail closed (preserve hub's emptied=false).
		{Seq: 7, Lamport: 41, Time: now.Add(-2 * time.Hour), Kind: journal.KindPut, Path: "legacy-ancestor.md", Blob: shaOld, Size: 12, Mode: 0o644},
		{Seq: 8, Lamport: 42, Time: now.Add(-time.Minute), Kind: journal.KindPut, Path: "legacy-ancestor.md", Blob: shaEmpty, Size: 0, Mode: 0o644},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSync(store.SyncState{Device: "dev-a", PushedSeq: 1, Lamport: 42, SnapshotSeeded: true}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	ts := httptest.NewServer(desktopHandler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/p/" + hubID + "/history/emptied")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET /history/emptied status = %d", resp.StatusCode)
	}
	var out desktopHistoryEmptied
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(out.Paths, []string{"split-move.md"}) {
		t.Fatalf("emptied = %v, want [split-move.md]", out.Paths)
	}
}

func TestDesktopWorktreeBlobImmutableSnapshot(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID = "m-immutable-wt"
	const hubID = "44445555-6666-4777-8888-999900001111"

	orig := "original materialized version bytes\n"
	origSum := sha256.Sum256([]byte(orig))
	origSHA := hex.EncodeToString(origSum[:])

	folder := t.TempDir()
	workPath := filepath.Join(folder, "doc.md")
	if err := os.WriteFile(workPath, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: "https://hub.example/p/" + hubID}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: "https://hub.example/p/" + hubID}}); err != nil {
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
	// Do NOT PutBlobBytes — record mount_files + op so FindMaterializedBlob serves from worktree.
	if err := st.ApplyCacheDelta(mountID, map[string]store.CachedFile{
		"doc.md": {Blob: origSHA, Size: int64(len(orig)), Mode: 0o644, MTimeNS: time.Now().UnixNano()},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("dev-a", []journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(),
		Kind: journal.KindPut, Path: "doc.md", Blob: origSHA, Size: int64(len(orig)), Mode: 0o644,
	}}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	vb := &volumesBackend{stores: map[string]*store.Store{}}
	defer vb.Close()

	rc, err := vb.Get(context.Background(), hubID+"/blobs/"+origSHA)
	if err != nil {
		t.Fatalf("vb.Get materialized worktree blob: %v", err)
	}
	defer rc.Close()

	// Overwrite the mutable worktree file before draining rc; reader must still yield orig.
	if err := os.WriteFile(workPath, []byte("overwritten concurrently in worktree!!"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != orig {
		t.Fatalf("immutable snapshot yielded %q, want %q", got, orig)
	}
}
