package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

// The Mac app's Keep on this Mac and Free up space (v2 e4): keep pins the
// file and puts it on disk; free takes a clean, pushed, unpinned file off
// disk and refuses everything else in words with no CLI command in them;
// both are guarded like every desktop write and refuse paths outside the
// project, including through a symlinked folder.
func TestDesktopKeepAndFree(t *testing.T) {
	folder := grepMount(t)
	proj, _, _ := config.LoadProject(folder)
	proj.Lazy = config.Lazy{Enabled: true, Threshold: 1}
	if _, err := config.SaveProject(folder, proj); err != nil {
		t.Fatal(err)
	}
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(vdir, 0o755)
	const conflict = "docs/c.md.bdrive-conflict-mac-20260101T000000Z"
	grepWrite(t, folder, "docs/big.md", "big file body\n")
	grepWrite(t, folder, "docs/dirty.md", "clean\n")
	grepWrite(t, folder, conflict, "theirs\n")
	sess, _, err := openSession(context.Background(), folder, false)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := sess.Cycle(context.Background()); err != nil || res.LocalOps != 3 {
		t.Fatalf("seed cycle: %+v %v, want 3 ops", res, err)
	}
	closeSession(sess)
	// A file under a folder that is a symlink out of the mount.
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "x.md"), []byte("outside\n"), 0o644)
	if err := os.Symlink(outside, filepath.Join(folder, "outlink")); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("seed", []journal.Op{{Seq: 1, Lamport: 9, Time: time.Now().UTC(), Device: "seed",
		Kind: journal.KindPut, Path: "outlink/x.md", Blob: shaOf("outside\n"), Size: 8}}); err != nil {
		t.Fatal(err)
	}
	st.Close()

	app := httptest.NewServer(desktopHandler())
	defer app.Close()
	desk := map[string]string{"X-Bdrive-Desktop": "1"}
	post := func(route, body string, hdr map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", app.URL+"/api/desktop/p/p-12345678/"+route, strings.NewReader(body))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	free := func(rel string) (int, string) { return post("free", `{"path":"`+rel+`"}`, desk) }
	keep := func(rel string, on bool) (int, string) {
		b, _ := json.Marshal(map[string]any{"path": rel, "keep": on})
		return post("keep", string(b), desk)
	}
	onDisk := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(folder, filepath.FromSlash(rel)))
		return err == nil
	}
	plain := func(what string, code int, out, want string) {
		t.Helper()
		if code != http.StatusConflict || !strings.Contains(out, want) || strings.Contains(out, "bdrive") {
			t.Errorf("%s: %d %q; want 409 saying %q, naming no CLI command", what, code, out, want)
		}
	}

	// The CSRF guards of every desktop write: the header, then the Origin.
	for _, route := range []string{"free", "keep"} {
		body := `{"path":"docs/big.md","keep":true}`
		if code, _ := post(route, body, nil); code != http.StatusForbidden {
			t.Errorf("%s without the desktop header: %d, want 403", route, code)
		}
		if code, _ := post(route, body, map[string]string{"X-Bdrive-Desktop": "1", "Origin": "https://evil.example"}); code != http.StatusForbidden {
			t.Errorf("%s from a foreign origin: %d, want 403", route, code)
		}
	}
	if !onDisk("docs/big.md") {
		t.Fatal("a refused free took the file off disk")
	}
	if p, _, _ := config.LoadProject(folder); len(p.Lazy.Pinned) != 0 {
		t.Fatalf("a refused keep pinned: %v", p.Lazy.Pinned)
	}
	// Paths outside the project, and through a symlinked folder.
	for _, bad := range []string{"", "../x.md", "/etc/passwd", ".bdrive/config.json"} {
		if code, _ := free(bad); code != http.StatusBadRequest {
			t.Errorf("free %q: %d, want 400", bad, code)
		}
		if code, _ := keep(bad, true); code != http.StatusBadRequest {
			t.Errorf("keep %q: %d, want 400", bad, code)
		}
	}
	if code, _ := free("docs/nope.md"); code != http.StatusNotFound {
		t.Errorf("free of a file the project lacks: %d, want 404", code)
	}
	if code, _ := keep("outlink/x.md", true); code != http.StatusConflict {
		t.Errorf("keep through a symlinked folder: %d, want 409", code)
	}
	if code, _ := free("outlink/x.md"); code != http.StatusConflict || !onDisk("outlink/x.md") {
		t.Errorf("free through a symlinked folder: %d, want 409 and the file left", code)
	}

	// Not pushed yet: this device journaled it, the hub has not seen it.
	code, out := free("docs/big.md")
	plain("unsynced", code, out, "not on the hub yet")
	st, _ = store.Open(vdir)
	ss, _ := st.LoadSync()
	ss.PushedSeq = 1 << 30
	if err := st.SaveSync(ss); err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Kept: pinned, listed as pinned, and Free refuses it.
	if code, out := keep("docs/big.md", true); code != 200 {
		t.Fatalf("keep: %d %s", code, out)
	}
	if p, _, _ := config.LoadProject(folder); !slices.Equal(p.Lazy.Pinned, []string{"docs/big.md"}) {
		t.Fatalf("pins after keep: %v", p.Lazy.Pinned)
	}
	resp, err := http.Get(app.URL + "/api/desktop/p/p-12345678/absent?prefix=docs")
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Absent []string `json:"absent"`
		Lazy   bool     `json:"lazy"`
		Pinned []string `json:"pinned"`
	}
	json.NewDecoder(resp.Body).Decode(&listed)
	resp.Body.Close()
	if !listed.Lazy || !slices.Equal(listed.Pinned, []string{"docs/big.md"}) || len(listed.Absent) != 0 {
		t.Fatalf("absent listing: %+v; want lazy, big.md pinned, nothing absent", listed)
	}
	code, out = free("docs/big.md")
	plain("pinned", code, out, "kept on this Mac")

	// Dirty and conflict copies stay.
	grepWrite(t, folder, "docs/dirty.md", "edited, not synced\n")
	code, out = free("docs/dirty.md")
	plain("dirty", code, out, "changed since the last sync")
	code, out = free(conflict)
	plain("conflict copy", code, out, "conflict copies always stay on disk")

	// Unkept, it frees: off disk, listed on hub, and keep brings it back.
	if code, out := keep("docs/big.md", false); code != 200 {
		t.Fatalf("unkeep: %d %s", code, out)
	}
	if code, out := free("docs/big.md"); code != 200 || onDisk("docs/big.md") {
		t.Fatalf("free: %d %s (still on disk: %v)", code, out, onDisk("docs/big.md"))
	}
	if code, out := keep("docs/big.md", true); code != 200 || strings.Contains(out, "warning") || readRel(folder, "docs/big.md") != "big file body\n" {
		t.Fatalf("keep after free: %d %s, file %q; want it back on disk", code, out, readRel(folder, "docs/big.md"))
	}

	// Kept by its folder (a hand-edited pin, slashes and all): unkeeping the
	// file is a 409 in words, never a 500 in CLI wording, and pins nothing.
	proj, _, err = config.LoadProject(folder)
	if err != nil {
		t.Fatal(err)
	}
	proj.Lazy.Pinned = []string{"/docs/"}
	if _, err := config.SaveProject(folder, proj); err != nil {
		t.Fatal(err)
	}
	if code, out := keep("docs/big.md", false); code != http.StatusConflict || !strings.Contains(out, "its folder is") {
		t.Errorf("unkeep under a kept folder: %d %q; want 409 naming the folder", code, out)
	}
	if p, _, _ := config.LoadProject(folder); !slices.Equal(p.Lazy.Pinned, []string{"/docs/"}) {
		t.Errorf("a refused unkeep changed the pins: %v", p.Lazy.Pinned)
	}
	proj.Lazy.Pinned = []string{"docs/big.md"}
	if _, err := config.SaveProject(folder, proj); err != nil {
		t.Fatal(err)
	}

	// docs/ swapped for a symlink to the same files moved out of the mount
	// (mtimes kept, so the fingerprint still matches): Free must not take
	// the file outside the project off disk.
	if code, out := keep("docs/big.md", false); code != 200 {
		t.Fatalf("unkeep: %d %s", code, out)
	}
	moved := filepath.Join(t.TempDir(), "docs")
	if err := os.Rename(filepath.Join(folder, "docs"), moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, filepath.Join(folder, "docs")); err != nil {
		t.Fatal(err)
	}
	if code, _ := free("docs/big.md"); code != http.StatusConflict {
		t.Errorf("free through a symlinked docs/: %d, want 409", code)
	}
	if _, err := os.Stat(filepath.Join(moved, "big.md")); err != nil {
		t.Errorf("free through a symlinked docs/ removed the file outside the project: %v", err)
	}
}
