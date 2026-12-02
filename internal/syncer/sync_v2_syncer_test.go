package syncer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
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
