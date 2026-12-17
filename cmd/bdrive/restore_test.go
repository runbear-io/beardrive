package main

import (
	"bytes"
	"encoding/json"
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

// ops builds a newest-first log like syncer.LogEntries returns.
func ops(specs ...[3]string) []journal.Op {
	var out []journal.Op
	base := time.Date(2026, 7, 28, 14, 0, 0, 0, time.UTC)
	for i := len(specs) - 1; i >= 0; i-- { // specs are oldest-first; log is newest-first
		s := specs[i]
		op := journal.Op{Kind: s[0], Path: s[1], Blob: s[2], Time: base.Add(time.Duration(i) * time.Minute)}
		if s[0] == journal.KindPut {
			op.Size = 10
			op.Lamport = int64(i + 1)
		} else {
			op.Lamport = int64(i + 1)
		}
		out = append(out, op)
	}
	return out
}

const (
	v1 = "a3f9c1e2000000000000000000000000000000000000000000000000000000aa"
	v2 = "b7d40000000000000000000000000000000000000000000000000000000000bb"
	v3 = "a3f900000000000000000000000000000000000000000000000000000000cccc"
)

// The previous version is the last content that differs from what the file
// holds now — not simply "the op before this one", which is wrong as soon as
// a run wrote the same path twice.
func TestPickPreviousVersion(t *testing.T) {
	log := ops(
		[3]string{journal.KindPut, "f.md", v1},
		[3]string{journal.KindPut, "f.md", v2},
		[3]string{journal.KindPut, "f.md", v2}, // same content written twice
	)
	vs := versionsOf(log, "f.md")
	got, err := pickVersion(vs, currentBlob(log, "f.md"), "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Blob != v1 {
		t.Fatalf("previous = %s, want v1 (%s)", got.Blob, v1)
	}
}

// Latest op is a delete: the file has no current content, so "previous" is
// simply its last content — which is what makes restoring a deleted file work.
func TestPickPreviousAfterDelete(t *testing.T) {
	log := ops(
		[3]string{journal.KindPut, "f.md", v1},
		[3]string{journal.KindPut, "f.md", v2},
		[3]string{journal.KindDelete, "f.md", ""},
	)
	got, err := pickVersion(versionsOf(log, "f.md"), currentBlob(log, "f.md"), "")
	if err != nil {
		t.Fatal(err)
	}
	if got.Blob != v2 {
		t.Fatalf("previous after delete = %s, want v2", got.Blob)
	}
}

// The only version there has ever been is not restorable — say so instead of
// writing the same bytes back.
func TestPickPreviousWhenOnlyVersion(t *testing.T) {
	log := ops([3]string{journal.KindPut, "f.md", v1})
	if _, err := pickVersion(versionsOf(log, "f.md"), currentBlob(log, "f.md"), ""); err == nil {
		t.Fatal("want an error when there is no earlier version")
	}
}

func TestPickByShortSHA(t *testing.T) {
	log := ops(
		[3]string{journal.KindPut, "f.md", v1},
		[3]string{journal.KindPut, "f.md", v3}, // shares the "a3f9" prefix with v1
		[3]string{journal.KindPut, "f.md", v2},
	)
	vs, cur := versionsOf(log, "f.md"), currentBlob(log, "f.md")

	got, err := pickVersion(vs, cur, "a3f9c1")
	if err != nil || got.Blob != v1 {
		t.Fatalf("unique prefix → %v, %v", got.Blob, err)
	}
	if _, err := pickVersion(vs, cur, "a3f9"); err == nil || !strings.Contains(err.Error(), "more characters") {
		t.Fatalf("ambiguous prefix must refuse, got %v", err)
	}
	if _, err := pickVersion(vs, cur, "ffff"); err == nil {
		t.Fatal("unknown prefix must error")
	}
}

// LogEntries' path filter also matches directories and prefixes, so the
// command re-filters: restoring the wrong file would be the worst bug here.
func TestVersionsOfIsExactPath(t *testing.T) {
	log := ops(
		[3]string{journal.KindPut, "docs/f.md", v1},
		[3]string{journal.KindPut, "docs/f.md.bak", v2},
		[3]string{journal.KindPut, "docs", v3},
	)
	vs := versionsOf(log, "docs/f.md")
	if len(vs) != 1 || vs[0].Blob != v1 {
		t.Fatalf("versionsOf = %+v, want just docs/f.md", vs)
	}
	if len(versionsOf(log, "nope.md")) != 0 {
		t.Fatal("a path with no history must yield no versions")
	}
}

func TestPrintVersionsMarksCurrent(t *testing.T) {
	log := ops(
		[3]string{journal.KindPut, "f.md", v1},
		[3]string{journal.KindPut, "f.md", v2},
	)
	var out bytes.Buffer
	printVersions(&out, versionsOf(log, "f.md"), currentBlob(log, "f.md"))
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("listing = %d lines, want 2:\n%s", len(lines), out.String())
	}
	if !strings.HasPrefix(lines[0], "* "+v2[:8]) {
		t.Fatalf("current version not marked: %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "  "+v1[:8]) {
		t.Fatalf("older version line = %q", lines[1])
	}
}

func TestRestoreListUsesOnlineHeadOverStaleLocalWinner(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	folder := t.TempDir()
	folder, _ = filepath.EvalSymlinks(folder)
	if err := os.WriteFile(filepath.Join(folder, "f.md"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	const hubID = "11112222-3333-4444-8555-666677779999"
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/p/"+hubID+"/history" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bdrive-History-Order", "causal")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"entries": []map[string]any{
				{
					"time": "2026-12-10T12:01:00Z", "op_time": t0.Add(time.Minute).Format(time.RFC3339Nano),
					"kind": "edit", "path": "f.md", "size": 2, "blob": v2, "prev": v1,
					"device": map[string]any{"id": "dev-peer"}, "seq": 1, "lamport": 2,
				},
				{
					"time": "2026-12-10T12:00:00Z", "op_time": t0.Format(time.RFC3339Nano),
					"kind": "add", "path": "f.md", "size": 2, "blob": v1,
					"device": map[string]any{"id": "dev-local"}, "seq": 1, "lamport": 1,
				},
			},
			"current_blob": v2,
		})
	}))
	defer hub.Close()

	proj, err := config.SaveProject(folder, config.Project{
		ID:     "m-rest-online",
		Volume: "wiki",
		Remote: hub.URL + "/p/" + hubID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.EnrollMount(folder); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-rest"}); err != nil {
		t.Fatal(err)
	}

	dev, err := config.LoadDevice()
	if err != nil {
		t.Fatal(err)
	}
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Local fold_winners still sits at stale v1 (pushed up to seq 1, never pulled peer's v2).
	st, err := store.Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps(dev.ID, []journal.Op{{
		Seq: 1, Lamport: 1, Time: t0, Device: dev.ID, Kind: journal.KindPut,
		Path: "f.md", Blob: v1, Size: 2, Mode: 0o644,
	}}); err != nil {
		st.Close()
		t.Fatal(err)
	}
	if err := st.SaveSync(store.SyncState{PushedSeq: 1}); err != nil {
		st.Close()
		t.Fatal(err)
	}
	st.Close()

	cmd := restoreCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{filepath.Join(folder, "f.md"), "--list"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("restore --list: %v\n%s", err, out.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("restore --list lines = %d, want 2:\n%s", len(lines), out.String())
	}
	if !strings.HasPrefix(lines[0], "* "+v2[:8]) {
		t.Fatalf("expected online head %s marked current (*), got %q\nfull output:\n%s", v2[:8], lines[0], out.String())
	}
	if !strings.HasPrefix(lines[1], "  "+v1[:8]) {
		t.Fatalf("expected stale local %s NOT marked current, got %q", v1[:8], lines[1])
	}
}
