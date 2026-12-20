package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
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
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/webapp"
)

// The Mac app's Open: a file the hub keeps (journaled here, absent from disk,
// not in the blob cache) is listed as absent, Open downloads it from a REAL
// hub through Session.Hydrate with the hub's exact bytes, then launches the
// (stubbed) opener; paths outside the project are refused.
func TestDesktopOpenHydratesAnAbsentFile(t *testing.T) {
	hubHome := t.TempDir()
	const (
		token    = "tok-open-e1"
		member   = "bob@x.io"
		filePath = "media/report.bin"
	)
	sum := sha256.Sum256([]byte(token))
	now := time.Now().UTC()
	authJSON, _ := json.Marshal(map[string]any{
		"users":  []map[string]any{{"id": "u-bob", "email": member, "name": "Bob", "status": "active", "created": now}},
		"tokens": []map[string]any{{"hash": hex.EncodeToString(sum[:]), "user": "u-bob", "device": "bob-mac", "created": now}},
	})
	authPath := filepath.Join(hubHome, "auth.json")
	if err := os.WriteFile(authPath, authJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	auth, err := webapp.OpenBuiltinAuth(authPath, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	orgs, err := webapp.OpenOrgDB(filepath.Join(hubHome, "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	org, err := orgs.Create("acme", member)
	if err != nil {
		t.Fatal(err)
	}
	projects, err := webapp.OpenProjectDB(filepath.Join(hubHome, "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := projects.GetOrCreate("wiki", org.ID)
	if err != nil {
		t.Fatal(err)
	}

	body := []byte(strings.Repeat("report bytes\n", 1000))
	bs := sha256.Sum256(body)
	blob := hex.EncodeToString(bs[:])
	op := journal.Op{Seq: 1, Lamport: 1, Time: now, Device: "seed", Kind: journal.KindPut,
		Path: filePath, Blob: blob, Size: int64(len(body)), User: member}
	hubStore := filepath.Join(hubHome, "storage")
	os.MkdirAll(filepath.Join(hubStore, p.ID, "journal"), 0o755)
	os.MkdirAll(filepath.Join(hubStore, p.ID, "blobs"), 0o755)
	os.WriteFile(filepath.Join(hubStore, p.ID, "blobs", blob), body, 0o644)
	// Same bytes at paths the test then shadows on disk: a symlink out of the
	// mount, a directory, and a file under a symlinked parent folder.
	ops := []journal.Op{op}
	for i, rel := range []string{"media/link.txt", "media/dir.txt", "outlink/x.txt", "outempty/y.txt"} {
		o := op
		o.Seq, o.Lamport, o.Path = int64(i+2), int64(i+2), rel
		ops = append(ops, o)
	}
	line, err := journal.Marshal(ops)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(hubStore, p.ID, "journal", "seed.jsonl"), line, 0o644)
	backend, err := remote.Open(t.Context(), "file://"+hubStore)
	if err != nil {
		t.Fatal(err)
	}
	hubSrv := &webapp.Server{
		Root: backend, Projects: projects, Auth: auth,
		Dir: webapp.LocalDirectory{OrgDB: orgs}, Device: webapp.Identity{ID: "hub", Name: "hub"},
	}
	hub := httptest.NewServer(hubSrv.Handler())
	defer hub.Close()

	// The Mac: the op is journaled locally (a lazy join), the bytes are not.
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "")
	const mountID = "m-open"
	folder := t.TempDir()
	remoteURL := hub.URL + "/p/" + p.ID
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: remoteURL}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: remoteURL}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: token, Email: member, Name: "Bob"}); err != nil {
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
	if err := st.AppendOps("seed", ops); err != nil {
		t.Fatal(err)
	}
	st.Close()

	var opened, revealed []string
	prevO, prevR := openFile, revealFile
	openFile = func(p string) error { opened = append(opened, p); return nil }
	revealFile = func(p string) error { revealed = append(revealed, p); return nil }
	defer func() { openFile, revealFile = prevO, prevR }()

	app := httptest.NewServer(desktopHandler())
	defer app.Close()
	absent := func() []string {
		t.Helper()
		resp, err := http.Get(app.URL + "/api/desktop/p/" + p.ID + "/absent?prefix=media")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ Absent []string }
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != 200 {
			t.Fatalf("absent: %d %v", resp.StatusCode, err)
		}
		return out.Absent
	}
	open := func(path string, reveal bool, guard bool) (int, string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"path": path, "reveal": reveal})
		req, _ := http.NewRequest("POST", app.URL+"/api/desktop/p/"+p.ID+"/open", strings.NewReader(string(b)))
		if guard {
			req.Header.Set("X-Bdrive-Desktop", "1")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}

	if got := absent(); !slices.Equal(got, []string{"media/dir.txt", "media/link.txt", filePath}) {
		t.Fatalf("absent before open = %v, want [%s]", got, filePath)
	}
	if code, _ := open(filePath, false, false); code != http.StatusForbidden {
		t.Fatalf("open without the desktop header: %d, want 403", code)
	}
	for _, bad := range []string{"../outside.txt", "/etc/passwd", "media/../../x", ".bdrive/config.json", "media/nope.bin"} {
		if code, out := open(bad, false, true); code != http.StatusBadRequest && code != http.StatusNotFound {
			t.Errorf("open %q: %d %s, want 400/404", bad, code, out)
		}
	}
	if len(opened) != 0 {
		t.Fatalf("a refused open launched %v", opened)
	}

	code, out := open(filePath, false, true)
	if code != 200 || !strings.Contains(out, `"downloaded":true`) {
		t.Fatalf("open: %d %s", code, out)
	}
	abs := filepath.Join(folder, "media", "report.bin")
	got, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("open did not put the file on disk: %v", err)
	}
	if gs := sha256.Sum256(got); hex.EncodeToString(gs[:]) != blob {
		t.Fatal("the file on disk does not match the hub's sha")
	}
	if !slices.Equal(opened, []string{abs}) {
		t.Fatalf("opened %v, want [%s]", opened, abs)
	}
	if got := absent(); slices.Contains(got, filePath) {
		t.Fatalf("absent after open = %v, still lists %s", got, filePath)
	}
	// Reveal on a file already on disk: no download, Finder only.
	code, out = open(filePath, true, true)
	if code != 200 || !strings.Contains(out, `"downloaded":false`) || !slices.Equal(revealed, []string{abs}) {
		t.Fatalf("reveal: %d %s, revealed %v", code, out, revealed)
	}

	// A tracked file the user deleted is a local delete, not "on hub", and
	// Open refuses it rather than bringing it back.
	if err := os.Remove(abs); err != nil {
		t.Fatal(err)
	}
	if got := absent(); slices.Contains(got, filePath) {
		t.Fatalf("a locally deleted tracked file is listed as on hub: %v", got)
	}
	opened = nil
	if code, out := open(filePath, false, true); code != http.StatusConflict || len(opened) != 0 {
		t.Fatalf("open of a locally deleted file: %d %s, opened %v; want 409, nothing launched", code, out, opened)
	}
	if _, err := os.Lstat(abs); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("open brought a locally deleted file back: %v", err)
	}

	// Never follow anything out of the mount, never launch a non-file.
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside"), 0o644)
	os.WriteFile(filepath.Join(outside, "x.txt"), body, 0o644)
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(folder, "media", "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(folder, "media", "dir.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(folder, "outlink")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"media/link.txt", "media/dir.txt", "outlink/x.txt"} {
		for _, reveal := range []bool{false, true} {
			opened, revealed = nil, nil
			code, out := open(rel, reveal, true)
			if code == 200 || len(opened)+len(revealed) != 0 {
				t.Errorf("open %s (reveal=%v): %d %s, launched %v %v; want a refusal", rel, reveal, code, out, opened, revealed)
			}
		}
	}

	// A file over the download limit is a state the app can show (409 plus a
	// header), never a 502 telling the app user to run a CLI command.
	huge := make([]byte, 101<<20)
	for i := range huge {
		huge[i] = byte(i * 7)
	}
	hs := sha256.Sum256(huge)
	hblob := hex.EncodeToString(hs[:])
	os.WriteFile(filepath.Join(hubStore, p.ID, "blobs", hblob), huge, 0o644)
	hop := op
	hop.Seq, hop.Lamport, hop.Path, hop.Blob, hop.Size = 9, 9, "media/huge.bin", hblob, int64(len(huge))
	if st, err = store.Open(volDir); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("seed", []journal.Op{hop}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	b, _ := json.Marshal(map[string]any{"path": "media/huge.bin"})
	req, _ := http.NewRequest("POST", app.URL+"/api/desktop/p/"+p.ID+"/open", strings.NewReader(string(b)))
	req.Header.Set("X-Bdrive-Desktop", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || resp.Header.Get("X-Bdrive-Error") != "too-large" ||
		!strings.Contains(string(msg), "larger than this device downloads (100 MiB)") || strings.Contains(string(msg), "bdrive") {
		t.Fatalf("desktop open of a too-large file: %d %q %q", resp.StatusCode, resp.Header.Get("X-Bdrive-Error"), msg)
	}

	// The case the guard BEFORE the download exists for: the file is absent
	// and its parent links out of the mount, so Hydrate would write through
	// the link. Nothing may land outside.
	empty := t.TempDir()
	if err := os.Symlink(empty, filepath.Join(folder, "outempty")); err != nil {
		t.Fatal(err)
	}
	opened = nil
	// 409 from the sidecar's own guard, before any download — Hydrate's
	// materialize would also refuse, but only after fetching (a 502).
	if code, out := open("outempty/y.txt", false, true); code != http.StatusConflict || !strings.Contains(out, "not inside the project folder") || len(opened) != 0 {
		t.Errorf("open under a symlinked parent: %d %s, launched %v", code, out, opened)
	}
	if ents, _ := os.ReadDir(empty); len(ents) != 0 {
		t.Errorf("open wrote %d entr(ies) outside the mount, through a symlinked parent", len(ents))
	}
}

// The sidecar is a fixed loopback port, so a page on evil.example:8990 that
// rebinds its name to 127.0.0.1 is "same-origin" with it. Every route refuses
// a Host that is not this listener's own loopback address.
func TestDesktopRefusesForeignHost(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	app := httptest.NewServer(desktopHandler())
	defer app.Close()
	port := app.URL[strings.LastIndex(app.URL, ":")+1:]
	for host, want := range map[string]int{
		"127.0.0.1:" + port:    200,
		"localhost:" + port:    200,
		"evil.example:" + port: http.StatusMisdirectedRequest,
		"127.0.0.1:1":          http.StatusMisdirectedRequest,
		"127.0.0.1":            http.StatusMisdirectedRequest,
	} {
		for _, path := range []string{"/api/config", "/api/desktop/status", "/"} {
			req, _ := http.NewRequest("GET", app.URL+path, nil)
			req.Host = host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if (want == 200) != (resp.StatusCode < 400) || want != 200 && resp.StatusCode != want {
				t.Errorf("GET %s with Host %q: %d, want %d", path, host, resp.StatusCode, want)
			}
		}
	}
}

// --addr takes any loopback IP, so the Host check must accept [::1]:<port>
// when the sidecar listens there.
func TestDesktopAcceptsIPv6LoopbackHost(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skip("no IPv6 loopback here:", err)
	}
	t.Setenv("BDRIVE_HOME", t.TempDir())
	app := httptest.NewUnstartedServer(desktopHandler())
	app.Listener.Close()
	app.Listener = ln
	app.Start()
	defer app.Close()
	resp, err := http.Get(app.URL + "/api/config")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s/api/config: %d, want 200", app.URL, resp.StatusCode)
	}
}
