package webapp

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// The hub learns a signed-in account has the Mac app from the app's own
// sign-in (X-Bdrive-App), and keeps knowing it after the daemon's syncs,
// which don't say. /api/config tells only that
// account, so its browser knows a beardrive:// link has somewhere to go.
func TestConfigReportsDesktopAppSeen(t *testing.T) {
	srv, _, _ := authHub(t, true)
	devPath := filepath.Join(t.TempDir(), "devices.json")
	devs, err := OpenDeviceRegistry(devPath)
	if err != nil {
		t.Fatal(err)
	}
	srv.Devices = devs
	h := srv.Handler()
	alice := signupAndSession(t, h, "a@x.io", "Alice", "password1")
	bob := signupAndSession(t, h, "b@x.io", "Bob", "password1")
	seen := func(c *http.Cookie) bool {
		t.Helper()
		req := httptest.NewRequest("GET", "/api/config", nil)
		req.AddCookie(c)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		var out struct {
			DesktopApp bool `json:"desktopApp"`
		}
		json.Unmarshal(rec.Body.Bytes(), &out)
		return out.DesktopApp
	}
	if seen(alice) {
		t.Fatal("no app seen yet")
	}
	devs.Observe(DeviceInfo{ID: "dev1", Name: "mac", App: true, User: "a@x.io"})
	devs.Observe(DeviceInfo{ID: "dev1", Name: "mac", User: "a@x.io"}) // the daemon's sync
	if !seen(alice) || seen(bob) {
		t.Fatalf("alice %v bob %v, want true false", seen(alice), seen(bob))
	}
	// The flag comes from the app's sign-in header, nothing else.
	req := httptest.NewRequest("POST", "/api/auth/exchange", nil)
	req.Header.Set("X-Bdrive-Device", "dev2")
	if srv.deviceFromRequest(req, "b@x.io").App {
		t.Fatal("a CLI sign-in marked the app")
	}
	req.Header.Set("X-Bdrive-App", "desktop")
	if !srv.deviceFromRequest(req, "b@x.io").App {
		t.Fatal("the app's sign-in did not mark the app")
	}
	// Offboarding takes the flag with the devices.
	devs.Observe(DeviceInfo{ID: "dev3", Name: "mac", App: true, User: "c@x.io"})
	if !devs.HasApp("C@x.io") {
		t.Fatal("HasApp is case-sensitive on the email")
	}
	devs.Release("c@x.io")
	if devs.HasApp("c@x.io") {
		t.Fatal("released account still has the app")
	}
	// And across a restart.
	again, _ := OpenDeviceRegistry(devPath)
	if !again.HasApp("a@x.io") {
		t.Fatal("app flag lost across reload")
	}
}

type failingPutDevices struct{ DeviceRepo }

func (failingPutDevices) Put(DeviceInfo) error { return errors.New("disk full") }

// The set itself, read with no reload in between (a reload rebuilds it and
// would hide a wrong entry): a first sighting flags its account, never "",
// and a write that failed flags nobody.
func TestAppUsersSetOnFirstSightingOnly(t *testing.T) {
	devs, err := OpenDeviceRegistry(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	devs.Observe(DeviceInfo{ID: "dev1", Name: "mac", App: true, User: "a@x.io"})
	devs.mu.Lock()
	got := fmt.Sprint(devs.appUsers)
	devs.mu.Unlock()
	if got != "map[a@x.io:true]" {
		t.Fatalf("appUsers after a first sighting = %s", got)
	}

	failing, err := NewDeviceRegistry(failingPutDevices{newFileDeviceRepo(filepath.Join(t.TempDir(), "devices.json"))})
	if err != nil {
		t.Fatal(err)
	}
	failing.Observe(DeviceInfo{ID: "dev2", Name: "mac", App: true, User: "b@x.io"})
	failing.mu.Lock()
	got = fmt.Sprint(failing.appUsers)
	failing.mu.Unlock()
	if got != "map[]" {
		t.Fatalf("a failed write flagged %s", got)
	}
}
