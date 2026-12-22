package syncer

import (
	"context"
	"errors"
	"testing"

	"github.com/runbear-io/beardrive/internal/config"
)

// An edit made while signed out must not be journaled: the op would name no
// account, the hub refuses any journal holding one, and a journal is pushed
// whole — so the device would never push again. It must instead be journaled
// by the first cycle after sign-in, stamped with the account, and reach peers.
func TestSignedOutEditWaitsForSignIn(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "")
	const hub = "https://hub.test"
	be := sharedRemote(t)
	a, b := newDevice(t, "a", be), newDevice(t, "b", be)
	if _, err := config.SaveProject(a.Folder, config.Project{ID: "m-signout1", Volume: "v", Remote: hub + "/p/proj1"}); err != nil {
		t.Fatal(err)
	}
	signIn := func() {
		s := config.Settings{Server: hub, Token: "tok", Email: "a@x.io", Name: "A"}
		if err := config.SaveSettings(s); err != nil {
			t.Fatal(err)
		}
		a.Account = s
	}
	signIn()
	write(t, a.Folder, "notes.md", "v1")
	cycle(t, a)

	// Sign out (logout keeps the server, drops token and account), then edit.
	out := config.Settings{Server: hub, SignedOut: true}
	if err := config.SaveSettings(out); err != nil {
		t.Fatal(err)
	}
	a.Account = out
	write(t, a.Folder, "notes.md", "v2 while signed out")
	res, err := a.Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.Offline || !errors.Is(res.OfflineErr, ErrSignedOut) || res.LocalOps != 0 {
		t.Fatalf("signed-out cycle: offline=%v err=%v localOps=%d, want offline ErrSignedOut and no ops",
			res.Offline, res.OfflineErr, res.LocalOps)
	}
	ops, err := a.Store.OwnOpsFrom("a", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		if op.User == "" {
			t.Fatalf("journal holds an op naming no account: %+v", op)
		}
	}

	signIn()
	if res := cycle(t, a); res.LocalOps == 0 {
		t.Fatal("the signed-out edit was not journaled after sign-in")
	}
	cycle(t, b)
	if got := read(t, b.Folder, "notes.md"); got != "v2 while signed out" {
		t.Fatalf("peer has %q, want the signed-out edit", got)
	}
}

// A hub that needs no sign-in never gives the device a token: its folders
// must keep syncing, so the signed-out gate keys on `bdrive logout`, not on
// the missing credential alone.
func TestNoAuthHubStillCommitsWithoutAToken(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "")
	const hub = "https://open-hub.test"
	a := newDevice(t, "a", sharedRemote(t))
	if _, err := config.SaveProject(a.Folder, config.Project{ID: "m-noauth01", Volume: "v", Remote: hub + "/p/proj1"}); err != nil {
		t.Fatal(err)
	}
	a.Account = config.Settings{Server: hub}
	if err := config.SaveSettings(a.Account); err != nil {
		t.Fatal(err)
	}
	write(t, a.Folder, "notes.md", "v1")
	if res := cycle(t, a); res.LocalOps == 0 {
		t.Fatal("a no-auth hub's folder journaled nothing")
	}
}

// The gate decides from the session's Account snapshot alone. A login landing
// between the caller's settings read and this cycle must wait a tick: reading
// the credential from disk here would let a SignedOut snapshot (User "")
// commit an op the hub then refuses forever.
func TestSignedOutSnapshotCommitsNothingEvenIfLoginLanded(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "")
	const hub = "https://hub.test"
	a := newDevice(t, "a", sharedRemote(t))
	if _, err := config.SaveProject(a.Folder, config.Project{ID: "m-signout2", Volume: "v", Remote: hub + "/p/proj1"}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveSettings(config.Settings{Server: hub, Token: "tok", Email: "a@x.io"}); err != nil {
		t.Fatal(err)
	}
	a.Account = config.Settings{Server: hub, SignedOut: true}
	write(t, a.Folder, "notes.md", "edit")
	res, err := a.Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.LocalOps != 0 || !errors.Is(res.OfflineErr, ErrSignedOut) {
		t.Fatalf("signed-out snapshot committed %d ops (err=%v); want none and ErrSignedOut", res.LocalOps, res.OfflineErr)
	}
}
