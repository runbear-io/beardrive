package syncer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// freePair is lazyPair with B holding docs/big.html on disk (opened), synced.
func freePair(t *testing.T) (a, b *Session) {
	t.Helper()
	a, b = lazyPair(t)
	if _, err := b.Hydrate(context.Background(), []string{"docs/big.html"}); err != nil {
		t.Fatal(err)
	}
	cycle(t, b)
	cycle(t, a)
	return a, b
}

// opCounts is how many ops each device's own journal holds.
func opCounts(t *testing.T, devs ...*Session) []int {
	t.Helper()
	var out []int
	for _, d := range devs {
		ops, err := d.Store.DeviceOps(d.Device.ID)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, len(ops))
	}
	return out
}

func sameCounts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func free1(t *testing.T, s *Session, rel string) FreeResult {
	t.Helper()
	res, err := s.Free([]string{rel})
	if err != nil {
		t.Fatalf("Free(%s): %v", rel, err)
	}
	if len(res) != 1 {
		t.Fatalf("Free(%s) = %+v, want one result", rel, res)
	}
	return res[0]
}

func tracked(t *testing.T, s *Session, rel string) bool {
	t.Helper()
	_, ok, err := s.Store.CacheAt(s.mountID(), rel)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// asides lists the Free leftovers in the working folder.
func asides(t *testing.T, s *Session) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(s.Folder, func(p string, d os.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), freeAsidePrefix) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func TestFree_CleanFileJournalsNothing(t *testing.T) {
	a, b := freePair(t)
	before := opCounts(t, a, b)
	r := free1(t, b, "docs/big.html")
	if !r.Freed {
		t.Fatalf("Free refused a clean file: %s", r.Reason)
	}
	if onDisk(b, "docs/big.html") || tracked(t, b, "docs/big.html") {
		t.Fatal("freed file still on disk or tracked")
	}
	for range 2 {
		cycle(t, b)
		cycle(t, a)
	}
	if after := opCounts(t, a, b); !sameCounts(before, after) {
		t.Fatalf("free journaled ops: %v -> %v", before, after)
	}
	if onDisk(b, "docs/big.html") {
		t.Fatal("a cycle downloaded the freed file again")
	}
	if read(t, a.Folder, "docs/big.html") != big("v1") {
		t.Fatal("peer lost the file")
	}
	if l := asides(t, b); len(l) != 0 {
		t.Fatalf("aside left behind: %v", l)
	}
	// It reads like any on-hub file, and opens again.
	ix, _ := b.LoadIndex()
	if ix.Materialized("docs/big.html") {
		t.Fatal("index still reports the file materialized")
	}
	if _, err := b.Hydrate(context.Background(), []string{"docs/big.html"}); err != nil || read(t, b.Folder, "docs/big.html") != big("v1") {
		t.Fatalf("reopen after free: %v", err)
	}
}

func TestFree_PeerEditStaysOnHub(t *testing.T) {
	a, b := freePair(t)
	if r := free1(t, b, "docs/big.html"); !r.Freed {
		t.Fatal(r.Reason)
	}
	bOps := opCounts(t, b)
	write(t, a.Folder, "docs/big.html", big("v2"))
	cycle(t, a)
	cycle(t, b)
	cycle(t, a)
	if onDisk(b, "docs/big.html") {
		t.Fatal("peer's edit to a freed file was downloaded")
	}
	if got := opCounts(t, b); !sameCounts(bOps, got) {
		t.Fatalf("B journaled ops after free: %v -> %v", bOps, got)
	}
	win, ok, _ := b.Store.LookupWinner("docs/big.html")
	if !ok || win.Blob != sha(big("v2")) {
		t.Fatalf("B's fold lost the peer's edit: %+v", win)
	}
	if read(t, a.Folder, "docs/big.html") != big("v2") {
		t.Fatal("peer's edit reverted")
	}
}

func TestFree_Refuses(t *testing.T) {
	ctx := context.Background()
	refused := func(t *testing.T, b *Session, rel, want string) {
		t.Helper()
		r := free1(t, b, rel)
		if r.Freed || !strings.Contains(r.Reason, want) {
			t.Fatalf("Free(%s) = %+v, want refusal %q", rel, r, want)
		}
		if !onDisk(b, rel) || !tracked(t, b, rel) {
			t.Fatalf("refused free of %s still took it off disk", rel)
		}
	}
	t.Run("dirty", func(t *testing.T) {
		_, b := freePair(t)
		write(t, b.Folder, "docs/big.html", big("v9"))
		refused(t, b, "docs/big.html", "changed")
		if read(t, b.Folder, "docs/big.html") != big("v9") {
			t.Fatal("edit lost")
		}
	})
	t.Run("pinned", func(t *testing.T) {
		_, b := freePair(t)
		refused(t, b, "pinned/big.json", "pinned")
	})
	t.Run("small", func(t *testing.T) {
		_, b := freePair(t)
		refused(t, b, "small.md", "small")
	})
	t.Run("unpushed", func(t *testing.T) {
		_, b := freePair(t)
		write(t, b.Folder, "docs/big.html", big("v3"))
		if _, err := b.CycleWithScanHint(ctx, &ScanHint{Full: true, SkipPush: true}); err != nil {
			t.Fatal(err)
		}
		refused(t, b, "docs/big.html", "not on the hub")
	})
	t.Run("not tracked", func(t *testing.T) {
		_, b := lazyPair(t)
		r := free1(t, b, "docs/big.html")
		if r.Freed || !strings.Contains(r.Reason, "not on this device") {
			t.Fatalf("Free of an on-hub file = %+v", r)
		}
		if _, err := b.Free([]string{"nope.txt"}); err == nil {
			t.Fatal("Free of a path the project does not hold succeeded")
		}
	})
	t.Run("lazy off", func(t *testing.T) {
		_, b := freePair(t)
		setLazy(t, b, false)
		if _, err := b.Free([]string{"docs/big.html"}); err == nil || !strings.Contains(err.Error(), "lazy mode is off") {
			t.Fatalf("Free with lazy off: %v", err)
		}
		if !onDisk(b, "docs/big.html") {
			t.Fatal("lazy-off free took the file off disk")
		}
	})
}

// A folder frees its clean large files and reports the rest.
func TestFree_Folder(t *testing.T) {
	a, b := lazyPair(t)
	write(t, a.Folder, "docs/b2.html", big("b2"))
	write(t, a.Folder, "docs/tiny.md", "tiny")
	cycle(t, a)
	cycle(t, b)
	if _, err := b.Hydrate(context.Background(), []string{"docs/big.html", "docs/b2.html"}); err != nil {
		t.Fatal(err)
	}
	cycle(t, b)
	res, err := b.Free([]string{"docs"})
	if err != nil {
		t.Fatal(err)
	}
	freed := 0
	for _, r := range res {
		if r.Freed {
			freed++
		}
	}
	if freed != 2 || onDisk(b, "docs/big.html") || onDisk(b, "docs/b2.html") || !onDisk(b, "docs/tiny.md") {
		t.Fatalf("folder free = %+v", res)
	}
}

var errCrash = errors.New("injected crash")

func withFreeHook(t *testing.T, fn func(step, abs, aside string) error) {
	t.Helper()
	old := freeHook
	freeHook = fn
	t.Cleanup(func() { freeHook = old })
}

// A write that lands anywhere between the size check and the unlink survives,
// and Free refuses.
func TestFree_InjectedWriteSurvives(t *testing.T) {
	for _, step := range []string{freeStepChecked, freeStepAside, freeStepHashed, freeStepDropped} {
		t.Run(step, func(t *testing.T) {
			a, b := freePair(t)
			withFreeHook(t, func(s, abs, aside string) error {
				if s != step {
					return nil
				}
				switch step {
				case freeStepChecked, freeStepAside:
					// An editor's save at the real path.
					return os.WriteFile(abs, []byte(big("edit")), 0o644)
				default:
					// A writer holding an open fd appends into the aside.
					f, err := os.OpenFile(aside, os.O_APPEND|os.O_WRONLY, 0)
					if err != nil {
						return err
					}
					defer f.Close()
					_, err = f.WriteString("appended\n")
					return err
				}
			})
			r := free1(t, b, "docs/big.html")
			if r.Freed {
				t.Fatal("Free succeeded over a concurrent write")
			}
			want := big("edit")
			if step == freeStepHashed || step == freeStepDropped {
				want = big("v1") + "appended\n"
			}
			if got := read(t, b.Folder, "docs/big.html"); got != want {
				t.Fatalf("on disk after refusal: %q...", clip(got, 20))
			}
			freeHook = nil
			cycle(t, b)
			cycle(t, a)
			if got := read(t, a.Folder, "docs/big.html"); got != want {
				t.Fatal("the concurrent write did not reach the peer")
			}
			if d := ownDeletes(t, b); len(d) != 0 {
				t.Fatalf("journaled deletes: %v", d)
			}
			if l := asides(t, b); len(l) != 0 {
				t.Fatalf("aside left behind: %v", l)
			}
		})
	}
}

// A crash after any step leaves no op and no lost bytes on the next cycle.
func TestFree_CrashAfterEachStep(t *testing.T) {
	for _, step := range []string{freeStepChecked, freeStepAside, freeStepHashed, freeStepDropped} {
		t.Run(step, func(t *testing.T) {
			a, b := freePair(t)
			before := opCounts(t, a, b)
			withFreeHook(t, func(s, _, _ string) error {
				if s == step {
					return errCrash
				}
				return nil
			})
			if _, err := b.Free([]string{"docs/big.html"}); !errors.Is(err, errCrash) {
				t.Fatalf("want the injected crash, got %v", err)
			}
			freeHook = nil
			// A new process on the same folder and store.
			b2 := &Session{Folder: b.Folder, Store: b.Store, Device: b.Device, Backend: b.Backend}
			cycle(t, b2)
			cycle(t, a)
			cycle(t, b2)
			if after := opCounts(t, a, b2); !sameCounts(before, after) {
				t.Fatalf("crash recovery journaled ops: %v -> %v", before, after)
			}
			if l := asides(t, b2); len(l) != 0 {
				t.Fatalf("aside left behind: %v", l)
			}
			if read(t, a.Folder, "docs/big.html") != big("v1") {
				t.Fatal("peer lost the file")
			}
			if step == freeStepDropped {
				if onDisk(b2, "docs/big.html") {
					t.Fatal("free completed past the cache drop, yet the file is back")
				}
				return
			}
			if read(t, b2.Folder, "docs/big.html") != big("v1") || !tracked(t, b2, "docs/big.html") {
				t.Fatal("crashed free did not put the file back")
			}
		})
	}
}

// A conflict copy is always kept on disk (lazyUnmaterialized), so freeing one
// would only download it again.
func TestFree_RefusesConflictCopy(t *testing.T) {
	a, b := lazyPair(t)
	cp := "docs/big.html" + conflictMarker + "deva-20261220T000000Z"
	write(t, a.Folder, cp, big("lost"))
	cycle(t, a)
	cycle(t, b)
	if !onDisk(b, cp) {
		t.Fatal("conflict copy not materialized")
	}
	r := free1(t, b, cp)
	if r.Freed || !strings.Contains(r.Reason, "conflict") {
		t.Fatalf("Free of a conflict copy = %+v", r)
	}
	if !onDisk(b, cp) || !tracked(t, b, cp) {
		t.Fatal("refused free took the conflict copy off disk")
	}
}

// #449: Free reads a big file before it takes the volume flock, so a cycle
// (here: pulling a peer's edit) runs while the hash is in flight instead of
// waiting behind it; the free still lands and journals nothing.
func TestFree_HashesBeforeTheFlock(t *testing.T) {
	a, b := freePair(t)
	write(t, a.Folder, "notes.md", "from a")
	cycle(t, a)
	before := opCounts(t, a, b)
	ran := false
	withFreeHook(t, func(step, _, _ string) error {
		if step != freeStepPrehash {
			return nil
		}
		done := make(chan error, 1)
		go func() { _, err := b.Cycle(context.Background()); done <- err }()
		select {
		case err := <-done:
			ran = err == nil
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("a cycle waited behind Free's hash: the flock is held")
		}
		return nil
	})
	r := free1(t, b, "docs/big.html")
	if !ran {
		t.Fatal("Free never hashed outside the flock")
	}
	if !r.Freed || onDisk(b, "docs/big.html") {
		t.Fatalf("not freed: %+v", r)
	}
	if read(t, b.Folder, "notes.md") != "from a" {
		t.Fatal("the cycle during the hash did not pull the peer's edit")
	}
	if after := opCounts(t, a, b); !sameCounts(before, after) {
		t.Fatalf("free journaled ops: %v -> %v", before, after)
	}
}

// A save between the unlocked hash and the flock is never freed: the stat
// moved, so Free hashes the aside again and finds new bytes.
func TestFree_WriteAfterPrehashSurvives(t *testing.T) {
	a, b := freePair(t)
	withFreeHook(t, func(step, abs, _ string) error {
		if step != freeStepPrehash {
			return nil
		}
		return os.WriteFile(abs, []byte(big("edit")), 0o644)
	})
	if r := free1(t, b, "docs/big.html"); r.Freed {
		t.Fatal("Free freed a file saved after its hash")
	}
	freeHook = nil
	cycle(t, b)
	cycle(t, a)
	if read(t, a.Folder, "docs/big.html") != big("edit") {
		t.Fatal("the save did not reach the peer")
	}
}
