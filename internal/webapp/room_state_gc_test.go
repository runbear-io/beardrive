package webapp

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/runbear-io/beardrive/internal/remote"
)

func TestRoomStateCollection(t *testing.T) {
	s, _, p := newHubPair(t)
	// The test pair wraps its filesystem with a lease emulator. The
	// collector runs against the underlying hub root, like bdrive serve.
	s.Root = s.Root.(*casBackend).Backend
	ctx := context.Background()
	stage := func(data []byte) string {
		t.Helper()
		ref, e := s.stageRoomState(ctx, p.ID, data)
		if e != nil {
			t.Fatal(e)
		}
		return ref
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := s.Ops.w.Exec(q, args...); e != nil {
			t.Fatal(e)
		}
	}
	sweep := func() {
		t.Helper()
		if e := s.sweepRoomStates(ctx); e != nil {
			t.Fatal(e)
		}
	}
	verify := func(ref string, want []byte) {
		t.Helper()
		got, err := s.loadRoomState(ctx, p.ID, ref)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("protected room state lost: %v", err)
		}
	}
	parts := bytes.Repeat([]byte{1}, maxHistoryBytes+1)
	orphan := stage(parts)
	s.Collab.HistoryReadLimit = maxHistoryBytes
	if _, err := s.loadRoomState(ctx, p.ID, orphan); err == nil {
		t.Fatal("reconstructed a history past the configured memory limit")
	}
	s.Collab.HistoryReadLimit = len(parts)
	verify(orphan, parts)
	protected := stage([]byte("bound"))
	exec(`INSERT INTO ydoc_states(project,path,win,sha,digest) VALUES(?,?,?,?,?)`, p.ID, "a", "1", "sha", protected)
	sweep()
	verify(orphan, parts)
	exec(`UPDATE ydoc_pending SET expires=1`)
	fresh := stage([]byte("active"))
	sweep()
	verify(fresh, []byte("active"))
	verify(protected, []byte("bound"))
	obj, err := parseRoomObject(orphan)
	if err != nil {
		t.Fatal(err)
	}
	for i := range obj.parts() {
		if exists, err := s.Root.Exists(ctx, p.ID+"/"+obj.key(i)); err != nil || exists {
			t.Fatalf("unreferenced part %d still present: %v", i, err)
		}
	}
	// A previous collector may have crashed between two part removals.
	exec(`UPDATE ydoc_pending SET expires=0 WHERE digest=?`, fresh)
	if _, err := s.stageRoomState(ctx, p.ID, []byte("active")); err == nil {
		t.Fatal("reused a state while its parts were being deleted")
	}
	sweep()
	stage([]byte("active"))
	verify(fresh, []byte("active"))
	// Two writers can stage the same state. Renewing the pin after the
	// collector's SELECT invalidates the stale candidate.
	exec(`UPDATE ydoc_pending SET expires=1 WHERE digest=?`, fresh)
	stage([]byte("active"))
	if err := s.cleanRoomStage(ctx, p.ID, fresh); err != nil {
		t.Fatal(err)
	}
	verify(fresh, []byte("active"))
}

func TestRoomStateCollectorResumesAtFailedPart(t *testing.T) {
	s, _, p := newHubPair(t)
	root := t.TempDir()
	be, err := remote.Open(context.Background(), "file://"+root)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	s.Root = be
	ctx := context.Background()
	ref := roomStateHash([]byte("orphan")) + ":8388609"
	obj, err := parseRoomObject(ref)
	if err != nil {
		t.Fatal(err)
	}
	stagePending(t, s.Ops, p.ID, ref, deadStage)
	part := func(i int) string { return filepath.Join(root, p.ID, obj.key(i)) }
	// The first delete succeeds, but the second encounters a storage error.
	if err := os.MkdirAll(part(1), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part(0), []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.sweepRoomStates(ctx); err == nil {
		t.Fatal("expected part 1 failure")
	}
	if err := s.Ops.pinRoomState(ctx, p.ID, ref); err == nil {
		t.Fatal("restaged during collection")
	}
	// Refuse any attempt to delete the already completed part.
	if err := os.Rename(part(1), part(0)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part(1), []byte("last"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.sweepRoomStates(ctx); err != nil {
		t.Fatalf("collector restarted at part 0: %v", err)
	}
	if _, err := os.Stat(part(1)); !os.IsNotExist(err) {
		t.Fatalf("part 1 still present: %v", err)
	}
	if err := s.Ops.pinRoomState(ctx, p.ID, ref); err != nil {
		t.Fatalf("restaging remained blocked: %v", err)
	}
}

func TestRoomStateRefBounds(t *testing.T) {
	sha := roomStateHash([]byte("state"))
	for _, ref := range []string{"", "../" + sha, sha + ":-1", sha + ":00000001", sha + ":1", sha + ":8388608", sha + ":99999999999999999999999"} {
		if _, err := parseRoomObject(ref); err == nil {
			t.Errorf("accepted invalid reference %q", ref)
		}
	}
	if obj, err := parseRoomObject(sha + ":67108864"); err != nil || obj.parts() != 8 {
		t.Fatalf("invalid upper bound %v: %v", obj, err)
	}
}
