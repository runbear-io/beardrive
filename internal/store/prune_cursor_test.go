package store

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// pruneEligible is the oracle: the ids PruneOldOps' original full search
// (no cursor, no LIMIT) considers prunable right now.
func pruneEligible(t *testing.T, s *Store, ownDevice string, pushedSeq int64) []int64 {
	t.Helper()
	meta, err := s.readFoldMeta(s.db.r)
	if err != nil {
		t.Fatal(err)
	}
	ignDev, ignSeq := "", int64(-1)
	if meta.HasIgnorePut {
		ignDev, ignSeq = meta.LatestIgnorePut.Device, meta.LatestIgnorePut.Seq
	}
	rows, err := s.db.r.Query(`SELECT id FROM ops
		WHERE NOT (is_remote = 0 AND device = ? AND seq > ?)
		  AND NOT (device = ? AND seq = ?)
		  AND NOT EXISTS (
			SELECT 1 FROM fold_winners fw
			WHERE fw.path = ops.path AND fw.device = ops.device AND fw.seq = ops.seq
		  )
		ORDER BY id`, ownDevice, pushedSeq, ignDev, ignSeq)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

func allOpIDs(t *testing.T, s *Store) []int64 {
	t.Helper()
	rows, err := s.db.r.Query(`SELECT id FROM ops ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

func foldMetaRow(t *testing.T, s *Store) string {
	t.Helper()
	var total, gen, drainedID, drainedSeq, drainedGen int64
	var dev string
	if err := s.db.r.QueryRow(`SELECT total_ops, fold_gen, drained_id, drained_device, drained_seq, drained_gen FROM fold_meta WHERE id = 1`).
		Scan(&total, &gen, &drainedID, &dev, &drainedSeq, &drainedGen); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("total=%d gen=%d drained=%d/%s/%d/%d", total, gen, drainedID, dev, drainedSeq, drainedGen)
}

func cursorValid(t *testing.T, s *Store) bool {
	t.Helper()
	st, err := readPruneState(s.db.r)
	if err != nil {
		t.Fatal(err)
	}
	return st.cursor.gen == st.gen
}

func pcBlob(n int) string { return fmt.Sprintf("%064x", n) }

// pruneAndCheck runs one PruneOldOps pass with keepRecent 0 and checks it
// against the oracle: it deletes exactly the oracle's eligible ids when they
// fit in batch, only eligible ids otherwise, and keeps total_ops and the
// per-device op counts equal to the table.
func pruneAndCheck(t *testing.T, s *Store, own string, pushedSeq int64, batch int) {
	t.Helper()
	want := pruneEligible(t, s, own, pushedSeq)
	before := allOpIDs(t, s)
	n, err := s.PruneOldOps(own, pushedSeq, 0, batch)
	if err != nil {
		t.Fatal(err)
	}
	after := allOpIDs(t, s)
	var deleted []int64
	for _, id := range before {
		if _, ok := slices.BinarySearch(after, id); !ok {
			deleted = append(deleted, id)
		}
	}
	if int64(len(deleted)) != n {
		t.Fatalf("PruneOldOps reported %d, deleted %d", n, len(deleted))
	}
	for _, id := range deleted {
		if _, ok := slices.BinarySearch(want, id); !ok {
			t.Fatalf("deleted ineligible op id %d (eligible %v)", id, want)
		}
	}
	if len(want) <= batch && len(deleted) != len(want) {
		t.Fatalf("deleted %v, want every eligible %v", deleted, want)
	}
	meta, err := s.readFoldMeta(s.db.r)
	if err != nil {
		t.Fatal(err)
	}
	if meta.TotalOps != len(after) {
		t.Fatalf("total_ops = %d, COUNT(*) = %d", meta.TotalOps, len(after))
	}
	rows, err := s.db.r.Query(`SELECT h.device, h.op_count, (SELECT COUNT(*) FROM ops o WHERE o.device = h.device) FROM device_heads h`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var dev string
		var stored, actual int64
		if err := rows.Scan(&dev, &stored, &actual); err != nil {
			t.Fatal(err)
		}
		if stored != actual {
			t.Fatalf("device_heads[%s].op_count = %d, COUNT(*) = %d", dev, stored, actual)
		}
	}
}

// TestPruneCursorMatchesFullSearch interleaves peer and own appends, pushes,
// lowered cutoffs, owner changes, ignore puts and small batches, and checks
// every pass against the full-search oracle.
func TestPruneCursorMatchesFullSearch(t *testing.T) {
	s := openTestStore(t)
	rng := rand.New(rand.NewPCG(420, 1))
	now := time.Unix(1_800_000_000, 0).UTC()
	own := "own"
	peers := []string{"peer-a", "peer-b"}
	seqs := map[string]int64{}
	var lamport, pushed int64
	nextOp := func(dev string) journal.Op {
		seqs[dev]++
		lamport++
		path := fmt.Sprintf("f%02d.md", rng.IntN(24))
		if rng.IntN(20) == 0 {
			path = ".bdriveignore"
		}
		kind := journal.KindPut
		if rng.IntN(8) == 0 {
			kind = journal.KindDelete
		}
		op := journal.Op{Device: dev, Seq: seqs[dev], Lamport: lamport, Time: now.Add(time.Duration(lamport) * time.Second), Kind: kind, Path: path}
		if kind == journal.KindPut {
			op.Blob, op.Size = pcBlob(int(lamport)), lamport
		}
		return op
	}
	incremental := 0
	for range 400 {
		switch r := rng.IntN(10); {
		case r < 5:
			dev := peers[rng.IntN(len(peers))]
			batch := make([]journal.Op, 1+rng.IntN(3))
			for i := range batch {
				batch[i] = nextOp(dev)
			}
			if err := s.AppendRemoteOps(dev, batch); err != nil {
				t.Fatal(err)
			}
		case r < 8:
			if err := s.AppendOps(own, []journal.Op{nextOp(own)}); err != nil {
				t.Fatal(err)
			}
		default:
			pushed = min(seqs[own], pushed+int64(1+rng.IntN(3)))
		}
		cutoff, owner := pushed, own
		switch rng.IntN(25) {
		case 0:
			cutoff = max(0, pushed-2) // a lowered cutoff must not reuse the proof
		case 1:
			owner = "someone-else" // nor a different owner
		}
		st, err := readPruneState(s.db.r)
		if err != nil {
			t.Fatal(err)
		}
		if st.incremental(owner, cutoff) {
			incremental++
		}
		batch := 1000
		if rng.IntN(6) == 0 {
			batch = 1 + rng.IntN(3) // a full batch must leave the cursor invalid
		}
		pruneAndCheck(t, s, owner, cutoff, batch)
	}
	if incremental < 100 {
		t.Fatalf("only %d of 400 passes ran incrementally; the cursor is not being kept", incremental)
	}
}

func TestPruneCursorFullBatchInvalidates(t *testing.T) {
	s := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	var ops []journal.Op
	for i := int64(1); i <= 10; i++ {
		ops = append(ops, journal.Op{Device: "peer", Seq: i, Lamport: i, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(int(i)), Size: i})
	}
	if err := s.AppendRemoteOps("peer", ops); err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneOldOps("own", 0, 0, 3); err != nil || n != 3 {
		t.Fatalf("PruneOldOps = %d, %v; want 3", n, err)
	}
	if cursorValid(t, s) {
		t.Fatal("a batch that hit its LIMIT left the cursor valid")
	}
	pruneAndCheck(t, s, "own", 0, 1000)
	if got := pruneEligible(t, s, "own", 0); len(got) != 0 {
		t.Fatalf("eligible after drain = %v", got)
	}
	if !cursorValid(t, s) {
		t.Fatal("a short batch did not record the cursor")
	}
}

// TestPruneCursorNoOpWritesNothing: with nothing new since the last pass, a
// prune leaves fold_meta, the fold cache and the WAL untouched.
func TestPruneCursorNoOpWritesNothing(t *testing.T) {
	s := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	if err := s.AppendRemoteOps("peer", []journal.Op{
		{Device: "peer", Seq: 1, Lamport: 1, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(1), Size: 1},
		{Device: "peer", Seq: 2, Lamport: 2, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(2), Size: 2},
	}); err != nil {
		t.Fatal(err)
	}
	pruneAndCheck(t, s, "own", 0, 1000)
	if _, err := s.ReplayFoldReadOnly(); err != nil {
		t.Fatal(err)
	}
	wal := filepath.Join(s.dbDir(), "volume.db-wal")
	walBefore, _ := os.Stat(wal)
	rowBefore := foldMetaRow(t, s)
	for range 3 {
		if n, err := s.PruneOldOps("own", 0, 0, 1000); err != nil || n != 0 {
			t.Fatalf("no-op PruneOldOps = %d, %v", n, err)
		}
	}
	if got := foldMetaRow(t, s); got != rowBefore {
		t.Fatalf("no-op prune rewrote fold_meta:\n before %s\n after  %s", rowBefore, got)
	}
	if walBefore != nil {
		if walAfter, err := os.Stat(wal); err == nil && walAfter.Size() != walBefore.Size() {
			t.Fatalf("no-op prune grew the WAL %d -> %d", walBefore.Size(), walAfter.Size())
		}
	}
	s.mu.Lock()
	cached := s.cachedFoldOK
	s.mu.Unlock()
	if !cached {
		t.Fatal("prune invalidated the fold cache")
	}
}

// TestPruneKeepsFoldCacheWithFreshTotal: a prune changes total_ops but no
// winner, so a cached fold must still report the current count.
func TestPruneKeepsFoldCacheWithFreshTotal(t *testing.T) {
	s := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	var ops []journal.Op
	for i := int64(1); i <= 5; i++ {
		ops = append(ops, journal.Op{Device: "peer", Seq: i, Lamport: i, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(int(i)), Size: i})
	}
	if err := s.AppendRemoteOps("peer", ops); err != nil {
		t.Fatal(err)
	}
	before, err := s.ReplayFoldReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.PruneOldOps("own", 0, 0, 1000); err != nil || n != 4 {
		t.Fatalf("PruneOldOps = %d, %v; want 4", n, err)
	}
	after, err := s.ReplayFoldReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	if before.TotalOps != 5 || after.TotalOps != 1 {
		t.Fatalf("TotalOps before/after = %d/%d, want 5/1", before.TotalOps, after.TotalOps)
	}
	if after.Target["a.md"].Blob != pcBlob(5) {
		t.Fatalf("winner = %+v", after.Target["a.md"])
	}
}

// TestPruneCursorResetByOtherWriters: snapshot, rebase, eviction and an
// older binary's REPLACE of fold_meta each void the proof, and the next pass
// still matches the oracle.
func TestPruneCursorResetByOtherWriters(t *testing.T) {
	now := time.Unix(1_800_000_000, 0).UTC()
	seed := func(t *testing.T) *Store {
		s := openTestStore(t)
		if err := s.AppendRemoteOps("peer", []journal.Op{
			{Device: "peer", Seq: 1, Lamport: 1, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(1), Size: 1},
			{Device: "peer", Seq: 2, Lamport: 2, Time: now, Kind: journal.KindPut, Path: "b.md", Blob: pcBlob(2), Size: 1},
		}); err != nil {
			t.Fatal(err)
		}
		if err := s.AppendOps("own", []journal.Op{
			{Device: "own", Seq: 1, Lamport: 3, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(3), Size: 1},
			{Device: "own", Seq: 2, Lamport: 4, Time: now, Kind: journal.KindPut, Path: "c.md", Blob: pcBlob(4), Size: 1},
		}); err != nil {
			t.Fatal(err)
		}
		pruneAndCheck(t, s, "own", 1, 1000)
		if !cursorValid(t, s) {
			t.Fatal("drained pass did not record the cursor")
		}
		return s
	}
	cases := []struct {
		name  string
		write func(t *testing.T, s *Store)
	}{
		{"snapshot", func(t *testing.T, s *Store) {
			if err := s.ApplySnapshotOps([]journal.Op{
				{Device: "peer", Seq: 3, Lamport: 5, Time: now, Kind: journal.KindPut, Path: "b.md", Blob: pcBlob(5), Size: 1},
			}, 3, 5, "own", 2, ""); err != nil {
				t.Fatal(err)
			}
		}},
		{"rebase", func(t *testing.T, s *Store) {
			if _, _, err := s.RebaseUnpushedOpsForSeq("own", 1, 10); err != nil {
				t.Fatal(err)
			}
		}},
		{"evict", func(t *testing.T, s *Store) { s.EvictPeerJournals("own") }},
		{"legacy replace", func(t *testing.T, s *Store) {
			// The schema-2 writeFoldMetaTx, which names no cursor column.
			if _, err := s.db.w.Exec(`INSERT OR REPLACE INTO fold_meta(
				id, total_ops, max_lamport, has_ignore_put, ignore_put_json,
				has_ignore_winner, ignore_winner_json, fold_gen
			) SELECT 1, total_ops, max_lamport, has_ignore_put, ignore_put_json,
				has_ignore_winner, ignore_winner_json, fold_gen + 1 FROM fold_meta WHERE id = 1`); err != nil {
				t.Fatal(err)
			}
		}},
		{"ignore put", func(t *testing.T, s *Store) {
			if err := s.AppendRemoteOps("peer", []journal.Op{
				{Device: "peer", Seq: 9, Lamport: 9, Time: now, Kind: journal.KindPut, Path: ".bdriveignore", Blob: pcBlob(9), Size: 1},
			}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := seed(t)
			tc.write(t, s)
			if cursorValid(t, s) {
				t.Fatalf("%s left the prune cursor valid", tc.name)
			}
			pruneAndCheck(t, s, "own", 2, 1000)
			if got := pruneEligible(t, s, "own", 2); len(got) != 0 {
				t.Fatalf("eligible after pass = %v", got)
			}
		})
	}
}

func downgradeCursorSchema(t *testing.T, s *Store) {
	t.Helper()
	for _, c := range pruneCursorColumns {
		if _, err := s.db.w.Exec(`ALTER TABLE fold_meta DROP COLUMN ` + c.name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.w.Exec(`PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
}

// TestPruneCursorLegacyUpgrade: a schema-2 volume gains the cursor columns
// invalid, its ops stay intact, and counters it carried wrong are recounted
// once, since the delta-maintained counters never recount after that.
func TestPruneCursorLegacyUpgrade(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "volume")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	if err := s.AppendRemoteOps("peer", []journal.Op{
		{Device: "peer", Seq: 1, Lamport: 1, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(1), Size: 1},
		{Device: "peer", Seq: 2, Lamport: 2, Time: now, Kind: journal.KindPut, Path: "a.md", Blob: pcBlob(2), Size: 1},
	}); err != nil {
		t.Fatal(err)
	}
	downgradeCursorSchema(t, s)
	// Drift in both directions: op_count 0 would hide peer from Devices.
	if _, err := s.db.w.Exec(`UPDATE fold_meta SET total_ops = 999 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.w.Exec(`UPDATE device_heads SET op_count = 0 WHERE device = 'peer'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var ver int
	if err := s.db.r.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil || ver != currentSchemaVersion {
		t.Fatalf("user_version = %d, %v", ver, err)
	}
	if cursorValid(t, s) {
		t.Fatal("upgraded volume starts with a valid cursor")
	}
	var total, peerCount int64
	if err := s.db.r.QueryRow(`SELECT total_ops FROM fold_meta WHERE id = 1`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if err := s.db.r.QueryRow(`SELECT op_count FROM device_heads WHERE device = 'peer'`).Scan(&peerCount); err != nil {
		t.Fatal(err)
	}
	if total != 2 || peerCount != 2 {
		t.Fatalf("after upgrade total_ops = %d, peer op_count = %d; want 2, 2", total, peerCount)
	}
	if devs, err := s.Devices(); err != nil || !slices.Contains(devs, "peer") {
		t.Fatalf("Devices = %v, %v; want peer listed", devs, err)
	}
	pruneAndCheck(t, s, "own", 0, 1000)
	if len(allOpIDs(t, s)) != 1 {
		t.Fatalf("ops after prune = %v", allOpIDs(t, s))
	}
}

// TestPruneConcurrentReaders: folds read while appends and prunes run see a
// consistent winner map and never a total below the winners they hold.
func TestPruneConcurrentReaders(t *testing.T) {
	s := openTestStore(t)
	now := time.Unix(1_800_000_000, 0).UTC()
	stop := make(chan struct{})
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				res, err := s.ReplayFoldReadOnly()
				if err != nil {
					errs <- err
					return
				}
				if res.TotalOps < len(res.Target) {
					errs <- fmt.Errorf("TotalOps %d < winners %d", res.TotalOps, len(res.Target))
					return
				}
			}
		}()
	}
	for i := int64(1); i <= 200; i++ {
		if err := s.AppendRemoteOps("peer", []journal.Op{{
			Device: "peer", Seq: i, Lamport: i, Time: now, Kind: journal.KindPut,
			Path: fmt.Sprintf("f%d.md", i%7), Blob: pcBlob(int(i)), Size: i,
		}}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.PruneOldOps("own", 0, 0, 1000); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if got := pruneEligible(t, s, "own", 0); len(got) != 0 {
		t.Fatalf("eligible after run = %v", got)
	}
}
