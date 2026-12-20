package syncer

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
)

// rchar includes reads served from the OS page cache. Measuring physical I/O
// would miss a repeated full scan on a machine with enough free memory.
func TestTargetedCycleReadAmplification(t *testing.T) {
	readBytes := func() int64 {
		t.Helper()
		data, err := os.ReadFile("/proc/self/io")
		if err != nil {
			t.Skipf("process I/O counters unavailable: %v", err)
		}
		var n int64
		if _, err := fmt.Sscanf(string(data), "rchar: %d", &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	readBytes()
	t.Setenv("BDRIVE_HOME", t.TempDir())
	base := sharedRemote(t)
	blob, size := putMockBlob(t, base, "arrived\n")
	var page remote.PullOpsPage
	backend := &mockOpSyncBackend{Backend: base, pullFn: func(int64, int) (remote.PullOpsPage, error) {
		return page, nil
	}}
	s := newDevice(t, "local", backend)
	defer s.Store.Close()
	// Stay above the 10k history floor. Every old op is a winner, so the
	// maintenance pass has nothing to delete even after the new file lands.
	const files = 12000
	ops := make([]journal.Op, files)
	cache := make(map[string]store.CachedFile, files)
	for i := range ops {
		seq := int64(i + 1)
		path := fmt.Sprintf("team/project/notes/meeting-%05d.md", seq)
		sha := fmt.Sprintf("%064x", seq)
		ops[i] = journal.Op{Device: "peer", Seq: seq, Lamport: seq, Kind: journal.KindPut,
			Time: time.Unix(seq, 0), Path: path, Blob: sha, Size: 1, Mode: 0644}
		cache[path] = store.CachedFile{Blob: sha, Size: 1, Mode: 0644}
	}
	if err := s.Store.AppendRemoteOps("peer", ops); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SaveCache(s.mountID(), cache); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SaveSync(store.SyncState{Device: s.Device.ID, Lamport: files, AfterSeq: files}); err != nil {
		t.Fatal(err)
	}
	pass := func(backend remote.Backend, hint *ScanHint, local int) int64 {
		s.Backend = backend
		t.Helper()
		before := readBytes()
		res, err := s.CycleWithScanHint(context.Background(), hint)
		if err != nil || res.Offline || res.ScanFull || res.LocalOps != local || res.PulledOps != len(page.Ops) {
			t.Fatalf("unexpected cycle: %+v, %v", res, err)
		}
		return readBytes() - before
	}
	page.NextSeq = files
	cold := pass(backend, &ScanHint{}, 0)
	idle := pass(backend, &ScanHint{}, 0)
	page.NextSeq++
	page.Ops = []journal.Op{{Device: "peer", Seq: page.NextSeq, Lamport: page.NextSeq, Time: time.Unix(page.NextSeq, 0),
		Kind: journal.KindPut, Path: "new.md", Blob: blob, Size: size, Mode: 0644}}
	update := pass(backend, &ScanHint{}, 0)
	if got := read(t, s.Folder, "new.md"); got != "arrived\n" {
		t.Fatalf("received %q", got)
	}
	// The worker journals a watcher event locally, then pushes on the next
	// pass. Both passes must stay bounded even with an unpushed edit.
	page.Ops = nil
	write(t, s.Folder, "new.md", "local edit\n")
	edit := pass(nil, &ScanHint{Events: []ScanEvent{{Path: "new.md", Kind: ScanWrite}}}, 1)
	push := pass(backend, &ScanHint{}, 0)
	if pending, err := s.Store.UnpushedLocalOps(); err != nil || len(pending) != 0 {
		t.Fatalf("local edit not pushed: %v, %v", pending, err)
	}
	// Compare to the cost of loading this same fixture, not a wall-clock
	// threshold. A scan of even one of its three large tables breaks the bound.
	if max(idle, update, edit, push) >= cold/5 {
		t.Fatalf("read bytes: cold=%d idle=%d single update=%d local=%d push=%d", cold, idle, update, edit, push)
	}
}
