package webapp

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Sign out, edit, sync, sign back in, sync: the edit must reach the hub.
// Before the fix the signed-out cycle journaled an op naming no account, the
// hub's attribution check (opsNameTheirAuthor) refused the journal, and since a
// journal is pushed whole every later push was refused too — "N changes
// waiting" forever.
func TestCLISignedOutEditSyncsAfterSignIn(t *testing.T) {
	e := newCLIEnv(t)
	folder := filepath.Join(t.TempDir(), "proj")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(folder, "notes.md")
	if err := os.WriteFile(notes, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := e.run(folder, "init", "--name", "signout", "--yes"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	defer e.run(folder, "stop", "--all")
	id := projectIDByName(t, e.browser, e.hub.URL, "signout")

	if out, err := e.run(folder, "logout"); err != nil {
		t.Fatalf("logout: %v\n%s", err, out)
	}
	if err := os.WriteFile(notes, []byte("v2 edited while signed out\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	signedOut, _ := e.run(folder, "sync") // may fail: there is no credential
	time.Sleep(4 * time.Second)           // and let the daemon's scan tick see it too

	e.login()
	var last string
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		out, _ := e.run(folder, "sync")
		last = out
		if got := hubFile(t, e.browser, e.hub.URL, id, "notes.md"); got == "v2 edited while signed out\n" {
			return
		}
	}
	t.Fatalf("the signed-out edit never reached the hub after sign-in (hub has %q).\n"+
		"signed-out sync:\n%s\nlast signed-in sync:\n%s",
		hubFile(t, e.browser, e.hub.URL, id, "notes.md"), signedOut, last)
}

func hubFile(t *testing.T, browser *http.Client, hubURL, project, path string) string {
	t.Helper()
	resp, err := browser.Get(hubURL + "/api/p/" + project + "/file?path=" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// The fix keeps signed-out edits out of the journal; it must not loosen the
// hub. A push from a bound device is still refused when an op names another
// account, or names an author with no account behind it.
func TestStorePushStillRefusesOpsNotNamingTheDeviceAccount(t *testing.T) {
	h, _, c, p := permHub(t)
	dev := secfx11BoundDevice(t, h, p, c["bob"], "devbob02")
	for name, op := range map[string]map[string]any{
		"another account":    {"device": dev, "user": "alice@x.io", "user_name": "Alice"},
		"author, no account": {"device": dev, "author": "bob@laptop"},
	} {
		if rec := secfx4PushJournal(t, h, p.ID, dev, secfx11Op(op), c["bob"]); rec.Code != http.StatusForbidden {
			t.Errorf("%s: push answered %d %s, want 403", name, rec.Code, rec.Body)
		}
	}
	honest := secfx11Op(map[string]any{"device": dev, "user": "bob@x.io", "user_name": "Bob"})
	if rec := secfx4PushJournal(t, h, p.ID, dev, honest, c["bob"]); rec.Code != 200 {
		t.Fatalf("control: an op naming the device's own account: %d %s", rec.Code, rec.Body)
	}
}
