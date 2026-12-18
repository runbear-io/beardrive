package webapp

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/runbear-io/beardrive/internal/journal"
)

// roomStatePut commits one hub-stamped put of sha at path, carrying pub as
// the snapshot publication when it is non-nil, and returns the commit error.
func roomStatePut(ctx context.Context, ops *OpStore, project, path, sha string, pub *roomPublication) error {
	if pub != nil {
		ctx = context.WithValue(ctx, snapshotPutStateKey{}, &snapshotPutState{publication: pub})
	}
	_, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:     project,
		StampDevice: Identity{ID: "hub01", Name: "Hub"},
		Ops:         []journal.Op{{Kind: journal.KindPut, Path: path, Blob: sha, Size: 1}},
	})
	return err
}

func liveWin(t *testing.T, ops *OpStore, project, path string) (FileInfo, string) {
	t.Helper()
	fi, ok, err := ops.LiveFile(context.Background(), project, path)
	if err != nil || !ok {
		t.Fatalf("LiveFile %s: ok=%v err=%v", path, ok, err)
	}
	return fi, fileWin(fi, path)
}

func pendingCount(t *testing.T, ops *OpStore, project, digest string) int {
	t.Helper()
	var n int
	if err := ops.r.QueryRow(ops.q(`SELECT COUNT(*) FROM ydoc_pending WHERE project = ? AND digest = ?`), project, digest).Scan(&n); err != nil {
		t.Fatalf("count pending: %v", err)
	}
	return n
}

// stagePending records digest as staged with the given expiry; liveStage is
// far in the future in any unit, deadStage in the past in any unit.
const (
	liveStage = int64(1) << 62
	deadStage = int64(1)
)

func stagePending(t *testing.T, ops *OpStore, project, digest string, expires int64) {
	t.Helper()
	if _, err := ops.w.Exec(ops.q(`INSERT INTO ydoc_pending (project, digest, expires) VALUES (?, ?, ?)`), project, digest, expires); err != nil {
		t.Fatalf("stage pending: %v", err)
	}
}

// The state a snapshot publishes is bound, in the commit's transaction, to
// exactly the version the commit wrote — the same win every reader derives
// from the live file — and the head moves to it.
func TestRoomStateSQLPublicationBindsCommittedVersion(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("pub")
		sha := testSHA("text")
		stagePending(t, ops, proj, "d1", liveStage)
		if err := roomStatePut(ctx, ops, proj, "a.md", sha, &roomPublication{project: proj, path: "a.md", sha: sha, digest: "d1"}); err != nil {
			t.Fatalf("publishing commit: %v", err)
		}
		_, win := liveWin(t, ops, proj, "a.md")
		if d, err := ops.roomStateDigest(ctx, proj, "a.md", sha, win); err != nil || d != "d1" {
			t.Fatalf("binding at live win = %q, %v; want d1", d, err)
		}
		if d, err := ops.roomStateDigest(ctx, proj, "a.md", sha, ""); err != nil || d != "d1" {
			t.Fatalf("newest binding of sha = %q, %v; want d1", d, err)
		}
		head, d, err := ops.roomHeadDigest(ctx, proj, "a.md")
		if err != nil || head.SHA != sha || head.Win != win || d != "d1" {
			t.Fatalf("head = %+v digest %q err %v; want %s@%s d1", head, d, err, sha, win)
		}
		if n := pendingCount(t, ops, proj, "d1"); n != 0 {
			t.Fatalf("stage of a bound digest still pending (%d)", n)
		}
	})
}

// A publication that does not describe the commit refuses the commit:
// nothing is written, so no state is ever attached to bytes it did not
// produce.
func TestRoomStateSQLPublicationMismatchRefusesCommit(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("pubbad")
		sha := testSHA("text")
		stagePending(t, ops, proj, "d", liveStage)
		stagePending(t, ops, proj, "expired", deadStage)
		for name, pub := range map[string]*roomPublication{
			"empty digest":  {project: proj, path: "a.md", sha: sha},
			"other project": {project: proj + "-x", path: "a.md", sha: sha, digest: "d"},
			"other path":    {project: proj, path: "b.md", sha: sha, digest: "d"},
			"other sha":     {project: proj, path: "a.md", sha: testSHA("else"), digest: "d"},
			"unstaged":      {project: proj, path: "a.md", sha: sha, digest: "unstaged"},
			"expired stage": {project: proj, path: "a.md", sha: sha, digest: "expired"},
		} {
			if err := roomStatePut(ctx, ops, proj, "a.md", sha, pub); err == nil {
				t.Fatalf("%s: commit accepted", name)
			}
		}
		if _, ok, err := ops.LiveFile(ctx, proj, "a.md"); err != nil || ok {
			t.Fatalf("refused commits left a live file: ok=%v err=%v", ok, err)
		}
		if head, d, err := ops.roomHeadDigest(ctx, proj, "a.md"); err != nil || head != (roomHeadRec{}) || d != "" {
			t.Fatalf("refused commits left head %+v digest %q err %v", head, d, err)
		}
	})
}

// Identical bytes at two paths, written with different histories, keep two
// bindings: a room seeded for one path never replays the other's state.
func TestRoomStateSQLIdenticalBytesAcrossPathsStaySeparate(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("same")
		sha := testSHA("same")
		for path, digest := range map[string]string{"one.md": "d-one", "two.md": "d-two"} {
			stagePending(t, ops, proj, digest, liveStage)
			if err := roomStatePut(ctx, ops, proj, path, sha, &roomPublication{project: proj, path: path, sha: sha, digest: digest}); err != nil {
				t.Fatalf("commit %s: %v", path, err)
			}
		}
		for path, want := range map[string]string{"one.md": "d-one", "two.md": "d-two"} {
			_, win := liveWin(t, ops, proj, path)
			if d, err := ops.roomStateDigest(ctx, proj, path, sha, win); err != nil || d != want {
				t.Fatalf("%s binding = %q, %v; want %s", path, d, err, want)
			}
		}
	})
}

// A claim binds only the version the fold currently resolves the path to;
// the first claim wins and every later one reads its digest back; only the
// winning stage is consumed.
func TestRoomStateSQLClaim(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("claim")
		v1, v2 := testSHA("v1"), testSHA("v2")
		if err := roomStatePut(ctx, ops, proj, "a.md", v1, nil); err != nil {
			t.Fatal(err)
		}
		_, win1 := liveWin(t, ops, proj, "a.md")
		if d, err := ops.roomStateDigest(ctx, proj, "a.md", v1, win1); err != nil || d != "" {
			t.Fatalf("unpublished version bound: %q, %v", d, err)
		}

		if _, err := ops.claimRoomState(ctx, proj, "a.md", v1, win1, "unstaged"); err == nil {
			t.Fatal("claim of a digest with no stage accepted")
		}
		stagePending(t, ops, proj, "expired", deadStage)
		if _, err := ops.claimRoomState(ctx, proj, "a.md", v1, win1, "expired"); err == nil {
			t.Fatal("claim of an expired stage accepted")
		}
		if d, _ := ops.roomStateDigest(ctx, proj, "a.md", v1, win1); d != "" {
			t.Fatalf("refused claims left a binding: %q", d)
		}
		stagePending(t, ops, proj, "first", liveStage)
		stagePending(t, ops, proj, "second", liveStage)
		if d, err := ops.claimRoomState(ctx, proj, "a.md", v1, win1, "first"); err != nil || d != "first" {
			t.Fatalf("first claim = %q, %v", d, err)
		}
		if d, err := ops.claimRoomState(ctx, proj, "a.md", v1, win1, "second"); err != nil || d != "first" {
			t.Fatalf("second claim = %q, %v; want the first digest", d, err)
		}
		if pendingCount(t, ops, proj, "first") != 0 || pendingCount(t, ops, proj, "second") != 1 {
			t.Fatal("only the winning claim's stage may be consumed")
		}
		if head, d, _ := ops.roomHeadDigest(ctx, proj, "a.md"); head.Win != win1 || d != "first" {
			t.Fatalf("head after claim = %+v %q", head, d)
		}

		if _, err := ops.claimRoomState(ctx, proj, "a.md", v1, win1, ""); err == nil {
			t.Fatal("claim without a digest accepted")
		}
		if _, err := ops.claimRoomState(ctx, proj, "a.md", v2, win1, "x"); !errors.Is(err, errRoomStateChanged) {
			t.Fatalf("claim of a blob the version did not write: %v", err)
		}

		if err := roomStatePut(ctx, ops, proj, "a.md", v2, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.claimRoomState(ctx, proj, "a.md", v1, win1, "late"); !errors.Is(err, errRoomStateChanged) {
			t.Fatalf("claim of a superseded version: %v", err)
		}
		_, win2 := liveWin(t, ops, proj, "a.md")
		stagePending(t, ops, proj, "v2", liveStage)
		if d, err := ops.claimRoomState(ctx, proj, "a.md", v2, win2, "v2"); err != nil || d != "v2" {
			t.Fatalf("claim of current version = %q, %v", d, err)
		}
		if head, _, _ := ops.roomHeadDigest(ctx, proj, "a.md"); head.SHA != v2 || head.Win != win2 {
			t.Fatalf("head did not advance: %+v", head)
		}
		if d, _ := ops.roomStateDigest(ctx, proj, "a.md", v1, win1); d != "first" {
			t.Fatalf("older binding lost: %q", d)
		}

		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: Identity{ID: "hub01"},
			Ops:         []journal.Op{{Kind: journal.KindDelete, Path: "a.md"}},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.claimRoomState(ctx, proj, "a.md", v2, win2, "gone"); !errors.Is(err, errRoomStateChanged) {
			t.Fatalf("claim of a removed file: %v", err)
		}
	})
}

// Concurrent claims of one version all return the single digest that won.
func TestRoomStateSQLClaimRace(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("race")
		sha := testSHA("v")
		if err := roomStatePut(ctx, ops, proj, "a.md", sha, nil); err != nil {
			t.Fatal(err)
		}
		_, win := liveWin(t, ops, proj, "a.md")
		got := make([]string, 8)
		for i := range got {
			stagePending(t, ops, proj, string(rune('a'+i)), liveStage)
		}
		var wg sync.WaitGroup
		for i := range got {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				d, err := ops.claimRoomState(ctx, proj, "a.md", sha, win, string(rune('a'+i)))
				if err != nil {
					t.Errorf("claim %d: %v", i, err)
				}
				got[i] = d
			}(i)
		}
		wg.Wait()
		for _, d := range got {
			if d != got[0] {
				t.Fatalf("claims disagree: %v", got)
			}
		}
		for i := range got {
			d := string(rune('a' + i))
			want := 1
			if d == got[0] {
				want = 0
			}
			if pendingCount(t, ops, proj, d) != want {
				t.Fatalf("stage %s: want %d pending", d, want)
			}
		}
	})
}

// A head an older hub wrote carries no win; the first bound version moves
// it, and a binding never moves a head backwards.
func TestRoomStateSQLLegacyHeadAdvances(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("legacy")
		old, cur := testSHA("old"), testSHA("cur")
		if _, err := ops.InsertYDocHeadIfAbsent(ctx, proj, "a.md", old, ""); err != nil {
			t.Fatal(err)
		}
		if head, d, err := ops.roomHeadDigest(ctx, proj, "a.md"); err != nil || head.SHA != old || d != "" {
			t.Fatalf("legacy head = %+v %q %v", head, d, err)
		}
		stagePending(t, ops, proj, "d", liveStage)
		if err := roomStatePut(ctx, ops, proj, "a.md", cur, &roomPublication{project: proj, path: "a.md", sha: cur, digest: "d"}); err != nil {
			t.Fatal(err)
		}
		_, win := liveWin(t, ops, proj, "a.md")
		head, d, err := ops.roomHeadDigest(ctx, proj, "a.md")
		if err != nil || head.SHA != cur || head.Win != win || d != "d" {
			t.Fatalf("head after publication = %+v %q %v", head, d, err)
		}
		if _, err := ops.UpsertYDocHeadMonotonic(ctx, proj, "a.md", old, "0"); err != nil {
			t.Fatal(err)
		}
		if head, _, _ := ops.roomHeadDigest(ctx, proj, "a.md"); head.Win != win {
			t.Fatalf("head moved backwards: %+v", head)
		}
	})
}
