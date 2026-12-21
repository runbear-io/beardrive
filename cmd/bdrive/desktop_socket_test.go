package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/runbear-io/beardrive/internal/config"
)

// TestDesktopCollabSocketProxy: the Mac editor joins the hub's live room
// through the sidecar (v2 e4), so /ycollab must arrive at the hub as a real
// websocket carrying the device token — and only from the app's own page,
// since any site the user has open can reach loopback.
func TestDesktopCollabSocketProxy(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID = "m-50c4e7aa"
	const hubID = "5a0c4e7a-1b2c-4d3e-8f4a-5b6c7d8e9f01"

	var sawAuth, sawOrigin, sawPath string
	up := websocket.Upgrader{} // default: same-origin only, like ygo
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth, sawOrigin, sawPath = r.Header.Get("Authorization"), r.Header.Get("Origin"), r.URL.Path+"?"+r.URL.RawQuery
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			mt, b, err := c.ReadMessage()
			if err != nil {
				return
			}
			c.WriteMessage(mt, b)
		}
	}))
	defer hub.Close()

	folder := t.TempDir()
	remoteURL := hub.URL + "/p/" + hubID
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: remoteURL}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: remoteURL}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok123"}); err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(desktopHandler())
	defer app.Close()
	wsURL := "ws" + strings.TrimPrefix(app.URL, "http") + "/api/p/" + hubID + "/ycollab/notes%2Fa.md?path=notes%2Fa.md"

	// The app's own page: through to the hub, token on, Origin off.
	c, resp, err := websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {app.URL}})
	if err != nil {
		t.Fatalf("dial through sidecar: %v (resp %v)", err, resp)
	}
	if err := c.WriteMessage(websocket.BinaryMessage, []byte{0, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if _, b, err := c.ReadMessage(); err != nil || string(b) != "\x00\x01\x02" {
		t.Fatalf("echo = %q, %v", b, err)
	}
	c.Close()
	if sawAuth != "Bearer tok123" || sawOrigin != "" || !strings.HasPrefix(sawPath, "/api/p/"+hubID+"/ycollab") {
		t.Fatalf("hub saw auth=%q origin=%q path=%q", sawAuth, sawOrigin, sawPath)
	}

	// Another site's page: refused here, the hub never asked.
	sawAuth = ""
	_, resp, err = websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {"https://evil.example"}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden || sawAuth != "" {
		t.Fatalf("cross-origin socket: err=%v resp=%v hubAuth=%q", err, resp, sawAuth)
	}

	// The hub down: a plain refusal the editor reads as "unreachable".
	hub.Close()
	_, resp, err = websocket.DefaultDialer.Dial(wsURL, http.Header{"Origin": {app.URL}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("hub down: err=%v resp=%v", err, resp)
	}
}
