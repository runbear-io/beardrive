package webapp

import (
	"encoding/json"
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
	// And across a restart.
	again, _ := OpenDeviceRegistry(devPath)
	if !again.HasApp("a@x.io") {
		t.Fatal("app flag lost across reload")
	}
}
