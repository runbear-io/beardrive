package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
)

// UX round 3: with the hub hung (it accepts the connection and never
// answers), the app's footer kept a green "synced" — nothing on this Mac knew.
// The tray status now reports, per mount, a hub that stopped answering.
func TestDesktopStatusReportsUnreachableHub(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer hung.Close()
	defer close(release)
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	}))
	defer healthy.Close()

	const hungHub, okHub = "0b5e8a1f-2c3d-4e5f-8a9b-0c1d2e3f4a51", "0b5e8a1f-2c3d-4e5f-8a9b-0c1d2e3f4a52"
	mounts := map[string]config.MountInfo{}
	for id, remote := range map[string]string{
		"m-aaaa0001": hung.URL + "/p/" + hungHub,
		"m-aaaa0002": healthy.URL + "/p/" + okHub,
	} {
		folder := t.TempDir()
		if _, err := config.SaveProject(folder, config.Project{ID: id, Remote: remote}); err != nil {
			t.Fatal(err)
		}
		mounts[id] = config.MountInfo{Path: folder, Remote: remote}
	}
	if err := config.SaveMounts(mounts); err != nil {
		t.Fatal(err)
	}

	unreachable := func() map[string]bool {
		rec := httptest.NewRecorder()
		start := time.Now()
		desktopStatus(rec, httptest.NewRequest("GET", "/api/desktop/status", nil))
		if d := time.Since(start); d > time.Second {
			t.Fatalf("status took %v: it must never wait on the hub", d)
		}
		var out struct {
			Mounts []struct {
				Project     string `json:"project"`
				Unreachable bool   `json:"hub_unreachable"`
			} `json:"mounts"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, x := range out.Mounts {
			m[x.Project] = x.Unreachable
		}
		return m
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		m := unreachable()
		if m[hungHub] {
			if m[okHub] {
				t.Fatal("a hub that answers was reported unreachable")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("a hung hub was never reported unreachable: %v", m)
		}
		time.Sleep(200 * time.Millisecond)
	}
}
