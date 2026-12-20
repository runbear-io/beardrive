package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
