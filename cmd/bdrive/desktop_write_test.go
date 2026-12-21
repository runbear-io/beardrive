package main

import (
	"context"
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
	"github.com/runbear-io/beardrive/internal/store"
)

func shaOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// The Mac app's editor save (PUT /api/p/<id>/file): it lands in the working
// folder and is a journaled op after one cycle; a stale base is a clear 409;
// an agent writing in the same instant is kept, never overwritten; read-only
// folders and requests without the desktop header are refused.
func TestDesktopWriteSavesThroughTheWorkingFolder(t *testing.T) {
	folder := grepMount(t)
	proj, _, _ := config.LoadProject(folder)
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(vdir, 0o755)
	grepWrite(t, folder, "docs/a.md", "v1\n")
	cycle := func() int {
		t.Helper()
		sess, _, err := openSession(context.Background(), folder, false)
		if err != nil {
			t.Fatal(err)
		}
		defer closeSession(sess)
		res, err := sess.Cycle(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return res.LocalOps
	}
	if n := cycle(); n != 1 {
		t.Fatalf("seed cycle journaled %d ops, want 1", n)
	}

	app := httptest.NewServer(desktopHandler())
	defer app.Close()
	put := func(rel, query, body string, hdr map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("PUT", app.URL+"/api/p/p-12345678/file?path="+rel+query, strings.NewReader(body))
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
	desk := map[string]string{"X-Bdrive-Desktop": "1"}
	disk := func(rel string) string {
		b, _ := os.ReadFile(filepath.Join(folder, filepath.FromSlash(rel)))
		return string(b)
	}

	if code, _ := put("docs/a.md", "&base="+shaOf("v1\n"), "evil\n", nil); code != http.StatusForbidden || disk("docs/a.md") != "v1\n" {
		t.Fatalf("write without the desktop header: %d, file %q", code, disk("docs/a.md"))
	}
	code, out := put("docs/a.md", "&base="+shaOf("old\n"), "v2\n", desk)
	if code != http.StatusConflict || !strings.Contains(out, "changed since you opened it") || disk("docs/a.md") != "v1\n" {
		t.Fatalf("stale base: %d %q, file %q; want 409 with a clear message, file untouched", code, out, disk("docs/a.md"))
	}

	code, out = put("docs/a.md", "&base="+shaOf("v1\n"), "v2\n", desk)
	if code != 200 || !strings.Contains(out, shaOf("v2\n")) || disk("docs/a.md") != "v2\n" {
		t.Fatalf("save: %d %s, file %q", code, out, disk("docs/a.md"))
	}
	if n := cycle(); n != 1 {
		t.Fatalf("the cycle after a save journaled %d ops, want 1", n)
	}
	sess, _, _ := openSession(context.Background(), folder, false)
	ix, err := sess.LoadIndex()
	closeSession(sess)
	if err != nil || ix.Files["docs/a.md"].Blob != shaOf("v2\n") {
		t.Fatalf("journal after the save: %+v %v, want blob %s", ix.Files["docs/a.md"], err, shaOf("v2\n"))
	}

	// The editor's own spelling of base (If-Match) works too.
	if code, out := put("docs/a.md", "", "v3\n", map[string]string{"X-Bdrive-Desktop": "1", "If-Match": shaOf("v2\n")}); code != 200 {
		t.Fatalf("If-Match save: %d %s", code, out)
	}

	// An agent saves the same file at the same moment: its bytes stay.
	mcpBeforeRename = func() { os.WriteFile(filepath.Join(folder, "docs", "a.md"), []byte("agent\n"), 0o644) }
	code, out = put("docs/a.md", "&base="+shaOf("v3\n"), "mine\n", desk)
	mcpBeforeRename = nil
	if code != http.StatusConflict || disk("docs/a.md") != "agent\n" {
		t.Fatalf("concurrent agent write: %d %q, file %q; want 409 and the agent's bytes kept", code, out, disk("docs/a.md"))
	}

	// Create-only, as the editor parks a conflict copy.
	create := map[string]string{"X-Bdrive-Desktop": "1", "If-None-Match": "*"}
	if code, out := put("docs/new.md", "", "fresh\n", create); code != 200 || disk("docs/new.md") != "fresh\n" {
		t.Fatalf("create: %d %s", code, out)
	}
	if code, _ := put("docs/new.md", "", "again\n", create); code != http.StatusConflict || disk("docs/new.md") != "fresh\n" {
		t.Fatalf("create over an existing file: %d, file %q", code, disk("docs/new.md"))
	}

	// A folder the hub made read-only for this device.
	st, err := store.Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	ss, _ := st.LoadSync()
	ss.ReadOnly = []string{"locked/"}
	if err := st.SaveSync(ss); err != nil {
		t.Fatal(err)
	}
	st.Close()
	code, out = put("locked/x.md", "", "nope\n", desk)
	if _, err := os.Lstat(filepath.Join(folder, "locked", "x.md")); code != http.StatusForbidden || !strings.Contains(out, "read-only") || err == nil {
		t.Fatalf("read-only folder: %d %q (file exists: %v)", code, out, err == nil)
	}
	for _, bad := range []string{"", "../x.md", ".bdrive/config.json"} {
		if code, _ := put(bad, "", "x", desk); code != http.StatusBadRequest {
			t.Errorf("path %q: %d, want 400", bad, code)
		}
	}
}

// desktopWriteRig is one mount with docs/a.md on disk and the sidecar up.
func desktopWriteRig(t *testing.T, body string) (folder, vdir string, put func(rel, query, body string, hdr map[string]string) (int, string)) {
	t.Helper()
	folder = grepMount(t)
	proj, _, _ := config.LoadProject(folder)
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(vdir, 0o755)
	grepWrite(t, folder, "docs/a.md", body)
	app := httptest.NewServer(desktopHandler())
	t.Cleanup(app.Close)
	put = func(rel, query, body string, hdr map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("PUT", app.URL+"/api/p/p-12345678/file?path="+rel+query, strings.NewReader(body))
		req.Header.Set("X-Bdrive-Desktop", "1")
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
	return folder, vdir, put
}

func readRel(folder, rel string) string {
	b, _ := os.ReadFile(filepath.Join(folder, filepath.FromSlash(rel)))
	return string(b)
}

// The hub's backstop, on the desktop route too: a based save that empties or
// sharply shrinks a file is a 422 the editor turns into "are you sure", until
// it confirms.
func TestDesktopWriteRefusesSharpShrink(t *testing.T) {
	big := strings.Repeat("a line of the document\n", 50) // 1150 bytes
	folder, _, put := desktopWriteRig(t, big)
	base := "&base=" + shaOf(big)
	for _, body := range []string{"", "tiny\n"} {
		code, out := put("docs/a.md", base, body, nil)
		if code != http.StatusUnprocessableEntity || !strings.Contains(out, `"shrink":true`) || readRel(folder, "docs/a.md") != big {
			t.Fatalf("shrink to %d bytes: %d %s; want 422 shrink, file untouched", len(body), code, out)
		}
	}
	if code, out := put("docs/a.md", base, "tiny\n", map[string]string{"X-Bdrive-Confirm-Shrink": "1"}); code != 200 || readRel(folder, "docs/a.md") != "tiny\n" {
		t.Fatalf("confirmed shrink: %d %s", code, out)
	}
}

// A closing window's last save cannot answer a 409: with
// X-Bdrive-Park-On-Conflict the sidecar keeps it beside the file instead.
func TestDesktopWriteParksOnConflict(t *testing.T) {
	folder, _, put := desktopWriteRig(t, "v1\n")
	park := map[string]string{"X-Bdrive-Park-On-Conflict": "1"}
	parkedAt := func(out string) string {
		var r struct{ Parked string }
		json.Unmarshal([]byte(out), &r)
		return r.Parked
	}
	// A stale base.
	code, out := put("docs/a.md", "&base="+shaOf("v0\n"), "typed before closing\n", park)
	p := parkedAt(out)
	if code != 200 || !strings.Contains(p, ".bdrive-conflict-") || readRel(folder, p) != "typed before closing\n" || readRel(folder, "docs/a.md") != "v1\n" {
		t.Fatalf("stale base with park: %d %s; parked %q holds %q", code, out, p, readRel(folder, p))
	}
	// An agent writing in the same instant.
	mcpBeforeRename = func() { os.WriteFile(filepath.Join(folder, "docs", "a.md"), []byte("agent\n"), 0o644) }
	code, out = put("docs/a.md", "&base="+shaOf("v1\n"), "mine\n", park)
	mcpBeforeRename = nil
	p = parkedAt(out)
	if code != 200 || p == "" || readRel(folder, p) != "mine\n" || readRel(folder, "docs/a.md") != "agent\n" {
		t.Fatalf("racing write with park: %d %s; parked %q holds %q, file %q", code, out, p, readRel(folder, p), readRel(folder, "docs/a.md"))
	}
}

// Only another writer is a 409 (the editor rebases on it). A busy project is
// a 503 and a path that turned into a symlink a 400, so the editor shows an
// error instead of rebasing forever.
func TestDesktopWriteStatusIsNotAlwaysConflict(t *testing.T) {
	folder, vdir, put := desktopWriteRig(t, "v1\n")
	st, err := store.Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, ok := st.LockWithin(time.Second)
	if !ok {
		t.Fatal("could not take the volume lock")
	}
	prev := putLockWait
	putLockWait = 50 * time.Millisecond
	code, out := put("docs/a.md", "&base="+shaOf("v1\n"), "v2\n", nil)
	putLockWait = prev
	unlock()
	st.Close()
	if code != http.StatusServiceUnavailable || readRel(folder, "docs/a.md") != "v1\n" {
		t.Fatalf("busy project: %d %s; want 503", code, out)
	}
	grepWrite(t, folder, "docs/other.md", "v1\n")
	os.Remove(filepath.Join(folder, "docs", "a.md"))
	if err := os.Symlink("other.md", filepath.Join(folder, "docs", "a.md")); err != nil {
		t.Fatal(err)
	}
	if code, out := put("docs/a.md", "&base="+shaOf("v1\n"), "v2\n", nil); code != http.StatusBadRequest || readRel(folder, "docs/other.md") != "v1\n" {
		t.Fatalf("path is now a symlink: %d %s; want 400, target untouched", code, out)
	}
}
