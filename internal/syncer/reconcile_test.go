package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
)

// reconcileDevice is an op-sync session on mount "m" that has already synced
// once (cache present, AfterSeq > 0), the state a daemon worker runs in.
func reconcileDevice(t *testing.T, be remote.Backend, page *remote.PullOpsPage) *Session {
	t.Helper()
	mb := &mockOpSyncBackend{Backend: be, pullFn: func(after int64, limit int) (remote.PullOpsPage, error) {
		return *page, nil
	}}
	s := newDevice(t, "self", mb)
	t.Cleanup(func() { _ = s.Store.Close() })
	s.MountID = "m"
	if err := s.Store.SaveCache("m", map[string]store.CachedFile{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SaveSync(store.SyncState{Device: "self", Lamport: 1, AfterSeq: 1}); err != nil {
		t.Fatal(err)
	}
	return s
}

func reconcilePolicyOf(t *testing.T, s *Session) string {
	t.Helper()
	proj, _, err := config.LoadProject(s.Folder)
	if err != nil {
		t.Fatal(err)
	}
	st, err := s.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	return s.reconcilePolicy(proj, st)
}

// TestReconcileTargetedMatchesFull drives two devices through the same peer
// ops and local edits: one may take targeted cycles, the control is forced
// to full reconciliation before every cycle. Their folders must agree after
// every step, through duplicate slots, losing ops, deletes, a write another
// process makes to the store, a path materialize cannot write until later, a
// blob that arrives a cycle late, and a dirty local file.
func TestReconcileTargetedMatchesFull(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	be := sharedRemote(t)
	var page remote.PullOpsPage
	fast := reconcileDevice(t, be, &page)
	full := reconcileDevice(t, be, &page)
	devices := []*Session{fast, full}

	lateContent := []byte("arrives late\n")
	lateSum := sha256.Sum256(lateContent)
	lateSha := hex.EncodeToString(lateSum[:])

	names := []string{"f0.md", "f1.md", "f2.md", "f3.md", "f4.md", "f5.md",
		"mine.txt", "external.md", "blocked", "late.md"}
	for i := 2; i < 60; i++ {
		p := fmt.Sprintf("f%d.md", i%6)
		sha, size := putMockBlob(t, be, fmt.Sprint(i))
		op := journal.Op{Device: "peer", Seq: int64(i), Lamport: int64(i), Time: time.Unix(int64(i), 0).UTC(),
			Path: p, Kind: journal.KindPut, Blob: sha, Size: size, Mode: 0o644}
		if i%5 == 0 {
			op.Kind, op.Blob, op.Size = journal.KindDelete, "", 0
		}
		if i%11 == 0 {
			op.Lamport = 1 // loses to every earlier op on its path
		}
		page = remote.PullOpsPage{NextSeq: int64(i), Ops: []journal.Op{op}}
		if i%7 == 0 {
			page.Ops = append(page.Ops, op) // a slot repeated within one page
		}
		switch i {
		case 17, 33, 45:
			page.Ops = nil
		case 26:
			page.Ops[0].Path = "blocked" // a directory sits there until step 27
		case 40:
			// Named before its blob exists on the hub.
			page.Ops[0].Path, page.Ops[0].Blob, page.Ops[0].Size = "late.md", lateSha, int64(len(lateContent))
			page.Ops[0].Kind = journal.KindPut
		case 41:
			if err := be.Put(context.Background(), "blobs/"+lateSha, bytes.NewReader(lateContent), int64(len(lateContent))); err != nil {
				t.Fatal(err)
			}
			page.Ops = nil
		case 44:
			page.Ops[0].Path, page.Ops[0].Lamport = "f3.md", 44 // onto the dirty file
		}
		for _, s := range devices {
			hint := &ScanHint{}
			switch i {
			case 17:
				write(t, s.Folder, "mine.txt", "mine")
				hint.Events = []ScanEvent{{Path: "mine.txt", Kind: ScanCreate}}
			case 33:
				if err := os.Remove(filepath.Join(s.Folder, "mine.txt")); err != nil {
					t.Fatal(err)
				}
				hint.Events = []ScanEvent{{Path: "mine.txt", Kind: ScanRemove}}
			case 20:
				// Another process writes to the store between cycles: the
				// targeted device must notice the generation move.
				other, err := store.Open(s.Store.Dir())
				if err != nil {
					t.Fatal(err)
				}
				o := op
				o.Path, o.Device, o.Kind, o.Blob, o.Size = "external.md", "other", journal.KindPut, sha, size
				if err := other.AppendRemoteOps("other", []journal.Op{o}); err != nil {
					t.Fatal(err)
				}
				other.Close()
			case 26:
				if err := os.Mkdir(filepath.Join(s.Folder, "blocked"), 0o755); err != nil {
					t.Fatal(err)
				}
			case 27:
				if err := os.Remove(filepath.Join(s.Folder, "blocked")); err != nil {
					t.Fatal(err)
				}
			case 44:
				// Edited behind the watcher's back, then a peer op lands on
				// the same path: materialize must leave it for both devices.
				write(t, s.Folder, "f3.md", "local edit")
			case 45:
				hint.Events = []ScanEvent{{Path: "f3.md", Kind: ScanWrite}}
			}
			if s == full {
				s.Store.BeginReconcile("m", "", false)
			}
			r, err := s.CycleWithScanHint(context.Background(), hint)
			if err != nil {
				t.Fatalf("step %d: %v", i, err)
			}
			if r.Offline && i != 40 {
				t.Fatalf("step %d: offline: %v", i, r.OfflineErr)
			}
		}
		for _, name := range names {
			x, xe := os.ReadFile(filepath.Join(fast.Folder, name))
			y, ye := os.ReadFile(filepath.Join(full.Folder, name))
			if string(x) != string(y) || os.IsNotExist(xe) != os.IsNotExist(ye) {
				t.Fatalf("step %d %s: targeted %q (%v) vs full %q (%v)", i, name, x, xe, y, ye)
			}
		}
		switch i {
		case 20:
			if _, err := os.Stat(filepath.Join(fast.Folder, "external.md")); err != nil {
				t.Fatalf("external write missed: %v", err)
			}
		case 27:
			if _, err := os.Stat(filepath.Join(fast.Folder, "blocked")); err != nil {
				t.Fatalf("unwritable path never retried: %v", err)
			}
		case 41:
			if got := read(t, fast.Folder, "late.md"); got != string(lateContent) {
				t.Fatalf("late blob never backfilled: %q", got)
			}
		}
	}
}

// TestReconcileStampFollowsGenerations pins what lets a cycle go targeted: a
// reconciled cycle stamps the store, and any write it did not make itself,
// or a different policy, refuses the stamp.
func TestReconcileStampFollowsGenerations(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	be := sharedRemote(t)
	sha, size := putMockBlob(t, be, "peer\n")
	page := remote.PullOpsPage{NextSeq: 2, Ops: []journal.Op{{Device: "peer", Seq: 2, Lamport: 2,
		Time: time.Unix(2, 0).UTC(), Path: "a.md", Kind: journal.KindPut, Blob: sha, Size: size, Mode: 0o644}}}
	s := reconcileDevice(t, be, &page)
	cycle := func(hint *ScanHint) {
		t.Helper()
		r, err := s.CycleWithScanHint(context.Background(), hint)
		if err != nil || r.Offline {
			t.Fatalf("cycle: %v %+v", err, r)
		}
	}

	cycle(&ScanHint{})
	if !s.Store.BeginReconcile("m", reconcilePolicyOf(t, s), true) {
		t.Fatal("a reconciled cycle left no stamp")
	}
	if s.Store.BeginReconcile("m", reconcilePolicyOf(t, s), true) {
		t.Fatal("a stamp outlived the cycle that consumed it")
	}

	page.Ops = nil
	cycle(&ScanHint{})
	if s.Store.BeginReconcile("m", "another policy", true) {
		t.Fatal("a stamp held under a different policy")
	}

	cycle(&ScanHint{})
	other, err := store.Open(s.Store.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if err := other.AppendRemoteOps("other", []journal.Op{{Device: "other", Seq: 1, Lamport: 3,
		Time: time.Unix(3, 0).UTC(), Path: "b.md", Kind: journal.KindPut, Blob: sha, Size: size, Mode: 0o644}}); err != nil {
		t.Fatal(err)
	}
	other.Close()
	if s.Store.BeginReconcile("m", reconcilePolicyOf(t, s), true) {
		t.Fatal("a stamp survived a write from another process")
	}
	cycle(&ScanHint{})
	if got := read(t, s.Folder, "b.md"); got != "peer\n" {
		t.Fatalf("b.md = %q after the generation moved", got)
	}

	// A dirty file materialize must skip leaves the cycle unreconciled.
	write(t, s.Folder, "a.md", "edited behind the watcher")
	sha2, size2 := putMockBlob(t, be, "newer\n")
	page = remote.PullOpsPage{NextSeq: 4, Ops: []journal.Op{{Device: "peer", Seq: 4, Lamport: 4,
		Time: time.Unix(4, 0).UTC(), Path: "a.md", Kind: journal.KindPut, Blob: sha2, Size: size2, Mode: 0o644}}}
	cycle(&ScanHint{})
	if s.Store.BeginReconcile("m", reconcilePolicyOf(t, s), true) {
		t.Fatal("a cycle that left a dirty file unwritten stamped the store")
	}
}

func TestReconcilePendingEditAndExistingConflict(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	be := sharedRemote(t)
	when := time.Unix(100, 0).UTC()
	sha, size := putMockBlob(t, be, "peer version\n")
	page := remote.PullOpsPage{NextSeq: 2, Ops: []journal.Op{{
		Device: "peer", Seq: 2, Lamport: 2, Path: "doc", Blob: sha, Size: size,
		Kind: journal.KindPut, Mode: 0644, Time: when,
	}}}
	s := reconcileDevice(t, be, &page)
	// Previous sync already preserved these bytes at the derived path. The
	// original losing op is still unpushed, but the copy isn't in that tail.
	body := "already preserved"
	mine, n, err := s.Store.PutBlobBytes([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	name := conflictName("doc", "self", when)
	page.Ops = append(page.Ops, journal.Op{Device: "other", Seq: 1, Lamport: 3,
		Path: name, Kind: journal.KindPut, Blob: mine, Size: n, Mode: 0644, Time: when})
	if err := s.Store.AppendOps("self", []journal.Op{{Device: "self", DeviceName: "self",
		Seq: 1, Lamport: 1, Path: "doc", Kind: journal.KindPut, Blob: mine, Size: n, Mode: 0644, Time: when}}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		r, err := s.CycleWithScanHint(context.Background(), &ScanHint{SkipPush: true})
		if err != nil || r.Offline || r.Conflicts != 0 || r.LocalOps != 0 {
			t.Fatalf("duplicated a preserved conflict: %+v, %v", r, err)
		}
		page.Ops = nil
	}
	if got := read(t, s.Folder, name); got != body {
		t.Fatalf("conflict content = %q", got)
	}
}

func TestReconcileIgnoredWinnerReturnsAfterRuleChange(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	be := sharedRemote(t)
	sha, size := putMockBlob(t, be, "restored\n")
	page := remote.PullOpsPage{NextSeq: 2, Ops: []journal.Op{{Device: "peer", Seq: 2, Lamport: 2,
		Time: time.Unix(2, 0), Path: "ignored.md", Kind: journal.KindPut, Blob: sha, Size: size, Mode: 0644}}}
	s := reconcileDevice(t, be, &page)
	write(t, s.Folder, IgnoreFile, "ignored.md\n")
	for range 2 {
		if _, err := s.CycleWithScanHint(context.Background(), &ScanHint{}); err != nil {
			t.Fatal(err)
		}
		page.Ops = nil
	}
	if _, err := os.Stat(filepath.Join(s.Folder, "ignored.md")); !os.IsNotExist(err) {
		t.Fatalf("ignored path should be absent: %v", err)
	}
	write(t, s.Folder, IgnoreFile, "# allow all\n")
	if _, err := s.CycleWithScanHint(context.Background(), &ScanHint{}); err != nil {
		t.Fatal(err)
	}
	if got := read(t, s.Folder, "ignored.md"); got != "restored\n" {
		t.Fatalf("materialized content = %q", got)
	}
}

// TestReconcileHintFallsBackToFull pins the hints a targeted cycle refuses.
func TestReconcileHintFallsBackToFull(t *testing.T) {
	many := &ScanHint{}
	for i := 0; i <= reconcileMaxEvents; i++ {
		many.Events = append(many.Events, ScanEvent{Path: fmt.Sprintf("f%d", i)})
	}
	for name, hint := range map[string]*ScanHint{
		"nil":       nil,
		"full":      {Full: true},
		"directory": {Events: []ScanEvent{{Path: "docs", Directory: true}}},
		"ignore":    {Events: []ScanEvent{{Path: IgnoreFile}}},
		"unclean":   {Events: []ScanEvent{{Path: "a/../b"}}},
		"escaping":  {Events: []ScanEvent{{Path: "../x"}}},
		"too many":  many,
	} {
		if reconcileHint(hint) {
			t.Errorf("%s: hint admitted a targeted cycle", name)
		}
	}
	if !reconcileHint(&ScanHint{Events: []ScanEvent{{Path: "docs/a.md", Kind: ScanWrite}}}) {
		t.Error("a single file event refused a targeted cycle")
	}
}
