package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runbear-io/beardrive/internal/agenthooks"
	"github.com/runbear-io/beardrive/internal/config"
)

// fakeAppBinary stands in for BearDrive.app/Contents/MacOS/bdrive: a script
// that records its arguments, reported as the running executable, with bdrive
// NOT on PATH — the Mac app's real situation.
func fakeAppBinary(t *testing.T) (ranLog string) {
	t.Helper()
	dir := t.TempDir()
	ranLog = filepath.Join(t.TempDir(), "ran")
	bin := filepath.Join(dir, "bdrive")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" >> '"+ranLog+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	old := agenthooks.Executable
	agenthooks.Executable = func() (string, error) { return bin, nil }
	t.Cleanup(func() { agenthooks.Executable = old })
	return ranLog
}

// claudePullHook returns the UserPromptSubmit command in ~/.claude/settings.json.
func claudePullHook(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".claude", "settings.json"))
	if err != nil {
		t.Fatalf("no Claude settings written: %v", err)
	}
	var cfg struct {
		Hooks map[string][]struct {
			Hooks []struct{ Command string }
		}
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	for _, g := range cfg.Hooks["UserPromptSubmit"] {
		for _, h := range g.Hooks {
			if strings.Contains(h.Command, "bdrive sync") {
				return h.Command
			}
		}
	}
	t.Fatalf("no BearDrive hook in %s", data)
	return ""
}

func desktopPostJSON(t *testing.T, url string) int {
	t.Helper()
	req, _ := http.NewRequest("POST", url, strings.NewReader("{}"))
	req.Header.Set("X-Bdrive-Desktop", "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

// TestDesktopHooksAgentInstalledLater is Snow's MacBook: the app connected a
// folder before Claude Code existed on the machine, so nothing was detected
// and no hook was written. The next launch must find Claude and register the
// hook, and that hook must reach the app's bdrive with bdrive not on PATH.
func TestDesktopHooksAgentInstalledLater(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)
	ranLog := fakeAppBinary(t)

	if code, body := postInit(t, ts, `{"root":"`+root+`","name":"team"}`); code != 200 {
		t.Fatalf("init: %d %s", code, body)
	}
	if st := waitInit(t, ts); st["phase"] != "done" {
		t.Fatalf("connect: %v", st)
	}
	home := os.Getenv("HOME")
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatal("no Claude on the machine yet, so no hook should exist")
	}

	// Claude Code gets installed; the app is relaunched.
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	refreshDesktopAgentHooks()
	hook := claudePullHook(t)

	// Run the hook the way Claude Code does, in the mount, with a PATH that
	// has no bdrive on it.
	cmd := exec.Command("sh", "-c", hook)
	cmd.Env = append(os.Environ(), "PATH=/usr/bin:/bin", "CLAUDE_PROJECT_DIR="+filepath.Join(root, "team"))
	cmd.Stdin = strings.NewReader(`{"session_id":"s1"}`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hook: %v %s", err, out)
	}
	ran, _ := os.ReadFile(ranLog)
	if !strings.Contains(string(ran), "sync . --hook claude-code") {
		t.Fatalf("the hook never reached the app's bdrive; ran: %q\nhook: %s", ran, hook)
	}

	// Outside any BearDrive folder the hook is still a silent no-op.
	os.Remove(ranLog)
	cmd = exec.Command("sh", "-c", hook)
	cmd.Env = append(os.Environ(), "PATH=/usr/bin:/bin", "CLAUDE_PROJECT_DIR="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil || len(out) != 0 {
		t.Fatalf("outside a mount: %v %q", err, out)
	}
	if _, err := os.Stat(ranLog); !os.IsNotExist(err) {
		t.Fatal("the hook ran bdrive outside a BearDrive folder")
	}
}

// TestDesktopHooksToggleOff: the user turned the Claude integration off, so a
// relaunch writes nothing and the app offers "Connect Claude" instead; taking
// the offer registers the hook and the offer goes away.
func TestDesktopHooksToggleOff(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)
	fakeAppBinary(t)
	home := os.Getenv("HOME")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}

	if code, body := postInit(t, ts, `{"root":"`+root+`","name":"team","hooks":false}`); code != 200 {
		t.Fatalf("init: %d %s", code, body)
	}
	if st := waitInit(t, ts); st["phase"] != "done" {
		t.Fatalf("connect: %v", st)
	}
	refreshDesktopAgentHooks()
	if _, err := os.Stat(filepath.Join(home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatal("integration is off: a relaunch must not write hooks")
	}
	session := func() map[string]any {
		resp, err := http.Get(ts.URL + "/api/desktop/session")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out map[string]any
		json.NewDecoder(resp.Body).Decode(&out)
		return out
	}
	if session()["offer_claude"] != true {
		t.Fatalf("session must offer Connect Claude: %v", session())
	}

	if code := desktopPostJSON(t, ts.URL+"/api/desktop/hooks"); code != 200 {
		t.Fatalf("connect claude: %d", code)
	}
	claudePullHook(t)
	if session()["offer_claude"] == true {
		t.Fatal("offer must go away once Claude is connected")
	}
}

// TestHooksOffFlagScope: the off flag is one global choice, so installing
// hooks for ONE agent must not clear it (the next app launch would re-add
// Claude the user turned off); a full install and a CLI `bdrive init` clear
// it, so the app picks up agents installed later; and a flag that could not
// be saved is an error, never dropped.
func TestHooksOffFlagScope(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("BDRIVE_HOME", t.TempDir())
	run := func(args ...string) error {
		c := hooksCmd()
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		c.SilenceUsage, c.SilenceErrors = true, true
		c.SetArgs(args)
		var err error
		secloginCapture(t, func() { err = c.Execute() })
		return err
	}
	if err := config.SetAgentHooksOff(true); err != nil {
		t.Fatal(err)
	}
	if err := run("install", "--agent", "codex", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !config.AgentHooksOff() {
		t.Fatal("hooks install --agent codex cleared the off choice for every agent")
	}
	secloginCapture(t, func() { installAgentHooks(t.TempDir()) })
	if config.AgentHooksOff() {
		t.Fatal("bdrive init installed hooks but left them off for the app")
	}

	blocker := filepath.Join(t.TempDir(), "file")
	os.WriteFile(blocker, nil, 0o644)
	t.Setenv("BDRIVE_HOME", filepath.Join(blocker, "sub"))
	if err := run("uninstall"); err == nil {
		t.Fatal("uninstall could not save the off choice and said nothing")
	}
}

// TestDesktopHooksDetectHomeOnly: a synced repo's .claude/ is not Claude Code
// being installed, so a launch on a Mac without Claude writes no settings.
func TestDesktopHooksDetectHomeOnly(t *testing.T) {
	hub := onboardHub(t, map[string]string{}, nil)
	ts, root := onboardEnv(t, hub.URL)
	fakeAppBinary(t)
	if code, body := postInit(t, ts, `{"root":"`+root+`","name":"team"}`); code != 200 {
		t.Fatalf("init: %d %s", code, body)
	}
	if st := waitInit(t, ts); st["phase"] != "done" {
		t.Fatalf("connect: %v", st)
	}
	if err := os.MkdirAll(filepath.Join(root, "team", ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	refreshDesktopAgentHooks()
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatal("a project's .claude/ made the launch register Claude on a Mac without it")
	}
}
