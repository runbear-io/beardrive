package syncer

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	_ "modernc.org/sqlite"
)

const lazyTestThreshold = 1024

// setLazy writes the device's .bdrive/config.json with a lazy policy.
func setLazy(t *testing.T, s *Session, on bool, pinned ...string) {
	t.Helper()
	p, _, err := config.LoadProject(s.Folder)
	if err != nil {
		t.Fatal(err)
	}
	p.Lazy = config.Lazy{Enabled: on, Threshold: lazyTestThreshold, Pinned: pinned}
	if _, err := config.SaveProject(s.Folder, p); err != nil {
		t.Fatal(err)
	}
}

func big(tag string) string { return tag + strings.Repeat("x", 4*lazyTestThreshold) + "\n" }

func ownDeletes(t *testing.T, s *Session) []string {
	t.Helper()
	ops, err := s.Store.DeviceOps(s.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, op := range ops {
		if op.Kind == journal.KindDelete {
			out = append(out, op.Path)
		}
	}
	return out
}

func onDisk(s *Session, rel string) bool {
	_, err := os.Lstat(filepath.Join(s.Folder, filepath.FromSlash(rel)))
	return err == nil
}

// lazyPair is A (syncs everything) and B (lazy, "pinned" pinned) after B's
// first cycle on a project holding one small, one big and one pinned big file.
func lazyPair(t *testing.T) (a, b *Session) {
	t.Helper()
	be := sharedRemote(t)
	a = newDevice(t, "deva", be)
	write(t, a.Folder, "small.md", "small")
	write(t, a.Folder, "docs/big.html", big("v1"))
	write(t, a.Folder, "pinned/big.json", big("pin"))
	cycle(t, a)
	b = newDevice(t, "devb", be)
	setLazy(t, b, true, "pinned")
	cycle(t, b)
	return a, b
}

func TestLazy_BigFileStaysOnHub(t *testing.T) {
	_, b := lazyPair(t)
	if read(t, b.Folder, "small.md") != "small" {
		t.Fatal("small file not materialized")
	}
	if read(t, b.Folder, "pinned/big.json") != big("pin") {
		t.Fatal("pinned big file not materialized")
	}
	if onDisk(b, "docs/big.html") {
		t.Fatal("lazy file was written to disk")
	}
	if b.Store.HasBlob(sha(big("v1"))) {
		t.Fatal("lazy file's content was downloaded on sync")
	}
	ix, err := b.LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ix.Files["docs/big.html"]; !ok || ix.Materialized("docs/big.html") {
		t.Fatal("index must know the lazy file and report it not materialized")
	}
	if n, _ := ix.LazyCount(); n != 1 {
		t.Fatalf("LazyCount = %d, want 1", n)
	}
}

// The core safety rule: a lazy file absent from disk is never a local delete,
// through a full scan, a watcher hint naming it (remove and rename), the
// parent folder removed, and a fresh Session on the same store (restart).
func TestLazy_AbsentIsNeverADelete(t *testing.T) {
	a, b := lazyPair(t)
	ctx := context.Background()
	cycle(t, b) // full scan
	for _, hint := range []*ScanHint{
		{Events: []ScanEvent{{Path: "docs/big.html", Kind: ScanRemove}}},
		{Events: []ScanEvent{{Path: "docs/big.html", Kind: ScanRename}}},
		{Events: []ScanEvent{{Path: "docs", Kind: ScanRemove, Directory: true}}},
		{Full: true},
	} {
		if _, err := b.CycleWithScanHint(ctx, hint); err != nil {
			t.Fatal(err)
		}
	}
	// Restart: a new process, same folder and store.
	b2 := &Session{Folder: b.Folder, Store: b.Store, Device: b.Device, Backend: b.Backend}
	cycle(t, b2)
	if d := ownDeletes(t, b2); len(d) != 0 {
		t.Fatalf("lazy device journaled deletes: %v", d)
	}
	cycle(t, a)
	if read(t, a.Folder, "docs/big.html") != big("v1") {
		t.Fatal("peer lost the lazy file")
	}
}

func TestLazy_ReadThroughCacheAndPeerUpdate(t *testing.T) {
	a, b := lazyPair(t)
	ctx := context.Background()
	ix, _ := b.LoadIndex()
	rc, src, err := b.Open(ctx, ix, "docs/big.html")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != big("v1") || src != FromHub {
		t.Fatalf("first read: src=%s ok=%v", src, string(got) == big("v1"))
	}
	// Cache hit: no backend needed at all.
	be := b.Backend
	b.Backend = nil
	rc, src, err = b.Open(ctx, ix, "docs/big.html")
	if err != nil || src != FromCache {
		t.Fatalf("second read: src=%s err=%v", src, err)
	}
	rc.Close()
	b.Backend = be
	// Reading never puts the file on disk, even with its blob cached.
	cycle(t, b)
	if onDisk(b, "docs/big.html") {
		t.Fatal("a read materialized the lazy file")
	}
	// A peer update moves the fold; the old cached copy is not served.
	write(t, a.Folder, "docs/big.html", big("v2"))
	cycle(t, a)
	cycle(t, b)
	if onDisk(b, "docs/big.html") || b.Store.HasBlob(sha(big("v2"))) {
		t.Fatal("peer update of a lazy file was downloaded")
	}
	ix, _ = b.LoadIndex()
	rc, src, err = b.Open(ctx, ix, "docs/big.html")
	if err != nil {
		t.Fatal(err)
	}
	got, _ = io.ReadAll(rc)
	rc.Close()
	if string(got) != big("v2") || src != FromHub {
		t.Fatalf("after update: src=%s, v2=%v", src, string(got) == big("v2"))
	}
	// A peer delete of a lazy file touches nothing on this disk.
	if err := os.Remove(filepath.Join(a.Folder, "docs/big.html")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	cycle(t, b)
	ix, _ = b.LoadIndex()
	if _, ok := ix.Files["docs/big.html"]; ok {
		t.Fatal("deleted lazy file still in index")
	}
	if d := ownDeletes(t, b); len(d) != 0 {
		t.Fatalf("lazy device journaled deletes: %v", d)
	}
}

// A write to a lazy path fetches the hub version first, so a concurrent edit
// on another device merges instead of forking into a conflict copy.
func TestLazy_WriteFetchesBaseAndMerges(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	lines := make([]string, 0, 400)
	for i := 0; i < 400; i++ {
		lines = append(lines, "line "+strings.Repeat("y", 10))
	}
	base := strings.Join(lines, "\n") + "\n"
	write(t, a.Folder, "notes.md", base)
	cycle(t, a)
	b := newDevice(t, "devb", be)
	setLazy(t, b, true)
	cycle(t, b)
	if onDisk(b, "notes.md") {
		t.Fatal("precondition: notes.md should be lazy")
	}
	ctx := context.Background()
	ix, _ := b.LoadIndex()
	rc, _, err := b.Open(ctx, ix, "notes.md") // fetches the base into the store
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := io.ReadAll(rc)
	rc.Close()
	write(t, b.Folder, "notes.md", "B top\n"+string(cur))
	write(t, a.Folder, "notes.md", base+"A bottom\n")
	cycle(t, a)
	cycle(t, b)
	cycle(t, a)
	want := "B top\n" + base + "A bottom\n"
	if got := read(t, a.Folder, "notes.md"); got != want {
		t.Fatalf("A did not get the merge (len %d vs %d)", len(got), len(want))
	}
	if got := read(t, b.Folder, "notes.md"); got != want {
		t.Fatal("B did not get the merge")
	}
	// B wrote it, so it is an ordinary local file now.
	if ix, _ := b.LoadIndex(); !ix.Materialized("notes.md") {
		t.Fatal("a written lazy path should be tracked")
	}
}

func TestLazy_TurnOffAndPinDownload(t *testing.T) {
	_, b := lazyPair(t)
	setLazy(t, b, true, "pinned", "docs")
	cycle(t, b)
	if read(t, b.Folder, "docs/big.html") != big("v1") {
		t.Fatal("pinning a folder did not download it")
	}
	setLazy(t, b, false)
	cycle(t, b)
	if d := ownDeletes(t, b); len(d) != 0 {
		t.Fatalf("journaled deletes: %v", d)
	}
}

// A conflict copy is always written to disk, even when it is large: it holds
// a losing edit, and lazy mode must not make that edit vanish from view.
func TestLazy_ConflictCopyIsMaterialized(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	bin := func(tag string) string { return tag + "\x00" + strings.Repeat("b", 4*lazyTestThreshold) }
	write(t, a.Folder, "data.bin", bin("v0"))
	cycle(t, a)
	b := newDevice(t, "devb", be)
	setLazy(t, b, true)
	cycle(t, b)
	write(t, b.Folder, "data.bin", bin("from-b")) // B's own edit: tracked now
	write(t, a.Folder, "data.bin", bin("from-a"))
	cycle(t, a)
	cycle(t, b)
	entries, _ := os.ReadDir(b.Folder)
	found := false
	for _, e := range entries {
		if strings.Contains(e.Name(), conflictMarker) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no conflict copy on the lazy device's disk: %v", entries)
	}
}

// A stale untracked file under a read-only folder, at a lazy path, is put
// back from the hub (its bytes kept aside), not left serving stale content.
func TestLazy_ReadOnlyStaleFileIsReverted(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	write(t, a.Folder, "locked/big.md", big("hub"))
	cycle(t, a)
	b := newDevice(t, "devb", scopedRemote{Backend: be, readOnly: []string{"locked/"}, tag: "t1"})
	setLazy(t, b, true)
	write(t, b.Folder, "locked/big.md", "stale local copy")
	cycle(t, b)
	cycle(t, b)
	if got := read(t, b.Folder, "locked/big.md"); got != big("hub") {
		t.Fatalf("read-only stale file not reverted: %q", got[:min(20, len(got))])
	}
	if got := read(t, b.Folder, "locked/big (local, not synced).md"); got != "stale local copy" {
		t.Fatalf("local bytes not kept aside: %q", got)
	}
	if d := ownDeletes(t, b); len(d) != 0 {
		t.Fatalf("deletes: %v", d)
	}
}

// Open serves only what the project syncs: never an excluded local file or a
// file inside a nested project (bot review P1).
func TestLazy_OpenRefusesExcludedAndNestedFiles(t *testing.T) {
	a := newDevice(t, "deva", nil)
	setLazy(t, a, true)
	write(t, a.Folder, IgnoreFile, ".env\n")
	write(t, a.Folder, ".env", "SECRET=1")
	write(t, a.Folder, "notes.md", "ok")
	write(t, a.Folder, "inner/notes.md", "other project")
	if _, err := config.SaveProject(filepath.Join(a.Folder, "inner"), config.Project{}); err != nil {
		t.Fatal(err)
	}
	write(t, a.Folder, "fresh.md", "not journaled yet")
	cycle(t, a)
	write(t, a.Folder, "fresh2.md", "not journaled yet")
	ix, err := a.LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, rel := range []string{".env", "inner/notes.md"} {
		if rc, _, err := a.Open(ctx, ix, rel); err == nil {
			rc.Close()
			t.Errorf("%s was readable", rel)
		}
	}
	for _, rel := range []string{"notes.md", "fresh2.md"} {
		rc, _, err := a.Open(ctx, ix, rel)
		if err != nil {
			t.Errorf("%s: %v", rel, err)
			continue
		}
		rc.Close()
	}
}

// A local file this device's accepted rules exclude is never served from
// disk, even when a teammate syncs a file at the same path; and nothing
// inside a nested project is writable from the parent (bot review P1).
func TestLazy_LocalOnlyFileAndNestedProjectAreProtected(t *testing.T) {
	be := sharedRemote(t)
	b := newDevice(t, "devb", be)
	write(t, b.Folder, IgnoreFile, ".env\n")
	write(t, b.Folder, ".env", "MY SECRET")
	cycle(t, b) // b accepts rules that exclude .env
	a := newDevice(t, "deva", be)
	cycle(t, a)
	write(t, a.Folder, IgnoreFile, "# widened\n")
	write(t, a.Folder, ".env", "team value")
	cycle(t, a)
	cycle(t, b)
	ix, err := b.LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	rc, src, err := b.Open(context.Background(), ix, ".env")
	if err == nil {
		got, _ := io.ReadAll(rc)
		rc.Close()
		if string(got) == "MY SECRET" || src == FromDisk {
			t.Fatalf("served the local excluded .env from %s", src)
		}
	}
	if _, err := config.SaveProject(filepath.Join(b.Folder, "inner"), config.Project{}); err != nil {
		t.Fatal(err)
	}
	if err := b.Writable("inner/new.md"); err == nil {
		t.Fatal("a nested project's path must not be writable from the parent")
	}
	if err := b.Writable("notes/new.md"); err != nil {
		t.Fatalf("ordinary path: %v", err)
	}
}

// Quarantined local content is never journaled — full scan, watcher hint,
// restart — so a peer never receives it; any other content at the path
// syncs and ends the quarantine.
func TestQuarantinedContentNeverSyncs(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	write(t, a.Folder, "notes.md", "v1")
	cycle(t, a)
	b := newDevice(t, "devb", be)
	cycle(t, b)
	if err := b.Quarantine("notes.md", sha("refused"), false); err != nil {
		t.Fatal(err)
	}
	write(t, b.Folder, "notes.md", "refused")
	cycle(t, b)
	if _, err := b.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{Path: "notes.md", Kind: ScanWrite}}}); err != nil {
		t.Fatal(err)
	}
	b2 := &Session{Folder: b.Folder, Store: b.Store, Device: b.Device, Backend: b.Backend}
	cycle(t, b2)
	cycle(t, a)
	if got := read(t, a.Folder, "notes.md"); got != "v1" {
		t.Fatalf("peer received quarantined content: %q", got)
	}
	write(t, b.Folder, "notes.md", "real edit")
	cycle(t, b2)
	cycle(t, a)
	if got := read(t, a.Folder, "notes.md"); got != "real edit" {
		t.Fatalf("a later real edit did not sync: %q", got)
	}
	q, _ := b.Store.LoadQuarantine(b.mountID())
	if len(q) != 0 {
		t.Fatalf("quarantine not ended by a real edit: %v", q)
	}
}

// An unreadable quarantine fails the cycle closed: nothing is scanned or
// pushed, rather than scanning as if nothing were quarantined.
func TestQuarantineUnreadableFailsClosed(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	write(t, a.Folder, "notes.md", "v1")
	cycle(t, a)
	if err := a.Quarantine("notes.md", sha("refused"), false); err != nil {
		t.Fatal(err)
	}
	write(t, a.Folder, "notes.md", "refused")
	db, err := sql.Open("sqlite", filepath.Join(a.Store.Dir(), "db", "volume.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DROP TABLE quarantine`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	db.Close()
	if _, err := a.Cycle(context.Background()); err == nil {
		t.Fatal("a cycle with an unreadable quarantine must fail")
	}
	ops, _ := a.Store.DeviceOps("deva")
	for _, op := range ops {
		if op.Blob == sha("refused") {
			t.Fatal("refused content journaled")
		}
	}
}

// A file over the download ceiling is an explicit state, never a silent skip:
// an eager device lists it as too large, a read names the override, and the
// override (AllowLarge, `bdrive open --allow-large`) puts it on disk.
func TestLazy_TooLargeIsExplicit(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	content := make([]byte, maxPullBytes+(1<<20))
	rand.New(rand.NewSource(7)).Read(content)
	write(t, a.Folder, "media/huge.bin", string(content))
	write(t, a.Folder, "small.md", "small")
	cycle(t, a)

	c := newDevice(t, "devc", be) // eager
	var logged bytes.Buffer
	log.SetOutput(&logged)
	for range 3 { // a skip is not offline, and the daemon log says it once
		if res := cycle(t, c); res.Offline {
			log.SetOutput(os.Stderr)
			t.Fatalf("a too-large skip marked the cycle offline: %v", res.OfflineErr)
		}
	}
	log.SetOutput(os.Stderr)
	if n := strings.Count(logged.String(), `"media/huge.bin" is larger than this device downloads (100 MiB): sync skips it`); n != 1 {
		t.Fatalf("too-large skip logged %d times over 3 cycles, want 1:\n%s", n, logged.String())
	}
	if onDisk(c, "media/huge.bin") || !onDisk(c, "small.md") {
		t.Fatal("setup: the huge file must be skipped by sync, the small one land")
	}
	ix, err := c.LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if got, n := ix.TooLarge(); len(got) != 1 || got[0] != "media/huge.bin" || n != int64(len(content)) {
		t.Fatalf("TooLarge = %v (%d bytes), want [media/huge.bin]", got, n)
	}
	_, _, err = c.Open(context.Background(), ix, "media/huge.bin")
	var tl *TooLargeError
	if !errors.As(err, &tl) || err.Error() != `"media/huge.bin" is larger than this device downloads (100 MiB)` {
		t.Fatalf("Open of a too-large file: %v", err)
	}
	if _, err := c.Hydrate(context.Background(), []string{"media/huge.bin"}); !errors.As(err, &tl) {
		t.Fatalf("Hydrate without the override: %v", err)
	}

	c.AllowLarge = true
	// Under the override, a size the history under-declared is a mismatch,
	// never "too large" (whose fix is the override already in effect).
	under := ix.Files["media/huge.bin"]
	under.Size -= 2 << 20
	if err := c.EnsureContent(context.Background(), "media/huge.bin", under); err == nil || errors.As(err, &tl) ||
		!strings.Contains(err.Error(), "more than the") {
		t.Fatalf("AllowLarge with an under-declared size: %v", err)
	}
	res, err := c.Hydrate(context.Background(), []string{"media/huge.bin"})
	if err != nil || len(res) != 1 || res[0].State != Hydrated {
		t.Fatalf("Hydrate with AllowLarge = %v, %v", res, err)
	}
	c.AllowLarge = false
	if got := read(t, c.Folder, "media/huge.bin"); got != string(content) {
		t.Fatal("hydrated bytes differ")
	}
	if ix, _ = c.LoadIndex(); ix != nil {
		if got, _ := ix.TooLarge(); len(got) != 0 {
			t.Fatalf("TooLarge after the override = %v", got)
		}
	}
	cycle(t, c) // it now syncs like any file: no delete, still on disk
	if !onDisk(c, "media/huge.bin") || len(ownDeletes(t, c)) != 0 {
		t.Fatal("the hydrated huge file did not stay a synced file")
	}
}

// A size another device declared is never grounds to refuse a read: an
// honest small file journaled with an inflated size still opens, since the
// ceiling is enforced on the bytes actually read.
func TestLazy_OverDeclaredSizeStillOpens(t *testing.T) {
	_, b := lazyPair(t)
	ix, err := b.LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	want := ix.Files["docs/big.html"]
	if b.Store.HasBlob(want.Blob) {
		t.Fatal("setup: the lazy file must not be held yet")
	}
	want.Size = 200 << 20
	if err := b.EnsureContent(context.Background(), "docs/big.html", want); err != nil {
		t.Fatalf("over-declared honest file: %v", err)
	}
}

// status/ls judge too-large on the real bytes where this device knows them:
// once an over-declared honest file's blob is held, it is not listed.
func TestLazy_TooLargeUsesRealBytesWhenHeld(t *testing.T) {
	_, b := lazyPair(t)
	ix, err := b.LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	honest := ix.Files["docs/big.html"]
	lie := journal.Op{Seq: 1, Lamport: 1 << 20, Time: time.Now().UTC(), Device: "liar", Kind: journal.KindPut,
		Path: "docs/big.html", Blob: honest.Blob, Size: 200 << 20}
	if err := b.Store.AppendOps("liar", []journal.Op{lie}); err != nil {
		t.Fatal(err)
	}
	if ix, err = b.LoadIndex(); err != nil {
		t.Fatal(err)
	}
	if got, _ := ix.TooLarge(); !slices.Equal(got, []string{"docs/big.html"}) {
		t.Fatalf("not held: TooLarge = %v, want the declared size as the fallback", got)
	}
	if err := b.EnsureContent(context.Background(), "docs/big.html", ix.Files["docs/big.html"]); err != nil {
		t.Fatal(err)
	}
	if ix, err = b.LoadIndex(); err != nil {
		t.Fatal(err)
	}
	if got, _ := ix.TooLarge(); len(got) != 0 {
		t.Fatalf("held, real bytes small: TooLarge = %v, want none", got)
	}
}

// conflictCopiesOf lists the conflict copies of rel on s's disk, by content.
func conflictCopiesOf(t *testing.T, s *Session, rel string) []string {
	t.Helper()
	dir := filepath.Join(s.Folder, filepath.FromSlash(path.Dir(rel)))
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if orig, _, _, ok := journal.ParseConflictName(path.Join(path.Dir(rel), e.Name())); ok && orig == rel {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, string(b))
		}
	}
	return out
}

// A write to a lazy path this device never fetched is a blind overwrite of
// the hub's version (UX round 4 #4: an agent Write replaced a 95 KB file
// with 31 bytes). The local bytes win the path, and the hub's version is kept
// beside it as a conflict copy on every device.
func TestLazy_BlindWriteKeepsHubVersion(t *testing.T) {
	a, b := lazyPair(t)
	if onDisk(b, "docs/big.html") || b.Store.HasBlob(sha(big("v1"))) {
		t.Fatal("precondition: docs/big.html should be lazy and unfetched on B")
	}
	const mine = "<p>written by an agent on B</p>"
	write(t, b.Folder, "docs/big.html", mine)
	cycle(t, b)
	cycle(t, a)
	cycle(t, b)
	for _, d := range []*Session{a, b} {
		if got := read(t, d.Folder, "docs/big.html"); got != mine {
			t.Fatalf("%s: docs/big.html = %d bytes, want B's write", d.Device.Name, len(got))
		}
		if got := conflictCopiesOf(t, d, "docs/big.html"); len(got) != 1 || got[0] != big("v1") {
			t.Fatalf("%s: hub version not kept as a conflict copy (copies: %d)", d.Device.Name, len(got))
		}
	}
}

// An edit made after the device fetched the hub version (hydrated to disk, or
// read through Open) is an ordinary edit, never a conflict.
func TestLazy_EditAfterFetchIsNoConflict(t *testing.T) {
	a, b := lazyPair(t)
	ctx := context.Background()
	write(t, a.Folder, "docs/read.html", big("r1"))
	cycle(t, a)
	cycle(t, b)
	if _, err := b.Hydrate(ctx, []string{"docs/big.html"}); err != nil {
		t.Fatal(err)
	}
	ix, _ := b.LoadIndex()
	rc, _, err := b.Open(ctx, ix, "docs/read.html")
	if err != nil {
		t.Fatal(err)
	}
	cur, _ := io.ReadAll(rc)
	rc.Close()
	write(t, b.Folder, "docs/big.html", read(t, b.Folder, "docs/big.html")+"edit\n")
	write(t, b.Folder, "docs/read.html", string(cur)+"edit\n")
	cycle(t, b)
	cycle(t, a)
	cycle(t, b)
	for _, d := range []*Session{a, b} {
		for _, rel := range []string{"docs/big.html", "docs/read.html"} {
			if got := conflictCopiesOf(t, d, rel); len(got) != 0 {
				t.Fatalf("%s: false conflict copy for %s", d.Device.Name, rel)
			}
		}
		if read(t, d.Folder, "docs/big.html") != big("v1")+"edit\n" || read(t, d.Folder, "docs/read.html") != big("r1")+"edit\n" {
			t.Fatalf("%s: edits did not converge", d.Device.Name)
		}
	}
}

// hangingBlobs blocks every blob Get until the caller's context ends, like a
// hub that accepts the connection and never answers. The 30s cap only keeps a
// failing test from leaking a goroutine forever.
type hangingBlobs struct{ remote.Backend }

func (h hangingBlobs) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if strings.HasPrefix(key, "blobs/") {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(30 * time.Second):
			return nil, errors.New("hung")
		}
	}
	return h.Backend.Get(ctx, key)
}

// The blind-write guard fetches the hub version during the scan, under the
// volume flock. A hung hub must not hold the cycle past one short bound, however
// many files were blind-written; the writes wait unjournaled and are committed,
// with their copies, once the hub answers.
func TestLazy_BlindWriteFetchIsBounded(t *testing.T) {
	a, b := lazyPair(t)
	write(t, a.Folder, "docs/big2.html", big("w1"))
	cycle(t, a)
	cycle(t, b)
	old := scanFetchTimeout
	scanFetchTimeout = 300 * time.Millisecond
	t.Cleanup(func() { scanFetchTimeout = old })
	write(t, b.Folder, "docs/big.html", "mine 1")
	write(t, b.Folder, "docs/big2.html", "mine 2")
	real := b.Backend
	b.Backend = hangingBlobs{real}
	done := make(chan error, 1)
	start := time.Now()
	go func() { _, err := b.Cycle(context.Background()); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cycle blocked on a hung hub during the scan")
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("cycle took %v", el)
	}
	for _, op := range ownOps(t, b) {
		if strings.HasPrefix(op.Path, "docs/big") {
			t.Fatalf("journaled %s without the hub version kept", op.Path)
		}
	}
	b.Backend = real
	cycle(t, b)
	cycle(t, a)
	for _, rel := range []string{"docs/big.html", "docs/big2.html"} {
		if got := conflictCopiesOf(t, a, rel); len(got) != 1 {
			t.Fatalf("%s: want one conflict copy after the hub answered, got %d", rel, len(got))
		}
	}
}

func ownOps(t *testing.T, s *Session) []journal.Op {
	t.Helper()
	ops, err := s.Store.DeviceOps(s.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	return ops
}
