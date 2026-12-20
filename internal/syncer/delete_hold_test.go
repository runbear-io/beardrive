package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

func seedFiles(t *testing.T, folder, dir string, n int) {
	t.Helper()
	for i := range n {
		write(t, folder, fmt.Sprintf("%s/f%02d.md", dir, i), fmt.Sprintf("file %d", i))
	}
}

func dirEntries(t *testing.T, folder, dir string) int {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(folder, dir))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(ents)
}

// An `rm -rf` of more than the limit is held at scan on the deleting device:
// nothing is journaled, the peer keeps its copies, and a quiet cycle neither
// restores the files locally nor lets the hold lapse. --confirm-deletes then
// commits every one of them and the peer converges.
func TestLargeDeleteHeldUntilConfirmed(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)
	seedFiles(t, a.Folder, "wiki", 25)
	write(t, a.Folder, "keep.md", "v1")
	cycle(t, a)
	cycle(t, b)
	if got := dirEntries(t, b.Folder, "wiki"); got != 25 {
		t.Fatalf("b has %d wiki files, want 25", got)
	}

	if err := os.RemoveAll(filepath.Join(a.Folder, "wiki")); err != nil {
		t.Fatal(err)
	}
	write(t, a.Folder, "keep.md", "v2") // an ordinary edit in the same scan still syncs
	for i := range 2 {
		res := cycle(t, a)
		if res.HeldDeletes != 25 {
			t.Fatalf("cycle %d: HeldDeletes = %d, want 25", i, res.HeldDeletes)
		}
		if got := dirEntries(t, a.Folder, "wiki"); got != 0 {
			t.Fatalf("cycle %d: a's held deletes were restored (%d files)", i, got)
		}
		st, err := a.Store.LoadSync()
		if err != nil {
			t.Fatal(err)
		}
		if st.HeldDeletes[a.mountID()] != 25 {
			t.Fatalf("persisted held = %v, want 25", st.HeldDeletes)
		}
	}
	cycle(t, b)
	if got := dirEntries(t, b.Folder, "wiki"); got != 25 {
		t.Fatalf("held deletes reached b: %d wiki files left", got)
	}
	if got := read(t, b.Folder, "keep.md"); got != "v2" {
		t.Fatalf("b keep.md = %q, want the edit that shared the scan", got)
	}

	a.ConfirmDeletes = true
	res := cycle(t, a)
	if res.LocalOps != 25 || res.HeldDeletes != 0 {
		t.Fatalf("confirm: LocalOps=%d HeldDeletes=%d, want 25/0", res.LocalOps, res.HeldDeletes)
	}
	if st, _ := a.Store.LoadSync(); len(st.HeldDeletes) != 0 {
		t.Fatalf("held count not cleared: %v", st.HeldDeletes)
	}
	cycle(t, b)
	if got := dirEntries(t, b.Folder, "wiki"); got != 0 {
		t.Fatalf("b still has %d wiki files after confirm", got)
	}
}

// Restoring the files by hand releases the hold without anything syncing.
func TestLargeDeleteHoldClearsWhenFilesReturn(t *testing.T) {
	a := newDevice(t, "deva", nil)
	seedFiles(t, a.Folder, "wiki", 25)
	cycle(t, a)
	if err := os.RemoveAll(filepath.Join(a.Folder, "wiki")); err != nil {
		t.Fatal(err)
	}
	if res := cycle(t, a); res.HeldDeletes != 25 {
		t.Fatalf("HeldDeletes = %d, want 25", res.HeldDeletes)
	}
	seedFiles(t, a.Folder, "wiki", 25)
	res := cycle(t, a)
	if res.HeldDeletes != 0 || res.LocalOps != 0 {
		t.Fatalf("after restore: %+v", res)
	}
	if st, _ := a.Store.LoadSync(); len(st.HeldDeletes) != 0 {
		t.Fatalf("held count not cleared: %v", st.HeldDeletes)
	}
}

// At the limit is not over it, and a folder rename is a move, not a loss:
// neither is held.
func TestDeleteHoldSparesSmallDeletesAndMoves(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)
	seedFiles(t, a.Folder, "small", 20)
	seedFiles(t, a.Folder, "old", 25)
	cycle(t, a)
	cycle(t, b)

	if err := os.RemoveAll(filepath.Join(a.Folder, "small")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(a.Folder, "old"), filepath.Join(a.Folder, "new")); err != nil {
		t.Fatal(err)
	}
	res := cycle(t, a)
	if res.HeldDeletes != 0 || res.LocalOps != 20+25+25 {
		t.Fatalf("HeldDeletes=%d LocalOps=%d, want 0/70", res.HeldDeletes, res.LocalOps)
	}
	cycle(t, b)
	if s, o, n := dirEntries(t, b.Folder, "small"), dirEntries(t, b.Folder, "old"), dirEntries(t, b.Folder, "new"); s != 0 || o != 0 || n != 25 {
		t.Fatalf("b: small=%d old=%d new=%d, want 0/0/25", s, o, n)
	}
}

// Once anything is held, the hold is sticky: a narrow watcher scan over part
// of the held set, or a partial restore, sees fewer than the limit missing —
// and must still commit none of them.
func TestLargeDeleteHoldIsSticky(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)
	seedFiles(t, a.Folder, "wiki/a", 12)
	seedFiles(t, a.Folder, "wiki/b", 13)
	cycle(t, a)
	cycle(t, b)
	if err := os.RemoveAll(filepath.Join(a.Folder, "wiki")); err != nil {
		t.Fatal(err)
	}
	if res := cycle(t, a); res.HeldDeletes != 25 {
		t.Fatalf("HeldDeletes = %d, want 25", res.HeldDeletes)
	}

	// The agent recreates wiki/a with one new file: the watcher names only
	// that directory, but a hold makes the scan full, so all 25 stay held.
	write(t, a.Folder, "wiki/a/index.md", "new")
	res, err := a.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{Path: "wiki/a", Directory: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.LocalOps != 1 || res.HeldDeletes != 25 || !res.ScanFull {
		t.Fatalf("hinted scan: LocalOps=%d HeldDeletes=%d ScanFull=%v, want 1/25/true", res.LocalOps, res.HeldDeletes, res.ScanFull)
	}
	if st, _ := a.Store.LoadSync(); st.HeldDeletes[a.mountID()] != 25 {
		t.Fatalf("hinted scan changed the count: %v", st.HeldDeletes)
	}

	// Put back 6 of wiki/b's files: 19 missing is under the limit, still held.
	for i := range 6 {
		write(t, a.Folder, fmt.Sprintf("wiki/b/f%02d.md", i), fmt.Sprintf("file %d", i))
	}
	if res := cycle(t, a); res.LocalOps != 0 || res.HeldDeletes != 19 {
		t.Fatalf("partial restore: LocalOps=%d HeldDeletes=%d, want 0/19", res.LocalOps, res.HeldDeletes)
	}
	cycle(t, b)
	if got := dirEntries(t, b.Folder, "wiki/a") + dirEntries(t, b.Folder, "wiki/b"); got != 26 {
		t.Fatalf("held deletes leaked: b has %d wiki files, want 25 + index.md", got)
	}
}

// A teammate's edit to a held file during the hold survives the confirm: it
// is newer than the delete this device made, so it comes back instead.
func TestConfirmedDeleteSparesTeammateEdit(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)
	seedFiles(t, a.Folder, "wiki", 25)
	cycle(t, a)
	cycle(t, b)
	if err := os.RemoveAll(filepath.Join(a.Folder, "wiki")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	write(t, b.Folder, "wiki/f03.md", "teammate edit")
	cycle(t, b)
	cycle(t, a) // pulls the edit; the file stays missing on a (held)

	a.ConfirmDeletes = true
	if res := cycle(t, a); res.LocalOps != 24 {
		t.Fatalf("confirm: LocalOps = %d, want 24", res.LocalOps)
	}
	if got := read(t, a.Folder, "wiki/f03.md"); got != "teammate edit" {
		t.Fatalf("a wiki/f03.md = %q, want the teammate's edit back", got)
	}
	cycle(t, b)
	if got := read(t, b.Folder, "wiki/f03.md"); got != "teammate edit" {
		t.Fatalf("b wiki/f03.md = %q, the confirm deleted the teammate's edit", got)
	}
	if got := dirEntries(t, b.Folder, "wiki"); got != 1 {
		t.Fatalf("b has %d wiki files, want 1", got)
	}
}

func removeFiles(t *testing.T, folder, dir string, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		if err := os.Remove(filepath.Join(folder, dir, fmt.Sprintf("f%02d.md", i))); err != nil {
			t.Fatal(err)
		}
	}
}

// An agent that deletes in batches under the limit, one scan each, is held
// once the deletes inside the window pass it. The peer keeps the held batch,
// and --confirm-deletes releases it and starts a fresh window.
func TestDeleteHoldCountsAcrossScans(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)
	seedFiles(t, a.Folder, "wiki", 40)
	cycle(t, a)
	cycle(t, b)

	for batch, want := range []int{10, 10} { // 10 + 10 = 20: at the limit, not over it
		removeFiles(t, a.Folder, "wiki", batch*10, batch*10+10)
		if res := cycle(t, a); res.LocalOps != want || res.HeldDeletes != 0 {
			t.Fatalf("batch %d: LocalOps=%d HeldDeletes=%d, want %d/0", batch, res.LocalOps, res.HeldDeletes, want)
		}
	}
	removeFiles(t, a.Folder, "wiki", 20, 25) // 25 in the window: over it
	if res := cycle(t, a); res.LocalOps != 0 || res.HeldDeletes != 5 {
		t.Fatalf("third batch: LocalOps=%d HeldDeletes=%d, want 0/5", res.LocalOps, res.HeldDeletes)
	}
	cycle(t, b)
	if got := dirEntries(t, b.Folder, "wiki"); got != 20 {
		t.Fatalf("b has %d wiki files, want 20 (the held 5 stay)", got)
	}

	a.ConfirmDeletes = true
	if res := cycle(t, a); res.LocalOps != 5 || res.HeldDeletes != 0 {
		t.Fatalf("confirm: LocalOps=%d HeldDeletes=%d, want 5/0", res.LocalOps, res.HeldDeletes)
	}
	a.ConfirmDeletes = false
	if st, _ := a.Store.LoadSync(); len(st.RecentDeletes) != 0 {
		t.Fatalf("confirm kept the window: %v", st.RecentDeletes)
	}
	removeFiles(t, a.Folder, "wiki", 25, 40) // 15 after a confirm: a fresh window
	if res := cycle(t, a); res.LocalOps != 15 || res.HeldDeletes != 0 {
		t.Fatalf("after confirm: LocalOps=%d HeldDeletes=%d, want 15/0", res.LocalOps, res.HeldDeletes)
	}
	cycle(t, b)
	if got := dirEntries(t, b.Folder, "wiki"); got != 0 {
		t.Fatalf("b has %d wiki files, want 0", got)
	}
}

// Deletes older than the window no longer count, and moves never do.
func TestDeleteWindowExpiresAndSkipsMoves(t *testing.T) {
	a := newDevice(t, "deva", nil)
	seedFiles(t, a.Folder, "wiki", 30)
	seedFiles(t, a.Folder, "old", 25)
	cycle(t, a)

	removeFiles(t, a.Folder, "wiki", 0, 15)
	if res := cycle(t, a); res.LocalOps != 15 {
		t.Fatalf("LocalOps = %d, want 15", res.LocalOps)
	}
	// A rename of 25 files is 25 puts and 25 deletes: none of it counts.
	if err := os.Rename(filepath.Join(a.Folder, "old"), filepath.Join(a.Folder, "new")); err != nil {
		t.Fatal(err)
	}
	if res := cycle(t, a); res.HeldDeletes != 0 || res.LocalOps != 50 {
		t.Fatalf("rename: LocalOps=%d HeldDeletes=%d, want 50/0", res.LocalOps, res.HeldDeletes)
	}
	// Age the first batch out of the window.
	st, err := a.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if got := st.RecentDeleteCount(a.mountID(), 0); got != 15 {
		t.Fatalf("window holds %d deletes, want 15", got)
	}
	for i := range st.RecentDeletes[a.mountID()] {
		st.RecentDeletes[a.mountID()][i].At -= int64(deleteWindow.Seconds()) + 1
	}
	if err := a.Store.SaveSync(st); err != nil {
		t.Fatal(err)
	}
	removeFiles(t, a.Folder, "wiki", 15, 30)
	if res := cycle(t, a); res.LocalOps != 15 || res.HeldDeletes != 0 {
		t.Fatalf("after the window: LocalOps=%d HeldDeletes=%d, want 15/0", res.LocalOps, res.HeldDeletes)
	}
}

// The daemon sees an agent's batches as narrow watcher scans, one directory
// each: the window adds them up the same way.
func TestDeleteWindowCountsNarrowScans(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)
	seedFiles(t, a.Folder, "wiki/a", 15)
	seedFiles(t, a.Folder, "wiki/b", 10)
	cycle(t, a)
	cycle(t, b)
	narrow := func(dir string) *Result {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(a.Folder, dir)); err != nil {
			t.Fatal(err)
		}
		res, err := a.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{Path: dir, Directory: true}}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := narrow("wiki/a"); res.LocalOps != 15 || res.HeldDeletes != 0 {
		t.Fatalf("wiki/a: LocalOps=%d HeldDeletes=%d, want 15/0", res.LocalOps, res.HeldDeletes)
	}
	if res := narrow("wiki/b"); res.LocalOps != 0 || res.HeldDeletes != 10 {
		t.Fatalf("wiki/b: LocalOps=%d HeldDeletes=%d, want 0/10", res.LocalOps, res.HeldDeletes)
	}
	cycle(t, b)
	if got := dirEntries(t, b.Folder, "wiki/b"); got != 10 {
		t.Fatalf("held deletes reached b: wiki/b has %d files, want 10", got)
	}
}

// A watcher scan that sees the held files come back clears the hold: the
// persisted count (what `status` and the agent hook read) drops to 0 and a
// later small delete is not held by a stale sticky hold.
func TestHeldCountDropsOnHintedRestore(t *testing.T) {
	a := newDevice(t, "deva", sharedRemote(t))
	seedFiles(t, a.Folder, "wiki", 25)
	cycle(t, a)
	if err := os.RemoveAll(filepath.Join(a.Folder, "wiki")); err != nil {
		t.Fatal(err)
	}
	if res := cycle(t, a); res.HeldDeletes != 25 {
		t.Fatalf("HeldDeletes = %d, want 25", res.HeldDeletes)
	}
	seedFiles(t, a.Folder, "wiki", 25)
	hint := &ScanHint{Events: []ScanEvent{{Path: "wiki", Directory: true}}}
	if _, err := a.CycleWithScanHint(context.Background(), hint); err != nil {
		t.Fatal(err)
	}
	if st, _ := a.Store.LoadSync(); st.HeldDeletes[a.mountID()] != 0 {
		t.Fatalf("restore left a stale held count: %v", st.HeldDeletes)
	}
	if err := os.Remove(filepath.Join(a.Folder, "wiki/f00.md")); err != nil {
		t.Fatal(err)
	}
	if res := cycle(t, a); res.HeldDeletes != 0 || res.LocalOps != 1 {
		t.Fatalf("small delete after restore: LocalOps=%d HeldDeletes=%d, want 1/0", res.LocalOps, res.HeldDeletes)
	}
}

// A confirm whose winner lookup fails keeps the path held and mints no
// delete: an unknown winner may be a teammate's newer put.
func TestConfirmedDeleteHeldOnLookupError(t *testing.T) {
	a := newDevice(t, "deva", nil)
	seedFiles(t, a.Folder, "wiki", 25)
	cycle(t, a)
	if err := os.RemoveAll(filepath.Join(a.Folder, "wiki")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)

	orig := lookupWinner
	lookupWinner = func(*store.Store, string) (journal.Op, bool, error) {
		return journal.Op{}, false, errors.New("disk I/O error")
	}
	a.ConfirmDeletes = true
	res := cycle(t, a)
	lookupWinner = orig
	if res.LocalOps != 0 || res.HeldDeletes != 25 {
		t.Fatalf("confirm on lookup error: LocalOps=%d HeldDeletes=%d, want 0/25", res.LocalOps, res.HeldDeletes)
	}
	if res = cycle(t, a); res.LocalOps != 25 || res.HeldDeletes != 0 {
		t.Fatalf("retry: LocalOps=%d HeldDeletes=%d, want 25/0", res.LocalOps, res.HeldDeletes)
	}
}
