package main

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

// The app's sync footer must not say "synced" while this Mac holds changes
// the hub has not taken (offline, signed out, a failing push): the tray
// status reports each mount's count of this device's unpushed ops.
func TestDesktopStatusReportsPending(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const mountID, hubID = "m-5678abcd", "0b5e8a1f-2c3d-4e5f-8a9b-0c1d2e3f4a5c"
	remote := "https://hub.example/p/" + hubID
	folder := t.TempDir()
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: remote}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: remote}}); err != nil {
		t.Fatal(err)
	}
	dev, err := config.LoadDevice()
	if err != nil {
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
	defer st.Close()

	pending := func() int64 {
		t.Helper()
		rec := httptest.NewRecorder()
		desktopStatus(rec, httptest.NewRequest("GET", "/api/desktop/status", nil))
		var out struct {
			Mounts []struct {
				Project string `json:"project"`
				Pending int64  `json:"pending"`
			} `json:"mounts"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || len(out.Mounts) != 1 || out.Mounts[0].Project != hubID {
			t.Fatalf("status: %v %s", err, rec.Body)
		}
		return out.Mounts[0].Pending
	}
	if n := pending(); n != 0 {
		t.Fatalf("fresh mount pending = %d, want 0", n)
	}

	now := time.Now().UTC()
	if err := st.AppendOps(dev.ID, []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: dev.ID, Kind: journal.KindPut, Path: "a.md", Blob: "aa", Size: 1},
		{Seq: 2, Lamport: 2, Time: now, Device: dev.ID, Kind: journal.KindPut, Path: "b.md", Blob: "bb", Size: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if n := pending(); n != 2 {
		t.Fatalf("pending after two local edits = %d, want 2", n)
	}
	s, _ := st.LoadSync()
	s.PushedSeq = 2
	if err := st.SaveSync(s); err != nil {
		t.Fatal(err)
	}
	if n := pending(); n != 0 {
		t.Fatalf("pending after push = %d, want 0", n)
	}
}
