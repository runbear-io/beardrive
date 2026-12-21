package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/syncer"
)

func testLocalMCP(t *testing.T) *localMCP {
	t.Helper()
	t.Setenv("BDRIVE_HOME", t.TempDir())
	root := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "vol"))
	if err != nil {
		t.Fatal(err)
	}
	sess := &syncer.Session{Folder: root, Store: st, Device: config.Device{ID: "dev"}}
	v := &projectView{root: root, sess: sess}
	if err := v.refresh(); err != nil {
		t.Fatal(err)
	}
	return &localMCP{v: v}
}

// An outside write landing after the caller's sha check — right up to the
// moment of the swap — is refused, and the outside version stays on disk
// (bot review P1). mcpBeforeRename runs just before the swap; there is no
// later check to slip past, because the check runs on what the swap displaced.
func TestLocalMCPWriteRefusesARacingWrite(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	abs := filepath.Join(m.v.root, "notes.md")
	if err := os.WriteFile(abs, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := m.read(ctx, lRead{Path: "notes.md"})
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	mcpBeforeRename = func() { os.WriteFile(abs, []byte("editor save\n"), 0o644) }
	defer func() { mcpBeforeRename = nil }()
	if _, err := m.edit(ctx, lEdit{Path: "notes.md", OldString: "v1", NewString: "v2", SHA: sha}); err == nil || !strings.Contains(err.Error(), "changed while") {
		t.Fatalf("racing write not refused: %v", err)
	}
	if b, _ := os.ReadFile(abs); string(b) != "editor save\n" {
		t.Fatalf("the outside write was overwritten: %q", b)
	}
	mcpBeforeRename = nil
	if _, err := m.write(ctx, lWrite{Path: "new.md", Content: "x"}); err != nil {
		t.Fatalf("plain create: %v", err)
	}
	mcpBeforeRename = func() { os.WriteFile(filepath.Join(m.v.root, "new2.md"), []byte("someone else"), 0o644) }
	if _, err := m.write(ctx, lWrite{Path: "new2.md", Content: "mine"}); err == nil {
		t.Fatal("a create racing another create must be refused")
	}
}

// Restore and write refuse a read-only folder up front (bot review P1).
func TestLocalMCPRefusesReadOnlyFolder(t *testing.T) {
	m := testLocalMCP(t)
	st, _ := m.v.sess.Store.LoadSync()
	st.ReadOnly = []string{"locked/"}
	if err := m.v.sess.Store.SaveSync(st); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "locked/a.md", Content: "x"}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("write: %v", err)
	}
	if _, err := m.restore(ctx, lRestore{Path: "locked/a.md", SHA: strings.Repeat("a", 64)}); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("restore: %v", err)
	}
}

// The CAS above has no check-then-rename window on macOS and Linux: the
// staged file is swapped in atomically and only the DISPLACED file is
// checked. This pins that the swap is really available here, so CI would
// notice a platform silently falling back to check-then-rename.
func TestSwapFilesExchanges(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.WriteFile(a, []byte("A"), 0o644)
	os.WriteFile(b, []byte("B"), 0o644)
	if err := swapFiles(a, b); err != nil {
		t.Skipf("no atomic swap on this filesystem: %v", err)
	}
	ga, _ := os.ReadFile(a)
	gb, _ := os.ReadFile(b)
	if string(ga) != "B" || string(gb) != "A" {
		t.Fatalf("swap: a=%q b=%q", ga, gb)
	}
}

// A third save landing between the swap and the swap back is kept on disk,
// never deleted with the staging file (bot review P1).
func TestLocalMCPKeepsASaveDuringSwapBack(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	out, _ := m.read(ctx, lRead{Path: "notes.md"})
	sha := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	mcpBeforeRename = func() { os.WriteFile(abs, []byte("second\n"), 0o644) }
	mcpBeforeSwapBack = func() { os.WriteFile(abs, []byte("third\n"), 0o644) }
	defer func() { mcpBeforeRename, mcpBeforeSwapBack = nil, nil }()
	_, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: sha})
	if err == nil {
		t.Fatal("write must be refused")
	}
	if b, _ := os.ReadFile(abs); string(b) != "second\n" {
		t.Fatalf("file = %q, want the second writer's version back", b)
	}
	matches, _ := filepath.Glob(abs + ".bdrive-mcp-displaced-*")
	if len(matches) != 1 {
		t.Fatalf("third save not kept: %v (%v)", matches, err)
	}
	if b, _ := os.ReadFile(matches[0]); string(b) != "third\n" {
		t.Fatalf("kept file = %q", b)
	}
}

// Without an atomic exchange an existing file is never overwritten.
func TestLocalMCPRefusesOverwriteWithoutSwap(t *testing.T) {
	m := testLocalMCP(t)
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	swapFn = func(a, b string) error { return errNoSwap }
	defer func() { swapFn = swapFiles }()
	if _, err := m.write(context.Background(), lWrite{Path: "notes.md", Content: "x"}); err == nil || !strings.Contains(err.Error(), "atomically") {
		t.Fatalf("got %v", err)
	}
	if b, _ := os.ReadFile(abs); string(b) != "v1\n" {
		t.Fatalf("file changed: %q", b)
	}
	if _, err := m.write(context.Background(), lWrite{Path: "fresh.md", Content: "x"}); err != nil {
		t.Fatalf("creating a new file needs no swap: %v", err)
	}
}

// An editor holding the old file open writes through that descriptor after
// the swap succeeded: the write lands on the displaced file, which is kept
// rather than deleted (bot review P1).
func TestLocalMCPKeepsALateWriteThroughAnOpenDescriptor(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	out, _ := m.read(ctx, lRead{Path: "notes.md"})
	sha := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	fd, err := os.OpenFile(abs, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	if _, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: sha}); err != nil {
		t.Fatal(err)
	}
	// The write lands AFTER every check and after cleanup has run.
	if _, err := fd.WriteAt([]byte("late edit\n"), 0); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(abs); string(b) != "mine\n" {
		t.Fatalf("file = %q", b)
	}
	// The next tool call settles it: a changed displaced file becomes a
	// visible, syncing file next to the original and is reported.
	late := m.sweepDisplaced()
	if len(late) != 1 || !strings.HasPrefix(late[0], "notes.md.bdrive-mcp-late-") {
		t.Fatalf("late save not surfaced: %v", late)
	}
	if b, _ := os.ReadFile(filepath.Join(m.v.root, late[0])); !strings.HasPrefix(string(b), "late edit") {
		t.Fatalf("late write through an open descriptor was lost: %q", b)
	}
}

// Nothing displaced is ever deleted automatically, however old: an untouched
// version stays (a program may still write to it), a changed one is surfaced
// (bot review P1).
func TestLocalMCPDisplacedTTL(t *testing.T) {
	m := testLocalMCP(t)
	dir := m.displacedDir()
	os.MkdirAll(dir, 0o700)
	old := strconv.FormatInt(time.Now().Add(-48*time.Hour).UnixNano(), 10)
	old2 := strconv.FormatInt(time.Now().Add(-47*time.Hour).UnixNano(), 10)
	put := func(id, content, base string) {
		os.WriteFile(filepath.Join(dir, id), []byte(content), 0o600)
		meta, _ := json.Marshal(displacedMeta{Path: "a.md", Base: base})
		os.WriteFile(filepath.Join(dir, id+".json"), meta, 0o600)
	}
	untouched, _ := fileSHAOf("prev")
	put(old, "prev", untouched)
	put(old2, "changed later", untouched)
	late := m.sweepDisplaced()
	if _, err := os.Stat(filepath.Join(dir, old)); err != nil {
		t.Fatal("an untouched old version was deleted")
	}
	if len(late) != 1 {
		t.Fatalf("a changed expired version must be surfaced, not deleted: %v", late)
	}
	if b, _ := os.ReadFile(filepath.Join(m.v.root, late[0])); string(b) != "changed later" {
		t.Fatalf("surfaced = %q", b)
	}
}

func fileSHAOf(s string) (string, error) {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:]), nil
}

// A kept file gets a short name, so a long file name cannot make keeping it
// fail and let cleanup delete it (bot review P1).
func TestLocalMCPKeepsDisplacedFileWithALongName(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	name := strings.Repeat("n", 240) + ".md"
	abs := filepath.Join(m.v.root, name)
	if err := os.WriteFile(abs, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _ := m.read(ctx, lRead{Path: name})
	sha := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	mcpBeforeRename = func() { os.WriteFile(abs, []byte("second\n"), 0o644) }
	mcpBeforeSwapBack = func() { os.WriteFile(abs, []byte("third\n"), 0o644) }
	defer func() { mcpBeforeRename, mcpBeforeSwapBack = nil, nil }()
	if _, err := m.write(ctx, lWrite{Path: name, Content: "mine\n", SHA: sha}); err == nil {
		t.Fatal("write must be refused")
	}
	found := false
	entries, _ := os.ReadDir(m.v.root)
	for _, e := range entries {
		if b, _ := os.ReadFile(filepath.Join(m.v.root, e.Name())); string(b) == "third\n" {
			found = true
		}
	}
	if !found {
		t.Fatal("the third save was lost")
	}
}

// When .bdrive/displaced cannot take the displaced version, it is kept next to
// the file (same directory, same filesystem) and the reply says where (bot
// review P1).
func TestLocalMCPDisplacedFallbackIsVisibleAndReported(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	os.MkdirAll(filepath.Join(m.v.root, ".bdrive"), 0o755)
	os.WriteFile(m.displacedDir(), []byte("not a folder"), 0o644) // MkdirAll fails
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	out, _ := m.read(ctx, lRead{Path: "notes.md"})
	sha := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	res, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: sha})
	if err != nil {
		t.Fatal(err)
	}
	matches, _ := filepath.Glob(abs + ".bdrive-mcp-displaced-*")
	if len(matches) != 1 || !strings.Contains(res, filepath.Base(matches[0])) {
		t.Fatalf("fallback not kept/reported: %v\n%s", matches, res)
	}
}

// restore goes through the same conditional swap as write (bot review P1).
func TestLocalMCPRestoreRefusesARacingWrite(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	if _, err := m.v.sess.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(abs, []byte("v2\n"), 0o644)
	if _, err := m.v.sess.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.v.refresh(); err != nil {
		t.Fatal(err)
	}
	v1, _ := fileSHAOf("v1\n")
	mcpBeforeRename = func() { os.WriteFile(abs, []byte("editor save\n"), 0o644) }
	defer func() { mcpBeforeRename = nil }()
	if _, err := m.restore(ctx, lRestore{Path: "notes.md", SHA: v1}); err == nil {
		t.Fatal("restore over a racing save must be refused")
	}
	if b, _ := os.ReadFile(abs); string(b) != "editor save\n" {
		t.Fatalf("racing save lost: %q", b)
	}
	mcpBeforeRename = nil
	if _, err := m.restore(ctx, lRestore{Path: "notes.md", SHA: v1}); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(abs); string(b) != "v1\n" {
		t.Fatalf("restore = %q", b)
	}
}

// restore passes put's note about a displaced version through.
func TestLocalMCPRestoreReportsDisplacedFallback(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	m.v.sess.Cycle(ctx)
	os.WriteFile(abs, []byte("v2\n"), 0o644)
	m.v.sess.Cycle(ctx)
	m.v.refresh()
	os.MkdirAll(filepath.Join(m.v.root, ".bdrive"), 0o755)
	os.WriteFile(m.displacedDir(), []byte("not a folder"), 0o644)
	v1, _ := fileSHAOf("v1\n")
	res, err := m.restore(ctx, lRestore{Path: "notes.md", SHA: v1})
	if err != nil || !strings.Contains(res, "kept as") {
		t.Fatalf("restore reply lost the note: %q %v", res, err)
	}
}

// A local-only file at a path a teammate also syncs: the local pass skips it
// (excluded here), so its journaled version must still be searched — and the
// local bytes never matched (bot review P2).
func TestLocalMCPGrepSearchesJournaledVersionOfLocalOnlyPath(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	ctx := context.Background()
	be, err := remote.Open(ctx, "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dev := func(id string) *syncer.Session {
		st, _ := store.Open(filepath.Join(t.TempDir(), "vol"))
		return &syncer.Session{Folder: t.TempDir(), Store: st, Device: config.Device{ID: id}, Backend: be}
	}
	b := dev("devb")
	os.WriteFile(filepath.Join(b.Folder, ".bdriveignore"), []byte(".env\n"), 0o644)
	os.WriteFile(filepath.Join(b.Folder, ".env"), []byte("MY SECRET needle\n"), 0o644)
	if _, err := b.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	a := dev("deva")
	a.Cycle(ctx)
	os.WriteFile(filepath.Join(a.Folder, ".bdriveignore"), []byte("# widened\n"), 0o644)
	os.WriteFile(filepath.Join(a.Folder, ".env"), []byte("team needle\n"), 0o644)
	if _, err := a.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Cycle(ctx); err != nil {
		t.Fatal(err)
	}
	v := &projectView{root: b.Folder, sess: b}
	if err := v.refresh(); err != nil {
		t.Fatal(err)
	}
	m := &localMCP{v: v}
	out, err := m.grep(ctx, lGrep{Pattern: "needle"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, ".env:1:team needle") || strings.Contains(out, "MY SECRET") {
		t.Fatalf("grep:\n%s", out)
	}
}

// restore refuses a version larger than the tool's read bound instead of
// loading it into memory (bot review P1).
func TestLocalMCPRestoreRefusesAHugeVersion(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	abs := filepath.Join(m.v.root, "big.md")
	os.WriteFile(abs, []byte(strings.Repeat("x", 4096)), 0o644)
	m.v.sess.Cycle(ctx)
	os.WriteFile(abs, []byte("small now"), 0o644)
	m.v.sess.Cycle(ctx)
	m.v.refresh()
	old := localReadMax
	localReadMax = 1024
	defer func() { localReadMax = old }()
	v1, _ := fileSHAOf(strings.Repeat("x", 4096))
	if _, err := m.restore(ctx, lRestore{Path: "big.md", SHA: v1}); err == nil || !strings.Contains(err.Error(), "bdrive restore") {
		t.Fatalf("got %v", err)
	}
	if b, _ := os.ReadFile(abs); string(b) != "small now" {
		t.Fatalf("file changed: %q", b)
	}
}

// read pages without splitting the whole file: numbering, paging and the
// line count stay right on a file of many tiny lines (bot review P1).
func TestLocalMCPReadPagesInPlace(t *testing.T) {
	m := testLocalMCP(t)
	os.WriteFile(filepath.Join(m.v.root, "many.md"), []byte(strings.Repeat("a\n", 100000)+"last"), 0o644)
	out, err := m.read(context.Background(), lRead{Path: "many.md", Offset: 99999, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "(100001 lines") || !strings.Contains(out, " 99999\ta\n") || !strings.Contains(out, "100001\tlast\n") {
		t.Fatalf("read:\n%s", out)
	}
	out, _ = m.read(context.Background(), lRead{Path: "many.md", Limit: 2})
	if !strings.Contains(out, "     2\ta\n") || !strings.Contains(out, "[99999 more lines — read with offset:3]") {
		t.Fatalf("read head:\n%s", out)
	}
}

// A grep reply is bounded in bytes whatever limit is asked, and says it was cut.
func TestLocalMCPGrepOutputIsBounded(t *testing.T) {
	m := testLocalMCP(t)
	os.WriteFile(filepath.Join(m.v.root, "many.md"), []byte(strings.Repeat("needle "+strings.Repeat("z", 300)+"\n", 20000)), 0o644)
	out, err := m.grep(context.Background(), lGrep{Pattern: "needle", Limit: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) > localReadOut+64<<10 || !strings.Contains(out, "results cut") {
		t.Fatalf("reply of %d bytes", len(out))
	}
}

// A write over the size bound is refused before anything touches the disk.
func TestLocalMCPRefusesAnOversizeWriteUpFront(t *testing.T) {
	m := testLocalMCP(t)
	old := localReadMax
	localReadMax = 10
	defer func() { localReadMax = old }()
	if _, err := m.write(context.Background(), lWrite{Path: "big.md", Content: strings.Repeat("x", 11)}); err == nil {
		t.Fatal("oversize write must be refused")
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "big.md")); err == nil {
		t.Fatal("refused write still landed")
	}
}

// replace_all is sized before it is built (bot review P1).
func TestLocalMCPEditRefusesAnOversizeResultBeforeBuildingIt(t *testing.T) {
	m := testLocalMCP(t)
	abs := filepath.Join(m.v.root, "a.md")
	os.WriteFile(abs, []byte(strings.Repeat("a", 1000)), 0o644)
	old := localReadMax
	localReadMax = 5000
	defer func() { localReadMax = old }()
	_, err := m.edit(context.Background(), lEdit{Path: "a.md", OldString: "a", NewString: strings.Repeat("b", 100), ReplaceAll: true})
	if err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("got %v", err)
	}
	if b, _ := os.ReadFile(abs); len(b) != 1000 {
		t.Fatal("file changed")
	}
}

// A raw read is bounded like a numbered one (bot review P1).
func TestLocalMCPRawReadIsBounded(t *testing.T) {
	m := testLocalMCP(t)
	os.WriteFile(filepath.Join(m.v.root, "big.md"), []byte(strings.Repeat("x", localReadOut+1)), 0o644)
	if _, err := m.read(context.Background(), lRead{Path: "big.md", Raw: true}); err == nil || !strings.Contains(err.Error(), "bdrive cat") {
		t.Fatalf("got %v", err)
	}
	os.WriteFile(filepath.Join(m.v.root, "ok.md"), []byte("small"), 0o644)
	if out, err := m.read(context.Background(), lRead{Path: "ok.md", Raw: true}); err != nil || out != "small" {
		t.Fatalf("small raw read: %q %v", out, err)
	}
}

// The swap, the check and any swap back happen under the volume lock, so no
// sync cycle can scan the moment our bytes sit at the path before a refusal
// (bot review P1).
func TestLocalMCPSwapHoldsTheVolumeLock(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	out, _ := m.read(ctx, lRead{Path: "notes.md"})
	sha := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	held := false
	mcpBeforeRename = func() { os.WriteFile(abs, []byte("second\n"), 0o644) }
	mcpBeforeSwapBack = func() {
		unlock, err := m.v.sess.Store.TryLock()
		if err != nil || unlock == nil {
			held = true
			return
		}
		unlock()
	}
	defer func() { mcpBeforeRename, mcpBeforeSwapBack = nil, nil }()
	if _, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: sha}); err == nil {
		t.Fatal("must be refused")
	}
	if !held {
		t.Fatal("the volume lock was not held between the swap and the swap back")
	}
}

// swapBackFails sets notes.md at v1 (journaled), reads its sha, and arranges
// for a second writer to save just before our swap and for the swap back to
// fail — the case where our refused bytes are left at the path.
func swapBackFails(t *testing.T) (*localMCP, string, string) {
	m := testLocalMCP(t)
	abs := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(abs, []byte("v1\n"), 0o644)
	if _, err := m.v.sess.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.v.refresh()
	out, _ := m.read(context.Background(), lRead{Path: "notes.md"})
	sha := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	mcpBeforeRename = func() { os.WriteFile(abs, []byte("second\n"), 0o644) }
	calls := 0
	swapFn = func(a, b string) error {
		calls++
		if calls == 2 {
			return os.ErrPermission
		}
		return swapFiles(a, b)
	}
	t.Cleanup(func() { mcpBeforeRename, mcpBeforeSwapBack, swapFn = nil, nil, swapFiles })
	return m, abs, sha
}

func journaled(t *testing.T, m *localMCP, content string) bool {
	t.Helper()
	want, _ := fileSHAOf(content)
	ops, _ := m.v.sess.Store.DeviceOps("dev")
	for _, op := range ops {
		if op.Blob == want {
			return true
		}
	}
	return false
}

// When nothing can put the other version back, nothing more is written over
// the path (that could destroy a save made since), and the refused bytes are
// quarantined: no sync cycle journals them — not the next, not after a
// restart — until the file changes, which then syncs normally (bot review P1).
func TestLocalMCPFailedSwapBackQuarantinesTheRefusedWrite(t *testing.T) {
	m, abs, sha := swapBackFails(t)
	ctx := context.Background()
	_, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: sha})
	if err == nil || !strings.Contains(err.Error(), "will NOT sync") {
		t.Fatalf("got %v", err)
	}
	matches, _ := filepath.Glob(abs + ".bdrive-mcp-displaced-*")
	if len(matches) != 1 {
		t.Fatalf("the other version was not kept: %v", matches)
	}
	if b, _ := os.ReadFile(matches[0]); string(b) != "second\n" {
		t.Fatalf("kept = %q", b)
	}
	m.v.sess.Cycle(ctx)
	restarted := &syncer.Session{Folder: m.v.sess.Folder, Store: m.v.sess.Store, Device: m.v.sess.Device}
	restarted.Cycle(ctx)
	if journaled(t, m, "mine\n") {
		t.Fatal("the refused write was journaled")
	}
	os.WriteFile(abs, []byte("merged by hand\n"), 0o644)
	restarted.Cycle(ctx)
	if !journaled(t, m, "merged by hand\n") {
		t.Fatal("a later edit at the quarantined path did not sync")
	}
}

// A save landing while the swap back fails is never written over: it stays
// at the path, and because it is not the refused bytes it syncs.
func TestLocalMCPConcurrentSaveDuringFailedSwapBackIsKeptAndSyncs(t *testing.T) {
	m, abs, sha := swapBackFails(t)
	mcpBeforeSwapBack = func() { os.WriteFile(abs, []byte("third\n"), 0o644) }
	if _, err := m.write(context.Background(), lWrite{Path: "notes.md", Content: "mine\n", SHA: sha}); err == nil {
		t.Fatal("must be refused")
	}
	if b, _ := os.ReadFile(abs); string(b) != "third\n" {
		t.Fatalf("concurrent save overwritten: %q", b)
	}
	m.v.sess.Cycle(context.Background())
	if !journaled(t, m, "third\n") || journaled(t, m, "mine\n") {
		t.Fatal("want the concurrent save journaled and the refused bytes not")
	}
}

// A successful write releases its quarantine: the bytes sync.
func TestLocalMCPSuccessfulWriteSyncs(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "ok.md", Content: "fine\n"}); err != nil {
		t.Fatal(err)
	}
	m.v.sess.Cycle(ctx)
	if !journaled(t, m, "fine\n") {
		t.Fatal("a successful write must sync")
	}
}

// A later write to a path whose earlier refused bytes are quarantined adds
// its own entry and releases only its own: when it fails too (or dies before
// its swap), the earlier refused bytes stay held back (bot review P1).
func TestLocalMCPRetryKeepsAnEarlierQuarantine(t *testing.T) {
	m, abs, sha := swapBackFails(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: sha}); err == nil {
		t.Fatal("first write must be refused")
	}
	// Second attempt fails at its own swap (not stuck): releases only itself.
	mcpBeforeRename = nil
	swapFn = func(a, b string) error { return os.ErrPermission }
	out, _ := m.read(ctx, lRead{Path: "notes.md"})
	cur := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	if _, err := m.write(ctx, lWrite{Path: "notes.md", Content: "again\n", SHA: cur}); err == nil {
		t.Fatal("second write must fail")
	}
	m.v.sess.Cycle(ctx)
	if journaled(t, m, "mine\n") {
		t.Fatal("the earlier refused write lost its quarantine and synced")
	}
	if b, _ := os.ReadFile(abs); string(b) != "mine\n" {
		t.Fatalf("file = %q", b)
	}
}

// Retrying the exact refused content is refused while it is held back, so the
// retry can never release the earlier attempt's quarantine (bot review P1).
func TestLocalMCPSameContentRetryCannotReleaseTheQuarantine(t *testing.T) {
	m, _, sha := swapBackFails(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: sha}); err == nil {
		t.Fatal("first write must be refused")
	}
	mcpBeforeRename = nil
	swapFn = func(a, b string) error { return os.ErrPermission }
	out, _ := m.read(ctx, lRead{Path: "notes.md"})
	cur := strings.TrimPrefix(strings.Fields(out)[1], "sha:")
	if _, err := m.write(ctx, lWrite{Path: "notes.md", Content: "mine\n", SHA: cur}); err == nil || !strings.Contains(err.Error(), "held back") {
		t.Fatalf("same-content retry: %v", err)
	}
	m.v.sess.Cycle(ctx)
	if journaled(t, m, "mine\n") {
		t.Fatal("the refused write synced after a same-content retry")
	}
}

// move is mv inside the folder: the next scan journals put(to) + delete(from)
// with one blob. It refuses the hub's refusals — an existing destination, a
// folder, a read-only folder at either end — and touches neither path then.
func TestLocalMCPMove(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	for p, body := range map[string]string{"a.md": "A\n", "b.md": "B\n", "locked/c.md": "C\n"} {
		if _, err := m.write(ctx, lWrite{Path: p, Content: body}); err != nil {
			t.Fatal(err)
		}
	}
	m.v.sess.Cycle(ctx)
	st, _ := m.v.sess.Store.LoadSync()
	st.ReadOnly = []string{"locked/"}
	if err := m.v.sess.Store.SaveSync(st); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ from, to, want string }{
		{"a.md", "b.md", "already exists"},
		{"a.md", "locked/a.md", "read-only"},
		{"locked/c.md", "c.md", "read-only"},
		{"nope.md", "x.md", "no such file"},
		{"a.md", "docs/", "ends in a slash"},
	} {
		if _, err := m.move(ctx, lMove{From: c.from, To: c.to}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("move %s → %s: %v, want %q", c.from, c.to, err, c.want)
		}
	}
	if _, err := m.move(ctx, lMove{From: "a.md", To: "docs/a.md"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "a.md")); !os.IsNotExist(err) {
		t.Fatalf("source still on disk: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(m.v.root, "docs", "a.md")); string(b) != "A\n" {
		t.Fatalf("destination = %q", b)
	}
	m.v.sess.Cycle(ctx)
	want, _ := fileSHAOf("A\n")
	ops, _ := m.v.sess.Store.DeviceOps("dev")
	var put, del bool
	for _, op := range ops {
		put = put || op.Kind == "put" && op.Path == "docs/a.md" && op.Blob == want
		del = del || op.Kind == "delete" && op.Path == "a.md"
	}
	if !put || !del {
		t.Fatalf("journal after move: put=%v delete=%v", put, del)
	}
}

// A destination kept on the hub by lazy mode is in the fold but not on disk.
// Moving onto it must be refused: the next scan would journal put(to) over a
// teammate's file, last writer wins, with nothing to say it happened.
func TestLocalMCPMoveRefusesALazyDestination(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "a.md", Content: "A\n"}); err != nil {
		t.Fatal(err)
	}
	m.v.sess.Cycle(ctx)
	if err := m.v.sess.Store.AppendRemoteOps("teammate", []journal.Op{{
		Seq: 1, Lamport: 99, Time: time.Now(), Device: "teammate", Kind: journal.KindPut,
		Path: "b.md", Blob: strings.Repeat("b", 64), Size: 1 << 20,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := m.v.refresh(); err != nil {
		t.Fatal(err)
	}
	if _, known := m.v.ix.Files["b.md"]; !known {
		t.Fatal("fixture: b.md is not in the fold")
	}
	if _, err := m.move(ctx, lMove{From: "a.md", To: "b.md"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("move onto a lazy file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "a.md")); err != nil {
		t.Fatalf("refused move touched the source: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(m.v.root, "b.md")); !os.IsNotExist(err) {
		t.Fatalf("refused move created the destination: %v", err)
	}
}

// A parent of the destination that lazy mode keeps on the hub as a FILE is
// still a file: making it a folder here would journal docs/x next to the file
// docs, the clash the hub's /move refuses. Refused, and no folder is made.
func TestLocalMCPMoveRefusesALazyParentFile(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "a.md", Content: "A\n"}); err != nil {
		t.Fatal(err)
	}
	m.v.sess.Cycle(ctx)
	if err := m.v.sess.Store.AppendRemoteOps("teammate", []journal.Op{{
		Seq: 1, Lamport: 99, Time: time.Now(), Device: "teammate", Kind: journal.KindPut,
		Path: "docs", Blob: strings.Repeat("d", 64), Size: 1 << 20,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := m.v.refresh(); err != nil {
		t.Fatal(err)
	}
	if _, err := m.move(ctx, lMove{From: "a.md", To: "docs/sub/a.md"}); err == nil || !strings.Contains(err.Error(), "is a file") {
		t.Fatalf("move under a lazy file: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(m.v.root, "docs")); !os.IsNotExist(err) {
		t.Fatalf("refused move created a folder over the lazy file: %v", err)
	}
}

// A move that fails after its checks leaves no folders it created behind.
func TestLocalMCPFailedMoveLeavesNoNewFolders(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "a.md", Content: "A\n"}); err != nil {
		t.Fatal(err)
	}
	m.v.sess.Cycle(ctx)
	if err := os.MkdirAll(filepath.Join(m.v.root, "keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The source vanishes between the checks and the link.
	mcpBeforeRename = func() { os.Remove(filepath.Join(m.v.root, "a.md")) }
	defer func() { mcpBeforeRename = nil }()
	if _, err := m.move(ctx, lMove{From: "a.md", To: "keep/new/deeper/a.md"}); err == nil {
		t.Fatal("move of a vanished source succeeded")
	}
	if _, err := os.Lstat(filepath.Join(m.v.root, "keep", "new")); !os.IsNotExist(err) {
		t.Fatalf("failed move left keep/new behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "keep")); err != nil {
		t.Fatalf("a folder that already existed was removed: %v", err)
	}
}

// A symlink parent (to a folder, even) is still refused — moving through it
// would put the file somewhere the project does not journal — but it is not
// called a file.
func TestLocalMCPMoveUnderASymlinkSaysSymlink(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "a.md", Content: "A\n"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(m.v.root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(m.v.root, "lnk")); err != nil {
		t.Fatal(err)
	}
	m.v.sess.Cycle(ctx)
	if err := m.v.refresh(); err != nil {
		t.Fatal(err)
	}
	_, err := m.move(ctx, lMove{From: "a.md", To: "lnk/a.md"})
	if err == nil || !strings.Contains(err.Error(), "symlink") || strings.Contains(err.Error(), "is a file") {
		t.Fatalf("move under a symlinked folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "a.md")); err != nil {
		t.Fatalf("refused move touched the source: %v", err)
	}
}

// onHubFile puts rel in the fold as a teammate's file this disk never
// downloaded — lazy mode's "on hub" — with its blob already in the store, so
// hydrating it needs no network.
func onHubFile(t *testing.T, m *localMCP, rel, body string) {
	t.Helper()
	if _, err := config.SaveProject(m.v.root, config.Project{}); err != nil {
		t.Fatal(err)
	}
	sha, size, err := m.v.sess.Store.PutBlobBytes([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.v.sess.Store.AppendRemoteOps("teammate", []journal.Op{{
		Seq: 1, Lamport: 99, Time: time.Now(), Device: "teammate", Kind: journal.KindPut,
		Path: rel, Blob: sha, Size: size,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := m.v.refresh(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(m.v.root, rel)); !os.IsNotExist(err) {
		t.Fatalf("fixture: %s is on disk: %v", rel, err)
	}
}

// Moving or deleting a file lazy mode keeps on the hub hydrates it first
// (design §3.3) instead of refusing: the next scan journals the move as
// put(to)+delete(from) with one blob, and the delete as a delete.
func TestLocalMCPMoveAndDeleteHydrateAnOnHubFile(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	onHubFile(t, m, "media/report.txt", "REPORT\n")
	onHubFile(t, m, "media/old.txt", "OLD\n")
	if out, err := m.move(ctx, lMove{From: "media/report.txt", To: "media/renamed.txt"}); err != nil {
		t.Fatalf("move of an on-hub file: %v", err)
	} else if !strings.Contains(out, "moved") {
		t.Fatalf("move: %s", out)
	}
	if b, _ := os.ReadFile(filepath.Join(m.v.root, "media", "renamed.txt")); string(b) != "REPORT\n" {
		t.Fatalf("destination = %q", b)
	}
	if _, err := m.delete(ctx, lPath{Path: "media/old.txt"}); err != nil {
		t.Fatalf("delete of an on-hub file: %v", err)
	}
	m.v.sess.Cycle(ctx)
	ops, _ := m.v.sess.Store.DeviceOps("dev")
	var put, delFrom, delOld bool
	for _, op := range ops {
		put = put || op.Kind == journal.KindPut && op.Path == "media/renamed.txt"
		delFrom = delFrom || op.Kind == journal.KindDelete && op.Path == "media/report.txt"
		delOld = delOld || op.Kind == journal.KindDelete && op.Path == "media/old.txt"
	}
	if !put || !delFrom || !delOld {
		t.Fatalf("journal: put=%v delete(from)=%v delete(old)=%v", put, delFrom, delOld)
	}
}

// A taken destination is refused in the hub /move endpoint's one sentence,
// on disk or kept on the hub alike, so both MCP servers say the same thing.
func TestLocalMCPMoveTakenSaysTheEndpointSentence(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	for _, p := range []string{"a.md", "b.md"} {
		if _, err := m.write(ctx, lWrite{Path: p, Content: p}); err != nil {
			t.Fatal(err)
		}
	}
	m.v.sess.Cycle(ctx)
	onHubFile(t, m, "hub.md", "H\n")
	for _, to := range []string{"b.md", "hub.md"} {
		if _, err := m.move(ctx, lMove{From: "a.md", To: to}); err == nil || err.Error() != to+" already exists" {
			t.Fatalf("move onto %s: %v, want %q", to, err, to+" already exists")
		}
	}
}

// Comment right after a write: the hub has not seen the push yet and answers
// "no such file". The file is right here, so say it is on its way instead.
func TestLocalMCPCommentOnAnUnpushedFileSaysRetry(t *testing.T) {
	m := testLocalMCP(t)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Any wording: the hint keys on the 404, not the hub's text.
		http.Error(w, "file not found here", http.StatusNotFound)
	}))
	defer hub.Close()
	m.v.proj.Remote = hub.URL + "/p/proj1"
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "fresh.md", Content: "new\n"}); err != nil {
		t.Fatal(err)
	}
	_, err := m.comment(ctx, lComment{Path: "fresh.md", Text: "hi"})
	if err == nil || !strings.Contains(err.Error(), "not on the hub yet") || !strings.Contains(err.Error(), "retry in a few seconds") {
		t.Fatalf("comment on an unpushed file: %v", err)
	}
	// A file that is nowhere still gets the hub's own words.
	if _, err := m.comment(ctx, lComment{Path: "nope.md", Text: "hi"}); err == nil || err.Error() != "file not found here" {
		t.Fatalf("comment on a missing file: %v", err)
	}
}

// A move the destination refuses downloads nothing: the on-hub source stays
// on the hub, whatever the reason the move was refused.
func TestLocalMCPRefusedMoveLeavesTheOnHubSourceOnTheHub(t *testing.T) {
	m := testLocalMCP(t)
	ctx := context.Background()
	if _, err := m.write(ctx, lWrite{Path: "taken.md", Content: "T\n"}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(m.v.root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.v.sess.Cycle(ctx)
	onHubFile(t, m, "media/report.txt", "REPORT\n")
	for _, to := range []string{"taken.md", "dir", "taken.md/x.md"} {
		if _, err := m.move(ctx, lMove{From: "media/report.txt", To: to}); err == nil {
			t.Fatalf("move onto %s succeeded", to)
		}
		if _, err := os.Lstat(filepath.Join(m.v.root, "media", "report.txt")); !os.IsNotExist(err) {
			t.Fatalf("refused move onto %s downloaded the source: %v", to, err)
		}
	}
}

// A binary file is summarized, never dumped into the agent's context — raw
// or numbered — like the hub's read.
func TestLocalMCPReadRefusesBinary(t *testing.T) {
	m := testLocalMCP(t)
	os.WriteFile(filepath.Join(m.v.root, "big.bin"), append([]byte("PK\x03\x04\x00"), strings.Repeat("\x01\n", 5000)...), 0o644)
	for _, raw := range []bool{false, true} {
		out, err := m.read(context.Background(), lRead{Path: "big.bin", Raw: raw})
		if err == nil || !strings.Contains(err.Error(), "binary file") || !strings.Contains(err.Error(), "bdrive open big.bin") {
			t.Fatalf("raw=%v: got %q, %v", raw, out, err)
		}
	}
}

// The project's own name as a leading folder is forgiven while no real
// top-level entry has that name, and a miss names the path as typed.
func TestLocalMCPPathForgivesProjectName(t *testing.T) {
	m := testLocalMCP(t)
	m.v.proj.Volume = "ux2proj"
	ctx := context.Background()
	os.MkdirAll(filepath.Join(m.v.root, "media"), 0o755)
	os.WriteFile(filepath.Join(m.v.root, "media", "a.md"), []byte("hi\n"), 0o644)
	if out, err := m.list(ctx, lList{Path: "/ux2proj/media"}); err != nil || !strings.Contains(out, "a.md") {
		t.Fatalf("list /ux2proj/media: %q, %v", out, err)
	}
	if out, err := m.read(ctx, lRead{Path: "ux2proj/media/a.md"}); err != nil || !strings.Contains(out, "hi") {
		t.Fatalf("read: %q, %v", out, err)
	}
	if _, err := m.list(ctx, lList{Path: "Docs"}); err == nil || err.Error() != "no such folder: Docs" {
		t.Fatalf("list Docs: %v", err)
	}
	// A real folder of that name is never skipped over.
	os.MkdirAll(filepath.Join(m.v.root, "ux2proj"), 0o755)
	os.WriteFile(filepath.Join(m.v.root, "ux2proj", "b.md"), []byte("b\n"), 0o644)
	if _, err := m.read(ctx, lRead{Path: "ux2proj/media/a.md"}); err == nil {
		t.Fatal("read through a real ux2proj/ folder must not be redirected")
	}
}

// Tools that change files take the path literally: project wiki with no wiki/
// folder, write wiki/plan.md creates wiki/plan.md (never the root plan.md),
// and delete or move of wiki/notes.md touches nothing, hinting at notes.md.
func TestLocalMCPWritesNeverForgiveProjectName(t *testing.T) {
	m := testLocalMCP(t)
	m.v.proj.Volume = "wiki"
	ctx := context.Background()
	notes := filepath.Join(m.v.root, "notes.md")
	os.WriteFile(notes, []byte("keep\n"), 0o644)
	m.v.refresh()
	// First, while no wiki/ exists — exactly when the read tools' toolPath
	// WOULD rewrite wiki/notes.md to notes.md. The change tools must not.
	if _, err := m.delete(ctx, lPath{Path: "wiki/notes.md"}); err == nil || !strings.Contains(err.Error(), "did you mean notes.md") {
		t.Fatalf("delete wiki/notes.md: %v", err)
	}
	if _, err := m.move(ctx, lMove{From: "wiki/notes.md", To: "n2.md"}); err == nil || !strings.Contains(err.Error(), "did you mean notes.md") {
		t.Fatalf("move wiki/notes.md: %v", err)
	}
	if _, err := m.edit(ctx, lEdit{Path: "wiki/notes.md", OldString: "keep", NewString: "gone"}); err == nil || !strings.Contains(err.Error(), "did you mean notes.md") {
		t.Fatalf("edit wiki/notes.md: %v", err)
	}
	// A write back with the sha read through the forgiving read names the
	// file it came from, rather than inviting a duplicate.
	read, err := m.read(ctx, lRead{Path: "wiki/notes.md"})
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Fields(strings.SplitN(read, "sha:", 2)[1])[0]
	if _, err := m.write(ctx, lWrite{Path: "wiki/notes.md", Content: "new", SHA: sha}); err == nil || !strings.Contains(err.Error(), "did you mean notes.md") {
		t.Fatalf("write wiki/notes.md with sha: %v", err)
	}
	if b, err := os.ReadFile(notes); err != nil || string(b) != "keep\n" {
		t.Fatalf("root notes.md changed: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "n2.md")); err == nil {
		t.Fatal("move landed")
	}

	// A plain write creates the literal path, never the root one.
	if _, err := m.write(ctx, lWrite{Path: "wiki/plan.md", Content: "x"}); err != nil {
		t.Fatalf("write wiki/plan.md: %v", err)
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "plan.md")); err == nil {
		t.Fatal("write was redirected to the root plan.md")
	}
	if b, err := os.ReadFile(filepath.Join(m.v.root, "wiki", "plan.md")); err != nil || string(b) != "x" {
		t.Fatalf("wiki/plan.md: %q, %v", b, err)
	}
	// When the literal file exists, no hint points elsewhere (restore with a
	// bad sha is about wiki/plan.md, not about a root plan.md).
	os.WriteFile(filepath.Join(m.v.root, "plan.md"), []byte("root\n"), 0o644)
	m.v.refresh()
	if _, err := m.restore(ctx, lRestore{Path: "wiki/plan.md", SHA: "deadbeef"}); err == nil || strings.Contains(err.Error(), "did you mean") {
		t.Fatalf("restore with a bad sha on an existing path: %v", err)
	}
}

// v2 before #452 created docs/README.md in a project named docs; #452 refused
// it with no override. The write tools take the path as given.
func TestLocalMCPWriteIntoFolderNamedLikeProject(t *testing.T) {
	m := testLocalMCP(t)
	m.v.proj.Volume = "docs"
	if _, err := m.write(context.Background(), lWrite{Path: "docs/README.md", Content: "# docs\n"}); err != nil {
		t.Fatalf("write docs/README.md: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(m.v.root, "docs", "README.md")); err != nil || string(b) != "# docs\n" {
		t.Fatalf("docs/README.md: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(m.v.root, "README.md")); err == nil {
		t.Fatal("write landed on the root README.md")
	}
}
