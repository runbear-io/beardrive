package main

import (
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
)

// onboardHub is a fake hub that answers the two calls the connect step makes:
// list projects (the join lookup) and create-or-join by name. `existing` seeds
// the org's projects, so a test picks the founder or the joiner path by what
// it puts there.
func onboardHub(t *testing.T, existing map[string]string, seen *struct {
	name, template string
	created        bool
}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "GET" && r.URL.Path == "/api/projects":
			rows := []string{}
			for name, id := range existing {
				rows = append(rows, `{"id":"`+id+`","name":"`+name+`"}`)
			}
			io.WriteString(w, `{"projects":[`+strings.Join(rows, ",")+`]}`)
		case r.Method == "POST" && r.URL.Path == "/api/projects":
			var req struct{ Name, Template string }
			json.NewDecoder(r.Body).Decode(&req)
			id, joined := existing[req.Name]
			if !joined {
				id = "11111111-2222-4333-8444-55555555aaaa"
				existing[req.Name] = id
			}
			if seen != nil {
				seen.name, seen.template, seen.created = req.Name, req.Template, !joined
			}
			io.WriteString(w, `{"project":{"id":"`+id+`","name":"`+req.Name+`","org":"o-acme","template":"`+req.Template+`"},"created":`+
				map[bool]string{true: "false", false: "true"}[joined]+`}`)
		default:
			// The first sync cycle talks to /api/p/<id>/store/*; answering 404
			// makes it degrade to offline, which is what an unreachable hub
			// does — the connect step must still finish.
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// onboardEnv points BDRIVE_HOME at a scratch dir, signs the device in to the
// fake hub, and returns the sidecar under test plus a project-root folder.
func onboardEnv(t *testing.T, hub string) (*httptest.Server, string) {
	t.Helper()
	t.Setenv("BDRIVE_HOME", t.TempDir())
	// Agent hooks write to the USER config; keep them off this developer's Mac.
	t.Setenv("HOME", t.TempDir())
	if err := config.SaveSettings(config.Settings{Server: hub, Token: "tok-onboard", Email: "priya@acme.dev"}); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "CLAUDE.md"), []byte("# acme-app\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(desktopHandler())
	t.Cleanup(ts.Close)
	return ts, root
}

func postInit(t *testing.T, ts *httptest.Server, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+"/api/desktop/init", strings.NewReader(body))
	req.Header.Set("X-Bdrive-Desktop", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// waitInit polls the status endpoint until the connect step settles.
func waitInit(t *testing.T, ts *httptest.Server) map[string]any {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(ts.URL + "/api/desktop/init/status")
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		switch out["phase"] {
		case "done", "error":
			return out
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatal("connect step never finished")
	return nil
}

// TestDesktopInspect covers frame 5's live preview: what the folder is, what
// the shared folder would be, and the join lookup that makes one screen serve
// both the founder and the teammate.
func TestDesktopInspect(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)

	get := func(q string) map[string]any {
		t.Helper()
		resp, err := http.Get(ts.URL + "/api/desktop/inspect?" + q)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return out
	}

	out := get("path=" + root + "&name=team")
	if out["is_claude_project"] != true {
		t.Fatalf("CLAUDE.md must be recognized: %v", out)
	}
	if out["target"] != filepath.Join(root, "team") {
		t.Fatalf("target = %v, want <root>/team", out["target"])
	}
	if out["error"] != nil || out["conflict"] != nil {
		t.Fatalf("clean folder must have no error/conflict: %v", out)
	}
	// The preview shows the project's own top level: real entries plus the
	// markers (a bare .git stays hidden, .claude/ would show).
	entries, _ := out["entries"].([]any)
	got := map[string]bool{}
	for _, e := range entries {
		got[e.(string)] = true
	}
	if !got["src/"] || !got["CLAUDE.md"] || len(entries) != 2 {
		t.Fatalf("entries = %v, want CLAUDE.md + src/", out["entries"])
	}
	if out["join"] != nil {
		t.Fatalf("no project named team on the hub yet: %v", out["join"])
	}

	// A name the org already uses flips the screen into join mode.
	hubProjects := map[string]string{"team": "99999999-8888-4777-8666-555555555555"}
	hub2 := onboardHub(t, hubProjects, nil)
	if err := config.SaveSettings(config.Settings{Server: hub2.URL, Token: "tok-onboard"}); err != nil {
		t.Fatal(err)
	}
	out = get("path=" + root + "&name=team")
	join, _ := out["join"].(map[string]any)
	if join == nil || join["project"] != hubProjects["team"] {
		t.Fatalf("join lookup = %v, want the existing project", out["join"])
	}

	// Refusals: a name is one plain folder name, never a path.
	for _, bad := range []string{"../escape", "a/b", "", ".bdrive", "."} {
		out := get("path=" + root + "&name=" + bad)
		if bad == "" {
			continue // empty means "use the default"
		}
		if out["error"] == nil {
			t.Fatalf("name %q must be refused: %v", bad, out)
		}
	}
}

// TestDesktopInitFounder is the storyboard's happy path: the folder is
// created inside the project root, seeded from the LLM wiki template, the hub
// project is created by name, and sync starts — with nothing outside
// <root>/<name> written.
func TestDesktopInitFounder(t *testing.T) {
	var seen struct {
		name, template string
		created        bool
	}
	hub := onboardHub(t, map[string]string{}, &seen)
	ts, root := onboardEnv(t, hub.URL)

	code, body := postInit(t, ts, `{"root":"`+root+`","name":"team","hooks":false}`)
	if code != 200 {
		t.Fatalf("init: %d %s", code, body)
	}
	st := waitInit(t, ts)
	if st["phase"] != "done" {
		t.Fatalf("phase = %v (%v)", st["phase"], st["error"])
	}
	if st["joined"] != false {
		t.Fatalf("founder path must report joined=false: %v", st)
	}
	// The Done screen mints its invite in this org, not the caller's first.
	if st["org"] != "o-acme" {
		t.Fatalf("status must carry the project's org: %v", st)
	}
	// daemon.Start refuses to re-exec a TEST binary (that was a fork bomb), so
	// this path exercises the survivable-failure branch too: the connect step
	// still finishes, and says so.
	if warn, _ := st["error"].(string); !strings.Contains(warn, "background syncing did not start") {
		t.Fatalf("expected the daemon warning on a test binary, got %q", warn)
	}
	if seen.name != "team" || seen.template != "wiki" {
		t.Fatalf("hub saw name=%q template=%q, want team/wiki", seen.name, seen.template)
	}

	target := filepath.Join(root, "team")
	// Seeded from the wiki template, and the project config + ignore file are
	// inside the SHARED folder, never at the project root.
	for _, want := range []string{"index.md", "log.md", ".bdriveignore", ".bdrive/config.json"} {
		if _, err := os.Stat(filepath.Join(target, want)); err != nil {
			t.Fatalf("missing %s in the shared folder: %v", want, err)
		}
	}
	// The PROJECT ROOT must never become a mount. Since the workspace manifest
	// (DESIGN.md §Workspace root and projects) lives in the root's .bdrive,
	// assert the property itself rather than the directory's absence: no
	// project config, not a mount, and nothing in there but the manifest.
	if config.IsMount(root) {
		t.Fatal("the PROJECT ROOT must never become a mount")
	}
	if _, err := os.Stat(filepath.Join(root, config.ProjectDir, "config.json")); !os.IsNotExist(err) {
		t.Fatal("a project config was written at the PROJECT ROOT")
	}
	rootDotBdrive, err := os.ReadDir(filepath.Join(root, config.ProjectDir))
	if err != nil {
		t.Fatalf("the root's manifest directory: %v", err)
	}
	for _, e := range rootDotBdrive {
		if e.Name() != config.WorkspaceFile {
			t.Fatalf("%s written at the PROJECT ROOT: only the workspace manifest belongs there", e.Name())
		}
	}
	if !config.IsWorkspaceRoot(root) {
		t.Fatal("the connect flow did not index the root it was given")
	}
	if w, _, werr := config.LoadWorkspace(root); werr != nil ||
		len(w.Projects) != 1 || w.Projects[0].Path != "team" {
		t.Fatalf("root manifest = %+v (%v), want the project just connected", w.Projects, werr)
	}
	if _, err := os.Stat(filepath.Join(root, ".bdriveignore")); !os.IsNotExist(err) {
		t.Fatal("nothing but the manifest may be written outside <root>/<name>")
	}
	// The mount is registered at the shared folder.
	mounts, err := config.LoadMounts()
	if err != nil || len(mounts) != 1 {
		t.Fatalf("mounts = %v (%v)", mounts, err)
	}
	for _, mi := range mounts {
		if mi.Path != target {
			t.Fatalf("mount path = %s, want %s", mi.Path, target)
		}
	}

	// A second connect of the same folder is refused rather than making a
	// second mount of one project.
	if code, _ := postInit(t, ts, `{"root":"`+root+`","name":"team"}`); code != http.StatusConflict {
		t.Fatalf("re-connecting the same folder = %d, want 409", code)
	}
	// And so is a shared folder nested inside the one that now syncs.
	if code, _ := postInit(t, ts, `{"root":"`+target+`","name":"inner"}`); code != http.StatusConflict {
		t.Fatalf("nested mount = %d, want 409", code)
	}
}

// TestDesktopInitJoiner is frame 7: a teammate types the same name in their
// own project, so the hub hands back the existing project — and the folder is
// NOT seeded (the content arrives by syncing, not by a second template write).
func TestDesktopInitJoiner(t *testing.T) {
	var seen struct {
		name, template string
		created        bool
	}
	hub := onboardHub(t, map[string]string{"team": "99999999-8888-4777-8666-555555555555"}, &seen)
	ts, root := onboardEnv(t, hub.URL)

	if code, body := postInit(t, ts, `{"root":"`+root+`","name":"team","hooks":false}`); code != 200 {
		t.Fatalf("init: %d %s", code, body)
	}
	st := waitInit(t, ts)
	if st["phase"] != "done" {
		t.Fatalf("phase = %v (%v)", st["phase"], st["error"])
	}
	if st["joined"] != true || st["project"] != "99999999-8888-4777-8666-555555555555" || st["org"] != "o-acme" {
		t.Fatalf("joiner path = %v, want joined=true on the existing project", st)
	}
	if _, err := os.Stat(filepath.Join(root, "team", "index.md")); !os.IsNotExist(err) {
		t.Fatal("joining must not seed the template over a teammate's content")
	}
}

// TestDesktopInitRefusals pins the security rows: the name may not escape the
// root, the beardrive home may never become a mount, and a failed connect
// leaves nothing behind.
func TestDesktopInitRefusals(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)

	for _, tc := range []struct{ name, body string }{
		{"escaping name", `{"root":"` + root + `","name":"../escaped"}`},
		{"path as name", `{"root":"` + root + `","name":"a/b"}`},
		{"dotted name", `{"root":"` + root + `","name":".bdrive"}`},
		{"relative root", `{"root":"work","name":"team"}`},
		{"missing root", `{"root":"` + filepath.Join(root, "nope") + `","name":"team"}`},
	} {
		if code, body := postInit(t, ts, tc.body); code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s, want 400", tc.name, code, body)
		}
	}
	// The beardrive home holds the device token: never a mount, either way round.
	home, err := config.Home()
	if err != nil {
		t.Fatal(err)
	}
	if code, body := postInit(t, ts, `{"root":"`+home+`","name":"team"}`); code != http.StatusBadRequest {
		t.Fatalf("home as root = %d %s, want 400", code, body)
	}
	if _, err := os.Stat(filepath.Join(root, "../escaped")); !os.IsNotExist(err) {
		t.Fatal("a refused name must never create a folder")
	}

	// Signed out: no connect at all.
	if err := config.SaveSettings(config.Settings{Server: hub.URL}); err != nil {
		t.Fatal(err)
	}
	if code, _ := postInit(t, ts, `{"root":"`+root+`","name":"team"}`); code != http.StatusUnauthorized {
		t.Fatalf("signed-out connect = %d, want 401", code)
	}
	// Guard: a drive-by page cannot start one.
	req, _ := http.NewRequest("POST", ts.URL+"/api/desktop/init", strings.NewReader(`{}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("headerless init = %d, want 403", resp.StatusCode)
	}
}

// TestDesktopInspectBlockedFolder pins the macOS privacy behavior found on
// 2026-08-21: a folder the OS gates (Desktop/Documents/Downloads) does not
// refuse the syscall — it BLOCKS, because the sidecar has no UI for the
// prompt. The flow must never hang on that; it must say what to do. A blocked
// filesystem is simulated by a probe that never returns.
func TestDesktopInspectBlockedFolder(t *testing.T) {
	slow := make(chan struct{}) // never closed: the call never returns
	start := time.Now()
	_, err := probe("/Users/someone/Documents", func() (int, error) {
		<-slow
		return 0, nil
	})
	if err == nil {
		t.Fatal("a filesystem call that never returns must not be waited on forever")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("probe waited %s; the whole point is a bound", took)
	}
	// The message is the feature: it has to name the folder and the fix.
	for _, want := range []string{"Documents", "System Settings", "Files and Folders", "BearDrive"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("blocked-folder message %q is missing %q", err, want)
		}
	}
}

// TestDesktopInspectProtectedFolderWarns pins the warning that stops a user
// discovering, a day later, that every arriving file costs a permission
// prompt: the sync daemon is detached (Setsid), so macOS sees a helper binary
// rather than the app, and a folder inside Desktop/Documents/Downloads is
// gated for it. Legal, but worth saying out loud before the folder is picked.
func TestDesktopInspectProtectedFolderWarns(t *testing.T) {
	// A hermetic home, and the folders really created. protectedRoots() reads
	// $HOME, and store.UnderRoot answers false for a ROOT that does not exist
	// (it EvalSymlinks the root first) — so on any machine whose home has no
	// Desktop/Documents/Downloads, every case below silently measured "no
	// warning" against "no warning" and passed for the wrong reason. That is
	// every CI runner, which is where it finally failed.
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, dir := range []string{"Desktop", "Documents", "Downloads", "work"} {
		if err := os.MkdirAll(filepath.Join(home, dir, "acme-app", "team"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"Desktop", "Documents", "Downloads"} {
		got := protectedWarning(filepath.Join(home, dir, "acme-app", "team"))
		if got == "" {
			t.Fatalf("a mount inside ~/%s must warn", dir)
		}
		for _, want := range []string{dir, "Full Disk Access", "each time a file arrives"} {
			if !strings.Contains(got, want) {
				t.Fatalf("~/%s warning %q is missing %q", dir, got, want)
			}
		}
	}
	// An ordinary work folder says nothing at all.
	if got := protectedWarning(filepath.Join(home, "work", "acme-app", "team")); got != "" {
		t.Fatalf("~/work must not warn, got %q", got)
	}
}

// TestDesktopInitFailureUnroots: a connect that fails must hand the user's
// folder back exactly as it was — including its root-ness.
//
// The connect flow is the only thing that designates a workspace root, and
// nothing un-designates one: no `bdrive workspace` command exists, and
// `bdrive init` refuses a root outright. So a failed connect that left the
// manifest behind would silently convert the folder the user pointed at, with
// a screen saying the connect did not work.
//
// The failure is injected after the root is designated: a FILE sits where the
// wiki template needs the `sources/` directory, so the seed step fails.
func TestDesktopInitFailureUnroots(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)

	target := filepath.Join(root, "team")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "sources"), []byte("in the way"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, body := postInit(t, ts, `{"root":"`+root+`","name":"team","hooks":false}`)
	if code != 200 {
		t.Fatalf("init: %d %s", code, body)
	}
	st := waitInit(t, ts)
	if st["phase"] != "error" {
		t.Fatalf("phase = %v, want the seed failure this test injects (%v)", st["phase"], st["error"])
	}
	// Pin WHICH failure: the point of this test is a failure that lands AFTER
	// the root is designated. A future change that fails earlier would still
	// reach phase=error and quietly stop testing anything.
	if msg, _ := st["error"].(string); !strings.Contains(msg, "template") {
		t.Fatalf("error = %q, want the template seed failure that lands after designation", msg)
	}

	if config.IsWorkspaceRoot(root) {
		t.Fatal("a FAILED connect left the user's folder converted into a workspace root")
	}
	// The manifest is gone. An empty .bdrive directory may remain, and that is
	// deliberate: removing it "only if now empty" also removed one the user
	// already had, and unlinked a symlink whatever it pointed at. Empty, it is
	// inert — neither a root nor a mount.
	if _, err := os.Stat(filepath.Join(root, config.ProjectDir, config.WorkspaceFile)); !os.IsNotExist(err) {
		t.Fatal("a failed connect left the manifest behind at the root")
	}
	if ents, err := os.ReadDir(filepath.Join(root, config.ProjectDir)); err == nil && len(ents) != 0 {
		t.Fatalf("a failed connect left %v in the root's %s", ents, config.ProjectDir)
	}

	// And the refusal it would have caused is gone with it: the folder is an
	// ordinary folder again.
	if _, ok, err := config.LoadProject(root); err != nil || ok {
		t.Fatalf("LoadProject at the root = ok:%v %v, want an ordinary folder", ok, err)
	}
}

// TestDesktopInitFailureKeepsAPreExistingRoot: the mirror image — when the
// folder was ALREADY a workspace root, a failed connect must not delete the
// manifest it did not create.
//
// The manifest is left exactly as it was, not edited: designation is a no-op
// at an existing root, so the failed project was never listed and there is
// nothing to drop. (An earlier version of this comment and of undo's claimed
// the entry was dropped; nothing produced that, and the assertion below passed
// vacuously.) The new project appears when a daemon start next re-indexes.
func TestDesktopInitFailureKeepsAPreExistingRoot(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)

	// A root the user already had, with a project already in it.
	existing := filepath.Join(root, "notes")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := config.SaveProject(existing, config.Project{ID: "m-existing1", Volume: "notes"}); err != nil {
		t.Fatal(err)
	}
	if err := config.InitWorkspace(root); err != nil {
		t.Fatal(err)
	}

	target := filepath.Join(root, "team")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "sources"), []byte("in the way"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, body := postInit(t, ts, `{"root":"`+root+`","name":"team","hooks":false}`)
	if code != 200 {
		t.Fatalf("init: %d %s", code, body)
	}
	st := waitInit(t, ts)
	if st["phase"] != "error" {
		t.Fatalf("phase = %v, want the injected failure (%v)", st["phase"], st["error"])
	}
	if msg, _ := st["error"].(string); !strings.Contains(msg, "template") {
		t.Fatalf("error = %q, want the template seed failure that lands after designation", msg)
	}

	if !config.IsWorkspaceRoot(root) {
		t.Fatal("a failed connect deleted a workspace root it did not create")
	}
	w, ok, err := config.LoadWorkspace(root)
	if err != nil || !ok {
		t.Fatalf("LoadWorkspace: %v (ok=%v)", err, ok)
	}
	if len(w.Projects) != 1 || w.Projects[0].Path != "notes" {
		t.Fatalf("manifest = %+v, want the pre-existing entry, untouched", w.Projects)
	}
	// The failed project was never added, so nothing had to be removed — the
	// assertion above is about the manifest surviving, not about an edit.
	//
	// <root>/team itself stays, and should: this test created it beforehand to
	// plant the failure, and undo only removes a folder the run made itself
	// ("A folder the user already had keeps its contents").
	if _, err := os.Stat(filepath.Join(root, "team")); err != nil {
		t.Fatalf("undo removed a folder it did not create: %v", err)
	}
}

// TestDesktopInitLazy pins task e5: the Mac connect flow turns lazy mode on
// for a NEW mount unless the user unticks it, and a folder that already
// carries a project config keeps its own mode. (`bdrive init` staying eager
// is pinned in cli_lazy_e2e_test.)
func TestDesktopInitLazy(t *testing.T) {
	connect := func(t *testing.T, root, body string) config.Project {
		t.Helper()
		hub := onboardHub(t, map[string]string{}, nil)
		ts, envRoot := onboardEnv(t, hub.URL)
		if root == "" {
			root = envRoot
		}
		body = strings.Replace(body, "ROOT", root, 1)
		if code, out := postInit(t, ts, body); code != 200 {
			t.Fatalf("init: %d %s", code, out)
		}
		if st := waitInit(t, ts); st["phase"] != "done" {
			t.Fatalf("phase = %v (%v)", st["phase"], st["error"])
		}
		p, ok, err := config.LoadProject(filepath.Join(root, "team"))
		if err != nil || !ok {
			t.Fatalf("no project config: ok=%v %v", ok, err)
		}
		return p
	}

	t.Run("new mount defaults to lazy", func(t *testing.T) {
		if p := connect(t, "", `{"root":"ROOT","name":"team","hooks":false}`); !p.Lazy.Enabled {
			t.Fatalf("a new mount from the Mac app must be lazy: %+v", p.Lazy)
		}
	})
	t.Run("unticked stays eager", func(t *testing.T) {
		if p := connect(t, "", `{"root":"ROOT","name":"team","hooks":false,"lazy":false}`); p.Lazy.Enabled {
			t.Fatalf("lazy:false must connect eager: %+v", p.Lazy)
		}
	})
	t.Run("existing config keeps its mode", func(t *testing.T) {
		// A folder that already has files and a project config (a mount
		// forgotten on this Mac, or a reconnect): its eager mode and its
		// lazy settings survive the connect, and its files stay.
		root := t.TempDir()
		target := filepath.Join(root, "team")
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "notes.md"), []byte("mine\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := config.SaveProject(target, config.Project{
			ID: "m-old00001", Volume: "team", Remote: "https://old.example/p/x",
			Lazy: config.Lazy{Threshold: 4096, Pinned: []string{"docs"}},
		}); err != nil {
			t.Fatal(err)
		}
		p := connect(t, root, `{"root":"ROOT","name":"team","hooks":false}`)
		if p.Lazy.Enabled || p.Lazy.Threshold != 4096 || len(p.Lazy.Pinned) != 1 {
			t.Fatalf("reconnecting flipped the existing mode: %+v", p.Lazy)
		}
		if b, err := os.ReadFile(filepath.Join(target, "notes.md")); err != nil || string(b) != "mine\n" {
			t.Fatalf("the folder's own file changed: %q %v", b, err)
		}
	})
}

// TestDesktopInitShowsProjectWithoutRestart pins the sidecar half of item 11:
// the SAME running sidecar that answered "no projects" before the connect
// lists the new lazy mount — and its seeded tree — right after, with no
// relaunch. (The frontend half, refetching its cached list before Done, is
// desktop-onboarding.spec.ts.)
func TestDesktopInitShowsProjectWithoutRestart(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)
	get := func(path string) string {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 {
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
		}
		return string(b)
	}
	const id = "11111111-2222-4333-8444-55555555aaaa"
	if body := get("/api/projects"); strings.Contains(body, id) {
		t.Fatalf("project listed before the connect: %s", body)
	}
	if code, out := postInit(t, ts, `{"root":"`+root+`","name":"team","hooks":false}`); code != 200 {
		t.Fatalf("init: %d %s", code, out)
	}
	if st := waitInit(t, ts); st["phase"] != "done" {
		t.Fatalf("phase = %v (%v)", st["phase"], st["error"])
	}
	if body := get("/api/projects"); !strings.Contains(body, id) || !strings.Contains(body, `"team"`) {
		t.Fatalf("new project missing after connect: %s", body)
	}
	if body := get("/api/p/" + id + "/dir"); !strings.Contains(body, "index.md") {
		t.Fatalf("new project's tree missing the seeded template: %s", body)
	}
}
