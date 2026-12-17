package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
)
func qaBlob(t *testing.T, s *store.Store, text string) string {
	t.Helper()
	h, _, err := s.PutBlobReader(strings.NewReader(text))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func qaSession(t *testing.T, name string, be remote.Backend) *Session {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	return &Session{Folder: t.TempDir(), Store: s, Device: config.Device{ID: name, Name: name, Author: name + "@test"}, Backend: be}
}

func TestQA_C01_ScanDetectsConcurrentFileChange(t *testing.T) {
	be := sharedRemote(t)
	a := qaSession(t, "qa-a", be)
	write(t, a.Folder, "doc.md", "one")
	cycle(t, a)
	write(t, a.Folder, "doc.md", "two")
	res := cycle(t, a)
	if res.LocalOps == 0 {
		t.Fatal("scan did not detect changed file")
	}
	if got := read(t, a.Folder, "doc.md"); got != "two" {
		t.Fatalf("content = %q", got)
	}
}

func TestQA_C04_CoWBlobModeAndWorktreeWritable(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(t.TempDir(), "src")
	if err := os.WriteFile(src, []byte("content"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, _, _, _, _, err := s.PutBlobFileVerified(src)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.BlobPath(sha))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o400 {
		t.Fatalf("blob mode = %o, want 0400", fi.Mode().Perm())
	}
	tmp, fi, err := s.MaterializeBlobToTemp(sha, t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(tmp)
	if fi.Mode().Perm() != 0o644 {
		t.Fatalf("materialized mode = %o, want 0644", fi.Mode().Perm())
	}
	if err := os.WriteFile(tmp, []byte("edited"), 0o644); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	mat := &Session{Folder: work, Store: s, Device: config.Device{ID: "qa-cow"}}
	wrote, err := mat.materializeFile("work.md", journal.FileState{Blob: sha, Size: int64(len("content")), Mode: 0o644}, map[string]store.CachedFile{})
	if err != nil || !wrote {
		t.Fatalf("materializeFile wrote=%v err=%v", wrote, err)
	}
	workInfo, err := os.Stat(filepath.Join(work, "work.md"))
	if err != nil {
		t.Fatal(err)
	}
	if workInfo.Mode().Perm() != 0o644 {
		t.Fatalf("worktree mode = %o, want 0644", workInfo.Mode().Perm())
	}
	if err := os.RemoveAll(s.Dir()); err != nil {
		t.Fatal(err)
	}
}

func TestQA_C03_MaterializeDeletesDanglingSymlink(t *testing.T) {
	be := sharedRemote(t)
	a, b := qaSession(t, "qa-a", be), qaSession(t, "qa-b", be)
	if err := os.Symlink("missing-target", filepath.Join(a.Folder, "link")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	cycle(t, b)
	if _, err := os.Lstat(filepath.Join(b.Folder, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(a.Folder, "link")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	cycle(t, b)
	if _, err := os.Lstat(filepath.Join(b.Folder, "link")); !os.IsNotExist(err) {
		t.Fatalf("dangling link remains: %v", err)
	}
	cycle(t, b)
	if _, err := os.Lstat(filepath.Join(b.Folder, "link")); !os.IsNotExist(err) {
		t.Fatalf("link resurrected: %v", err)
	}
}

func qaOp(path, dev, kind, blob, base string, lamport int64) journal.Op {
	return journal.Op{Seq: lamport, Lamport: lamport, Time: time.Unix(lamport, 0).UTC(), Device: dev, Kind: kind, Path: path, Blob: blob, Base: base, Size: int64(len(blob)), Mode: 0o644}
}

func TestQA_C05_C07_C08_BaseMergeThreePeersAndJSONValidation(t *testing.T) {
	be := sharedRemote(t)
	a, b, c := qaSession(t, "qa-a", be), qaSession(t, "qa-b", be), qaSession(t, "qa-c", be)
	write(t, a.Folder, "lines.txt", "a\nb\nc\n")
	cycle(t, a)
	cycle(t, b)
	cycle(t, c)
	write(t, a.Folder, "lines.txt", "A\nb\nc\n")
	cycle(t, a)
	ops, err := a.Store.DeviceOps(a.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) < 2 || ops[len(ops)-1].Base == "" {
		t.Fatalf("edit Base not recorded: %+v", ops)
	}
	write(t, b.Folder, "lines.txt", "a\nB\nc\n")
	write(t, c.Folder, "lines.txt", "a\nb\nC\n")
	cycle(t, b)
	cycle(t, c)
	cycle(t, a)
	cycle(t, b)
	cycle(t, c)
	for _, s := range []*Session{a, b, c} {
		if got := read(t, s.Folder, "lines.txt"); got != "A\nB\nC\n" {
			t.Fatalf("merged lines on %s = %q", s.Device.ID, got)
		}
	}

	base := qaBlob(t, a.Store, "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 3\n}\n")
	ja := qaBlob(t, a.Store, "{\n  \"a\": 10,\n  \"b\": 2,\n  \"c\": 3\n}\n")
	jb := qaBlob(t, a.Store, "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 30\n}\n")
	mine := qaOp("x.json", "a", journal.KindPut, ja, base, 2)
	theirs := qaOp("x.json", "b", journal.KindPut, jb, base, 3)
	bad := qaBlob(t, a.Store, "{\n  \"a\": 1,\n  \"b\": 2,\n  \"c\": 30,\n  \"unterminated\":\n}\n")
	badOp := qaOp("x.json", "b", journal.KindPut, bad, base, 4)
	if _, ok := a.tryMerge("x.json", mine, badOp, []journal.Op{qaOp("x.json", "z", journal.KindPut, base, "", 1), mine, badOp}); ok {
		t.Fatal("invalid JSON merge accepted")
	}
	copies, err := a.conflictCopiesWithState([]journal.Op{mine}, 2, []journal.Op{badOp}, &store.SyncState{}, []journal.Op{qaOp("x.json", "z", journal.KindPut, base, "", 1), mine, badOp}, map[string]journal.FileState{"x.json": {Blob: bad}})
	if err != nil || len(copies) != 1 || !strings.Contains(copies[0].Path, ".bdrive-conflict-") {
		t.Fatalf("invalid JSON conflict copy = %+v, err=%v", copies, err)
	}
	if _, ok := a.tryMerge("x.json", mine, theirs, []journal.Op{qaOp("x.json", "z", journal.KindPut, base, "", 1), mine, theirs}); !ok {
		t.Fatal("valid JSON merge rejected")
	}

	jlBase := qaBlob(t, a.Store, "{\"base\":1}\n")
	jlA := qaBlob(t, a.Store, "{\"base\":1}\n{\"a\":1}\n")
	jlB := qaBlob(t, a.Store, "{\"base\":1}\n{\"b\":1}\n")
	jla := qaOp("x.jsonl", "a", journal.KindPut, jlA, jlBase, 2)
	jlb := qaOp("x.jsonl", "b", journal.KindPut, jlB, jlBase, 3)
	m, ok := a.tryMerge("x.jsonl", jla, jlb, []journal.Op{qaOp("x.jsonl", "z", journal.KindPut, jlBase, "", 1), jla, jlb})
	if !ok {
		t.Fatal("JSONL append merge rejected")
	}
	out, err := os.ReadFile(a.Store.BlobPath(m.blob))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); got != "{\"base\":1}\n{\"a\":1}\n{\"b\":1}\n" {
		t.Fatalf("JSONL output = %q", got)
	}
	if _, ok := mergeJSONLAppends([]byte("1"), []byte("12"), []byte("13"), jla, jlb); ok {
		t.Fatal("mergeJSONLAppends accepted in-line mutation on unterminated base")
	}
	if mergedUnterm, ok := mergeJSONLAppends([]byte("{\"base\":1}"), []byte("{\"base\":1}\n{\"a\":1}\n"), []byte("{\"base\":1}\n{\"b\":1}\n"), jla, jlb); !ok || string(mergedUnterm) != "{\"base\":1}\n{\"a\":1}\n{\"b\":1}\n" {
		t.Fatalf("mergeJSONLAppends newline-separated append on unterminated base = (%v, %q)", ok, string(mergedUnterm))
	}

	// Peer edits from an older ancestor V0 while mine edits from a newer V1:
	// commonAncestor must select V0, not mine.Base (V1), so V0->V1 additions
	// are preserved instead of treated as deleted by the peer.
	v0Blob := qaBlob(t, a.Store, "line1\nline2\nline3\n")
	v1Blob := qaBlob(t, a.Store, "line1\nline2\nline3\nadded-in-v1\n")
	mineV2Blob := qaBlob(t, a.Store, "line1\nline2\nline3\nadded-in-v1\nadded-in-v2\n")
	theirFromV0Blob := qaBlob(t, a.Store, "LINE1-THEIRS\nline2\nline3\n")
	v0Op := qaOp("anc.txt", "z", journal.KindPut, v0Blob, "", 1)
	v1Op := qaOp("anc.txt", "z", journal.KindPut, v1Blob, v0Blob, 3)
	theirFromV0 := qaOp("anc.txt", "b", journal.KindPut, theirFromV0Blob, v0Blob, 2)
	mineFromV1 := qaOp("anc.txt", "a", journal.KindPut, mineV2Blob, v1Blob, 4)
	mergedAnc, ok := a.tryMerge("anc.txt", mineFromV1, theirFromV0, []journal.Op{v0Op, theirFromV0, v1Op, mineFromV1})
	if !ok {
		t.Fatal("merge across older peer base V0 and newer mine.Base V1 failed")
	}
	mergedAncBytes, err := os.ReadFile(a.Store.BlobPath(mergedAnc.blob))
	if err != nil {
		t.Fatal(err)
	}
	if got := string(mergedAncBytes); got != "LINE1-THEIRS\nline2\nline3\nadded-in-v1\nadded-in-v2\n" {
		t.Fatalf("merged content = %q, want V0-based merge preserving added-in-v1 and added-in-v2", got)
	}
}

func TestQA_C06_LazyBlobPullSkipsHistoricalOverwrittenBlobs(t *testing.T) {
	base := sharedRemote(t)
	count := &qaCountingBackend{Backend: base, gets: map[string]int{}}
	a := qaSession(t, "qa-a", count)
	for i := range 10 {
		write(t, a.Folder, "doc.md", string(rune('a'+i)))
		cycle(t, a)
	}
	write(t, a.Folder, "gone.md", "never-needed")
	cycle(t, a)
	if err := os.Remove(filepath.Join(a.Folder, "gone.md")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	fold, err := a.Store.ReplayFold()
	if err != nil {
		t.Fatal(err)
	}
	live := fold.Target["doc.md"].Blob
	count.reset()
	b := qaSession(t, "qa-b", count)
	cycle(t, b)
	for key, n := range count.snapshot() {
		if strings.HasPrefix(key, "blobs/") && n > 0 && key != "blobs/"+live {
			t.Fatalf("historical blob fetched %s (%d)", key, n)
		}
	}
	if got := read(t, b.Folder, "doc.md"); got != "j" {
		t.Fatalf("live content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(b.Folder, "gone.md")); !os.IsNotExist(err) {
		t.Fatalf("deleted file materialized: %v", err)
	}

	// An unpushed local edit retains its loser blob; pulling a peer edit must
	// fetch the peer winner and the cached base needed by the three-way merge.
	collisionCount := &qaCountingBackend{Backend: base, gets: map[string]int{}}
	c := qaSession(t, "qa-c", collisionCount)
	cycle(t, c)
	if c.Store.HasBlob(live) {
		t.Fatalf("Worktree-as-Store should have reclaimed live blob %s after materialization", live)
	}
	write(t, c.Folder, "doc.md", "local edit")
	c.Backend = nil
	if _, err := c.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := qaSession(t, "qa-d", collisionCount)
	cycle(t, d)
	write(t, d.Folder, "doc.md", "peer edit")
	cycle(t, d)
	peerOps, err := d.Store.DeviceOps(d.Device.ID)
	if err != nil || len(peerOps) == 0 {
		t.Fatalf("peer ops = %+v, err=%v", peerOps, err)
	}
	peerBlob := peerOps[len(peerOps)-1].Blob
	collisionCount.reset()
	c.Backend = collisionCount
	cycle(t, c)
	counts := collisionCount.snapshot()
	if counts["blobs/"+peerBlob] == 0 || counts["blobs/"+live] == 0 {
		t.Fatalf("collision fetches = %v, peer=%s base=%s", counts, peerBlob, live)
	}
	if f, err := c.Store.OpenVersionContent(c.activeMountRoots(), peerBlob); err != nil {
		t.Fatalf("peer winner content unavailable: %v", err)
	} else {
		f.Close()
	}
	localOps, err := c.Store.DeviceOps(c.Device.ID)
	if err != nil || len(localOps) == 0 {
		t.Fatalf("local ops missing: %+v, err=%v", localOps, err)
	}
	if f, err := c.Store.OpenVersionContent(c.activeMountRoots(), localOps[len(localOps)-1].Blob); err != nil {
		t.Fatalf("local loser content unavailable: %v", err)
	} else {
		f.Close()
	}
}

type qaCountingBackend struct {
	remote.Backend
	mu   sync.Mutex
	gets map[string]int
}

func (b *qaCountingBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	b.gets[key]++
	b.mu.Unlock()
	return b.Backend.Get(ctx, key)
}
func (b *qaCountingBackend) reset() { b.mu.Lock(); defer b.mu.Unlock(); b.gets = map[string]int{} }
func (b *qaCountingBackend) snapshot() map[string]int {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := map[string]int{}
	for k, v := range b.gets {
		out[k] = v
	}
	return out
}

func TestQA_C09_C10_SpoolFlockAndMultiWorktreePruneLocalBlobs(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	const n = 100
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if err := s.LogRead("r/"+string(rune(i))+".md", "s"); err != nil {
				t.Error(err)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			if err := s.LogInboundForMount("mount2", "p/"+string(rune(i))+".md", i%2 == 0); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	var readDrain sync.WaitGroup
	readResults := make(chan []store.ReadEvent, 4)
	for range 4 {
		readDrain.Add(1)
		go func() {
			defer readDrain.Done()
			got, err := s.PendingReads()
			if err != nil {
				t.Error(err)
				return
			}
			readResults <- got
		}()
	}
	readDrain.Wait()
	close(readResults)
	for got := range readResults {
		if len(got) != n {
			t.Fatalf("concurrent reads drain = %d, want %d", len(got), n)
		}
	}
	if err := s.ClearPendingReads(); err != nil {
		t.Fatal(err)
	}
	var inboundDrain sync.WaitGroup
	inboundResults := make(chan []store.InboundEvent, 4)
	for range 4 {
		inboundDrain.Add(1)
		go func() {
			defer inboundDrain.Done()
			got, err := s.DrainInboundForMount("mount2")
			if err != nil {
				t.Error(err)
				return
			}
			inboundResults <- got
		}()
	}
	inboundDrain.Wait()
	close(inboundResults)
	var inboundTotal int
	for got := range inboundResults {
		inboundTotal += len(got)
	}
	if inboundTotal != n {
		t.Fatalf("concurrent inbound drain = %d, want %d", inboundTotal, n)
	}
	live := qaBlob(t, s, "live")
	old := qaBlob(t, s, "base-blob")
	orphan := qaBlob(t, s, "truly-orphan-blob")
	op := journal.Op{Seq: 1, Lamport: 1, Time: time.Now(), Device: "qa", Kind: journal.KindPut, Path: "live", Blob: live, Base: old, Size: 4}
	if err := s.AppendOps("qa", []journal.Op{op}); err != nil {
		t.Fatal(err)
	}
	cache := map[string]store.CachedFile{"other": {Blob: live}}
	if err := s.SaveCache("mount2", cache); err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Hour)
	_ = os.Chtimes(s.BlobPath(old), past, past)
	_ = os.Chtimes(s.BlobPath(orphan), past, past)
	removed, _, err := s.PruneLocalBlobs(nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if removed != 1 || s.HasBlob(orphan) || !s.HasBlob(live) || !s.HasBlob(old) {
		t.Fatalf("PruneLocalBlobs removed=%d, hasOrphan=%v, hasLive=%v, hasBase=%v",
			removed, s.HasBlob(orphan), s.HasBlob(live), s.HasBlob(old))
	}
}

func TestQA_V2JournalAppendAndTailPullWithFallback(t *testing.T) {
	be := newQAJournalBackend()
	a, b := qaSession(t, "qa-a", be), qaSession(t, "qa-b", be)
	write(t, a.Folder, "one", "1")
	cycle(t, a)
	cycle(t, b)
	write(t, a.Folder, "two", "2")
	cycle(t, a)
	if be.appendCalls == 0 {
		t.Fatal("append path not used")
	}
	cycle(t, b)
	if be.tailCalls == 0 {
		t.Fatal("tail path not used")
	}
	beforeFull := be.putJournalCalls
	be.unsupported = true
	write(t, a.Folder, "three", "3")
	cycle(t, a)
	if be.putJournalCalls <= beforeFull {
		t.Fatal("full journal fallback not used")
	}
}

type qaJournalBackend struct {
	mu                                      sync.Mutex
	objects                                 map[string][]byte
	modified                                map[string]time.Time
	modClock                                time.Time
	appendCalls, tailCalls, putJournalCalls int
	getCalls                                map[string]int
	unsupported                             bool
}

func newQAJournalBackend() *qaJournalBackend {
	return &qaJournalBackend{
		objects:  map[string][]byte{},
		modified: map[string]time.Time{},
		modClock: time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC),
		getCalls: map[string]int{},
	}
}
func (b *qaJournalBackend) Put(_ context.Context, key string, r io.Reader, _ int64) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.objects[key] = append([]byte(nil), data...)
	b.modClock = b.modClock.Add(time.Millisecond)
	b.modified[key] = b.modClock
	if strings.HasPrefix(key, "journal/") {
		b.putJournalCalls++
	}
	return nil
}
func (b *qaJournalBackend) Get(_ context.Context, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	b.getCalls[key]++
	d, ok := b.objects[key]
	b.mu.Unlock()
	if !ok {
		return nil, os.ErrNotExist
	}
	return io.NopCloser(bytes.NewReader(d)), nil
}
func (b *qaJournalBackend) resetPullCounts() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tailCalls = 0
	b.getCalls = map[string]int{}
}
func (b *qaJournalBackend) getCount(key string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.getCalls[key]
}
func (b *qaJournalBackend) List(_ context.Context, prefix string) ([]remote.Object, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []remote.Object
	for k, v := range b.objects {
		if strings.HasPrefix(k, prefix) {
			out = append(out, remote.Object{Key: k, Size: int64(len(v)), Modified: b.modified[k]})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}
func (b *qaJournalBackend) Exists(_ context.Context, key string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.objects[key]
	return ok, nil
}
func (b *qaJournalBackend) Close() error { return nil }
func (b *qaJournalBackend) AppendJournal(_ context.Context, req remote.JournalAppendRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.appendCalls++
	if b.unsupported {
		return remote.ErrJournalAppendUnsupported
	}
	key := "journal/" + req.Device + ".jsonl"
	b.objects[key] = append(b.objects[key], req.Data...)
	b.modClock = b.modClock.Add(time.Millisecond)
	b.modified[key] = b.modClock
	return nil
}
func (b *qaJournalBackend) GetJournalTail(_ context.Context, key string, offset int64, prefixSHA string) (io.ReadCloser, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.tailCalls++
	d := b.objects[key]
	if offset > int64(len(d)) {
		return nil, false, errors.New("offset")
	}
	appended := false
	if offset == 0 {
		appended = true
	} else {
		sum := sha256.Sum256(d[:offset])
		appended = hex.EncodeToString(sum[:]) == prefixSHA
	}
	if appended {
		return io.NopCloser(bytes.NewReader(d[offset:])), true, nil
	}
	return io.NopCloser(bytes.NewReader(d)), false, nil
}

func TestQA_RedefinesAppliedDetectsBaseMutation(t *testing.T) {
	ts := time.Date(2026, 11, 9, 15, 0, 0, 0, time.UTC)
	baseA := strings.Repeat("a", 64)
	baseB := strings.Repeat("b", 64)
	blob := strings.Repeat("c", 64)
	applied := []journal.Op{{
		Device: "peer-dev", Seq: 1, Lamport: 10, Time: ts,
		Kind: journal.KindPut, Path: "notes/doc.md", Blob: blob, Base: baseA, Size: 42, Mode: 0o644,
	}}
	same := []journal.Op{applied[0]}
	if redefinesApplied(same, applied) {
		t.Fatal("identical op was flagged as redefinition")
	}
	mutatedBase := []journal.Op{applied[0]}
	mutatedBase[0].Base = baseB
	if !redefinesApplied(mutatedBase, applied) {
		t.Fatal("redefinesApplied failed to detect Base mutation on applied (Device, Seq)")
	}

	// End-to-end pull check: a larger journal rewrite must be fetched rather
	// than skipped by the size gate, then rejected by redefinesApplied when it
	// mutates Base on an applied (Device, Seq) slot.
	remoteStore := newQAJournalBackend()
	victim := newDevice(t, "victim-dev", remoteStore)
	contentA := "same-size-body-A"
	contentB := "same-size-body-B"
	shaA := secfx4Blob(t, remoteStore, contentA)
	shaB := secfx4Blob(t, remoteStore, contentB)
	baseRemoteA := secfx4Blob(t, remoteStore, strings.Repeat("base-a", 16))
	baseRemoteB := secfx4Blob(t, remoteStore, strings.Repeat("base-b", 16))
	initial := journal.Op{
		Device: "peer-large", Seq: 1, Lamport: 1, Time: ts,
		Kind: journal.KindPut, Path: "a.txt", Blob: shaA, Base: baseRemoteA,
		Size: int64(len(contentA)), Mode: 0o644,
	}
	initialBytes, err := json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	lineA := string(initialBytes) + "\n"
	secfx4Journal(t, remoteStore, "peer-large", lineA)
	cycle(t, victim)
	if got := read(t, victim.Folder, "a.txt"); got != contentA {
		t.Fatalf("victim did not apply initial peer op: %q", got)
	}
	remoteStore.resetPullCounts()
	mutated := initial
	mutated.Base = baseRemoteB
	mutatedBytes, err := json.Marshal(mutated)
	if err != nil {
		t.Fatal(err)
	}
	lineB := string(mutatedBytes) + "\n"
	if len(lineB) != len(lineA) {
		t.Fatalf("same-size rewrite length changed: old=%d new=%d", len(lineA), len(lineB))
	}
	secfx4Journal(t, remoteStore, "peer-large", lineB)
	cycle(t, victim)
	if remoteStore.tailCalls != 1 {
		t.Fatalf("same-size rewrite tail calls = %d, want 1", remoteStore.tailCalls)
	}
	if got := read(t, victim.Folder, "a.txt"); got != contentA {
		t.Fatalf("same-size Base-mutating rewrite was accepted: %q", got)
	}
	storedBefore, err := victim.Store.DeviceOps("peer-large")
	if err != nil {
		t.Fatal(err)
	}
	if len(storedBefore) != 1 || storedBefore[0].Base != initial.Base || storedBefore[0].Blob != initial.Blob {
		t.Fatalf("stored ops before rewrite = %+v, want [%+v]", storedBefore, initial)
	}

	remoteStore.resetPullCounts()
	rewritten := lineB +
		secfx7Op(t, "peer-large", 2, journal.KindPut, "c.txt", shaB, len(contentB)) + "\n"
	if len(rewritten) <= len(lineA) {
		t.Fatalf("larger rewrite is not larger: old=%d new=%d", len(lineA), len(rewritten))
	}
	secfx4Journal(t, remoteStore, "peer-large", rewritten)
	cycle(t, victim)
	if remoteStore.tailCalls != 1 {
		t.Fatalf("larger rewrite tail calls = %d, want 1", remoteStore.tailCalls)
	}
	if got := read(t, victim.Folder, "a.txt"); got != contentA {
		t.Fatalf("larger Base-mutating rewrite was accepted: %q", got)
	}
	if _, err := os.Stat(filepath.Join(victim.Folder, "c.txt")); !os.IsNotExist(err) {
		t.Fatalf("larger rewrite appended op was accepted: err=%v", err)
	}
	storedAfter, err := victim.Store.DeviceOps("peer-large")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(storedAfter, storedBefore) {
		t.Fatalf("local peer ops were overwritten by larger rewrite: %+v", storedAfter)
	}

	// A peer withdrawing an applied op under a read-only path must not cause a
	// read-only / folder-restricted client to re-assert the op into its own journal.
	roLine1 := secfx7Op(t, "peer-ro", 1, journal.KindPut, "ro/doc.txt", shaA, len(contentA)) + "\n"
	roLine2 := secfx7Op(t, "peer-ro", 2, journal.KindPut, "other.txt", shaB, len(contentB)) + "\n"
	secfx4Journal(t, remoteStore, "peer-ro", roLine1+roLine2)
	cycle(t, victim)
	stRO, err := victim.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	stRO.ReadOnly = []string{"ro/"}
	if err := victim.Store.SaveSync(stRO); err != nil {
		t.Fatal(err)
	}
	roLine3 := secfx7Op(t, "peer-ro", 3, journal.KindPut, "other2.txt", shaB, len(contentB)) + "\n"
	secfx4Journal(t, remoteStore, "peer-ro", "{corrupt-line\n"+roLine2+roLine3)
	cycle(t, victim)
	ownOps, err := victim.Store.DeviceOps(victim.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ownOps {
		if strings.HasPrefix(op.Path, "ro/") {
			t.Fatalf("victim re-asserted read-only path into own journal: %+v", op)
		}
	}
}
func TestQA_PruneLocalBlobsReclaimsPushedHistoryAndPullSkipsUnchanged(t *testing.T) {
	be := newQAJournalBackend()
	devA, devB := qaSession(t, "devA", be), qaSession(t, "devB", be)

	for _, content := range []string{"v1", "v2", "v3"} {
		write(t, devA.Folder, "doc.txt", content)
		cycle(t, devA)
	}
	ops, err := devA.Store.DeviceOps(devA.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 3 {
		t.Fatalf("devA ops = %d, want 3", len(ops))
	}
	v1, v2, v3 := ops[0].Blob, ops[1].Blob, ops[2].Blob
	st, err := devA.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if st.PushedOps != 3 {
		t.Fatalf("PushedOps = %d, want 3", st.PushedOps)
	}
	write(t, devB.Folder, "peer-seed.txt", "seed")
	cycle(t, devB)
	cycle(t, devA)
	fold, err := devA.Store.ReplayFold()
	if err != nil {
		t.Fatal(err)
	}
	if got := fold.Target["doc.txt"].Blob; got != v3 {
		t.Fatalf("live fold blob = %s, want %s", got, v3)
	}
	cache, err := devA.Store.LoadCache(devA.mountID())
	if err != nil {
		t.Fatal(err)
	}
	if got := cache["doc.txt"].Blob; got != v3 {
		t.Fatalf("live cache blob = %s, want %s", got, v3)
	}

	// Worktree-as-Store: pushed history and already-materialized blobs were reclaimed.
	if devA.Store.HasBlob(v1) || devA.Store.HasBlob(v2) || devA.Store.HasBlob(v3) {
		t.Fatalf("pushed blobs unexpectedly retained in .bdrive/blobs: v1=%v v2=%v v3=%v",
			devA.Store.HasBlob(v1), devA.Store.HasBlob(v2), devA.Store.HasBlob(v3))
	}

	// Stage v1, v2, v3 to test PruneLocalBlobs and PruneBlobsWithPolicy directly.
	for _, content := range []string{"v1", "v2", "v3"} {
		qaBlob(t, devA.Store, content)
	}
	minAge := time.Minute
	old := time.Now().Add(-2 * time.Hour)
	for _, blob := range []string{v1, v2} {
		if err := os.Chtimes(devA.Store.BlobPath(blob), old, old); err != nil {
			t.Fatal(err)
		}
	}
	removed, _, err := devA.Store.PruneLocalBlobs(nil, minAge)
	if err != nil {
		t.Fatal(err)
	}
	if removed < 2 || devA.Store.HasBlob(v1) || devA.Store.HasBlob(v2) || !devA.Store.HasBlob(v3) {
		t.Fatalf("generic prune removed=%d, v1=%v, v2=%v, v3=%v",
			removed, devA.Store.HasBlob(v1), devA.Store.HasBlob(v2), devA.Store.HasBlob(v3))
	}
	if _, _, err := devA.Store.PruneLocalBlobsForDevice(devA.Device.ID, nil, minAge); err != nil {
		t.Fatal(err)
	}
	if !devA.Store.HasBlob(v3) {
		t.Fatal("device prune removed the live v3 blob")
	}
	if err := os.Chtimes(devA.Store.BlobPath(v3), old, old); err != nil {
		t.Fatal(err)
	}
	if removed, _, err := devA.Store.PruneBlobsWithPolicy(devA.Device.ID, []store.MountPolicy{{MountID: devA.mountID()}}, nil, minAge, false); err != nil || removed != 1 || devA.Store.HasBlob(v3) {
		t.Fatalf("policy prune of materialized v3 = (%d, %v), has=%v", removed, err, devA.Store.HasBlob(v3))
	}

	write(t, devA.Folder, "doc.txt", "v4")
	devA.Backend = nil
	cycle(t, devA)
	devA.Backend = be
	ops, err = devA.Store.DeviceOps(devA.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	v4op := ops[len(ops)-1]
	if v4op.Blob == "" || v4op.Base != v3 {
		t.Fatalf("v4 op = %+v, want Base=%s", v4op, v3)
	}
	st, err = devA.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if st.PushedOps != 3 {
		t.Fatalf("unpushed v4 changed PushedOps to %d", st.PushedOps)
	}
	qaBlob(t, devA.Store, "v3")
	for _, blob := range []string{v3, v4op.Blob} {
		if err := os.Chtimes(devA.Store.BlobPath(blob), old, old); err != nil {
			t.Fatal(err)
		}
	}
	removed, _, err = devA.Store.PruneBlobsWithPolicy(devA.Device.ID, []store.MountPolicy{{MountID: devA.mountID()}}, nil, minAge, false)
	if err != nil {
		t.Fatal(err)
	}
	if !devA.Store.HasBlob(v3) || !devA.Store.HasBlob(v4op.Blob) {
		t.Fatalf("unpushed prune removed Base/blob: removed=%d, base=%v, blob=%v",
			removed, devA.Store.HasBlob(v3), devA.Store.HasBlob(v4op.Blob))
	}

	devA.Backend = be
	be.resetPullCounts()
	cycle(t, devA)
	if be.tailCalls != 0 {
		t.Fatalf("unchanged peer journal tail calls = %d, want 0", be.tailCalls)
	}

	write(t, devB.Folder, "peer.txt", "peer")
	cycle(t, devB)
	bOps, err := devB.Store.DeviceOps(devB.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	var peerBlob string
	for _, op := range bOps {
		if op.Path == "peer.txt" && op.Kind == journal.KindPut {
			peerBlob = op.Blob
		}
	}
	if peerBlob == "" {
		t.Fatal("devB peer op was not recorded")
	}

	be.resetPullCounts()
	cycle(t, devA)
	if be.tailCalls != 1 {
		t.Fatalf("grown peer journal tail calls = %d, want 1", be.tailCalls)
	}
	for _, blob := range []string{v1, v2, v3} {
		if be.getCount("blobs/" + blob) != 0 {
			t.Fatalf("historical devA blob %s was re-fetched %d times", blob, be.getCount("blobs/"+blob))
		}
	}
	if got := read(t, devA.Folder, "peer.txt"); got != "peer" {
		t.Fatalf("peer.txt = %q, want peer", got)
	}
	if f, err := devA.Store.OpenVersionContent(devA.activeMountRoots(), peerBlob); err != nil {
		t.Fatalf("peer.txt version content unavailable: %v", err)
	} else {
		f.Close()
	}
}
