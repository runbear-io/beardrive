package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/secrets"
	"github.com/runbear-io/beardrive/internal/store"
)

// TestPushProgress verifies the push phase reports upload progress: the total
// is the number of unique blobs, Done climbs to that total, and byte totals
// are populated. (Done isn't strictly ordered across the parallel workers, so
// we only assert it reaches the total.)
func TestPushProgress(t *testing.T) {
	a := newDevice(t, "deva", sharedRemote(t))
	const n = 25
	for i := 0; i < n; i++ {
		write(t, a.Folder, fmt.Sprintf("f%02d.txt", i), fmt.Sprintf("unique content for file %d — pad pad pad", i))
	}
	var mu sync.Mutex
	var total, maxDone int
	var toBytes int64
	a.OnProgress = func(p Progress) {
		mu.Lock()
		defer mu.Unlock()
		total = p.Total
		toBytes = p.ToBytes
		if p.Done > maxDone {
			maxDone = p.Done
		}
	}
	cycle(t, a)
	if total != n {
		t.Fatalf("progress Total = %d, want %d", total, n)
	}
	if maxDone != n {
		t.Fatalf("progress reached Done = %d, want %d", maxDone, n)
	}
	if toBytes == 0 {
		t.Fatal("progress ToBytes should be > 0")
	}
}

// TestPushCachesVerifiedHTTPBlobsAfterPartialFailure covers the retry shape
// where most immutable blobs are already present but a later sign is refused.
// The second attempt must not repeat either sign or exists for the confirmed
// blobs, even though the failed push leaves the journal cursor unchanged.
func TestPushCachesVerifiedHTTPBlobsAfterPartialFailure(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	const n = 10
	ctx := context.Background()

	st, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	ops := make([]journal.Op, 0, n)
	existing := make(map[string]bool, n-1)
	var failedKey string
	for i := range n {
		sum, size, err := st.PutBlobBytes([]byte(fmt.Sprintf("cache-test-blob-%02d", i)))
		if err != nil {
			t.Fatal(err)
		}
		key := "blobs/" + sum
		if i == n-1 {
			failedKey = key
		} else {
			existing[key] = true
		}
		ops = append(ops, journal.Op{
			Seq: int64(i + 1), Lamport: int64(i + 1), Device: "deva",
			Kind: journal.KindPut, Path: fmt.Sprintf("file-%02d", i),
			Blob: sum, Size: size, Time: time.Now().UTC(),
		})
	}

	var mu sync.Mutex
	signs := make(map[string]int, n)
	exists := make(map[string]int, n)
	var existingSigns, existingExists int
	ready := make(chan struct{})
	var readyOnce sync.Once
	maybeReady := func() {
		if existingSigns == n-1 && existingExists == n-1 {
			readyOnce.Do(func() { close(ready) })
		}
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/store/sign"):
			var in struct {
				Key string `json:"key"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			signs[in.Key]++
			if existing[in.Key] {
				existingSigns++
				maybeReady()
			}
			mu.Unlock()
			if in.Key == failedKey {
				<-ready
				http.Error(w, "quota exceeded", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"mode":"direct","exists":true}`)
		case strings.HasSuffix(r.URL.Path, "/store/exists"):
			key := r.URL.Query().Get("key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"exists":true}`)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			mu.Lock()
			exists[key]++
			if existing[key] {
				existingExists++
				maybeReady()
			}
			mu.Unlock()
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	be, err := remote.Open(ctx, ts.URL+"/p/p-0001")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	s := &Session{Store: st, Device: config.Device{ID: "deva"}, Backend: be}
	state := store.SyncState{Device: "deva"}

	if err := s.push(ctx, ops, &state); err == nil {
		t.Fatal("first push unexpectedly succeeded despite quota refusal")
	}
	if state.PushedOps != 0 {
		t.Fatalf("failed push advanced PushedOps to %d", state.PushedOps)
	}
	if err := s.push(ctx, ops, &state); err == nil {
		t.Fatal("second push unexpectedly succeeded despite quota refusal")
	}

	mu.Lock()
	defer mu.Unlock()
	for key := range existing {
		if got := signs[key]; got != 1 {
			t.Fatalf("sign requests for verified %s = %d, want 1", key, got)
		}
		if got := exists[key]; got != 1 {
			t.Fatalf("exists requests for verified %s = %d, want 1", key, got)
		}
	}
	if got := signs[failedKey]; got != 2 {
		t.Fatalf("sign requests for failed %s = %d, want 2", failedKey, got)
	}
	if got := exists[failedKey]; got != 0 {
		t.Fatalf("exists requests for failed %s = %d, want 0", failedKey, got)
	}
}

// newDevice simulates one device: its own folder, volume store, and identity,
// all syncing through a shared file:// remote.
func newDevice(t *testing.T, name string, backend remote.Backend) *Session {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	return &Session{
		Folder:  t.TempDir(),
		Store:   st,
		Device:  config.Device{ID: name, Name: name, Author: name + "@test"},
		Backend: backend,
	}
}

func sharedRemote(t *testing.T) remote.Backend {
	t.Helper()
	be, err := remote.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return be
}

func write(t *testing.T, folder, rel, content string) {
	t.Helper()
	abs := filepath.Join(folder, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, folder, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func cycle(t *testing.T, s *Session) *Result {
	t.Helper()
	res, err := s.Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Offline {
		t.Fatalf("unexpected offline: %v", res.OfflineErr)
	}
	return res
}

func TestOfflineCycle(t *testing.T) {
	a := newDevice(t, "deva", nil)
	write(t, a.Folder, "notes/hello.md", "hi")
	res := cycle(t, a)
	if res.LocalOps != 1 {
		t.Fatalf("LocalOps = %d, want 1", res.LocalOps)
	}
	// idempotent: second cycle sees no changes
	res = cycle(t, a)
	if res.Activity() {
		t.Fatalf("second cycle should be quiet, got %+v", res)
	}
}

func TestQuietCycleDoesNotRewriteCache(t *testing.T) {
	a := newDevice(t, "deva", nil)
	write(t, a.Folder, "quiet.txt", "unchanged")
	cycle(t, a)
	cacheGenBefore := queryCacheGen(t, a.Store, a.mountID())
	foldGenBefore := queryFoldGen(t, a.Store)
	cycle(t, a)
	if got := queryCacheGen(t, a.Store, a.mountID()); got != cacheGenBefore {
		t.Fatalf("quiet cycle bumped cache_gen %d -> %d", cacheGenBefore, got)
	}
	if got := queryFoldGen(t, a.Store); got != foldGenBefore {
		t.Fatalf("quiet cycle bumped fold_gen %d -> %d", foldGenBefore, got)
	}
}

func TestTargetedScanDoesNotDeleteUnvisitedCacheKeys(t *testing.T) {
	a := newDevice(t, "deva", nil)
	write(t, a.Folder, "left.txt", "left")
	write(t, a.Folder, "right.txt", "right")
	cycle(t, a)
	write(t, a.Folder, "left.txt", "left v2")
	res, err := a.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{
		Path: "left.txt", Kind: ScanWrite,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.LocalOps != 1 {
		t.Fatalf("targeted LocalOps = %d, want 1", res.LocalOps)
	}
	cache, err := a.Store.LoadCache(a.mountID())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache["right.txt"]; !ok {
		t.Fatalf("targeted scan deleted unvisited cache key: %v", cache)
	}
}

func TestCycleWithoutHintStillJournalsUnnamedEdit(t *testing.T) {
	a := newDevice(t, "deva", nil)
	write(t, a.Folder, "first.txt", "one")
	cycle(t, a)
	write(t, a.Folder, "second.txt", "two")
	if res := cycle(t, a); res.LocalOps != 1 {
		t.Fatalf("nil-hint cycle LocalOps = %d, want 1", res.LocalOps)
	}
}

func TestTargetedScanReconcilesExactDelete(t *testing.T) {
	a := newDevice(t, "deva", nil)
	write(t, a.Folder, "gone.txt", "gone")
	write(t, a.Folder, "keep.txt", "keep")
	cycle(t, a)
	if err := os.Remove(filepath.Join(a.Folder, "gone.txt")); err != nil {
		t.Fatal(err)
	}
	res, err := a.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{
		Path: "gone.txt", Kind: ScanRemove,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.LocalOps != 1 {
		t.Fatalf("targeted delete LocalOps = %d, want 1", res.LocalOps)
	}
	cache, err := a.Store.LoadCache(a.mountID())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache["keep.txt"]; !ok {
		t.Fatalf("targeted delete removed sibling cache key: %v", cache)
	}
}

func TestIgnoreEditForcesFullScan(t *testing.T) {
	a := newDevice(t, "deva", nil)
	write(t, a.Folder, "ignored/secret.txt", "secret")
	cycle(t, a)
	write(t, a.Folder, IgnoreFile, "ignored/\n")
	res, err := a.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{
		Path: IgnoreFile, Kind: ScanWrite,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.LocalOps != 1 {
		t.Fatalf("ignore edit LocalOps = %d, want ignore-file put only", res.LocalOps)
	}
	cache, err := a.Store.LoadCache(a.mountID())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache["ignored/secret.txt"]; ok {
		t.Fatalf("ignored path remained in cache after full policy scan: %v", cache)
	}
}

func TestIgnoreFingerprintFastScanAndPeerNarrowing(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	a.MountID = "creator"
	if _, err := config.SaveProject(a.Folder, config.Project{ID: a.MountID}); err != nil {
		t.Fatal(err)
	}
	const rules = "drop/\n"
	write(t, a.Folder, IgnoreFile, rules)
	write(t, a.Folder, "keep.txt", "keep")
	write(t, a.Folder, "drop/secret.txt", "secret")
	cycle(t, a)
	cycle(t, a)
	st, err := a.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if st.IgnoreAccepted != rules {
		t.Fatalf("creator IgnoreAccepted = %q, want %q", st.IgnoreAccepted, rules)
	}
	res, err := a.CycleWithScanHint(context.Background(), &ScanHint{Full: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.ScanFull {
		t.Fatal("CycleWithScanHint(&ScanHint{Full: true}) did not set ScanFull")
	}
	if !a.Store.IgnoreFingerprintMatches(a.mountID(), computeIgnoreFingerprint(rules, nil, st.IgnoreAccepted, st.IgnorePulled)) {
		t.Fatal("second full scan did not record the ignore fingerprint")
	}

	filter, err := loadFilter(a.Folder, nil)
	if err != nil {
		t.Fatal(err)
	}
	keepWalked := false
	if err := walkFolderPathsFast(a.Folder, filter, nil, func(rel string, _ fs.DirEntry) bool {
		return rel == "keep.txt"
	}, nil, func(_, rel string, _ fs.DirEntry, _ verdict) error {
		if rel == "keep.txt" {
			keepWalked = true
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if keepWalked {
		t.Fatal("walkFolderPathsFast visited a verified unchanged regular file")
	}
	be2 := sharedRemote(t)
	c := newDevice(t, "devc", be2)
	d := newDevice(t, "devd", be2)
	write(t, c.Folder, "drop/secret.txt", "secret")
	cycle(t, c)
	cycle(t, d)
	if _, ok := mustCache(t, d)["drop/secret.txt"]; !ok {
		t.Fatal("peer did not materialize the initially shared file")
	}
	// A peer-authored narrowed rule must force the slow path and drop the
	// newly ignored path from the receiver's cache without journaling a delete.
	write(t, c.Folder, IgnoreFile, "drop/\n")
	cycle(t, c)
	cycle(t, d)
	cycle(t, d)
	if _, ok := mustCache(t, d)["drop/secret.txt"]; ok {
		t.Fatal("peer-narrowed ignore left the newly ignored path in cache")
	}
}

func mustCache(t *testing.T, s *Session) map[string]store.CachedFile {
	t.Helper()
	cache, err := s.Store.LoadCache(s.mountID())
	if err != nil {
		t.Fatal(err)
	}
	return cache
}

func TestUnreadablePeerJournalLeavesStateUntouched(t *testing.T) {
	s := newDevice(t, "local", nil)
	write(t, s.Folder, IgnoreFile, "private/\n")
	st, err := s.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	st.Lamport = 41
	st.IgnoreAccepted = "private/\n"
	st.IgnorePulled = "private/\n"
	if err := s.Store.SaveSync(st); err != nil {
		t.Fatal(err)
	}
	dropSQLiteTable(t, s.Store, "ops")
	_, err = s.Cycle(context.Background())
	if err == nil {
		t.Fatal("cycle with unreadable peer journal unexpectedly succeeded")
	}
	if got := read(t, s.Folder, IgnoreFile); got != "private/\n" {
		t.Fatalf("ignore file changed after unreadable peer journal: %q", got)
	}
	after, err := s.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if after.Lamport != st.Lamport {
		t.Fatalf("persisted Lamport = %d, want %d", after.Lamport, st.Lamport)
	}
}

func TestPullPrefixAppendAndRewritePaths(t *testing.T) {
	be := sharedRemote(t)
	s := newDevice(t, "local", be)
	ctx := context.Background()
	op1 := journal.Op{Seq: 1, Lamport: 1, Device: "peer", Kind: journal.KindDelete, Path: "one.txt", Time: time.Now().UTC()}
	op2 := journal.Op{Seq: 2, Lamport: 2, Device: "peer", Kind: journal.KindDelete, Path: strings.Repeat("two", 100), Time: time.Now().UTC()}
	line := func(op journal.Op) []byte {
		b, err := json.Marshal(op)
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	first := line(op1)
	if err := be.Put(ctx, "journal/peer.jsonl", strings.NewReader(string(first)), int64(len(first))); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.pull(ctx, map[string]store.CachedFile{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("initial pull ops = %d, want 1", len(got))
	}
	appended := append(append([]byte(nil), first...), line(op2)...)
	if err := be.Put(ctx, "journal/peer.jsonl", strings.NewReader(string(appended)), int64(len(appended))); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.pull(ctx, map[string]store.CachedFile{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Seq != op2.Seq {
		t.Fatalf("prefix append pull = %+v, want op2", got)
	}
	op1Rewritten := op1
	op1Rewritten.Seq = 3
	op1Rewritten.Lamport = 3
	op1Rewritten.Path = strings.Repeat("rewritten", 100)
	op3 := journal.Op{Seq: 4, Lamport: 4, Device: "peer", Kind: journal.KindDelete, Path: "three.txt", Time: time.Now().UTC()}
	rewrite := append(append(line(op1Rewritten), line(op2)...), line(op3)...)
	if err := be.Put(ctx, "journal/peer.jsonl", strings.NewReader(string(rewrite)), int64(len(rewrite))); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.pull(ctx, map[string]store.CachedFile{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("rewrite pull = %+v, want 3 ops", got)
	}
	peerOps, err := s.Store.DeviceOps("peer")
	if err != nil || len(peerOps) != 4 {
		t.Fatalf("stored peer ops = %+v (err %v), want 4 (seq 1..4)", peerOps, err)
	}
	fi, err := os.Stat(filepath.Join(s.Store.Dir(), "db", "volume.db"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("volume.db mode = %o, want 600", fi.Mode().Perm())
	}
}

func TestEmptyFilteredMountInitializesCache(t *testing.T) {

	st, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	dev := config.Device{ID: "dev1", Name: "dev1", Author: "dev1@test"}
	m1 := &Session{Folder: t.TempDir(), MountID: "mount1", Store: st, Device: dev}
	write(t, m1.Folder, "shared.txt", "from the project")
	cycle(t, m1)

	m2 := &Session{Folder: t.TempDir(), MountID: "mount2", Store: st, Device: dev}
	_, err = config.SaveProject(m2.Folder, config.Project{ID: m2.MountID, Include: []string{"never"}})
	if err != nil {
		t.Fatal(err)
	}
	cycle(t, m2)
	if !st.HasCache(m2.MountID) {
		t.Fatal("empty first cycle did not initialize the mount cache")
	}
	cache, err := st.LoadCache(m2.MountID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cache) != 0 {
		t.Fatalf("filtered first cycle cache = %v, want empty", cache)
	}

	if _, err := config.SaveProject(m2.Folder, config.Project{ID: m2.MountID}); err != nil {
		t.Fatal(err)
	}
	write(t, m2.Folder, "shared.txt", "local edit")
	res := cycle(t, m2)
	if res.LocalOps != 1 || res.Adopted != 0 {
		t.Fatalf("later local file was treated as a join adoption: %+v", res)
	}
}

func TestJoiningIgnoresPartialHint(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	write(t, a.Folder, "shared.txt", "project")
	cycle(t, a)

	b := newDevice(t, "devb", be)
	write(t, b.Folder, "shared.txt", "stale local")
	res, err := b.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{
		Path: "unrelated.txt", Kind: ScanWrite,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Adopted == 0 {
		t.Fatalf("joining cycle did not use adoption path: %+v", res)
	}
	if got := read(t, b.Folder, "shared.txt"); got != "project" {
		t.Fatalf("joined content = %q, want project", got)
	}
}

func TestEmptyHintPullsWithoutLocalDeletePass(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)
	write(t, a.Folder, "peer.txt", "peer")
	cycle(t, a)
	cycle(t, b)
	write(t, a.Folder, "new-peer.txt", "new")
	cycle(t, a)
	res, err := b.CycleWithScanHint(context.Background(), &ScanHint{})
	if err != nil {
		t.Fatal(err)
	}
	if res.PulledOps == 0 || read(t, b.Folder, "new-peer.txt") != "new" {
		t.Fatalf("empty hint did not pull peer update: %+v", res)
	}
	cache, err := b.Store.LoadCache(b.mountID())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cache["peer.txt"]; !ok {
		t.Fatalf("remote-only cycle deleted unrelated cached path: %v", cache)
	}
}

func TestTwoDeviceSync(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	// A creates files, B receives them
	write(t, a.Folder, "doc.txt", "v1")
	write(t, a.Folder, "sub/nested.txt", "deep")
	cycle(t, a)
	res := cycle(t, b)
	if res.PulledOps != 2 || res.Materialized != 2 {
		t.Fatalf("b pull: %+v", res)
	}
	if read(t, b.Folder, "doc.txt") != "v1" || read(t, b.Folder, "sub/nested.txt") != "deep" {
		t.Fatal("content mismatch after sync")
	}

	// B edits, A receives the update
	time.Sleep(10 * time.Millisecond) // ensure mtime moves
	write(t, b.Folder, "doc.txt", "v2 from b")
	cycle(t, b)
	cycle(t, a)
	if got := read(t, a.Folder, "doc.txt"); got != "v2 from b" {
		t.Fatalf("a got %q", got)
	}

	// B deletes, A's copy disappears
	os.Remove(filepath.Join(b.Folder, "sub", "nested.txt"))
	cycle(t, b)
	cycle(t, a)
	if _, err := os.Stat(filepath.Join(a.Folder, "sub", "nested.txt")); !os.IsNotExist(err) {
		t.Fatal("delete did not propagate")
	}
	// empty dir pruned
	if _, err := os.Stat(filepath.Join(a.Folder, "sub")); !os.IsNotExist(err) {
		t.Fatal("empty dir not pruned")
	}
}

func TestHistoryTracksDeviceAndAuthor(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	write(t, a.Folder, "f.txt", "from a")
	cycle(t, a)
	cycle(t, b)
	time.Sleep(10 * time.Millisecond)
	write(t, b.Folder, "f.txt", "from b")
	cycle(t, b)
	cycle(t, a)

	entries, err := LogEntries(a.Store, "f.txt", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("want 2 history entries, got %d: %+v", len(entries), entries)
	}
	// newest first
	if entries[0].Author != "devb@test" || entries[0].DeviceName != "devb" {
		t.Fatalf("newest entry should be devb's: %+v", entries[0])
	}
	if entries[1].Author != "deva@test" {
		t.Fatalf("oldest entry should be deva's: %+v", entries[1])
	}
}

func TestConcurrentEditConflictPreserved(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	// shared base
	write(t, a.Folder, "shared.txt", "base")
	cycle(t, a)
	cycle(t, b)

	// both edit before syncing
	time.Sleep(10 * time.Millisecond)
	write(t, a.Folder, "shared.txt", "edit from a")
	write(t, b.Folder, "shared.txt", "edit from b")
	cycle(t, a) // a pushes first
	cycle(t, b) // b scans its edit, pulls a's, loses or wins deterministically
	cycle(t, a) // a converges
	cycle(t, b)

	aContent := read(t, a.Folder, "shared.txt")
	bContent := read(t, b.Folder, "shared.txt")
	if aContent != bContent {
		t.Fatalf("devices diverged: %q vs %q", aContent, bContent)
	}

	// both versions must survive somewhere (winner at path, loser as conflict copy)
	all := map[string]bool{aContent: true}
	for _, folder := range []string{a.Folder, b.Folder} {
		entries, err := os.ReadDir(folder)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".bdrive-conflict-") {
				all[read(t, folder, e.Name())] = true
			}
		}
	}
	if !all["edit from a"] || !all["edit from b"] {
		t.Fatalf("a version was lost; surviving: %v", all)
	}
}

func TestMountExistingFolderImports(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	write(t, a.Folder, "pre-existing.txt", "I was here first")
	res := cycle(t, a)
	if res.LocalOps != 1 || !res.Pushed {
		t.Fatalf("import failed: %+v", res)
	}

	b := newDevice(t, "devb", be)
	cycle(t, b)
	if read(t, b.Folder, "pre-existing.txt") != "I was here first" {
		t.Fatal("existing file not imported/synced")
	}
}

func TestIgnoredFiles(t *testing.T) {
	a := newDevice(t, "deva", nil)
	write(t, a.Folder, ".DS_Store", "junk")
	write(t, a.Folder, ".git/config", "gitstuff")
	write(t, a.Folder, "real.txt", "data")
	res := cycle(t, a)
	if res.LocalOps != 1 {
		t.Fatalf("ignores leaked into journal: %+v", res)
	}
}

func TestOfflineThenReconnect(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)

	// work offline
	a.Backend = nil
	write(t, a.Folder, "offline.txt", "written offline")
	cycle(t, a)

	// reconnect: pending ops push
	a.Backend = be
	res := cycle(t, a)
	if !res.Pushed {
		t.Fatalf("reconnect should push pending ops: %+v", res)
	}

	b := newDevice(t, "devb", be)
	cycle(t, b)
	if read(t, b.Folder, "offline.txt") != "written offline" {
		t.Fatal("offline edit did not propagate after reconnect")
	}
}

func TestSameVolumeMountedAtTwoFolders(t *testing.T) {
	// One device mounts the same volume at two folders (e.g. ./shared in two
	// repos). They share the store (blobs+journals) but have separate mount
	// caches, and content propagates between them even with no remote.
	st, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	dev := config.Device{ID: "dev1", Name: "dev1", Author: "dev1@test"}
	m1 := &Session{Folder: t.TempDir(), MountID: "mount1", Store: st, Device: dev}
	m2 := &Session{Folder: t.TempDir(), MountID: "mount2", Store: st, Device: dev}

	write(t, m1.Folder, "shared.md", "from folder one")
	cycle(t, m1)
	res := cycle(t, m2)
	if res.Materialized != 1 {
		t.Fatalf("folder two should materialize the file: %+v", res)
	}
	if read(t, m2.Folder, "shared.md") != "from folder one" {
		t.Fatal("content did not propagate between mounts")
	}

	// edit in folder two propagates back
	time.Sleep(10 * time.Millisecond)
	write(t, m2.Folder, "shared.md", "edited in folder two")
	cycle(t, m2)
	cycle(t, m1)
	if read(t, m1.Folder, "shared.md") != "edited in folder two" {
		t.Fatal("edit did not propagate back to folder one")
	}
}

func TestExecutableBitPreserved(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	abs := filepath.Join(a.Folder, "run.sh")
	os.WriteFile(abs, []byte("#!/bin/sh\necho hi\n"), 0o755)
	cycle(t, a)

	b := newDevice(t, "devb", be)
	cycle(t, b)
	fi, err := os.Stat(filepath.Join(b.Folder, "run.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm()&0o100 == 0 {
		t.Fatalf("exec bit lost: %v", fi.Mode())
	}
}

// TestNestedMountExcluded verifies that a subdirectory which is a BearDrive
// mount of its own (has .bdrive/config.json) is fenced off from the parent
// mount: the parent scanner never journals its files, dropping it emits no
// delete ops toward peers, and remote state is never materialized into it.
func TestNestedMountExcluded(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	// Both devices converge on a folder that includes team/.
	write(t, a.Folder, "readme.md", "root")
	write(t, a.Folder, "team/notes.md", "v1")
	cycle(t, a)
	cycle(t, b)
	if got := read(t, b.Folder, "team/notes.md"); got != "v1" {
		t.Fatalf("b team/notes.md = %q, want v1", got)
	}

	// team/ becomes a nested mount on A (its own project).
	write(t, a.Folder, "team/.bdrive/config.json", `{"mount_id":"m-nested"}`)
	write(t, a.Folder, "team/local.md", "only for the nested project")
	res, err := a.CycleWithScanHint(context.Background(), &ScanHint{Events: []ScanEvent{{
		Path: "team/local.md", Kind: ScanWrite,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.LocalOps != 0 {
		t.Fatalf("targeted nested-mount scan journaled %d ops, want 0", res.LocalOps)
	}

	// B must keep its copy (no delete propagated) and never see new files.
	res = cycle(t, b)
	if got := read(t, b.Folder, "team/notes.md"); got != "v1" {
		t.Fatalf("b team/notes.md = %q after a's cycle, want v1 (no deletes)", got)
	}
	if _, err := os.Stat(filepath.Join(b.Folder, "team/local.md")); !os.IsNotExist(err) {
		t.Fatal("nested-mount file leaked to peer")
	}

	// B edits inside team/; A must not materialize over its nested mount.
	write(t, b.Folder, "team/notes.md", "v2")
	cycle(t, b)
	cycle(t, a)
	if got := read(t, a.Folder, "team/notes.md"); got != "v1" {
		t.Fatalf("a team/notes.md = %q, want v1 (nested mount not written)", got)
	}

	// Paths outside the nested mount keep syncing both ways.
	write(t, a.Folder, "readme.md", "root v2")
	cycle(t, a)
	cycle(t, b)
	if got := read(t, b.Folder, "readme.md"); got != "root v2" {
		t.Fatalf("b readme.md = %q, want root v2", got)
	}
}

// gated wraps a backend and refuses the operations the hub would refuse for a
// given permission level, with the same sentinel the http backend produces.
// The flags are read on every call so a test can revoke (or restore) access
// mid-run, which is exactly the case that used to look like a network fault.
type gated struct {
	remote.Backend
	read  *atomic.Bool // pulls allowed (List/Get)
	write *atomic.Bool // pushes allowed (Put)
}

func newGated(be remote.Backend) *gated {
	g := &gated{Backend: be, read: &atomic.Bool{}, write: &atomic.Bool{}}
	g.read.Store(true)
	g.write.Store(true)
	return g
}

func (g *gated) List(ctx context.Context, prefix string) ([]remote.Object, error) {
	if !g.read.Load() {
		return nil, fmt.Errorf("%w: server: 403 Forbidden", remote.ErrForbidden)
	}
	return g.Backend.List(ctx, prefix)
}

func (g *gated) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if !g.read.Load() {
		return nil, fmt.Errorf("%w: server: 403 Forbidden", remote.ErrForbidden)
	}
	return g.Backend.Get(ctx, key)
}

func (g *gated) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if !g.write.Load() {
		return fmt.Errorf("%w: server: 403 Forbidden", remote.ErrForbidden)
	}
	return g.Backend.Put(ctx, key, r, size)
}

// A read-only device keeps pulling its teammates' changes and journals its own
// edits locally, but nothing of its own ever reaches the remote — and the
// cycle says ReadOnly, never Offline, so the user is told rather than left
// watching a silent retry loop.
func TestReadOnlyDevicePullsOnly(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	gate := newGated(be)
	b := newDevice(t, "devb", gate)

	write(t, a.Folder, "shared.md", "from A")
	cycle(t, a)

	gate.write.Store(false) // B is downgraded to read
	write(t, b.Folder, "mine.md", "local only")
	res, err := b.Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.ReadOnly || res.Offline {
		t.Fatalf("read-only push: %+v, want ReadOnly and not Offline", res)
	}
	if got := read(t, b.Folder, "shared.md"); got != "from A" {
		t.Fatalf("b shared.md = %q — a read-only device must still pull", got)
	}
	// B's own edit is journaled locally...
	ops, err := b.Store.DeviceOps(b.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 || ops[0].Path != "mine.md" {
		t.Fatalf("b's local journal = %+v, want one op for mine.md", ops)
	}
	// ...and never lands in the shared remote, however many cycles run.
	for i := 0; i < 3; i++ {
		if _, err := b.Cycle(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	c := newDevice(t, "devc", be)
	cycle(t, c)
	if _, err := os.Stat(filepath.Join(c.Folder, "mine.md")); !os.IsNotExist(err) {
		t.Fatal("a read-only device's edit reached the remote")
	}
	// The state is persisted so `bdrive status` can report it without a cycle.
	if st, err := b.Store.LoadSync(); err != nil || st.Access != store.AccessReadOnly {
		t.Fatalf("persisted access = %q (%v), want read-only", st.Access, err)
	}

	// Restoring write self-heals: the held-back op finally goes out.
	gate.write.Store(true)
	if res := cycle(t, b); !res.Pushed {
		t.Fatalf("re-granted device did not push: %+v", res)
	}
	cycle(t, c)
	if got := read(t, c.Folder, "mine.md"); got != "local only" {
		t.Fatalf("c mine.md = %q after the re-grant", got)
	}
	if st, _ := b.Store.LoadSync(); st.Access != store.AccessOK {
		t.Fatalf("persisted access = %q after re-grant, want cleared", st.Access)
	}
}

// refusingPush is a hub that answers every push with a real 403 body. The one
// that matters is the device-registration refusal: it is not about project
// permissions at all, so the user who checks their permissions finds `write`
// and has nowhere left to look — the hub's sentence is the only thing that
// points at the fix.
type refusingPush struct {
	remote.Backend
	msg string
}

func (p refusingPush) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	return fmt.Errorf("%w: server: 403 Forbidden: %s", remote.ErrForbidden, p.msg)
}

// A refused device must stay refused in its own records until the hub says
// otherwise — and it must be able to say WHY.
//
// Both halves come from one report: a mount whose journal pushes 403'd on every
// remote pass, while `bdrive status` said access was fine and the daemon log
// alternated "read-only on this project" / "access restored; syncing normally"
// every few seconds. The cycle recomputed access from scratch at the end of
// every pass, including the cheap local-only ones the daemon runs three of
// between remote passes, so the hub's answer was overwritten by a cycle that
// never asked it anything. And the answer itself — "this device is not
// registered to your account on this hub; run `bdrive login`" — was summarized
// into "read-only (pull only)" and lost.
func TestRefusedPushKeepsItsVerdictAndItsReason(t *testing.T) {
	const refusal = "this device is not registered to your account on this hub; run `bdrive login` on this machine"
	be := sharedRemote(t)
	b := newDevice(t, "devb", refusingPush{Backend: be, msg: refusal})

	write(t, b.Folder, "mine.md", "local only")
	res, err := b.Cycle(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.ReadOnly {
		t.Fatalf("a refused push should report ReadOnly: %+v", res)
	}
	if res.Reason() != refusal {
		t.Fatalf("Result.Reason() = %q, want the hub's own sentence %q", res.Reason(), refusal)
	}
	st, err := b.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if st.Access != store.AccessReadOnly || st.AccessReason != refusal {
		t.Fatalf("persisted access = %q/%q, want read-only + the hub's reason", st.Access, st.AccessReason)
	}

	// The daemon's local-only tick: same session, no backend at all. It learns
	// nothing about the hub, so it must not clear the hub's last answer.
	b.Backend = nil
	write(t, b.Folder, "second.md", "still local")
	if res := cycle(t, b); res.ReadOnly {
		t.Fatalf("a cycle with no remote leg cannot discover a refusal: %+v", res)
	}
	st, _ = b.Store.LoadSync()
	if st.Access != store.AccessReadOnly || st.AccessReason != refusal {
		t.Fatalf("a local-only tick reset access to %q/%q — `bdrive status` reports healthy "+
			"sync moments after the push the hub refused, and the daemon logs "+
			"\"access restored\" between every pair of remote passes", st.Access, st.AccessReason)
	}

	// Only the hub clears it: a push that lands does, and takes the stale
	// reason with it.
	b.Backend = be
	if res := cycle(t, b); !res.Pushed {
		t.Fatalf("re-granted device did not push: %+v", res)
	}
	if st, _ := b.Store.LoadSync(); st.Access != store.AccessOK || st.AccessReason != "" {
		t.Fatalf("after a successful push, access = %q/%q, want cleared", st.Access, st.AccessReason)
	}
}

// A hub message that could repaint the terminal it lands in is dropped rather
// than rendered: it reaches a log file, `bdrive status`, and an agent's context
// verbatim, and the hub is the one string source here nobody local vouches for.
func TestAccessReasonRefusesTerminalControls(t *testing.T) {
	esc := fmt.Errorf("%w: server: 403 Forbidden: nope\x1b[2Kaccess restored", remote.ErrForbidden)
	if got := accessReason(esc); got != "" {
		t.Errorf("accessReason kept a control sequence: %q", got)
	}
	long := fmt.Errorf("%w: server: 403 Forbidden: %s", remote.ErrForbidden, strings.Repeat("x", 400))
	if got := accessReason(long); got != "" {
		t.Errorf("accessReason kept a %d-rune message", len([]rune(got)))
	}
	if got := accessReason(nil); got != "" {
		t.Errorf("accessReason(nil) = %q", got)
	}
}

// A device whose access is revoked entirely pauses: the cycle reports
// NoAccess (not Offline), the working folder is left byte-for-byte alone —
// revoking access must never look like the hub deleting someone's files — and
// re-granting resumes normal sync with no manual step.
func TestNoAccessPausesSync(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	gate := newGated(be)
	c := newDevice(t, "devc", gate)

	write(t, a.Folder, "doc.md", "v1")
	cycle(t, a)
	cycle(t, c)
	if got := read(t, c.Folder, "doc.md"); got != "v1" {
		t.Fatalf("c doc.md = %q, want v1", got)
	}

	// A moves on while C's access is cut.
	write(t, a.Folder, "doc.md", "v2")
	write(t, a.Folder, "new.md", "after the cut")
	cycle(t, a)

	gate.read.Store(false)
	gate.write.Store(false)
	before := snapshotDir(t, c.Folder)
	write(t, c.Folder, "cs-own.md", "written while cut off")
	before["cs-own.md"] = "written while cut off"

	for i := 0; i < 3; i++ {
		res, err := c.Cycle(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !res.NoAccess || res.Offline {
			t.Fatalf("cycle %d: %+v, want NoAccess and not Offline", i, res)
		}
		if res.Materialized != 0 || res.Pushed {
			t.Fatalf("cycle %d touched the folder or pushed: %+v", i, res)
		}
	}
	if got := snapshotDir(t, c.Folder); !maps.Equal(got, before) {
		t.Fatalf("working folder changed while access was revoked:\n got %v\nwant %v", got, before)
	}
	if st, _ := c.Store.LoadSync(); st.Access != store.AccessNone {
		t.Fatalf("persisted access = %q, want no-access", st.Access)
	}

	// Re-granting needs no intervention: the next cycle converges both ways.
	gate.read.Store(true)
	gate.write.Store(true)
	cycle(t, c)
	if got := read(t, c.Folder, "doc.md"); got != "v2" {
		t.Fatalf("c doc.md = %q after the re-grant, want v2", got)
	}
	if got := read(t, c.Folder, "new.md"); got != "after the cut" {
		t.Fatalf("c new.md = %q after the re-grant", got)
	}
	cycle(t, a)
	if got := read(t, a.Folder, "cs-own.md"); got != "written while cut off" {
		t.Fatalf("a cs-own.md = %q — C's held-back edit should arrive", got)
	}
}

// snapshotDir reads every file under folder (excluding .bdrive) as path→content.
func snapshotDir(t *testing.T, folder string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(folder, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(folder, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, config.ProjectDir+"/") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func touch(t *testing.T, folder, rel string, when time.Time) {
	t.Helper()
	abs := filepath.Join(folder, filepath.FromSlash(rel))
	if err := os.Chtimes(abs, when, when); err != nil {
		t.Fatal(err)
	}
}

// TestLogDisplayOrder builds the skew that made `bdrive log` unreadable:
// device B commits after pulling A, so B's op carries the HIGHER lamport,
// while B's file was written hours EARLIER on the wall clock.
//
// The display sort follows the commit clock: early.md was written two hours
// ago but only ARRIVED in the project on B's cycle, and "what changed" means
// what arrived. Its own write time still reaches the reader — `bdrive log`
// prints it alongside — but it is not what orders the list. Before BEA-112
// the write time was the sort key, which is how the two halves of one rename
// landed a minute apart.
func TestLogDisplayOrder(t *testing.T) {
	be := sharedRemote(t)
	a, b := newDevice(t, "deva", be), newDevice(t, "devb", be)

	write(t, b.Folder, "early.md", "written two hours ago")
	touch(t, b.Folder, "early.md", time.Now().Add(-2*time.Hour))
	write(t, a.Folder, "late.md", "written just now")

	cycle(t, a) // lamport 1
	cycle(t, b) // pulls A (lamport 1), commits its own op at lamport 2
	cycle(t, a) // pull B, so A's store holds both journals

	entries, err := LogEntries(a.Store, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2: %+v", len(entries), entries)
	}
	// Precondition: the two orders really do disagree. Without this, the
	// assertion below would pass even if SortForDisplay did nothing.
	if entries[0].Path != "early.md" {
		t.Fatalf("causal order should lead with the higher-lamport op early.md, got %q", entries[0].Path)
	}

	SortForDisplay(entries)
	if entries[0].Path != "early.md" {
		t.Fatalf("display order should lead with the most recently journaled file early.md, got %q", entries[0].Path)
	}
	// Its write time is two hours old and still available to print.
	if gap := entries[0].Time.Sub(DisplayTime(entries[0])); gap < time.Hour {
		t.Fatalf("early.md's write time was lost: commit %v, display %v", entries[0].Time, DisplayTime(entries[0]))
	}
	assertNonIncreasing(t, entries)
}

// TestLogDisplayTimeIsEditTime covers the other half of the report: 22 ops of
// one agent run all printed the same stamp because Time is the commit time.
// Two files written a minute apart and committed in ONE cycle must carry two
// different display times.
func TestLogDisplayTimeIsEditTime(t *testing.T) {
	a := newDevice(t, "deva", sharedRemote(t))
	write(t, a.Folder, "first.md", "one")
	write(t, a.Folder, "second.md", "two")
	touch(t, a.Folder, "first.md", time.Now().Add(-2*time.Minute))
	touch(t, a.Folder, "second.md", time.Now().Add(-1*time.Minute))
	cycle(t, a)

	entries, err := LogEntries(a.Store, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2", len(entries))
	}
	byPath := map[string]journal.Op{}
	for _, op := range entries {
		if op.Mtime.IsZero() {
			t.Fatalf("put op %s has no Mtime", op.Path)
		}
		// Commit times are microseconds apart — indistinguishable at the
		// second resolution `bdrive log` prints, which is why one scan used
		// to collapse a whole agent run onto a single stamp.
		if d := op.Time.Sub(entries[0].Time); d > time.Second || d < -time.Second {
			t.Fatalf("expected both ops committed in one batch, Time differs by %v", d)
		}
		byPath[op.Path] = op
	}
	gap := DisplayTime(byPath["second.md"]).Sub(DisplayTime(byPath["first.md"]))
	if gap < 30*time.Second {
		t.Fatalf("display times only %v apart; one scan collapsed them again", gap)
	}

	SortForDisplay(entries)
	if entries[0].Path != "second.md" {
		t.Fatalf("newest edit should lead, got %q", entries[0].Path)
	}
}

// TestSortForDisplayFallsBackToTime covers journals written before Op.Mtime
// existed, and deletes, which never carry one: they sort and print by Time and
// must not sink to the bottom as zero-time rows.
func TestSortForDisplayFallsBackToTime(t *testing.T) {
	base := time.Date(2026, 7, 29, 6, 0, 0, 0, time.UTC)
	mk := func(path string, lamport int64, kind string, commit, mtime time.Time) journal.Op {
		return journal.Op{
			Seq: lamport, Lamport: lamport, Time: commit, Mtime: mtime,
			Device: "deva", Kind: kind, Path: path,
		}
	}
	ops := []journal.Op{
		mk("legacy-old.md", 1, journal.KindPut, base, time.Time{}), // no mtime
		mk("gone.md", 2, journal.KindDelete, base.Add(3*time.Minute), time.Time{}),
		mk("legacy-new.md", 3, journal.KindPut, base.Add(4*time.Minute), time.Time{}),
		mk("fresh.md", 4, journal.KindPut, base.Add(9*time.Minute), base.Add(2*time.Minute)),
	}
	SortForDisplay(ops)

	// Ordered by commit time. legacy ops and deletes carry no mtime, and the
	// point of the fallback is that they sort on their commit time like
	// everything else rather than sinking to the bottom as zero-time rows.
	want := []string{"fresh.md", "legacy-new.md", "gone.md", "legacy-old.md"}
	for i, w := range want {
		if ops[i].Path != w {
			t.Fatalf("order[%d] = %q, want %q (full: %v)", i, ops[i].Path, w, paths(ops))
		}
	}
	assertNonIncreasing(t, ops)
}

func paths(ops []journal.Op) []string {
	out := make([]string, len(ops))
	for i, op := range ops {
		out[i] = op.Path
	}
	return out
}

// assertNonIncreasing pins BEA-40's guarantee on the key the display sort now
// uses: `bdrive log` reads strictly newest-first by commit time, the column it
// prints. DisplayTime is deliberately not monotone down the list — an old file
// journaled today belongs at the top wearing its old write time.
func assertNonIncreasing(t *testing.T, ops []journal.Op) {
	t.Helper()
	for i := 1; i < len(ops); i++ {
		if CommitTime(ops[i]).After(CommitTime(ops[i-1])) {
			t.Fatalf("display order not newest-first at %d: %v then %v",
				i, CommitTime(ops[i-1]), CommitTime(ops[i]))
		}
	}
}

// A peer's journal is untrusted input: the scan-side exclusions (.bdrive/,
// .git/) never ran on the device that wrote it. Materializing an op that
// names one would let a compromised peer — or a poisoned hub — repoint this
// mount's own settings or drop a git hook that runs on the next commit.
func TestSec_Sync_PeerJournalCannotMaterializeReservedPaths(t *testing.T) {
	ctx := context.Background()
	be := sharedRemote(t)
	victim := newDevice(t, "victim", be)

	const content = "hostile"
	sum := sha256hex(content)
	if err := be.Put(ctx, "blobs/"+sum, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
	op := func(seq int64, p string) journal.Op {
		return journal.Op{
			Seq: seq, Lamport: seq, Time: time.Now().UTC(),
			Device: "attacker", DeviceName: "attacker", Author: "attacker@test",
			Kind: journal.KindPut, Path: p, Blob: sum, Size: int64(len(content)), Mode: 0o644,
		}
	}
	data, err := journal.Marshal([]journal.Op{
		op(1, ".bdrive/config.json"),
		op(2, ".git/hooks/pre-commit"),
		op(3, "docs/.bdrive/config.json"),
		op(4, "notes/ok.md"), // control: an ordinary op from the same journal
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := be.Put(ctx, "journal/attacker.jsonl", strings.NewReader(string(data)), int64(len(data))); err != nil {
		t.Fatal(err)
	}

	cycle(t, victim)

	// Control first: if this fails the pull didn't happen and the rest proves
	// nothing.
	if got := read(t, victim.Folder, "notes/ok.md"); got != content {
		t.Fatalf("control op did not materialize: %q", got)
	}
	for _, rel := range []string{".bdrive/config.json", ".git/hooks/pre-commit", "docs/.bdrive/config.json"} {
		if _, err := os.Stat(filepath.Join(victim.Folder, filepath.FromSlash(rel))); err == nil {
			t.Errorf("a peer journal materialized %s into the mount", rel)
		}
	}
}

func sha256hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// A rename is not an op — the scanner emits a put at the new path and a
// delete at the old, in one cycle, carrying the same blob. The hub infers
// moves from exactly that shape (internal/webapp/moves.go), which only stays
// true while sync keeps producing it. Nothing in the move index touches
// journal.Less or Replay; this is what pins that.
func TestRenameConvergesAsPutPlusDelete(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	write(t, a.Folder, "plan.md", "the plan")
	cycle(t, a)
	cycle(t, b)
	if got := read(t, b.Folder, "plan.md"); got != "the plan" {
		t.Fatalf("b before the rename = %q", got)
	}

	// The rename, exactly as a person or an editor does it.
	if err := os.MkdirAll(filepath.Join(a.Folder, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(a.Folder, "plan.md"), filepath.Join(a.Folder, "notes", "plan.md")); err != nil {
		t.Fatal(err)
	}
	res := cycle(t, a)
	if res.LocalOps != 2 {
		t.Fatalf("LocalOps = %d, want 2 (the put and the delete)", res.LocalOps)
	}
	cycle(t, b)

	if got := read(t, b.Folder, "notes/plan.md"); got != "the plan" {
		t.Fatalf("b after the rename = %q, want the plan", got)
	}
	if _, err := os.Stat(filepath.Join(b.Folder, "plan.md")); !os.IsNotExist(err) {
		t.Fatalf("the old path survived on b: %v", err)
	}

	// The two halves the hub pairs on: one device, same blob, same cycle.
	ops, err := a.Store.DeviceOps(a.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	var put, del *journal.Op
	for i := range ops {
		switch {
		case ops[i].Kind == journal.KindPut && ops[i].Path == "notes/plan.md":
			put = &ops[i]
		case ops[i].Kind == journal.KindDelete && ops[i].Path == "plan.md":
			del = &ops[i]
		}
	}
	if put == nil || del == nil {
		t.Fatalf("rename did not journal a put+delete pair: %+v", ops)
	}
	if put.Device != del.Device {
		t.Fatalf("halves on different devices: %q vs %q", put.Device, del.Device)
	}
	if want := ops[0].Blob; put.Blob != want {
		t.Fatalf("the moved file's blob changed: %q, want %q", put.Blob, want)
	}
	if d := del.Time.Sub(put.Time); d > 30*time.Second || d < -30*time.Second {
		t.Fatalf("the halves landed %v apart — wider than the hub's pairing window", d)
	}
}

// TestInboundSpool is the test that matters for the turn-start warning: the
// paths a cycle materializes from a peer are spooled for the next agent turn,
// this device's own edits never are, and the drain clears.
func TestInboundSpool(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	// B writes, A pulls: A's spool names the path.
	write(t, b.Folder, "notes/readme.md", "from b")
	cycle(t, b)
	cycle(t, a)
	evs, err := a.Store.DrainInbound()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Path != "notes/readme.md" || evs[0].Deleted {
		t.Fatalf("a inbound = %+v, want notes/readme.md written", evs)
	}

	// A's own edit is not inbound — it is scanned, not materialized.
	write(t, a.Folder, "local.md", "mine")
	cycle(t, a)
	if evs, _ := a.Store.DrainInbound(); len(evs) != 0 {
		t.Fatalf("a inbound = %+v, want own edits absent", evs)
	}

	// A peer delete is reported as removed, not as changed.
	cycle(t, b)
	os.Remove(filepath.Join(b.Folder, "notes", "readme.md"))
	cycle(t, b)
	cycle(t, a)
	evs, err = a.Store.DrainInbound()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Path != "notes/readme.md" || !evs[0].Deleted {
		t.Fatalf("a inbound = %+v, want notes/readme.md deleted", evs)
	}

	// The drain cleared: a quiet cycle reports nothing.
	cycle(t, a)
	if evs, _ := a.Store.DrainInbound(); len(evs) != 0 {
		t.Fatalf("a inbound = %+v, want empty after a quiet cycle", evs)
	}
}

// TestInboundSpoolOutlivesItsCycle is the reason this is a spool and not a
// Result field: in the ordinary case the daemon materializes a peer's change
// seconds before the turn starts, so the cycle the agent hook runs sees
// nothing. A second Session on the same volume — which is what the daemon and
// the hook are — still finds the path waiting.
func TestInboundSpoolOutlivesItsCycle(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	write(t, b.Folder, "notes/readme.md", "from b")
	cycle(t, b)

	// The "daemon" cycle materializes it.
	res := cycle(t, a)
	if res.Materialized != 1 {
		t.Fatalf("Materialized = %d, want 1", res.Materialized)
	}

	// A later, quiet cycle — the hook's — reports nothing itself...
	later := &Session{Folder: a.Folder, Store: a.Store, Device: a.Device, Backend: be}
	if res := cycle(t, later); res.Materialized != 0 {
		t.Fatalf("second cycle Materialized = %d, want 0", res.Materialized)
	}
	// ...but the spool still names what arrived.
	evs, err := later.Store.DrainInbound()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Path != "notes/readme.md" {
		t.Fatalf("inbound = %+v, want notes/readme.md from the earlier cycle", evs)
	}
}

// A fabricated, structurally-valid-looking AWS key. Not a real credential.
const testAWSKey = "AKIAIOSFODNN7EXAMPLE"

// TestSecretWarnsButStillSyncs is the whole posture of the credential check in
// one test: the file with the key in it converges exactly as any other file
// does — journaled, pushed, materialized on the peer — and the ONLY difference
// is a record on the writing device naming the path, the rule and the line.
// A regression that makes this hold the op fails here, not in production.
func TestSecretWarnsButStillSyncs(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	write(t, a.Folder, "deploy.md", "# Deploy\n\nrun it\n\nexport AWS_ACCESS_KEY_ID="+testAWSKey+"\n")
	res := cycle(t, a)
	if res.LocalOps != 1 {
		t.Fatalf("LocalOps = %d, want the op journaled anyway (warn, never hold)", res.LocalOps)
	}
	if !res.Pushed {
		t.Fatalf("Pushed = false, want the blob pushed anyway")
	}
	cycle(t, b)
	if got := read(t, b.Folder, "deploy.md"); !strings.Contains(got, testAWSKey) {
		t.Fatalf("peer content = %q, want the file to have synced normally", got)
	}

	found, err := a.Store.LoadSecrets(a.mountID())
	if err != nil {
		t.Fatal(err)
	}
	want := []secrets.Finding{{Rule: "aws_access_key_id", Line: 5}}
	if !reflect.DeepEqual(found["deploy.md"], want) {
		t.Fatalf("findings = %+v, want %+v for deploy.md", found, want)
	}

	// The record names the rule and the line and never the matched bytes —
	// the same contract the share-time 409 has always had.
	raw := querySecretsJSON(t, a.Store, a.mountID(), "deploy.md")
	if raw == "" || strings.Contains(raw, testAWSKey) {
		t.Fatalf("the persisted record missing or echoes the key: %q", raw)
	}

	// The peer that only RECEIVED the file records nothing: v1 warns the
	// device that wrote the credential, and materialize is not a scan.
	if found, _ := b.Store.LoadSecrets(b.mountID()); len(found) != 0 {
		t.Fatalf("peer findings = %+v, want none (the writing device only)", found)
	}
}

// TestSecretClearsWhenFixed is the reason the record is merged per path rather
// than rewritten whole. Nearly every cycle scans zero changed files, so a
// whole-set rewrite erases the warning seconds after it appears — here the
// quiet cycle must leave it standing, and only editing the key out clears it.
func TestSecretClearsWhenFixed(t *testing.T) {
	a := newDevice(t, "deva", sharedRemote(t))

	write(t, a.Folder, "deploy.md", "key = "+testAWSKey+"\n")
	cycle(t, a)

	// A quiet cycle: nothing changed, so nothing was scanned.
	cycle(t, a)
	if found, _ := a.Store.LoadSecrets(a.mountID()); len(found["deploy.md"]) == 0 {
		t.Fatalf("the warning vanished on a quiet cycle: %+v", found)
	}

	// Fixing the file is the whole remedy: no command, no flag.
	write(t, a.Folder, "deploy.md", "key = read it from the environment\n")
	cycle(t, a)
	found, err := a.Store.LoadSecrets(a.mountID())
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Fatalf("findings = %+v, want empty once the key is gone", found)
	}

	// And a deleted file takes its warning with it.
	write(t, a.Folder, "deploy.md", "key = "+testAWSKey+"\n")
	cycle(t, a)
	if err := os.Remove(filepath.Join(a.Folder, "deploy.md")); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	if found, _ := a.Store.LoadSecrets(a.mountID()); len(found) != 0 {
		t.Fatalf("findings = %+v, want empty once the file is gone", found)
	}
}

// The check must ride the branch that already reads the file, never add a pass
// of its own: an unchanged file is not re-read, so the daemon's 3-second tick
// costs nothing on a quiet folder. Clearing the record by hand and cycling is
// the direct test — a scan that re-read unchanged files would put it back.
func TestSecretScanSkipsUnchangedFiles(t *testing.T) {
	a := newDevice(t, "deva", sharedRemote(t))

	write(t, a.Folder, "deploy.md", "key = "+testAWSKey+"\n")
	cycle(t, a)
	if found, _ := a.Store.LoadSecrets(a.mountID()); len(found) != 1 {
		t.Fatalf("findings = %+v, want deploy.md flagged", found)
	}
	if err := a.Store.SaveSecrets(a.mountID(), map[string][]secrets.Finding{}); err != nil {
		t.Fatal(err)
	}

	cycle(t, a) // nothing changed on disk
	if found, _ := a.Store.LoadSecrets(a.mountID()); len(found) != 0 {
		t.Fatalf("findings = %+v — an unchanged file was read again", found)
	}
	// Touching it back into the changed branch does report it again.
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(filepath.Join(a.Folder, "deploy.md"), future, future); err != nil {
		t.Fatal(err)
	}
	cycle(t, a)
	if found, _ := a.Store.LoadSecrets(a.mountID()); len(found) != 1 {
		t.Fatalf("findings = %+v, want the touched file flagged again", found)
	}
}

func TestPullRejectsSymlinkTargetOnlySlotRedefinition(t *testing.T) {
	be := sharedRemote(t)
	s := newDevice(t, "local", be)
	ctx := context.Background()
	ts := time.Unix(1767225600, 0).UTC()
	line := func(op journal.Op) []byte {
		b, err := json.Marshal(op)
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	op1 := journal.Op{
		Seq: 1, Lamport: 1, Time: ts, Device: "peer",
		Kind: journal.KindPut, Path: "link", Link: "target-a",
	}
	first := line(op1)
	if err := be.Put(ctx, "journal/peer.jsonl", strings.NewReader(string(first)), int64(len(first))); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.pull(ctx, map[string]store.CachedFile{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Link != "target-a" {
		t.Fatalf("initial symlink pull = %+v, want Link=target-a", got)
	}
	op1Redefined := op1
	op1Redefined.Link = "target-b-longer"
	op2 := journal.Op{
		Seq: 2, Lamport: 2, Time: ts.Add(time.Second), Device: "peer",
		Kind: journal.KindPut, Path: "other.txt",
	}
	rewritten := append(line(op1Redefined), line(op2)...)
	if err := be.Put(ctx, "journal/peer.jsonl", strings.NewReader(string(rewritten)), int64(len(rewritten))); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.pull(ctx, map[string]store.CachedFile{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("pull accepted symlink target-only slot redefinition: %+v", got)
	}
}

func TestPullPrefixAppendRejectsSlotRedefinition(t *testing.T) {
	be := sharedRemote(t)
	s := newDevice(t, "local", be)
	ctx := context.Background()
	ts := time.Unix(1767225600, 0).UTC()
	line := func(op journal.Op) []byte {
		b, err := json.Marshal(op)
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	op1 := journal.Op{
		Seq: 1, Lamport: 1, Time: ts, Device: "peer",
		Kind: journal.KindPut, Path: "a.md", Blob: strings.Repeat("a", 64), Size: 1,
	}
	first := line(op1)
	if err := be.Put(ctx, "journal/peer.jsonl", strings.NewReader(string(first)), int64(len(first))); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.pull(ctx, map[string]store.CachedFile{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("initial pull = %d ops, want 1", len(got))
	}
	reusedSlot := journal.Op{
		Seq: 1, Lamport: 2, Time: ts.Add(time.Second), Device: "peer",
		Kind: journal.KindDelete, Path: "a.md",
	}
	appended := append(append([]byte(nil), first...), line(reusedSlot)...)
	if err := be.Put(ctx, "journal/peer.jsonl", strings.NewReader(string(appended)), int64(len(appended))); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.pull(ctx, map[string]store.CachedFile{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("prefix append accepted redefined (device, seq) slot: %+v", got)
	}
	stored, err := s.Store.DeviceOps("peer")
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 || stored[0].Seq != op1.Seq || stored[0].Kind != op1.Kind || stored[0].Blob != op1.Blob {
		t.Fatalf("local peer ops overwritten by rejected append: %+v", stored)
	}
}

// ownPuts is s's own journaled puts at rel.
func ownPuts(t *testing.T, s *Session, rel string) []journal.Op {
	t.Helper()
	ops, err := s.Store.DeviceOps(s.Device.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out []journal.Op
	for _, op := range ops {
		if op.Path == rel && op.Kind == journal.KindPut {
			out = append(out, op)
		}
	}
	return out
}

// §2.4: an untracked file holding exactly the fold winner's bytes and mode is
// re-cached with no op; one differing in content or in mode is journaled.
func TestScanRecachesUntrackedFileIdenticalToWinner(t *testing.T) {
	const rel = "docs/big.html"
	for _, tc := range []struct {
		name    string
		content string
		mode    os.FileMode
		wantOp  bool
	}{
		{"identical", big("v1"), 0o644, false},
		{"content differs", big("mine"), 0o644, true},
		{"mode differs", big("v1"), 0o755, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := lazyPair(t)
			if onDisk(b, rel) {
				t.Fatal("setup: lazy file on disk")
			}
			write(t, b.Folder, rel, tc.content)
			if err := os.Chmod(filepath.Join(b.Folder, rel), tc.mode); err != nil {
				t.Fatal(err)
			}
			cycle(t, b)
			puts := ownPuts(t, b, rel)
			if got := len(puts) > 0; got != tc.wantOp {
				t.Fatalf("journaled=%v, want %v (%+v)", got, tc.wantOp, puts)
			}
			if c := mustCache(t, b)[rel]; c.Blob == "" {
				t.Fatal("file not tracked after the scan")
			}
			// Either way the peer converges on what B holds.
			cycle(t, a)
			if read(t, a.Folder, rel) != tc.content {
				t.Fatal("peer did not converge")
			}
			if fi, err := os.Stat(filepath.Join(a.Folder, rel)); err != nil || fi.Mode().Perm() != tc.mode {
				t.Fatalf("peer mode = %v, want %v", fi.Mode().Perm(), tc.mode)
			}
		})
	}
}

// Hydrate onto a path where a differing local file just appeared leaves it
// alone; the next scan journals it as this device's edit.
func TestHydrateLeavesAppearedLocalFileForScan(t *testing.T) {
	const rel = "docs/big.html"
	a, b := lazyPair(t)
	write(t, b.Folder, rel, "typed locally\n")
	res, err := b.Hydrate(context.Background(), []string{rel})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].State != LocalDiffers {
		t.Fatalf("hydrate = %+v, want local kept", res)
	}
	if read(t, b.Folder, rel) != "typed locally\n" {
		t.Fatal("hydrate clobbered the local file")
	}
	cycle(t, b)
	if len(ownPuts(t, b, rel)) != 1 {
		t.Fatal("the scan did not journal the local file as an edit")
	}
	cycle(t, a)
	if read(t, a.Folder, rel) != "typed locally\n" {
		t.Fatal("peer did not receive the edit")
	}
}

// An opened (hydrated) file is an ordinary synced file: no op is minted for
// it, and a peer's later update lands on it.
func TestHydratedFileReceivesPeerUpdate(t *testing.T) {
	const rel = "docs/big.html"
	a, b := lazyPair(t)
	res, err := b.Hydrate(context.Background(), []string{rel})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].State != Hydrated || read(t, b.Folder, rel) != big("v1") {
		t.Fatalf("hydrate = %+v", res)
	}
	if again, err := b.Hydrate(context.Background(), []string{rel}); err != nil || again[0].State != AlreadyLocal {
		t.Fatalf("second hydrate = %+v, %v", again, err)
	}
	cycle(t, b)
	if puts := ownPuts(t, b, rel); len(puts) != 0 {
		t.Fatalf("hydrate minted ops: %+v", puts)
	}
	write(t, a.Folder, rel, big("v2"))
	cycle(t, a)
	cycle(t, b)
	if read(t, b.Folder, rel) != big("v2") {
		t.Fatal("hydrated file did not receive the peer's update")
	}
	if _, err := b.Hydrate(context.Background(), []string{"docs/nope.html"}); err == nil {
		t.Fatal("hydrating a path the project does not hold succeeded")
	}
}

// lockProbe records, on every download, whether the volume flock was held.
type lockProbe struct {
	remote.Backend
	st              *store.Store
	gets, underLock int
	onFirstGet      func()
}

func (p *lockProbe) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	p.gets++
	if p.gets == 1 && p.onFirstGet != nil {
		p.onFirstGet()
	}
	if unlock, err := p.st.TryLock(); err == nil && unlock == nil {
		p.underLock++
	} else if unlock != nil {
		_ = unlock()
	}
	return p.Backend.Get(ctx, key)
}

// A large open must never stall the daemon or the prompt hook: Hydrate
// downloads with the volume flock released and takes it only to write.
func TestHydrateDownloadsWithoutHoldingTheVolumeLock(t *testing.T) {
	_, b := lazyPair(t)
	probe := &lockProbe{Backend: b.Backend, st: b.Store}
	b.Backend = probe
	res, err := b.Hydrate(context.Background(), []string{"docs/big.html"})
	if err != nil || len(res) != 1 || res[0].State != Hydrated {
		t.Fatalf("hydrate = %+v, %v", res, err)
	}
	if probe.gets == 0 {
		t.Fatal("setup: nothing was downloaded")
	}
	if probe.underLock != 0 {
		t.Fatalf("%d of %d downloads ran under the volume flock", probe.underLock, probe.gets)
	}
}

// Opening a tracked file the user deleted locally reports the delete (the
// next scan journals it) and never writes the file back.
func TestHydrateReportsLocallyDeletedFile(t *testing.T) {
	_, b := lazyPair(t)
	if err := os.Remove(filepath.Join(b.Folder, "small.md")); err != nil {
		t.Fatal(err)
	}
	res, err := b.Hydrate(context.Background(), []string{"small.md"})
	if err != nil || len(res) != 1 || res[0].State != DeletedLocally {
		t.Fatalf("hydrate = %+v, %v", res, err)
	}
	if onDisk(b, "small.md") {
		t.Fatal("hydrate undid a local delete")
	}
}

// A cycle can run while Hydrate downloads (it holds no lock then). When that
// cycle pulls a newer version, the locked write re-reads the winner and
// downloads again rather than writing the stale one.
func TestHydrateRechecksTheWinnerUnderTheLock(t *testing.T) {
	const rel = "docs/big.html"
	a, b := lazyPair(t)
	probe := &lockProbe{Backend: b.Backend, st: b.Store}
	probe.onFirstGet = func() {
		write(t, a.Folder, rel, big("v2"))
		cycle(t, a)
		cycle(t, b) // must not block: Hydrate holds no lock while downloading
	}
	b.Backend = probe
	res, err := b.Hydrate(context.Background(), []string{rel})
	if err != nil || len(res) != 1 || res[0].State != Hydrated {
		t.Fatalf("hydrate = %+v, %v", res, err)
	}
	if got := read(t, b.Folder, rel); got != big("v2") {
		t.Fatalf("hydrate wrote a stale version (%d bytes)", len(got))
	}
	if puts := ownPuts(t, b, rel); len(puts) != 0 {
		t.Fatalf("hydrate minted ops: %+v", puts)
	}
}

// A pin follows a teammate's rename: B keeps a big file (and a folder) on
// disk with pins, A renames them, and B's next cycle moves the pins to the
// new paths in .bdrive/config.json and writes the files there.
func TestLazy_PinsFollowRenames(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	write(t, a.Folder, "media/big1.bin", big("one"))
	write(t, a.Folder, "media/other.bin", big("other"))
	write(t, a.Folder, "shots/a.png", big("a"))
	write(t, a.Folder, "shots/sub/b.png", big("b"))
	cycle(t, a)
	b := newDevice(t, "devb", be)
	setLazy(t, b, true, "media/big1.bin", "shots")
	cycle(t, b)
	if !onDisk(b, "media/big1.bin") || !onDisk(b, "shots/sub/b.png") || onDisk(b, "media/other.bin") {
		t.Fatal("setup: pinned files must be on disk, the unpinned big file on the hub")
	}

	cycle(t, a)
	for from, to := range map[string]string{
		"media/big1.bin":  "media/big1-renamed.bin",
		"shots/a.png":     "screens/a.png",
		"shots/sub/b.png": "screens/sub/b.png",
	} {
		mkParent(t, a.Folder, to)
		if err := os.Rename(filepath.Join(a.Folder, filepath.FromSlash(from)), filepath.Join(a.Folder, filepath.FromSlash(to))); err != nil {
			t.Fatal(err)
		}
	}
	cycle(t, a)
	cycle(t, b)

	p, _, err := config.LoadProject(b.Folder)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(p.Lazy.Pinned, ","), "media/big1-renamed.bin,screens"; got != want {
		t.Fatalf("pins = %q, want %q", got, want)
	}
	for _, rel := range []string{"media/big1-renamed.bin", "screens/a.png", "screens/sub/b.png"} {
		if !onDisk(b, rel) {
			t.Fatalf("%s is not on disk after the rename", rel)
		}
	}
	if onDisk(b, "media/big1.bin") || onDisk(b, "shots/a.png") {
		t.Fatal("old paths still on disk")
	}
	if got := read(t, b.Folder, "media/big1-renamed.bin"); got != big("one") {
		t.Fatal("renamed file has the wrong content")
	}
}

// A copy is not a rename: the pinned original stays, so the pin does too.
func TestLazy_PinStaysOnCopy(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	write(t, a.Folder, "media/big1.bin", big("one"))
	cycle(t, a)
	b := newDevice(t, "devb", be)
	setLazy(t, b, true, "media/big1.bin")
	cycle(t, b)
	write(t, a.Folder, "media/copy.bin", big("one"))
	cycle(t, a)
	cycle(t, b)
	p, _, _ := config.LoadProject(b.Folder)
	if got := strings.Join(p.Lazy.Pinned, ","); got != "media/big1.bin" {
		t.Fatalf("pins = %q after a copy, want the original", got)
	}
	if onDisk(b, "media/copy.bin") {
		t.Fatal("the unpinned copy downloaded")
	}
}

func mkParent(t *testing.T, folder, rel string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(folder, filepath.FromSlash(rel))), 0o755); err != nil {
		t.Fatal(err)
	}
}

func renameIn(t *testing.T, folder, from, to string) {
	t.Helper()
	mkParent(t, folder, to)
	if err := os.Rename(filepath.Join(folder, filepath.FromSlash(from)), filepath.Join(folder, filepath.FromSlash(to))); err != nil {
		t.Fatal(err)
	}
}

func pinsOf(t *testing.T, s *Session) string {
	t.Helper()
	p, _, err := config.LoadProject(s.Folder)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(p.Lazy.Pinned, ",")
}

// pinnedPair is A (eager) and B (lazy, pinning media/big1.bin) in sync.
func pinnedPair(t *testing.T) (a, b *Session) {
	t.Helper()
	be := sharedRemote(t)
	a = newDevice(t, "deva", be)
	write(t, a.Folder, "media/big1.bin", big("one"))
	cycle(t, a)
	b = newDevice(t, "devb", be)
	setLazy(t, b, true, "media/big1.bin")
	cycle(t, b)
	cycle(t, a)
	return a, b
}

// A pin follows a rename made on this device.
func TestLazy_PinFollowsLocalRename(t *testing.T) {
	_, b := pinnedPair(t)
	renameIn(t, b.Folder, "media/big1.bin", "media/mine.bin")
	cycle(t, b)
	if got := pinsOf(t, b); got != "media/mine.bin" {
		t.Fatalf("pins = %q after a local rename", got)
	}
	if !onDisk(b, "media/mine.bin") || len(ownDeletes(t, b)) != 1 {
		t.Fatal("the renamed file must stay on disk, journaled as one rename")
	}
}

// A teammate renames, then edits, before this device pulls: the put of the
// old bytes at the new path still identifies the rename, and the edit lands.
func TestLazy_PinFollowsRenameThenEdit(t *testing.T) {
	a, b := pinnedPair(t)
	renameIn(t, a.Folder, "media/big1.bin", "media/new.bin")
	cycle(t, a)
	write(t, a.Folder, "media/new.bin", big("edited"))
	cycle(t, a)
	cycle(t, b)
	if got := pinsOf(t, b); got != "media/new.bin" {
		t.Fatalf("pins = %q after rename-then-edit", got)
	}
	if got := read(t, b.Folder, "media/new.bin"); got != big("edited") {
		t.Fatal("the edited version did not land at the new path")
	}
}

// A rename and an edit inside one scan leave no trace of the old bytes at the
// new path: the pin is not followed, and the index reports it as matching no
// file (what `bdrive pin` and `bdrive status` show).
func TestLazy_UnfollowablePinIsReported(t *testing.T) {
	a, b := pinnedPair(t)
	renameIn(t, a.Folder, "media/big1.bin", "media/new.bin")
	write(t, a.Folder, "media/new.bin", big("edited"))
	cycle(t, a)
	cycle(t, b)
	if got := pinsOf(t, b); got != "media/big1.bin" {
		t.Fatalf("pins = %q, want the unfollowable pin left alone", got)
	}
	ix, err := b.LoadIndex()
	if err != nil {
		t.Fatal(err)
	}
	if got := ix.DanglingPins(b.Folder); len(got) != 1 || got[0] != "media/big1.bin" {
		t.Fatalf("DanglingPins = %v", got)
	}
}

// Pins never act in a targeted cycle: its fold and overlay hold only the
// paths it touched, so neither may be judged (or widened) for a folder pin.
func TestLazy_PinsNeverWidenATargetedCycle(t *testing.T) {
	_, b := pinnedPair(t)
	b.lazy = config.Lazy{Enabled: true, Pinned: []string{"media/big1.bin"}}
	b.partial = map[string]bool{}
	defer func() { b.partial = nil }()
	ov := newCacheOverlay(map[string]store.CachedFile{"media/big1.bin": {Blob: "b1"}})
	if got := b.pinnedBlobs(ov, []journal.Op{{Kind: journal.KindDelete, Path: "media/big1.bin"}}); got != nil {
		t.Fatalf("pinnedBlobs in a targeted cycle = %v", got)
	}
	b.followPinnedRenames(map[string]string{"media/big1.bin": "b1"},
		[]journal.Op{{Kind: journal.KindPut, Path: "media/x.bin", Blob: "b1"}, {Kind: journal.KindDelete, Path: "media/big1.bin"}},
		map[string]journal.FileState{"media/x.bin": {Blob: "b1"}})
	if got := pinsOf(t, b); got != "media/big1.bin" {
		t.Fatalf("a targeted cycle moved a pin: %q", got)
	}
}

// A cycle whose ops delete no pinned path never walks the cache for pins,
// and a root pin (which no rename can move) never makes it walk either.
func TestLazy_PinnedBlobsOnlyWhenAPinIsTouched(t *testing.T) {
	_, b := pinnedPair(t)
	ov := newCacheOverlay(map[string]store.CachedFile{"media/big1.bin": {Blob: "b1"}, "other.md": {Blob: "b2"}})
	b.lazy = config.Lazy{Enabled: true, Pinned: []string{"media/big1.bin"}}
	if got := b.pinnedBlobs(ov, []journal.Op{{Kind: journal.KindDelete, Path: "other.md"}, {Kind: journal.KindPut, Path: "media/big1.bin", Blob: "b3"}}); got != nil {
		t.Fatalf("no pinned delete: pinnedBlobs = %v, want no walk", got)
	}
	if got := b.pinnedBlobs(ov, []journal.Op{{Kind: journal.KindDelete, Path: "media/big1.bin"}}); len(got) != 1 || got["media/big1.bin"] != "b1" {
		t.Fatalf("pinned delete: pinnedBlobs = %v", got)
	}
	b.lazy.Pinned = []string{"."}
	if got := b.pinnedBlobs(ov, []journal.Op{{Kind: journal.KindDelete, Path: "other.md"}}); got != nil {
		t.Fatalf("root pin: pinnedBlobs = %v, want no walk", got)
	}
}

// outage makes a remote unreachable while off is set — every call fails the
// way a dead network does, not with a 403 — and, once armed, holds each of
// two devices' journal pushes until both have arrived. That is what a hub
// thawing after a freeze does to two daemons retrying on the same tick: each
// pulls before the other's push lands, then both pushes land.
type outage struct {
	off     atomic.Bool
	pending atomic.Int32
	release chan struct{}
}

var errHubDown = errors.New("dial tcp: connection refused")

func (o *outage) armRace() {
	o.release = make(chan struct{})
	o.pending.Store(2)
}

// atPush blocks a journal push until the other device's push arrives too.
func (o *outage) atPush() {
	if n := o.pending.Add(-1); n >= 0 {
		if n == 0 {
			close(o.release)
		}
		<-o.release
	}
}

type down struct {
	remote.Backend
	o *outage
}

func (d down) List(ctx context.Context, prefix string) ([]remote.Object, error) {
	if d.o.off.Load() {
		return nil, errHubDown
	}
	return d.Backend.List(ctx, prefix)
}

func (d down) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if d.o.off.Load() {
		return nil, errHubDown
	}
	return d.Backend.Get(ctx, key)
}

func (d down) Exists(ctx context.Context, key string) (bool, error) {
	if d.o.off.Load() {
		return false, errHubDown
	}
	return d.Backend.Exists(ctx, key)
}

func (d down) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if d.o.off.Load() {
		return errHubDown
	}
	if strings.HasPrefix(key, "journal/") {
		d.o.atPush()
	}
	return d.Backend.Put(ctx, key, r, size)
}

// outagePair builds two devices whose remote can go dark: "file" shares a
// file:// store, "hub" syncs through a real `bdrive serve` hub whose
// connections are dropped during the outage.
func outagePair(t *testing.T, via string, o *outage) (*Session, *Session) {
	t.Helper()
	if via == "file" {
		shared := sharedRemote(t)
		return newDevice(t, "deva", down{shared, o}), newDevice(t, "devb", down{shared, o})
	}
	hub, p := newHub(t, sharedRemote(t), true)
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if o.off.Load() {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
			return
		}
		if strings.HasSuffix(r.URL.Path, "/sync/push") {
			o.atPush()
		}
		hub.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(gate.Close)
	dev := func(name string) *Session {
		be, err := remote.Open(context.Background(), gate.URL+"/p/"+p.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { be.Close() })
		return newDevice(t, name, be)
	}
	return dev("deva"), dev("devb")
}

// UX round 2, finding 4: two devices edit one file while the hub is
// unreachable. When it returns, both daemons pull (nothing new yet) and then
// both pushes land, so neither device ever holds an UNPUSHED op when the
// other's arrives. They must still converge, with the losing text kept as a
// conflict copy on every device, whichever device cycles first afterwards.
func TestHubOutageConcurrentEditsKeepBothVersions(t *testing.T) {
	for _, tc := range []struct{ via, order string }{
		{"file", "a-first"}, {"file", "b-first"}, {"hub", "a-first"}, {"hub", "b-first"},
	} {
		t.Run(tc.via+"/"+tc.order, func(t *testing.T) {
			o := &outage{}
			a, b := outagePair(t, tc.via, o)

			write(t, a.Folder, "meeting.txt", "base\n")
			cycle(t, a)
			cycle(t, b)

			o.off.Store(true)
			write(t, a.Folder, "meeting.txt", "MY version: moved to Wednesday\n")
			write(t, b.Folder, "meeting.txt", "LAPTOP version: cancelled\n")
			for _, s := range []*Session{a, b, a, b} { // the daemons keep ticking
				if res, err := s.Cycle(context.Background()); err != nil || !res.Offline {
					t.Fatalf("cycle during outage: res=%+v err=%v", res, err)
				}
			}

			// The thaw: both retry at once and both pushes land.
			o.armRace()
			o.off.Store(false)
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i, s := range []*Session{a, b} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					res, err := s.Cycle(context.Background())
					if err == nil && res.Offline {
						err = res.OfflineErr
					}
					errs[i] = err
				}()
			}
			wg.Wait()
			if err := errors.Join(errs...); err != nil {
				t.Fatal(err)
			}

			first, second := a, b
			if tc.order == "b-first" {
				first, second = b, a
			}
			for range 3 {
				cycle(t, first)
				cycle(t, second)
			}

			want := []string{"MY version: moved to Wednesday\n", "LAPTOP version: cancelled\n"}
			main := read(t, a.Folder, "meeting.txt")
			for _, s := range []*Session{a, b} {
				if got := read(t, s.Folder, "meeting.txt"); got != main {
					t.Fatalf("%s diverged: %q vs %q", s.Device.Name, got, main)
				}
				seen := map[string]bool{main: true}
				entries, err := os.ReadDir(s.Folder)
				if err != nil {
					t.Fatal(err)
				}
				copies := 0
				for _, e := range entries {
					if strings.Contains(e.Name(), ".bdrive-conflict-") {
						copies++
						seen[read(t, s.Folder, e.Name())] = true
					}
				}
				if copies != 1 {
					t.Errorf("%s holds %d conflict copies, want 1", s.Device.Name, copies)
				}
				for _, w := range want {
					if !seen[w] {
						t.Errorf("%s lost %q; on disk: %v", s.Device.Name, w, seen)
					}
				}
			}
		})
	}
}

// Review of #480: every daemon scan during an outage journals its own op, so
// one device saving twice is the common case. X→a1→a2 on A and X→b on B with
// either side winning must still keep both final texts on both devices.
func TestHubOutageConcurrentEdits_SeveralSavesKeepBoth(t *testing.T) {
	for _, tc := range []struct{ via, twice string }{
		{"file", "a"}, {"file", "b"}, {"hub", "a"}, {"hub", "b"},
	} {
		t.Run(tc.via+"/"+tc.twice+"-saves-twice", func(t *testing.T) {
			o := &outage{}
			a, b := outagePair(t, tc.via, o)
			write(t, a.Folder, "meeting.txt", "base\n")
			cycle(t, a)
			cycle(t, b)
			o.off.Store(true)
			twice, once := a, b
			if tc.twice == "b" {
				twice, once = b, a
			}
			write(t, twice.Folder, "meeting.txt", "MY version 1\n")
			twice.Cycle(context.Background())
			write(t, twice.Folder, "meeting.txt", "MY version 2: moved to Wednesday\n")
			twice.Cycle(context.Background())
			write(t, once.Folder, "meeting.txt", "LAPTOP version: cancelled\n")
			once.Cycle(context.Background())
			thaw(t, o, a, b)
			for range 3 {
				cycle(t, a)
				cycle(t, b)
			}
			main := read(t, a.Folder, "meeting.txt")
			for _, s := range []*Session{a, b} {
				if got := read(t, s.Folder, "meeting.txt"); got != main {
					t.Fatalf("%s diverged: %q vs %q", s.Device.Name, got, main)
				}
				seen := map[string]bool{main: true}
				entries, _ := os.ReadDir(s.Folder)
				for _, e := range entries {
					if strings.Contains(e.Name(), ".bdrive-conflict-") {
						seen[read(t, s.Folder, e.Name())] = true
					}
				}
				for _, w := range []string{"MY version 2: moved to Wednesday\n", "LAPTOP version: cancelled\n"} {
					if !seen[w] {
						t.Errorf("%s lost %q; on disk: %v", s.Device.Name, w, seen)
					}
				}
			}
		})
	}
}

// Review of #480, minor 2: with the race both devices now see the pair, so
// both run the merge — with the arguments swapped. They must agree on one
// merged result, never journal two different merged blobs.
func TestHubOutageNonOverlappingEditsMergeOnce(t *testing.T) {
	for _, via := range []string{"file", "hub"} {
		t.Run(via, func(t *testing.T) {
			o := &outage{}
			a, b := outagePair(t, via, o)
			write(t, a.Folder, "plan.md", "# Plan\n\none\n\ntwo\n\nthree\n")
			cycle(t, a)
			cycle(t, b)
			o.off.Store(true)
			write(t, a.Folder, "plan.md", "# Plan\n\nONE from a\n\ntwo\n\nthree\n")
			write(t, b.Folder, "plan.md", "# Plan\n\none\n\ntwo\n\nTHREE from b\n")
			a.Cycle(context.Background())
			b.Cycle(context.Background())
			thaw(t, o, a, b)
			for range 3 {
				cycle(t, a)
				cycle(t, b)
			}
			const want = "# Plan\n\nONE from a\n\ntwo\n\nTHREE from b\n"
			merged := map[string]bool{}
			for _, s := range []*Session{a, b} {
				if got := read(t, s.Folder, "plan.md"); got != want {
					t.Fatalf("%s: %q, want %q", s.Device.Name, got, want)
				}
				ops, err := s.Store.AllOps()
				if err != nil {
					t.Fatal(err)
				}
				for _, op := range ops {
					if op.Note == mergeNote {
						merged[op.Blob] = true
					}
				}
				entries, _ := os.ReadDir(s.Folder)
				for _, e := range entries {
					if strings.Contains(e.Name(), ".bdrive-conflict-") {
						t.Errorf("%s: a mergeable pair forked into %s", s.Device.Name, e.Name())
					}
				}
			}
			if len(merged) != 1 {
				t.Fatalf("merged blobs journaled = %d, want exactly one result", len(merged))
			}
		})
	}
}

// thaw brings the remote back with both devices' first cycles racing: each
// pulls before the other's push lands, then both pushes land.
func thaw(t *testing.T, o *outage, a, b *Session) {
	t.Helper()
	o.armRace()
	o.off.Store(false)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, s := range []*Session{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := s.Cycle(context.Background())
			if err == nil && res.Offline {
				err = res.OfflineErr
			}
			errs[i] = err
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
}

// Re-review of #480: a peer-journal re-pull (what a folder-rule scope change
// does) re-delivers every old op as "pulled". A conflict copy the user
// already deleted must not come back — for an ordinary offline conflict and
// for an outage race alike.
func TestConflictCopyDeletedStaysDeletedAfterRepull(t *testing.T) {
	for _, kind := range []string{"ordinary", "outage-race"} {
		t.Run(kind, func(t *testing.T) {
			shared := sharedRemote(t)
			oa, oc := &outage{}, &outage{}
			if kind == "outage-race" {
				oc = oa // one hub, down for both
			}
			a := newDevice(t, "deva", down{shared, oa})
			c := newDevice(t, "devc", down{shared, oc})
			settle := func() {
				for range 4 {
					cycle(t, a)
					cycle(t, c)
				}
			}
			write(t, a.Folder, "m.md", "base\n")
			settle()
			if kind == "ordinary" {
				oc.off.Store(true)
				write(t, c.Folder, "m.md", "C offline\n")
				c.Cycle(context.Background())
				write(t, a.Folder, "m.md", "A online\n")
				cycle(t, a)
				oc.off.Store(false)
			} else {
				oa.off.Store(true)
				write(t, a.Folder, "m.md", "A during outage\n")
				write(t, c.Folder, "m.md", "C during outage\n")
				a.Cycle(context.Background())
				c.Cycle(context.Background())
				thaw(t, oa, a, c)
			}
			settle()
			copies := conflictCopies(t, a.Folder, "m.md")
			if len(copies) != 1 {
				t.Fatalf("setup: deva holds %v, want one conflict copy", copies)
			}
			if err := os.Remove(filepath.Join(a.Folder, copies[0])); err != nil {
				t.Fatal(err)
			}
			settle()
			for _, s := range []*Session{a, c} {
				if got := conflictCopies(t, s.Folder, "m.md"); len(got) != 0 {
					t.Fatalf("setup: %s still holds %v after the delete synced", s.Device.Name, got)
				}
			}
			a.Store.EvictPeerJournals(a.Device.ID) // what a scope change does
			c.Store.EvictPeerJournals(c.Device.ID)
			settle()
			for _, s := range []*Session{a, c} {
				if got := conflictCopies(t, s.Folder, "m.md"); len(got) != 0 {
					t.Errorf("%s: deleted conflict copy came back after a re-pull: %v", s.Device.Name, got)
				}
			}
		})
	}
}

// UX round 5 #3: a conflict resolved by KEEPING the losing side — a third
// device (the hub's Keep button, in the field) puts the loser's exact bytes
// back at the path and deletes the copy — came back on a device that later
// re-pulled its peer journals (a folder-rule scope change). The re-pull
// re-paired its own old edit with the original sibling; copyEverKept looked
// for a copy named after the LATEST pulled put (the Keep) rather than the
// sibling the copy was actually named after, missed the deleted copy, and
// journaled a second one holding the text the user had just discarded.
func TestConflictResolvedByKeepStaysResolvedAfterRepull(t *testing.T) {
	for _, kind := range []string{"ordinary", "outage-race"} {
		t.Run(kind, func(t *testing.T) {
			shared := sharedRemote(t)
			oa, oc := &outage{}, &outage{}
			if kind == "outage-race" {
				oc = oa
			}
			a := newDevice(t, "deva", down{shared, oa})
			c := newDevice(t, "devc", down{shared, oc})
			b := newDevice(t, "devb", shared)
			all := []*Session{a, b, c}
			settle := func() {
				for range 4 {
					for _, s := range all {
						cycle(t, s)
					}
				}
			}
			write(t, a.Folder, "m.md", "base\n")
			settle()
			if kind == "ordinary" {
				oc.off.Store(true)
				write(t, c.Folder, "m.md", "C offline\n")
				c.Cycle(context.Background())
				write(t, a.Folder, "m.md", "A online\n")
				cycle(t, a)
				oc.off.Store(false)
			} else {
				oa.off.Store(true)
				write(t, a.Folder, "m.md", "A during outage\n")
				write(t, c.Folder, "m.md", "C during outage\n")
				a.Cycle(context.Background())
				c.Cycle(context.Background())
				thaw(t, oa, a, c)
			}
			settle()
			copies := conflictCopies(t, b.Folder, "m.md")
			if len(copies) != 1 {
				t.Fatalf("setup: devb holds %v, want one conflict copy", copies)
			}
			kept := read(t, b.Folder, copies[0])
			// "Keep this version": the copy's bytes become the file, the copy goes.
			write(t, b.Folder, "m.md", kept)
			if err := os.Remove(filepath.Join(b.Folder, copies[0])); err != nil {
				t.Fatal(err)
			}
			settle()
			for _, s := range all {
				if got := conflictCopies(t, s.Folder, "m.md"); len(got) != 0 {
					t.Fatalf("setup: %s still holds %v after the keep synced", s.Device.Name, got)
				}
			}
			for _, s := range all {
				s.Store.EvictPeerJournals(s.Device.ID) // what a scope change does
			}
			settle()
			for _, s := range all {
				if got := conflictCopies(t, s.Folder, "m.md"); len(got) != 0 {
					t.Errorf("%s: resolved conflict came back after a re-pull: %v", s.Device.Name, got)
				}
				if got := read(t, s.Folder, "m.md"); got != kept {
					t.Errorf("%s: m.md = %q, want the kept %q", s.Device.Name, got, kept)
				}
			}
		})
	}
}

// Review of #495: in a re-pull, theirs[p] holds old siblings as well as new
// ones. An OLD sibling whose copy was resolved must not end the walk before a
// NEW sibling that forked later: the winner of the new race must still keep
// the loser's text itself, without waiting for the loser to cycle again.
func TestRepullResolvedOldSiblingDoesNotHideNewConflict(t *testing.T) {
	shared := sharedRemote(t)
	o := &outage{}
	a := newDevice(t, "deva", down{shared, o})
	c := newDevice(t, "devc", down{shared, o})
	settle := func() {
		for range 4 {
			cycle(t, a)
			cycle(t, c)
		}
	}
	write(t, a.Folder, "m.md", "base\n")
	settle()
	// 1. An outage race; the user deletes the copy (the pair is resolved).
	o.off.Store(true)
	write(t, a.Folder, "m.md", "A during outage 1\n")
	write(t, c.Folder, "m.md", "C during outage 1\n")
	a.Cycle(context.Background())
	c.Cycle(context.Background())
	thaw(t, o, a, c)
	settle()
	copies := conflictCopies(t, a.Folder, "m.md")
	if len(copies) != 1 {
		t.Fatalf("setup: deva holds %v, want one conflict copy", copies)
	}
	w, l := a, c // the copy is named after the loser
	if strings.Contains(copies[0], "-deva-") {
		w, l = c, a
	}
	if err := os.Remove(filepath.Join(a.Folder, copies[0])); err != nil {
		t.Fatal(err)
	}
	settle()
	// 2. The winner keeps editing from its own version. Conflict names have
	// one-second resolution, so every phase lands in its own second.
	time.Sleep(1100 * time.Millisecond)
	write(t, w.Folder, "m.md", "W2\n")
	settle()
	// 3. A second outage race: L3 first, W3 over a second later, so W3 wins.
	time.Sleep(1100 * time.Millisecond)
	o.off.Store(true)
	write(t, l.Folder, "m.md", "L3 during outage 2\n")
	l.Cycle(context.Background())
	time.Sleep(1100 * time.Millisecond)
	write(t, w.Folder, "m.md", "W3 during outage 2\n")
	w.Cycle(context.Background())
	thaw(t, o, a, c)
	// 4. The winner alone re-pulls and runs one cycle.
	w.Store.EvictPeerJournals(w.Device.ID)
	cycle(t, w)
	if got := read(t, w.Folder, "m.md"); got != "W3 during outage 2\n" {
		t.Fatalf("setup: %s m.md = %q, want W3 to win", w.Device.Name, got)
	}
	held := false
	for _, cp := range conflictCopies(t, w.Folder, "m.md") {
		if read(t, w.Folder, cp) == "L3 during outage 2\n" {
			held = true
		}
	}
	if !held {
		t.Errorf("%s: no copy of the new loser L3 after its re-pull cycle; copies %v",
			w.Device.Name, conflictCopies(t, w.Folder, "m.md"))
	}
}
