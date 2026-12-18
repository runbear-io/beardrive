package store

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

func ageBlobs(t *testing.T, s *Store, shas ...string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	for _, sha := range shas {
		if err := os.Chtimes(s.BlobPath(sha), old, old); err != nil {
			t.Fatal(err)
		}
	}
}

func putOp(dev string, seq int64, path, blob, base string) journal.Op {
	return journal.Op{
		Seq: seq, Lamport: seq, Time: time.Unix(1700000000+seq, 0).UTC(), Device: dev,
		Kind: journal.KindPut, Path: path, Blob: blob, Base: base, Size: 1,
	}
}

// The index-lookup and full-table strategies answer the same keep rule on
// random volumes: lazy and paused mounts, unpushed ops with their bases and
// path histories, shared blobs, and history blobs no winner names.
func TestPruneKeepSetLookupMatchesScan(t *testing.T) {
	for seed := int64(1); seed <= 40; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(uint64(seed), 420))
			s := openTestStore(t)
			var blobs []string
			for i := range 12 {
				sha, _, err := s.PutBlobBytes([]byte(fmt.Sprintf("c%d-%d", seed, i)))
				if err != nil {
					t.Fatal(err)
				}
				blobs = append(blobs, sha)
			}
			pick := func() string { return blobs[r.IntN(len(blobs))] }
			var ops []journal.Op
			for seq := int64(1); seq <= 30; seq++ {
				base := ""
				if r.IntN(3) == 0 {
					base = pick()
				}
				ops = append(ops, putOp("dev-a", seq, fmt.Sprintf("f%d.txt", r.IntN(10)), pick(), base))
			}
			if err := s.AppendOps("dev-a", ops); err != nil {
				t.Fatal(err)
			}
			pushed := int64(r.IntN(31))
			if err := s.SaveSync(SyncState{Device: "dev-a", Lamport: 30, PushedSeq: pushed, PushedOps: pushed}); err != nil {
				t.Fatal(err)
			}
			fold, err := s.ReplayFoldReadOnly()
			if err != nil {
				t.Fatal(err)
			}
			var policies []MountPolicy
			for m := range 3 {
				id := fmt.Sprintf("m%d", m)
				cache := map[string]CachedFile{}
				for rel, fs := range fold.Target {
					if r.IntN(2) == 0 {
						cache[rel] = CachedFile{Blob: fs.Blob, Size: fs.Size}
					}
				}
				if err := s.SaveCache(id, cache); err != nil {
					t.Fatal(err)
				}
				skip := fmt.Sprintf("f%d.txt", r.IntN(10))
				policies = append(policies, MountPolicy{
					MountID:   id,
					Paused:    r.IntN(4) == 0,
					WantsPath: func(rel string, _ int64) bool { return rel != skip },
				})
			}
			lookup, err := s.pruneKeepSet(blobs, "dev-a", policies)
			if err != nil {
				t.Fatal(err)
			}
			// Add unreferenced candidates to exercise the dense plan on
			// exactly the same volume, with the same expected live set.
			dense := append([]string(nil), blobs...)
			for i := range len(ops) {
				dense = append(dense, fmt.Sprintf("%064x", i))
			}
			scan, err := s.pruneKeepSet(dense, "dev-a", policies)
			if err != nil {
				t.Fatal(err)
			}
			for _, sha := range blobs {
				if lookup[sha] != scan[sha] {
					t.Fatalf("blob %s: lookup keep=%v, scan keep=%v", sha[:8], lookup[sha], scan[sha])
				}
			}
		})
	}
}

// One blob that is the winner at more paths than fit in a single IN list:
// it stays while any wanted path lacks it, and goes once every path has it.
func TestPruneSharedBlobFanout(t *testing.T) {
	s := openTestStore(t)
	sha, _, err := s.PutBlobBytes([]byte("shared"))
	if err != nil {
		t.Fatal(err)
	}
	n := blobQueryChunk + 201
	var ops []journal.Op
	cache := map[string]CachedFile{}
	for i := range n {
		rel := fmt.Sprintf("d/f%04d", i)
		ops = append(ops, putOp("dev-a", int64(i+1), rel, sha, ""))
		if i != n-1 {
			cache[rel] = CachedFile{Blob: sha, Size: 1}
		}
	}
	if err := s.AppendOps("dev-a", ops); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveSync(SyncState{Device: "dev-a", Lamport: int64(n), PushedSeq: int64(n), PushedOps: int64(n)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCache("mA", cache); err != nil {
		t.Fatal(err)
	}
	ageBlobs(t, s, sha)
	policies := []MountPolicy{{MountID: "mA"}}
	if removed, _, err := s.PruneBlobsWithPolicy("dev-a", policies, nil, time.Minute, true); err != nil || removed != 0 {
		t.Fatalf("removed %d (%v), want the blob kept for the unmaterialized path", removed, err)
	}
	cache[fmt.Sprintf("d/f%04d", n-1)] = CachedFile{Blob: sha, Size: 1}
	if err := s.SaveCache("mA", cache); err != nil {
		t.Fatal(err)
	}
	if removed, _, err := s.PruneBlobsWithPolicy("dev-a", policies, nil, time.Minute, true); err != nil || removed != 1 {
		t.Fatalf("removed %d (%v), want the fully materialized blob pruned", removed, err)
	}
}

// An inventory prunes only in the store that took it, and only the files it
// saw: one restaged since the walk is left alone even with no minimum age.
func TestPruneBlobInventoryGuards(t *testing.T) {
	a, b := openTestStore(t), openTestStore(t)
	sha, _, err := a.PutBlobBytes([]byte("orphan"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := b.PutBlobBytes([]byte("orphan")); err != nil {
		t.Fatal(err)
	}
	inv, err := a.ScanBlobs()
	if err != nil || inv.Len() != 1 {
		t.Fatalf("ScanBlobs = %d files, %v", inv.Len(), err)
	}
	if _, _, err := b.PruneBlobInventory(inv, "dev-a", nil, nil, 0, false); err != errForeignInventory {
		t.Fatalf("foreign inventory: err = %v, want errForeignInventory", err)
	}
	if !b.HasBlob(sha) {
		t.Fatal("a foreign inventory deleted a blob")
	}

	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(a.BlobPath(sha), later, later); err != nil {
		t.Fatal(err)
	}
	if removed, _, err := a.PruneBlobInventory(inv, "dev-a", nil, nil, 0, false); err != nil || removed != 0 || !a.HasBlob(sha) {
		t.Fatalf("restaged blob: removed %d (%v), present=%v", removed, err, a.HasBlob(sha))
	}

	inv, err = a.ScanBlobs()
	if err != nil {
		t.Fatal(err)
	}
	if removed, _, err := a.PruneBlobInventory(inv, "dev-a", nil, nil, 0, false); err != nil || removed != 1 || a.HasBlob(sha) {
		t.Fatalf("unreferenced blob: removed %d (%v), present=%v", removed, err, a.HasBlob(sha))
	}
}

// An empty blobs/ needs no keep set; the legacy backup is still aged out
// exactly as before.
func TestPruneEmptyInventoryCleansOldBackup(t *testing.T) {
	s := openTestStore(t)
	bak := filepath.Join(s.Dir(), "legacy-v020.bak")
	if err := os.MkdirAll(bak, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(bak, old, old); err != nil {
		t.Fatal(err)
	}
	if removed, _, err := s.PruneBlobsWithPolicy("dev-a", nil, nil, 0, false); err != nil || removed != 0 {
		t.Fatalf("minAge 0: removed %d, %v", removed, err)
	}
	if _, err := os.Stat(bak); err != nil {
		t.Fatalf("minAge 0 must not clean the backup: %v", err)
	}
	if _, _, err := s.PruneBlobsWithPolicy("dev-a", nil, nil, time.Minute, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bak); err != nil {
		t.Fatalf("a dry run must not clean the backup: %v", err)
	}
	if _, _, err := s.PruneBlobsWithPolicy("dev-a", nil, nil, time.Minute, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bak); !os.IsNotExist(err) {
		t.Fatalf("old backup survived: %v", err)
	}
}
