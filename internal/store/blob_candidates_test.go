package store

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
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

// The path-ordered and full-table strategies both answer the policy rule a
// plain Go reading of the fold and the mount caches gives, on random volumes
// with several mounts (paused, lazy by size, pinned, filtered), shared blobs,
// history blobs no winner names, duplicate candidates, and enough paths to
// cross the query chunk size. WinnersForBlobs agrees with the fold too.
func TestKeepPolicyNeedsMatchesOracle(t *testing.T) {
	for seed := uint64(1); seed <= 30; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 422))
			nPaths := 12
			if seed%5 == 0 {
				nPaths = 2*blobQueryChunk + 37
			}
			s := openTestStore(t)
			var blobs []string
			for i := range 2 + nPaths/8 {
				sha, _, err := s.PutBlobBytes([]byte(fmt.Sprintf("c%d-%d", seed, i)))
				if err != nil {
					t.Fatal(err)
				}
				blobs = append(blobs, sha)
			}
			pick := func() string { return blobs[r.IntN(len(blobs))] }
			var ops []journal.Op
			for seq := int64(1); seq <= int64(2*nPaths); seq++ {
				op := putOp("dev-a", seq, fmt.Sprintf("d%d/f%d", r.IntN(3), r.IntN(nPaths)), pick(), "")
				op.Size = int64(r.IntN(200))
				if r.IntN(10) == 0 {
					op.Kind, op.Blob, op.Size = journal.KindDelete, "", 0
				}
				ops = append(ops, op)
			}
			if err := s.AppendOps("dev-a", ops); err != nil {
				t.Fatal(err)
			}
			fold, err := s.ReplayFoldReadOnly()
			if err != nil {
				t.Fatal(err)
			}
			var policies []MountPolicy
			caches := map[string]map[string]CachedFile{}
			for m := range 4 {
				id := fmt.Sprintf("m%d", m)
				cache := map[string]CachedFile{}
				for rel, fs := range fold.Target {
					switch r.IntN(3) {
					case 0:
						cache[rel] = CachedFile{Blob: fs.Blob, Size: fs.Size}
					case 1:
						cache[rel] = CachedFile{Blob: pick(), Size: fs.Size} // stale
					}
				}
				if err := s.SaveCache(id, cache); err != nil {
					t.Fatal(err)
				}
				caches[id] = cache
				p := MountPolicy{MountID: id, Paused: r.IntN(5) == 0}
				switch m {
				case 1:
					p.LazyEnabled, p.LazyThreshold, p.LazyPinned = true, 100, []string{"d1"}
				case 2:
					skip := fmt.Sprintf("d%d/", r.IntN(3))
					p.WantsPath = func(rel string, _ int64) bool { return !strings.HasPrefix(rel, skip) }
				}
				policies = append(policies, p)
			}

			wantKeep, wantGrace := map[string]bool{}, map[string]bool{}
			for rel, fs := range fold.Target {
				if fs.Blob == "" {
					continue
				}
				for _, p := range policies {
					if p.Paused {
						continue
					}
					if !p.wants(rel, fs.Size) {
						wantGrace[fs.Blob] = true
						continue
					}
					if c, ok := caches[p.MountID][rel]; !ok || c.Blob != fs.Blob {
						wantKeep[fs.Blob] = true
					}
				}
			}

			candidates := append(append([]string(nil), blobs...), blobs[0], fmt.Sprintf("%064x", seed))
			for _, scan := range []bool{false, true} {
				tx, err := s.db.r.Begin()
				if err != nil {
					t.Fatal(err)
				}
				keep, grace := map[string]bool{}, map[string]bool{}
				err = keepPolicyNeedsTx(tx, candidates, policies, scan, keep, grace)
				_ = tx.Rollback()
				if err != nil {
					t.Fatal(err)
				}
				for _, sha := range candidates {
					if keep[sha] != wantKeep[sha] {
						t.Fatalf("scan=%v blob %s: keep=%v, want %v", scan, sha[:8], keep[sha], wantKeep[sha])
					}
					if !keep[sha] && grace[sha] != wantGrace[sha] {
						t.Fatalf("scan=%v blob %s: lazyGrace=%v, want %v", scan, sha[:8], grace[sha], wantGrace[sha])
					}
				}
			}

			winners, err := s.WinnersForBlobs(candidates)
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]journal.FileState{}
			for rel, fs := range fold.Target {
				if fs.Blob != "" {
					want[rel] = fs
				}
			}
			if !maps.Equal(winners, want) {
				t.Fatalf("WinnersForBlobs = %d paths, want %d", len(winners), len(want))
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
