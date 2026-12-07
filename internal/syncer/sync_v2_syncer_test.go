package syncer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
)

type mockOpSyncBackend struct {
	remote.Backend
	mu      sync.Mutex
	pullFn  func(afterSeq int64, limit int) (remote.PullOpsPage, error)
	pushFn  func(device string, ops []journal.Op) (remote.PushOpsResult, error)
	scopeFn func() (remote.Scope, error)
}

func (m *mockOpSyncBackend) PullOps(ctx context.Context, afterSeq int64, limit int) (remote.PullOpsPage, error) {
	m.mu.Lock()
	fn := m.pullFn
	m.mu.Unlock()
	return fn(afterSeq, limit)
}

func (m *mockOpSyncBackend) PushOps(ctx context.Context, device string, ops []journal.Op) (remote.PushOpsResult, error) {
	m.mu.Lock()
	fn := m.pushFn
	m.mu.Unlock()
	if fn == nil {
		return remote.PushOpsResult{Committed: len(ops), Seq: int64(len(ops)), Rev: 1}, nil
	}
	return fn(device, ops)
}

func (m *mockOpSyncBackend) Scope(ctx context.Context) (remote.Scope, error) {
	m.mu.Lock()
	fn := m.scopeFn
	m.mu.Unlock()
	if fn == nil {
		return remote.Scope{}, remote.ErrNoScope
	}
	return fn()
}

func putMockBlob(t *testing.T, be remote.Backend, content string) (string, int64) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "tmpstore"))
	if err != nil {
		t.Fatal(err)
	}
	sha, size, err := st.PutBlobBytes([]byte(content))
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Put(context.Background(), "blobs/"+sha, bytes.NewReader([]byte(content)), size); err != nil {
		t.Fatal(err)
	}
	return sha, size
}

func TestSyncV2_PullPage2ErrorDoesNotAdvanceAfterSeq(t *testing.T) {
	base := sharedRemote(t)
	sha1, sz1 := putMockBlob(t, base, "peer version of collided file\n")
	sha2, sz2 := putMockBlob(t, base, "page-two-content\n")
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	failPage2 := true
	var mu sync.Mutex
	mb := &mockOpSyncBackend{
		Backend: base,
		pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
			mu.Lock()
			doFail := failPage2
			mu.Unlock()
			if afterSeq == 0 {
				return remote.PullOpsPage{
					Ops: []journal.Op{{
						Seq: 1, Lamport: 1, Time: t0, Device: "peer-1", Author: "alice@x.io",
						Kind: journal.KindPut, Path: "docs/a.md", Blob: sha1, Size: sz1,
					}},
					NextSeq:  5,
					HasMore:  true,
					ScopeTag: "tag-1",
				}, nil
			}
			if doFail {
				return remote.PullOpsPage{}, errors.New("simulated transient page-2 failure")
			}
			return remote.PullOpsPage{
				Ops: []journal.Op{{
					Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "peer-1", Author: "alice@x.io",
					Kind: journal.KindPut, Path: "docs/b.md", Blob: sha2, Size: sz2,
				}},
				NextSeq:  10,
				HasMore:  false,
				ScopeTag: "tag-1",
			}, nil
		},
	}

	sess := newDevice(t, "dev-client", mb)
	// Local unpushed edit on docs/a.md with a higher lamport/time (so peer op loses in fold
	// and conflictCopies must still detect the collision once page 2 recovers!).
	write(t, sess.Folder, "docs/a.md", "local conflicting edit on a\n")
	res1, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 1 returned unexpected error: %v", err)
	}
	if !res1.Offline {
		t.Fatalf("expected Offline=true on page 2 failure, got %+v", res1)
	}
	if stAfterFail, _ := sess.Store.LoadSync(); stAfterFail.AfterSeq != 0 || stAfterFail.ScopeTag != "" {
		t.Fatalf("SyncState mutated on page 2 failure: %+v", stAfterFail)
	}
	if devOps, _ := sess.Store.DeviceOps("peer-1"); len(devOps) != 0 {
		t.Fatalf("peer journal persisted prematurely after page 2 failure: %d ops", len(devOps))
	}

	// Recover page 2 and verify retry re-pulls page 1 into newOps so collision detection runs!
	mu.Lock()
	failPage2 = false
	mu.Unlock()
	res2, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 2 returned unexpected error: %v", err)
	}
	if res2.Offline || res2.PulledOps != 2 || res2.Conflicts != 1 {
		t.Fatalf("expected recovery cycle PulledOps=2 Conflicts=1 Offline=false, got %+v", res2)
	}
	if stAfterOK, _ := sess.Store.LoadSync(); stAfterOK.AfterSeq != 10 || stAfterOK.ScopeTag != "tag-1" {
		t.Fatalf("SyncState after recovery = %+v, want AfterSeq=10 ScopeTag=tag-1", stAfterOK)
	}
}

func TestSyncV2_ScopeTagChangeCollectsGoneAndDropsRevokedFile(t *testing.T) {
	base := sharedRemote(t)
	shaKeep, szKeep := putMockBlob(t, base, "keep-content")
	shaHide, szHide := putMockBlob(t, base, "secret-content")
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	keepOp := journal.Op{
		Seq: 1, Lamport: 1, Time: t0, Device: "peer-1", Author: "alice@x.io",
		Kind: journal.KindPut, Path: "docs/keep.md", Blob: shaKeep, Size: szKeep,
	}
	hideOp := journal.Op{
		Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "peer-1", Author: "alice@x.io",
		Kind: journal.KindPut, Path: "revoked/hide.md", Blob: shaHide, Size: szHide,
	}

	tag := "scope-v1"
	opsList := []journal.Op{keepOp, hideOp}
	var denied []string

	mb := &mockOpSyncBackend{
		Backend: base,
		pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
			if afterSeq >= int64(len(opsList)) {
				return remote.PullOpsPage{NextSeq: afterSeq, ScopeTag: tag}, nil
			}
			return remote.PullOpsPage{
				Ops:      opsList[afterSeq:],
				NextSeq:  int64(len(opsList)),
				HasMore:  false,
				ScopeTag: tag,
			}, nil
		},
		scopeFn: func() (remote.Scope, error) {
			return remote.Scope{Tag: tag, Deny: denied}, nil
		},
	}

	sess := newDevice(t, "dev-client", mb)
	res1, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 1: %v", err)
	}
	if res1.PulledOps != 2 {
		t.Fatalf("cycle 1 pulled = %d, want 2", res1.PulledOps)
	}
	if _, err := os.Stat(filepath.Join(sess.Folder, "revoked/hide.md")); err != nil {
		t.Fatalf("expected revoked/hide.md before scope change: %v", err)
	}

	// Verify pullOpSyncer directly collects withdrawn ops in gone when ScopeTag flips mid-state.
	mb.mu.Lock()
	tag = "scope-v2"
	opsList = []journal.Op{keepOp}
	denied = []string{"revoked/"}
	mb.mu.Unlock()

	st, err := sess.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	cache, _ := sess.Store.LoadCache(sess.mountID())
	_, gone, err := sess.pullOpSyncer(context.Background(), mb, &st, cache)
	if err != nil {
		t.Fatalf("pullOpSyncer after scope flip: %v", err)
	}
	if len(gone) != 1 || gone[0].Path != "revoked/hide.md" {
		t.Fatalf("expected gone=[revoked/hide.md], got %+v", gone)
	}
	if st.ScopeTag != "scope-v2" {
		t.Fatalf("st.ScopeTag = %q, want scope-v2", st.ScopeTag)
	}

	// Also verify a full Cycle materializes the new fold cleanly without re-creating revoked/hide.md.
	res2, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 2: %v", err)
	}
	if res2.Offline {
		t.Fatalf("cycle 2 unexpectedly offline: %v", res2.OfflineErr)
	}
	if _, err := os.Stat(filepath.Join(sess.Folder, "revoked/hide.md")); !os.IsNotExist(err) {
		t.Fatalf("revoked/hide.md still exists after scope revocation (err=%v)", err)
	}
	if _, err := os.Stat(filepath.Join(sess.Folder, "docs/keep.md")); err != nil {
		t.Fatalf("docs/keep.md missing after scope change: %v", err)
	}
}

func TestSyncV2_PullRestartsOnMultipleScopeChangesMidPagination(t *testing.T) {
	base := sharedRemote(t)
	now := time.Now().UTC()

	// Seed 3 blobs: two initially allowed under scope-A/B, one initially filtered until scope-C expands.
	sha1, sz1 := putMockBlob(t, base, "one")
	shaFiltered, szFiltered := putMockBlob(t, base, "secret-then-granted")
	sha3, sz3 := putMockBlob(t, base, "three")

	op1 := journal.Op{Seq: 1, Lamport: 1, Time: now, Device: "dev-peer", Kind: journal.KindPut, Path: "a.md", Blob: sha1, Size: sz1}
	opExpanded := journal.Op{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: "dev-peer", Kind: journal.KindPut, Path: "secret/unlocked.md", Blob: shaFiltered, Size: szFiltered}
	op3 := journal.Op{Seq: 3, Lamport: 3, Time: now.Add(2 * time.Second), Device: "dev-peer", Kind: journal.KindPut, Path: "b.md", Blob: sha3, Size: sz3}

	t.Run("expand-twice-mid-pagination-recovers-earlier-page-ops", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		curTag := "scope-A"
		mb := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				mu.Lock()
				defer mu.Unlock()
				calls++
				// Simulation (Cycle enters loadScope seeing curTag="scope-A", preserving AfterSeq=1):
				// call 1 (after 1): server just moved to scope-B -> restarts #1 from 0
				// call 2 (after 0): page 1 of scope-B (filters opExpanded!), hasMore=true, NextSeq=2
				// call 3 (after 2): page 2 flips to scope-C -> restarts #2 from 0 (discards scope-B page 1!)
				// call 4 (after 0): page 1 of scope-C includes op1 + opExpanded, hasMore=true, NextSeq=2
				// call 5 (after 2): page 2 of scope-C returns op3, hasMore=false, NextSeq=3
				switch calls {
				case 1:
					if afterSeq != 1 {
						t.Fatalf("call 1 afterSeq = %d, want 1", afterSeq)
					}
					curTag = "scope-B"
					return remote.PullOpsPage{Ops: []journal.Op{op1}, NextSeq: 2, HasMore: true, ScopeTag: "scope-B"}, nil
				case 2:
					if afterSeq != 0 {
						t.Fatalf("call 2 afterSeq = %d, want 0 after 1st restart", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{op1}, NextSeq: 2, HasMore: true, ScopeTag: "scope-B"}, nil
				case 3:
					if afterSeq != 2 {
						t.Fatalf("call 3 afterSeq = %d, want 2", afterSeq)
					}
					curTag = "scope-C"
					return remote.PullOpsPage{Ops: []journal.Op{op3}, NextSeq: 3, HasMore: false, ScopeTag: "scope-C"}, nil
				case 4:
					if afterSeq != 0 {
						t.Fatalf("call 4 afterSeq = %d, want 0 after 2nd restart", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{op1, opExpanded}, NextSeq: 2, HasMore: true, ScopeTag: "scope-C"}, nil
				case 5:
					if afterSeq != 2 {
						t.Fatalf("call 5 afterSeq = %d, want 2", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{op3}, NextSeq: 3, HasMore: false, ScopeTag: "scope-C"}, nil
				default:
					t.Fatalf("unexpected PullOps call #%d (afterSeq=%d)", calls, afterSeq)
					return remote.PullOpsPage{}, nil
				}
			},
			scopeFn: func() (remote.Scope, error) {
				mu.Lock()
				defer mu.Unlock()
				return remote.Scope{Tag: curTag}, nil
			},
		}

		// Pre-seed sync state as if we had previously finished scope-A at AfterSeq=1.
		sess := newDevice(t, "dev-expand-2x", mb)
		if err := sess.Store.SaveSync(store.SyncState{AfterSeq: 1, ScopeTag: "scope-A"}); err != nil {
			t.Fatal(err)
		}
		if res, err := sess.Cycle(context.Background()); err != nil || res.Offline {
			t.Fatalf("Cycle failed: res=%+v err=%v", res, err)
		}
		// Previously filtered opExpanded from page 1 must now be present on disk, alongside op1 and op3!
		for path, want := range map[string]string{
			"a.md":               "one",
			"secret/unlocked.md": "secret-then-granted",
			"b.md":               "three",
		} {
			got, err := os.ReadFile(filepath.Join(sess.Folder, path))
			if err != nil || string(got) != want {
				t.Fatalf("file %s = (%q, %v), want %q", path, string(got), err, want)
			}
		}
		st, err := sess.Store.LoadSync()
		if err != nil || st.ScopeTag != "scope-C" || st.AfterSeq != 3 {
			t.Fatalf("final SyncState = %+v (err=%v), want AfterSeq=3 ScopeTag=scope-C", st, err)
		}
	})

	t.Run("shrink-twice-and-exceeding-restart-budget", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		curTag := "scope-A"
		var denied []string
		mb := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				mu.Lock()
				defer mu.Unlock()
				calls++
				// Pre-seeded AfterSeq=1, ScopeTag="scope-A":
				// call 1 (after 1): server flips to scope-B -> restarts #1 from 0
				// call 2 (after 0): page 1 of scope-B includes opExpanded, hasMore=true
				// call 3 (after 2): page 2 flips to scope-C (revokes opExpanded) -> discards page 1 & restarts #2 from 0!
				// call 4 (after 0): page 1 of scope-C omits opExpanded, hasMore=true
				// call 5 (after 2): page 2 of scope-C returns op3, hasMore=false
				switch calls {
				case 1:
					if afterSeq != 1 {
						t.Fatalf("call 1 afterSeq = %d, want 1", afterSeq)
					}
					curTag = "scope-B"
					return remote.PullOpsPage{Ops: []journal.Op{op1}, NextSeq: 2, HasMore: true, ScopeTag: "scope-B"}, nil
				case 2:
					if afterSeq != 0 {
						t.Fatalf("call 2 afterSeq = %d, want 0 after 1st restart", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{op1, opExpanded}, NextSeq: 2, HasMore: true, ScopeTag: "scope-B"}, nil
				case 3:
					if afterSeq != 2 {
						t.Fatalf("call 3 afterSeq = %d, want 2", afterSeq)
					}
					curTag = "scope-C"
					denied = []string{"secret/"}
					return remote.PullOpsPage{Ops: []journal.Op{op3}, NextSeq: 3, HasMore: false, ScopeTag: "scope-C"}, nil
				case 4:
					if afterSeq != 0 {
						t.Fatalf("call 4 afterSeq = %d, want 0 after 2nd restart", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{op1}, NextSeq: 2, HasMore: true, ScopeTag: "scope-C"}, nil
				case 5:
					if afterSeq != 2 {
						t.Fatalf("call 5 afterSeq = %d, want 2", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{op3}, NextSeq: 3, HasMore: false, ScopeTag: "scope-C"}, nil
				default:
					t.Fatalf("unexpected call #%d", calls)
					return remote.PullOpsPage{}, nil
				}
			},
			scopeFn: func() (remote.Scope, error) {
				mu.Lock()
				defer mu.Unlock()
				return remote.Scope{Tag: curTag, Deny: denied}, nil
			},
		}
		sess := newDevice(t, "dev-shrink-2x", mb)
		if err := sess.Store.SaveSync(store.SyncState{AfterSeq: 1, ScopeTag: "scope-A"}); err != nil {
			t.Fatal(err)
		}
		if res, err := sess.Cycle(context.Background()); err != nil || res.Offline {
			t.Fatalf("Cycle failed: res=%+v err=%v", res, err)
		}
		if _, err := os.Stat(filepath.Join(sess.Folder, "secret/unlocked.md")); !os.IsNotExist(err) {
			t.Fatalf("secret/unlocked.md from discarded scope-B page should not exist (err=%v)", err)
		}
		for _, p := range []string{"a.md", "b.md"} {
			if _, err := os.Stat(filepath.Join(sess.Folder, p)); err != nil {
				t.Fatalf("%s missing: %v", p, err)
			}
		}

		// Exceeding maxScopeRestarts aborts without advancing SyncState.
		flappingCalls := 0
		flapMB := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				flappingCalls++
				return remote.PullOpsPage{Ops: []journal.Op{op1}, NextSeq: 1, HasMore: true, ScopeTag: fmt.Sprintf("flap-%d", flappingCalls)}, nil
			},
		}
		sessFlap := newDevice(t, "dev-flap", flapMB)
		st := store.SyncState{AfterSeq: 7, ScopeTag: "orig"}
		cache, _ := sessFlap.Store.LoadCache(sessFlap.mountID())
		if _, _, err := sessFlap.pullOpSyncer(context.Background(), flapMB, &st, cache); err == nil || !strings.Contains(err.Error(), "permission scope changed") {
			t.Fatalf("expected repeated scope change error, got %v", err)
		}
		if st.AfterSeq != 7 || st.ScopeTag != "orig" {
			t.Fatalf("SyncState mutated on aborted flapping pull: %+v", st)
		}
	})
}

func TestSyncV2_UpgradeRequiredSurfacedClearly(t *testing.T) {
	t.Run("pull-426", func(t *testing.T) {
		base := sharedRemote(t)
		mb := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				return remote.PullOpsPage{}, fmt.Errorf("%w: server: 426 Upgrade Required", remote.ErrUpgradeRequired)
			},
		}
		sess := newDevice(t, "dev-pull-426", mb)
		res, err := sess.Cycle(context.Background())
		if err != nil {
			t.Fatalf("Cycle returned error: %v", err)
		}
		if !res.UpgradeRequired || res.Offline || !errors.Is(res.UpgradeErr, remote.ErrUpgradeRequired) {
			t.Fatalf("unexpected pull 426 result: %+v", res)
		}
	})

	t.Run("push-426", func(t *testing.T) {
		base := sharedRemote(t)
		mb := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				return remote.PullOpsPage{NextSeq: afterSeq}, nil
			},
			pushFn: func(device string, ops []journal.Op) (remote.PushOpsResult, error) {
				return remote.PushOpsResult{}, fmt.Errorf("%w: server: 426 Upgrade Required", remote.ErrUpgradeRequired)
			},
		}
		sess := newDevice(t, "dev-push-426", mb)
		write(t, sess.Folder, "note.md", "local change")
		res, err := sess.Cycle(context.Background())
		if err != nil {
			t.Fatalf("Cycle returned error: %v", err)
		}
		if !res.UpgradeRequired || res.Offline || !errors.Is(res.UpgradeErr, remote.ErrUpgradeRequired) {
			t.Fatalf("unexpected push 426 result: %+v", res)
		}
	})
}

func TestSyncV2_ShrinkDuringPullRefreshesScopeAndNeverReassertsRevokedPath(t *testing.T) {
	base := sharedRemote(t)
	shaKeep, szKeep := putMockBlob(t, base, "keep-data")
	shaSecret, szSecret := putMockBlob(t, base, "secret-data")
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	keepOp := journal.Op{Seq: 1, Lamport: 1, Time: t0, Device: "peer-1", Kind: journal.KindPut, Path: "docs/keep.md", Blob: shaKeep, Size: szKeep}
	secretOp := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "peer-1", Kind: journal.KindPut, Path: "secret/hide.md", Blob: shaSecret, Size: szSecret}

	t.Run("shrink-mid-pull-skips-reassert-and-keeps-push-unblocked", func(t *testing.T) {
		var mu sync.Mutex
		tag := "scope-A"
		var denied []string
		ops := []journal.Op{keepOp, secretOp}
		phase := "cycle1"
		var pushed []journal.Op

		mb := &mockOpSyncBackend{
			Backend: base,
			scopeFn: func() (remote.Scope, error) {
				mu.Lock()
				defer mu.Unlock()
				return remote.Scope{Tag: tag, Deny: denied}, nil
			},
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				mu.Lock()
				defer mu.Unlock()
				if phase == "cycle2-first-pull" {
					// Simulate server narrowing permissions right between loadScope() and PullOps()!
					tag = "scope-B"
					denied = []string{"secret/"}
					ops = []journal.Op{keepOp}
					phase = "cycle2-shrunk"
					return remote.PullOpsPage{Ops: []journal.Op{keepOp}, NextSeq: 1, HasMore: false, ScopeTag: "scope-B"}, nil
				}
				if afterSeq >= int64(len(ops)) {
					return remote.PullOpsPage{NextSeq: afterSeq, ScopeTag: tag}, nil
				}
				return remote.PullOpsPage{Ops: ops[afterSeq:], NextSeq: int64(len(ops)), HasMore: false, ScopeTag: tag}, nil
			},
			pushFn: func(device string, batch []journal.Op) (remote.PushOpsResult, error) {
				mu.Lock()
				defer mu.Unlock()
				for _, op := range batch {
					if op.Path == "secret/hide.md" {
						return remote.PushOpsResult{}, fmt.Errorf("%w: access to secret/ revoked", remote.ErrForbidden)
					}
					pushed = append(pushed, op)
				}
				return remote.PushOpsResult{Committed: len(batch), Seq: int64(len(pushed)), Rev: 1}, nil
			},
		}

		sess := newDevice(t, "dev-shrink-live", mb)
		if res1, err := sess.Cycle(context.Background()); err != nil || res1.Offline {
			t.Fatalf("cycle 1 failed: res=%+v err=%v", res1, err)
		}
		if _, err := os.Stat(filepath.Join(sess.Folder, "secret/hide.md")); err != nil {
			t.Fatalf("secret/hide.md missing after cycle 1: %v", err)
		}

		// Trigger Cycle 2 where loadScope initially observes scope-A, then PullOps observes shrunk scope-B.
		mu.Lock()
		phase = "cycle2-first-pull"
		mu.Unlock()
		res2, err := sess.Cycle(context.Background())
		if err != nil || res2.Offline || res2.NoAccess {
			t.Fatalf("cycle 2 failed or wedged push: res=%+v err=%v", res2, err)
		}
		if _, err := os.Stat(filepath.Join(sess.Folder, "secret/hide.md")); !os.IsNotExist(err) {
			t.Fatalf("secret/hide.md still present locally after shrink: err=%v", err)
		}
		if ownOps, _ := sess.Store.DeviceOps(sess.Device.ID); len(ownOps) != 0 {
			t.Fatalf("device re-asserted revoked op into own journal: %+v", ownOps)
		}
		st, err := sess.Store.LoadSync()
		if err != nil || st.ScopeTag != "scope-B" || len(st.Denied) != 1 || st.Denied[0] != "secret/" {
			t.Fatalf("SyncState = %+v (err=%v), want ScopeTag=scope-B Denied=[secret/]", st, err)
		}

		// Subsequent local edit in allowed path must push cleanly without 403 wedge.
		write(t, sess.Folder, "docs/next.md", "allowed work")
		if res3, err := sess.Cycle(context.Background()); err != nil || res3.Offline || res3.NoAccess || !res3.Pushed {
			t.Fatalf("cycle 3 push failed: res=%+v err=%v", res3, err)
		}
	})

	t.Run("post-loop-scope-drift-restarts-and-aborts-past-limit", func(t *testing.T) {
		var mu sync.Mutex
		scopeCalls := 0
		mb := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				mu.Lock()
				defer mu.Unlock()
				// PullOps answers matching whatever tag the server currently thinks is active.
				if scopeCalls == 0 {
					return remote.PullOpsPage{Ops: []journal.Op{keepOp}, NextSeq: 1, HasMore: false, ScopeTag: "tag-1"}, nil
				}
				return remote.PullOpsPage{Ops: []journal.Op{keepOp}, NextSeq: 1, HasMore: false, ScopeTag: "tag-2"}, nil
			},
			scopeFn: func() (remote.Scope, error) {
				mu.Lock()
				defer mu.Unlock()
				scopeCalls++
				if scopeCalls == 1 {
					return remote.Scope{Tag: "tag-2", Deny: []string{"secret/"}}, nil
				}
				return remote.Scope{Tag: "tag-2", Deny: []string{"secret/"}}, nil
			},
		}
		sess := newDevice(t, "dev-post-loop", mb)
		st := store.SyncState{AfterSeq: 0, ScopeTag: "tag-0"}
		cache, _ := sess.Store.LoadCache(sess.mountID())
		_, _, err := sess.pullOpSyncer(context.Background(), mb, &st, cache)
		if err != nil {
			t.Fatalf("pullOpSyncer post-loop drift restart failed: %v", err)
		}
		if st.ScopeTag != "tag-2" || len(st.Denied) != 1 || st.Denied[0] != "secret/" {
			t.Fatalf("SyncState after post-loop drift = %+v", st)
		}

		// Exceeding maxScopeRestarts when Scope.Tag keeps shifting after last page aborts cleanly.
		flapSeq := 0
		flapMB := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				return remote.PullOpsPage{Ops: []journal.Op{keepOp}, NextSeq: 1, HasMore: false, ScopeTag: fmt.Sprintf("tag-%d", flapSeq)}, nil
			},
			scopeFn: func() (remote.Scope, error) {
				flapSeq++
				return remote.Scope{Tag: fmt.Sprintf("tag-%d", flapSeq)}, nil
			},
		}
		sessFlap := newDevice(t, "dev-post-flap", flapMB)
		stFlap := store.SyncState{AfterSeq: 5, ScopeTag: "orig"}
		cacheFlap, _ := sessFlap.Store.LoadCache(sessFlap.mountID())
		if _, _, err := sessFlap.pullOpSyncer(context.Background(), flapMB, &stFlap, cacheFlap); err == nil || !strings.Contains(err.Error(), "permission scope changed") {
			t.Fatalf("expected post-loop repeated scope change error, got %v", err)
		}
		if stFlap.AfterSeq != 5 || stFlap.ScopeTag != "orig" {
			t.Fatalf("SyncState mutated on post-loop flap abort: %+v", stFlap)
		}
	})
}

func TestSyncV2_PushConflictStaysOnlineAndSupportsSkipPush(t *testing.T) {
	base, err := remote.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()

	var pullSeq atomic.Int64
	var pushCalls atomic.Int64
	now := time.Now().UTC().Truncate(time.Millisecond)
	peerOp := journal.Op{
		Seq: 1, Lamport: 1, Time: now, Device: "peer-1",
		Kind: journal.KindPut, Path: "peer.md", Blob: shaHex([]byte("from peer")), Size: 9, Mode: 0o644,
	}
	_ = base.Put(context.Background(), "blobs/"+peerOp.Blob, strings.NewReader("from peer"), 9)

	mb := &mockOpSyncBackend{
		Backend: base,
		pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
			if afterSeq == 0 {
				pullSeq.Store(1)
				return remote.PullOpsPage{Ops: []journal.Op{peerOp}, NextSeq: 1}, nil
			}
			return remote.PullOpsPage{NextSeq: afterSeq}, nil
		},
		pushFn: func(device string, batch []journal.Op) (remote.PushOpsResult, error) {
			pushCalls.Add(1)
			return remote.PushOpsResult{}, &remote.ConflictError{
				RetryAfter: 90 * time.Second,
				Err:        errors.New("server: 409 Conflict: a journal is append-only; dropped ops"),
			}
		},
	}

	sess := newDevice(t, "dev-conflict", mb)
	write(t, sess.Folder, "local.md", "local work")

	res1, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 1 err = %v", err)
	}
	if res1.Offline || !res1.PushConflict || res1.PushRetryAfter != 90*time.Second || res1.PulledOps != 1 {
		t.Fatalf("cycle 1 res = %+v, want PushConflict=true RetryAfter=90s PulledOps=1 Offline=false", res1)
	}
	st1, err := sess.Store.LoadSync()
	if err != nil || st1.Access != store.AccessConflict {
		t.Fatalf("sync state after 409 = %+v (err=%v), want AccessConflict", st1, err)
	}
	if got, err := os.ReadFile(filepath.Join(sess.Folder, "peer.md")); err != nil || string(got) != "from peer" {
		t.Fatalf("peer file not materialized during push conflict: %q %v", got, err)
	}

	// Cycle 2 with SkipPush must keep pulling cleanly without calling PushOps or clearing AccessConflict.
	res2, err := sess.CycleWithScanHint(context.Background(), &ScanHint{SkipPush: true})
	if err != nil {
		t.Fatalf("cycle 2 err = %v", err)
	}
	if res2.PushConflict || res2.Offline || pushCalls.Load() != 1 {
		t.Fatalf("cycle 2 res=%+v pushCalls=%d, want skipped push", res2, pushCalls.Load())
	}
	st2, err := sess.Store.LoadSync()
	if err != nil || st2.Access != store.AccessConflict {
		t.Fatalf("sync state after SkipPush = %+v (err=%v), want AccessConflict preserved", st2, err)
	}

	// Cycle 3 with Full: true and SkipPush: true must preserve SkipPush across full-scan normalization.
	res3, err := sess.CycleWithScanHint(context.Background(), &ScanHint{Full: true, SkipPush: true})
	if err != nil {
		t.Fatalf("cycle 3 err = %v", err)
	}
	if res3.PushConflict || res3.Offline || !res3.ScanFull || pushCalls.Load() != 1 {
		t.Fatalf("cycle 3 res=%+v pushCalls=%d, want Full scan with skipped push", res3, pushCalls.Load())
	}
	if st1.ConflictOpCount != 1 {
		t.Fatalf("ConflictOpCount = %d, want 1", st1.ConflictOpCount)
	}
	if !strings.Contains(st1.AccessReason, "bdrive sync") {
		t.Fatalf("AccessReason = %q, want actionable guidance naming 'bdrive sync'", st1.AccessReason)
	}
}

func TestSyncV2_SeqBaseUsesOwnMaxSeqAcrossAllSites(t *testing.T) {
	base := sharedRemote(t)
	var hubOwnMax atomic.Int64
	hubOwnMax.Store(50)
	var mu sync.Mutex
	var pushedBatches [][]journal.Op

	mb := &mockOpSyncBackend{
		Backend: base,
		pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
			return remote.PullOpsPage{NextSeq: afterSeq, OwnMaxSeq: hubOwnMax.Load()}, nil
		},
		pushFn: func(device string, batch []journal.Op) (remote.PushOpsResult, error) {
			mu.Lock()
			pushedBatches = append(pushedBatches, append([]journal.Op(nil), batch...))
			mu.Unlock()
			var maxS int64
			for _, op := range batch {
				if op.Seq > maxS {
					maxS = op.Seq
				}
			}
			if maxS > hubOwnMax.Load() {
				hubOwnMax.Store(maxS)
			}
			return remote.PushOpsResult{Committed: len(batch), Seq: maxS}, nil
		},
	}

	// 1. Fresh deviceJoining store: scan runs before pull, then pull reports OwnMaxSeq=50,
	// so local op must be renumbered to 51 before commit/push while PushedOps tracks op count (1).
	sess := newDevice(t, "dev-seqbase", mb)
	write(t, sess.Folder, "first.md", "hello")
	res1, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 1 err = %v", err)
	}
	if !res1.Pushed {
		t.Fatalf("cycle 1 did not push: %+v", res1)
	}
	st1, err := sess.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if st1.PushedOps != 1 || st1.OwnMaxSeq != 51 {
		t.Fatalf("st1 = %+v, want PushedOps=1 OwnMaxSeq=51", st1)
	}
	mu.Lock()
	if len(pushedBatches) != 1 || len(pushedBatches[0]) != 1 || pushedBatches[0][0].Seq != 51 {
		t.Fatalf("cycle 1 pushed = %+v, want single op with Seq=51", pushedBatches)
	}
	mu.Unlock()

	// 2. Hub OwnMaxSeq jumps (e.g. another session/mount or prior state) to 100, and a
	// prune cycle runs: cycle 2 pulls OwnMaxSeq=100, then cycle 3 scan + pruneOps must start past 100
	// while PushedOps stays exact count.
	hubOwnMax.Store(100)
	write(t, sess.Folder, "second.md", "v1")
	res2, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 2 err = %v", err)
	}
	if !res2.Pushed {
		t.Fatalf("cycle 2 did not push: %+v", res2)
	}
	write(t, sess.Folder, ".bdriveignore", "first.md\n")
	sess.Prune = true
	res3, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 3 (prune) err = %v", err)
	}
	if !res3.Pushed || res3.Pruned != 1 {
		t.Fatalf("cycle 3 did not push/prune: %+v", res3)
	}
	myOps, err := sess.Store.DeviceOps("dev-seqbase")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(myOps); i++ {
		if myOps[i].Seq <= myOps[i-1].Seq {
			t.Fatalf("non-increasing local op Seq: [%d]=%d <= [%d]=%d", i, myOps[i].Seq, i-1, myOps[i-1].Seq)
		}
	}
	if myOps[len(myOps)-1].Seq <= 100 {
		t.Fatalf("op after hub OwnMaxSeq=100 got Seq=%d, want > 100", myOps[len(myOps)-1].Seq)
	}
	st3, _ := sess.Store.LoadSync()
	if st3.PushedOps != int64(len(myOps)) {
		t.Fatalf("PushedOps = %d, want %d (exact local op count)", st3.PushedOps, len(myOps))
	}
}

func TestSyncV2_RateLimitSurfacedWithoutOffline(t *testing.T) {
	t.Run("pull-429", func(t *testing.T) {
		base := sharedRemote(t)
		mb := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				return remote.PullOpsPage{}, &remote.RateLimitError{
					RetryAfter: 37 * time.Second,
					Err:        errors.New("server: 429 Too Many Requests"),
				}
			},
		}
		sess := newDevice(t, "dev-pull-429", mb)
		res, err := sess.Cycle(context.Background())
		if err != nil {
			t.Fatalf("Cycle returned error: %v", err)
		}
		if !res.RateLimited || res.Offline || res.RateLimitRetryAfter != 37*time.Second {
			t.Fatalf("unexpected pull 429 result: %+v", res)
		}
	})

	t.Run("push-429", func(t *testing.T) {
		base := sharedRemote(t)
		mb := &mockOpSyncBackend{
			Backend: base,
			pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
				return remote.PullOpsPage{NextSeq: afterSeq}, nil
			},
			pushFn: func(device string, ops []journal.Op) (remote.PushOpsResult, error) {
				return remote.PushOpsResult{}, &remote.RateLimitError{
					RetryAfter: 45 * time.Second,
					Err:        errors.New("server: 429 Too Many Requests"),
				}
			},
		}
		sess := newDevice(t, "dev-push-429", mb)
		write(t, sess.Folder, "note.md", "local change")
		res, err := sess.Cycle(context.Background())
		if err != nil {
			t.Fatalf("Cycle returned error: %v", err)
		}
		if !res.RateLimited || res.Offline || res.RateLimitRetryAfter != 45*time.Second {
			t.Fatalf("unexpected push 429 result: %+v", res)
		}
		st, _ := sess.Store.LoadSync()
		if st.Access != store.AccessOK {
			t.Fatalf("429 mutated st.Access to %q, want empty", st.Access)
		}
	})
}

func TestSyncV2_ExistingDeviceRenumbersLocalOpsAfterPullRaisesOwnMaxSeq(t *testing.T) {
	base := sharedRemote(t)
	var mu sync.Mutex
	hubOwnMaxSeq := int64(0)
	var pushedSeqs []int64

	mb := &mockOpSyncBackend{
		Backend: base,
		pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
			mu.Lock()
			oms := hubOwnMaxSeq
			mu.Unlock()
			return remote.PullOpsPage{NextSeq: afterSeq, OwnMaxSeq: oms}, nil
		},
		pushFn: func(device string, ops []journal.Op) (remote.PushOpsResult, error) {
			mu.Lock()
			for _, op := range ops {
				pushedSeqs = append(pushedSeqs, op.Seq)
			}
			mu.Unlock()
			return remote.PushOpsResult{Committed: len(ops), Seq: ops[len(ops)-1].Seq, Rev: 1}, nil
		},
	}

	sess := newDevice(t, "dev-existing-renum", mb)
	// Seed mount as an already-synced device (st.Lamport > 0, st.PushedOps = 1, cache present).
	write(t, sess.Folder, "a.md", "first\n")
	res1, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 1 error: %v", err)
	}
	if !res1.Pushed {
		t.Fatalf("cycle 1 Pushed = false, want true")
	}

	// Simulate hub already holding higher own_max_seq for this same device (e.g. restored backup / another clone).
	mu.Lock()
	hubOwnMaxSeq = 10
	pushedSeqs = nil
	mu.Unlock()

	write(t, sess.Folder, "b.md", "second\n")
	res2, err := sess.Cycle(context.Background())
	if err != nil {
		t.Fatalf("cycle 2 error: %v", err)
	}
	if res2.PushConflict || !res2.Pushed {
		t.Fatalf("cycle 2 unexpected result: %+v", res2)
	}
	mu.Lock()
	got := append([]int64(nil), pushedSeqs...)
	mu.Unlock()
	if len(got) != 1 || got[0] != 11 {
		t.Fatalf("pushed Seq = %v, want [11] (renumbered above pull own_max_seq=10 even when joining=false)", got)
	}
}

func TestSyncV2_PartialPullOwnMaxSeqRenumbersBeforeEarlyReturn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		page2Fn func() error
	}{
		{name: "forbidden", page2Fn: func() error { return remote.ErrForbidden }},
		{name: "upgrade-required", page2Fn: func() error { return remote.ErrUpgradeRequired }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := sharedRemote(t)
			sha1, sz1 := putMockBlob(t, base, "peer page 1\n")
			t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

			var mu sync.Mutex
			multiPage := false
			mb := &mockOpSyncBackend{
				Backend: base,
				pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
					mu.Lock()
					mp := multiPage
					mu.Unlock()
					if !mp {
						return remote.PullOpsPage{NextSeq: afterSeq}, nil
					}
					if afterSeq == 0 {
						return remote.PullOpsPage{
							Ops: []journal.Op{{
								Seq: 1, Lamport: 1, Time: t0, Device: "peer-1", Author: "alice@x.io",
								Kind: journal.KindPut, Path: "peer.md", Blob: sha1, Size: sz1,
							}},
							NextSeq:   1,
							HasMore:   true,
							OwnMaxSeq: 15,
						}, nil
					}
					return remote.PullOpsPage{}, tc.page2Fn()
				},
			}

			sess := newDevice(t, "dev-partial-early", mb)
			write(t, sess.Folder, "init.md", "initial\n")
			if res, err := sess.Cycle(context.Background()); err != nil || !res.Pushed {
				t.Fatalf("seed cycle: res=%+v err=%v", res, err)
			}

			mu.Lock()
			multiPage = true
			mu.Unlock()

			write(t, sess.Folder, "local.md", "offline edit before error\n")
			res2, err := sess.Cycle(context.Background())
			if err != nil {
				t.Fatalf("cycle 2 error: %v", err)
			}
			if !res2.NoAccess && !res2.UpgradeRequired {
				t.Fatalf("expected early-return refusal result, got %+v", res2)
			}
			committed, err := sess.Store.OwnOpsFrom(sess.Device.ID, 1)
			if err != nil {
				t.Fatalf("OwnOpsFrom: %v", err)
			}
			if len(committed) != 1 || committed[0].Seq != 16 {
				t.Fatalf("early-return committed ops = %+v, want 1 op renumbered to Seq=16", committed)
			}
		})
	}
}
