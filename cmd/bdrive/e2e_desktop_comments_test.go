package main

// E2E harness for desktop-comments.spec.ts: the sidecar on :8998 in front of
// a REAL webapp.Server hub on :8999 (real BuiltinAuth, OrgDB, ProjectDB,
// comment storage), because comments live only on the hub and a fake would
// prove nothing about the wire. Gated like the other desktop harnesses
// (BDRIVE_E2E_DESKTOP=1); Playwright starts it via its webServer config.
// Ports sit outside the reserved 8993-8996 block.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/webapp"
)

const (
	e2eCommentsApp = "127.0.0.1:8998"
	e2eCommentsHub = "127.0.0.1:8999"
	// The spec reads comments straight off the hub with this token.
	e2eCommentsToken = "tok-e2e-comments"
)

func TestE2EDesktopComments(t *testing.T) {
	if os.Getenv("BDRIVE_E2E_DESKTOP") == "" {
		t.Skip("frontend e2e desktop harness; set BDRIVE_E2E_DESKTOP=1 to run")
	}
	appLn, err := net.Listen("tcp", e2eCommentsApp)
	if err != nil {
		t.Fatalf("cannot bind %s: %v", e2eCommentsApp, err)
	}
	defer appLn.Close()
	hubLn, err := net.Listen("tcp", e2eCommentsHub)
	if err != nil {
		t.Fatalf("cannot bind %s: %v", e2eCommentsHub, err)
	}
	defer hubLn.Close()

	root := filepath.Join(os.TempDir(), "bdrive-e2e-desktop-comments")
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	hubHome := filepath.Join(root, "hub")
	os.MkdirAll(hubHome, 0o755)
	openFile = func(string) error { return nil }
	revealFile = func(string) error { return nil }

	const member, filePath = "bob@x.io", "notes/plan.md"
	sum := sha256.Sum256([]byte(e2eCommentsToken))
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

	// One file, journaled on the hub and in the Mac's volume store alike.
	body := []byte("# Plan\n\nShip the comments panel.\n")
	bs := sha256.Sum256(body)
	blob := hex.EncodeToString(bs[:])
	op := journal.Op{Seq: 1, Lamport: 1, Time: now, Device: "seed", Kind: journal.KindPut,
		Path: filePath, Blob: blob, Size: int64(len(body)), User: member}
	hubStore := filepath.Join(hubHome, "storage")
	os.MkdirAll(filepath.Join(hubStore, p.ID, "journal"), 0o755)
	os.MkdirAll(filepath.Join(hubStore, p.ID, "blobs"), 0o755)
	os.WriteFile(filepath.Join(hubStore, p.ID, "blobs", blob), body, 0o644)
	line, err := journal.Marshal([]journal.Op{op})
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
		Dir:    webapp.LocalDirectory{OrgDB: orgs},
		Device: webapp.Identity{ID: "hub", Name: "hub"},
	}
	go http.Serve(hubLn, hubSrv.Handler())

	t.Setenv("BDRIVE_HOME", filepath.Join(root, "mac"))
	hubURL := "http://" + e2eCommentsHub
	const mountID = "m-e2e-comments"
	folder := filepath.Join(root, "folder")
	os.MkdirAll(filepath.Join(folder, "notes"), 0o755)
	os.WriteFile(filepath.Join(folder, filePath), body, 0o644)
	remoteURL := hubURL + "/p/" + p.ID
	if _, err := config.SaveProject(folder, config.Project{ID: mountID, Remote: remoteURL}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{mountID: {Path: folder, Remote: remoteURL}}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hubURL, Token: e2eCommentsToken, Email: member, Name: "Bob"}); err != nil {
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
	if _, _, err := st.PutBlobBytes(body); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("seed", []journal.Op{op}); err != nil {
		t.Fatal(err)
	}
	t.Logf("desktop comments harness: app http://%s, hub %s, project %s", e2eCommentsApp, hubURL, p.ID)
	if err := http.Serve(appLn, desktopHandler()); err != nil {
		t.Logf("serve: %v", err)
	}
}
