package syncer

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

// A second peer edit makes the two tips' immediate bases differ. Merging
// then requires the original base op as well as the stored base bytes.
func TestMergeAfterFailedPushKeepsCommonAncestor(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	be := sharedRemote(t)
	var page remote.PullOpsPage
	failPush := false
	backend := &mockOpSyncBackend{Backend: be, pullFn: func(int64, int) (remote.PullOpsPage, error) { return page, nil }, pushFn: func(_ string, ops []journal.Op) (remote.PushOpsResult, error) {
		if failPush {
			return remote.PushOpsResult{}, errors.New("disconnected during push")
		}
		return remote.PushOpsResult{Committed: len(ops), Seq: 20000, Rev: 1}, nil
	}}
	s := newDevice(t, "self", backend)
	defer s.Store.Close()
	// Keep the volume above the history floor even after compaction.
	padding := make([]journal.Op, 10001)
	for i := range padding {
		padding[i] = journal.Op{Path: fmt.Sprintf("removed/%d", i), Kind: journal.KindDelete, Device: "old", Seq: int64(i + 1), Lamport: 1, Time: time.Unix(1, 0)}
	}
	if err := s.Store.AppendRemoteOps("old", padding); err != nil {
		t.Fatal(err)
	}
	put := func(body, base string, seq int64) journal.Op {
		sha, size := putMockBlob(t, be, body)
		return journal.Op{Path: "note.md", Kind: journal.KindPut, Blob: sha, Base: base, Device: "peer", Mode: 0644, Size: size, Time: time.Unix(seq, 0), Lamport: seq, Seq: seq}
	}
	pass := func() *Result {
		t.Helper()
		r, err := s.Cycle(context.Background())
		if err != nil || r.Offline != failPush {
			t.Fatalf("cycle: %+v %v", r, err)
		}
		return r
	}
	base := put("a\nb\nc\nd\ne\n", "", 2)
	page = remote.PullOpsPage{NextSeq: 2, Ops: []journal.Op{base}}
	pass()
	write(t, s.Folder, "note.md", "A\nb\nc\nd\ne\n")
	page.Ops = nil
	failPush = true
	pass()
	failPush = false
	first := put("a\nb\nc\nd\nE\n", base.Blob, 5)
	second := put("a\nb\nc\nD\nE\n", first.Blob, 6)
	page = remote.PullOpsPage{NextSeq: 6, Ops: []journal.Op{first, second}}
	r := pass()
	if got := read(t, s.Folder, "note.md"); r.Conflicts != 0 || got != "A\nb\nc\nD\nE\n" {
		t.Fatalf("got %q and %d conflict copies, want both edits", got, r.Conflicts)
	}
	ops, err := s.Store.OpsForPaths([]string{"note.md"})
	if err != nil || len(ops) != 1 {
		t.Fatalf("history after successful push: %d ops, %v", len(ops), err)
	}
}
