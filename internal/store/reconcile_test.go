package store

import (
	"fmt"
	"maps"
	"testing"

	"github.com/runbear-io/beardrive/internal/journal"
)

func TestReconcileStampRejectsStaleAndInterruptedCycles(t *testing.T) {
	s := openTestStore(t)
	if err := s.SaveCache("m", map[string]CachedFile{"a": {Blob: "old"}}); err != nil {
		t.Fatal(err)
	}
	other, err := Open(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	mark := func() {
		t.Helper()
		if err := s.MarkReconciled("m", "policy"); err != nil {
			t.Fatal(err)
		}
	}
	ready := func() bool { return s.BeginReconcile("m", "policy", true) }
	if ready() {
		t.Fatal("a new session must reconcile before using partial reads")
	}
	mark()
	if !ready() || ready() {
		t.Fatal("an interrupted cycle reused the prior stamp")
	}
	mark()
	if s.BeginReconcile("m", "changed", true) || ready() {
		t.Fatal("changed policy reused the prior stamp")
	}
	mark()
	if s.BeginReconcile("m", "policy", false) || ready() {
		t.Fatal("a failed full reconciliation left a usable stamp")
	}
	mark()
	if err := other.ApplyCacheDelta("m", nil, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if ready() {
		t.Fatal("a different writer changed the mount")
	}
	mark()
	if err := other.AppendRemoteOps("peer", []journal.Op{{Seq: 1, Lamport: 1, Kind: journal.KindDelete, Path: "a"}}); err != nil {
		t.Fatal(err)
	}
	if ready() {
		t.Fatal("a different writer changed the fold")
	}
}

func TestReconcilePreservesSiblingFold(t *testing.T) {
	s := openTestStore(t)
	if err := s.AppendRemoteOps("peer", []journal.Op{{Seq: 1, Lamport: 1, Kind: journal.KindPut, Path: "a", Blob: "v1"}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"eager", "lazy"} {
		if err := s.SaveCache(id, map[string]CachedFile{"a": {Blob: "v1"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ReplayFoldReadOnly(); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkReconciled("eager", "policy"); err != nil {
		t.Fatal(err)
	}
	if !s.BeginReconcile("eager", "policy", true) {
		t.Fatal("expected a partial comparison")
	}
	if !s.cachedFoldOK || s.cachedFold.Target["a"].Blob != "v1" {
		t.Fatal("reconciling the eager mount evicted its sibling's fold")
	}
}

func TestReplayPathsAndSlotsAcrossPages(t *testing.T) {
	s := openTestStore(t)
	ops := make([]journal.Op, 1003)
	paths := make(map[string]bool)
	for i := range ops {
		seq := int64(i + 1)
		path := fmt.Sprintf("p/%d", i)
		ops[i] = journal.Op{Seq: seq, Lamport: seq, Kind: journal.KindPut, Path: path, Blob: path, Mode: 0644, Size: seq}
		if i != 1 {
			paths[path] = true
		}
	}
	if err := s.AppendRemoteOps("peer", ops[:1002]); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendRemoteOps("other", []journal.Op{{Seq: 1003, Lamport: 1003, Kind: journal.KindDelete, Path: "p/0"}}); err != nil {
		t.Fatal(err)
	}
	slots, err := s.ExistingSlots("peer", ops)
	if err != nil || len(slots) != 1002 || slots[1003] || !slots[1002] {
		t.Fatalf("peer sequence lookup crossed a device or page boundary: %d entries, err=%v", len(slots), err)
	}
	full, err := s.ReplayFold()
	if err != nil {
		t.Fatal(err)
	}
	delete(full.Target, "p/1")
	partial, err := s.ReplayPaths(paths)
	if err != nil || !maps.Equal(partial.Target, full.Target) || partial.TotalOps != full.TotalOps || partial.MaxLamport != full.MaxLamport {
		t.Fatalf("partial replay disagrees with the selected full fold: %d entries, err=%v", len(partial.Target), err)
	}
	meta, err := s.ReplayPaths(map[string]bool{})
	if err != nil || len(meta.Target) != 0 || meta.TotalOps != full.TotalOps {
		t.Fatalf("empty selection: %d entries, %d ops, err=%v", len(meta.Target), meta.TotalOps, err)
	}
}

func TestCacheAtAndSubtreeMatchImmutableSnapshot(t *testing.T) {
	s := openTestStore(t)
	cf := CachedFile{Blob: "blob", Mode: 0755, Size: 2, MTimeNS: 55, Dev: ^uint64(0), Ino: 1 << 63}
	files := map[string]CachedFile{"a%_/one": cf, "a%_/two/link": {Link: "../one"}}
	cache := maps.Clone(files)
	cache["a%_0/sibling"] = cf
	cache["abc/sibling"] = cf
	if err := s.SaveCache("m", cache); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCache("other", map[string]CachedFile{"a%_/extra": cf}); err != nil {
		t.Fatal(err)
	}
	before, err := s.LoadCacheReadOnly("m")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.MarkReconciled("m", "policy"); err != nil || !s.BeginReconcile("m", "policy", true) {
		t.Fatalf("could not start a partial comparison: %v", err)
	}
	sub, err := s.Subtree("m", "a%_")
	if err != nil || !maps.Equal(sub, files) {
		t.Fatalf("literal subtree = %v, err=%v", sub, err)
	}
	for path, want := range files {
		got, ok, err := s.CacheAt("m", path)
		if err != nil || !ok || got != want {
			t.Fatalf("%q = %+v, found=%t, err=%v", path, got, ok, err)
		}
	}
	if err := s.ApplyCacheDelta("m", nil, []string{"a%_/one"}); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.CacheAt("m", "a%_/one"); err != nil || ok || !maps.Equal(before, cache) {
		t.Fatalf("deleted entry remained visible or changed prior snapshot: %v", err)
	}
}
