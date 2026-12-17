package syncer

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/store"
)

// bdrive gc: the dry run deletes nothing, the prune keeps unpushed content,
// unpushed path history, and young blobs while reclaiming pushed history and
// already-materialized blobs (Worktree-as-Store), and a removed version
// restores by fetching it back from the hub.
func TestGCKeepRulesAndRestoreFromHub(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	for _, v := range []string{"v1", "v2 longer", "v3 longest"} {
		write(t, a.Folder, "f.txt", v)
		cycle(t, a)
		time.Sleep(10 * time.Millisecond)
	}
	write(t, a.Folder, "g.txt", "g1")
	cycle(t, a)
	for _, pushed := range []string{"v1", "v2 longer", "v3 longest", "g1"} {
		if a.Store.HasBlob(sha(pushed)) {
			t.Fatalf("pushed/materialized blob %q unexpectedly kept in .bdrive/blobs", pushed)
		}
	}

	// An offline edit: committed locally, never pushed.
	a.Backend = nil
	write(t, a.Folder, "g.txt", "g2 offline")
	if _, err := a.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	a.Backend = be

	for _, c := range []string{"v1", "v2 longer", "v3 longest", "g1"} {
		if _, _, err := a.Store.PutBlobBytes([]byte(c)); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	for _, c := range []string{"v1", "v3 longest", "g1", "g2 offline"} {
		if err := os.Chtimes(a.Store.BlobPath(sha(c)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	// v2's blob stays young: pinned by minAge.

	policies := []store.MountPolicy{{MountID: a.mountID()}}
	n, freed, err := a.Store.PruneBlobsWithPolicy("deva", policies, nil, time.Minute, true)
	if err != nil {
		t.Fatal(err)
	}
	wantFreed := int64(len("v1") + len("v3 longest"))
	if n != 2 || freed != wantFreed || !a.Store.HasBlob(sha("v1")) || !a.Store.HasBlob(sha("v3 longest")) {
		t.Fatalf("dry run = %d blobs / %d bytes (want 2 / %d), v1=%v v3=%v",
			n, freed, wantFreed, a.Store.HasBlob(sha("v1")), a.Store.HasBlob(sha("v3 longest")))
	}

	if n, freed, err = a.Store.PruneBlobsWithPolicy("deva", policies, nil, time.Minute, false); err != nil || n != 2 || freed != wantFreed {
		t.Fatalf("prune removed %d / %d bytes (err %v), want 2 / %d", n, freed, err, wantFreed)
	}
	for c, want := range map[string]bool{
		"v1":         false, // old, pushed, not current
		"v2 longer":  true,  // young
		"v3 longest": false, // old, already materialized in active mount worktree
		"g1":         true,  // history of a path with an unpushed edit
		"g2 offline": true,  // unpushed
	} {
		if got := a.Store.HasBlob(sha(c)); got != want {
			t.Errorf("blob %q present=%v, want %v", c, got, want)
		}
	}

	if err := a.Restore(context.Background(), "f.txt", sha("v1")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	if got := read(t, a.Folder, "f.txt"); got != "v1" {
		t.Fatalf("after restore f.txt = %q, want v1", got)
	}
}
