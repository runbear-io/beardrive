package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/secrets"
)

func TestBlobRoundtrip(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sum, n, err := s.PutBlobBytes([]byte("hello beardrive"))
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(len("hello beardrive")) {
		t.Fatalf("size = %d, want %d", n, len("hello beardrive"))
	}
	if !s.HasBlob(sum) {
		t.Fatal("blob not stored")
	}
	// dedupe: same content, same sum, no error
	sum2, _, err := s.PutBlobBytes([]byte("hello beardrive"))
	if err != nil || sum2 != sum {
		t.Fatalf("dedupe failed: %v %v", sum2, err)
	}
	f, err := s.OpenBlob(sum)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	data := make([]byte, 16)
	k, _ := f.Read(data)
	if string(data[:k]) != "hello beardrive" {
		t.Fatalf("content mismatch: %q", data[:k])
	}
}

func TestJournalAndState(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ops := []journal.Op{{Seq: 1, Lamport: 1, Device: "devA", Kind: journal.KindPut, Path: "f", Blob: "b"}}
	if err := s.AppendOps("devA", ops); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendOps("devB", []journal.Op{{Seq: 1, Lamport: 2, Device: "devB", Kind: journal.KindDelete, Path: "f"}}); err != nil {
		t.Fatal(err)
	}
	all, err := s.AllOps()
	if err != nil || len(all) != 2 {
		t.Fatalf("AllOps = %v, %v", all, err)
	}
	devs, _ := s.Devices()
	if len(devs) != 2 {
		t.Fatalf("Devices = %v", devs)
	}

	cache := map[string]CachedFile{"f": {Blob: "b", Size: 1, MTimeNS: 42}}
	if err := s.SaveCache("m1", cache); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadCache("m1")
	if err != nil || got["f"].MTimeNS != 42 {
		t.Fatalf("cache roundtrip: %v %v", got, err)
	}
	// caches are isolated per mount
	other, err := s.LoadCache("m2")
	if err != nil || len(other) != 0 {
		t.Fatalf("mount caches must be isolated: %v %v", other, err)
	}

	// ReadOnly is here so the round trip covers the slice field too: a
	// SyncState holding a slice can no longer be compared with !=, and the
	// scope a device is holding is exactly the field a silent drop would
	// widen back to "everything is writable".
	st := SyncState{Lamport: 7, PushedOps: 3, OwnMaxSeq: 12, ConflictOpCount: 4, ReadOnly: []string{"locked/"}, ScopeTag: "t1",
		HeldDeletes: map[string]int{"m1": 25}, RecentDeletes: map[string][]DeleteBatch{"m1": {{At: 100, N: 3}}}}
	if err := s.SaveSync(st); err != nil {
		t.Fatal(err)
	}
	gotSt, err := s.LoadSync()
	if err != nil || !reflect.DeepEqual(gotSt, st) {
		t.Fatalf("sync state roundtrip: %v %v", gotSt, err)
	}
	if !SyncStateEqual(st, gotSt) {
		t.Fatal("SyncStateEqual returned false for identical SyncStates")
	}
	diff := st
	diff.OwnMaxSeq = 13
	if SyncStateEqual(st, diff) {
		t.Fatal("SyncStateEqual ignored OwnMaxSeq change")
	}
	diff2 := st
	diff2.ConflictOpCount = 5
	if SyncStateEqual(st, diff2) {
		t.Fatal("SyncStateEqual ignored ConflictOpCount change")
	}
}

func TestOwnMaxSeqHandlesSparseAndNonMonotonicOps(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if maxSeq, err := s.OwnMaxSeq("dev-x"); err != nil || maxSeq != 0 {
		t.Fatalf("empty OwnMaxSeq = (%d, %v), want (0, nil)", maxSeq, err)
	}
	if err := s.AppendOps("dev-x", []journal.Op{
		{Seq: 10, Lamport: 1, Device: "dev-x", Kind: journal.KindPut, Path: "a.md", Blob: strings.Repeat("a", 64)},
		{Seq: 25, Lamport: 2, Device: "dev-x", Kind: journal.KindPut, Path: "b.md", Blob: strings.Repeat("b", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	if maxSeq, err := s.OwnMaxSeq("dev-x"); err != nil || maxSeq != 25 {
		t.Fatalf("sparse OwnMaxSeq = (%d, %v), want (25, nil)", maxSeq, err)
	}
	// Non-monotonic append must still track the highest Seq.
	if err := s.AppendOps("dev-x", []journal.Op{
		{Seq: 5, Lamport: 3, Device: "dev-x", Kind: journal.KindPut, Path: "c.md", Blob: strings.Repeat("c", 64)},
		{Seq: 30, Lamport: 4, Device: "dev-x", Kind: journal.KindPut, Path: "d.md", Blob: strings.Repeat("d", 64)},
	}); err != nil {
		t.Fatal(err)
	}
	if maxSeq, err := s.OwnMaxSeq("dev-x"); err != nil || maxSeq != 30 {
		t.Fatalf("non-monotonic OwnMaxSeq = (%d, %v), want (30, nil)", maxSeq, err)
	}
}

func TestReplayFoldMatchesReplay(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	opsA := []journal.Op{
		{Seq: 1, Lamport: 1, Device: "actual-a", Kind: journal.KindPut, Path: "same", Blob: "not-hex"},
		{Seq: 2, Lamport: 3, Device: "actual-a", Kind: journal.KindDelete, Path: "gone"},
	}
	opsB := []journal.Op{
		{Seq: 1, Lamport: 2, Device: "actual-b", Kind: journal.KindPut, Path: "same", Blob: strings.Repeat("A", 64)},
		{Seq: 2, Lamport: 3, Device: "actual-b", Kind: journal.KindPut, Path: "link", Link: "target"},
	}
	if err := s.AppendOps("file-a", opsA); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendOps("file-b", opsB); err != nil {
		t.Fatal(err)
	}
	all, err := s.AllOps()
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.ReplayFold()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.Target, journal.Replay(all)) {
		t.Fatalf("fold target = %#v, replay = %#v", got.Target, journal.Replay(all))
	}
	ro, err := s.ReplayFoldReadOnly()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ro.Target, got.Target) {
		t.Fatalf("ReplayFoldReadOnly = %#v, want %#v", ro.Target, got.Target)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	again, err := reopened.ReplayFold()
	if err != nil || !reflect.DeepEqual(again.Target, got.Target) {
		t.Fatalf("reopened fold = %#v, %v", again.Target, err)
	}

	// Also verify legacy journal/*.jsonl migrates into the exact same fold.
	legacyDir := filepath.Join(t.TempDir(), "legacy")
	if err := os.MkdirAll(filepath.Join(legacyDir, "journal"), 0o755); err != nil {
		t.Fatal(err)
	}
	for dev, ops := range map[string][]journal.Op{"actual-a": opsA, "actual-b": opsB} {
		data, merr := journal.Marshal(ops)
		if merr != nil {
			t.Fatal(merr)
		}
		if werr := os.WriteFile(filepath.Join(legacyDir, "journal", dev+".jsonl"), data, 0o600); werr != nil {
			t.Fatal(werr)
		}
	}
	fresh, err := Open(legacyDir)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	migratedFold, err := fresh.ReplayFold()
	if err != nil || !reflect.DeepEqual(migratedFold.Target, got.Target) {
		t.Fatalf("migrated legacy fold = %#v, %v", migratedFold.Target, err)
	}
}

func TestSaveCacheStripsForeignKeys(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCache("m", map[string]CachedFile{
		"ok/file":     {Blob: "ok"},
		"../secret":   {Blob: "bad"},
		"/etc/passwd": {Blob: "bad"},
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadCache("m")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["ok/file"].Blob != "ok" {
		t.Fatalf("cache = %#v", got)
	}
}

func TestLock(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	// re-acquirable after unlock
	unlock2, err := s.Lock()
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
}

func TestWriteFileAtomic(t *testing.T) {
	p := t.TempDir() + "/x.json"
	if err := WriteFileAtomic(p, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil || string(b) != "data" {
		t.Fatalf("got %q %v", b, err)
	}
}

func shaHexBytes(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestEnsureMigratedStreamingAndArchive(t *testing.T) {
	volDir := filepath.Join(t.TempDir(), "vol")
	for _, d := range []string{volDir, filepath.Join(volDir, "journal"), filepath.Join(volDir, "blobs", "ab")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Legacy sync.json: PushedOps=5500 over sparse seqs (10, 20, ...) -> PushedSeq=55000.
	if err := WriteJSONAtomic(filepath.Join(volDir, "sync.json"), SyncState{
		Device:    "dev-own",
		Remote:    "https://hub.example/p/1",
		Lamport:   6200,
		PushedOps: 5500,
		ScopeTag:  "s1",
	}); err != nil {
		t.Fatal(err)
	}

	// Streamed >5000 ops journal.
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ownOps := make([]journal.Op, 6200)
	for i := range ownOps {
		ownOps[i] = journal.Op{
			Seq:     int64((i + 1) * 10),
			Lamport: int64(i + 1),
			Time:    t0.Add(time.Duration(i) * time.Millisecond),
			Device:  "dev-own",
			Kind:    journal.KindPut,
			Path:    fmt.Sprintf("f/%04d.txt", i%100),
			Blob:    shaHexBytes([]byte(fmt.Sprintf("v-%d", i))),
			Size:    4,
		}
	}
	rawOps, err := journal.Marshal(ownOps)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volDir, "journal", "dev-own.jsonl"), rawOps, 0o600); err != nil {
		t.Fatal(err)
	}

	// Streamed >10000 state entries plus a hostile foreign key.
	stateMap := make(map[string]CachedFile, 11501)
	for i := 0; i < 11500; i++ {
		stateMap[fmt.Sprintf("dir/file-%05d.txt", i)] = CachedFile{Blob: strings.Repeat("a", 64), Size: int64(i)}
	}
	stateMap["../escape.txt"] = CachedFile{Blob: "bad"}
	if err := WriteJSONAtomic(filepath.Join(volDir, "state-m1.json"), stateMap); err != nil {
		t.Fatal(err)
	}

	// Draining/flushing spools + notes + quarantine + secrets.
	if err := os.WriteFile(filepath.Join(volDir, "inbound-draining.jsonl"), []byte(`{"path":"drain.md","time":"2026-12-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volDir, "inbound.jsonl"), []byte(`{"path":"fresh.md","time":"2026-12-01T00:00:01Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volDir, "reads-flushing.jsonl"), []byte(`{"path":"r-flush.md","session":"s1","time":"2026-12-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volDir, "reads.jsonl"), []byte(`{"path":"r-fresh.md","session":"s2","time":"2026-12-01T00:00:01Z"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(filepath.Join(volDir, "note.json"), Note{Text: "legacy-note", Expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(filepath.Join(volDir, "note-m1.json"), Note{Text: "mount-note", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(filepath.Join(volDir, "quarantine-m1.json"), map[string][]string{"q.txt": {strings.Repeat("b", 64)}}); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSONAtomic(filepath.Join(volDir, "secrets-m1.json"), map[string][]secrets.Finding{"sec.md": {{Rule: "github_pat", Line: 3}}}); err != nil {
		t.Fatal(err)
	}

	// Untouched markers & blobs.
	for name, content := range map[string]string{
		"paused-m2":                           "paused\n",
		"lock":                                "",
		"pulled":                              "123\nm1\n",
		"daemon.pid":                          "999\n",
		filepath.Join("blobs", "ab", "ab123"): "blobdata",
	} {
		if err := os.WriteFile(filepath.Join(volDir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	st, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Open alone must not migrate yet.
	if _, err := os.Stat(filepath.Join(volDir, "sync.json")); err != nil {
		t.Fatalf("Open prematurely archived sync.json: %v", err)
	}

	if err := st.EnsureMigrated(); err != nil {
		t.Fatalf("EnsureMigrated: %v", err)
	}

	gotSync, err := st.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if gotSync.PushedSeq != 55000 || gotSync.Remote != "https://hub.example/p/1" {
		t.Fatalf("migrated SyncState = %+v, want PushedSeq=55000", gotSync)
	}
	unpushedCount, err := st.OwnUnpushedCount("dev-own", gotSync.PushedSeq)
	if err != nil || unpushedCount != 700 {
		t.Fatalf("OwnUnpushedCount = (%d, %v), want (700, nil)", unpushedCount, err)
	}

	cache, err := st.LoadCache("m1")
	if err != nil || len(cache) != 11500 {
		t.Fatalf("migrated cache len = %d (err=%v), want 11500", len(cache), err)
	}
	if _, hasEsc := cache["../escape.txt"]; hasEsc {
		t.Fatal("foreign key survived migration")
	}

	inb, err := st.DrainInbound()
	if err != nil || len(inb) != 2 {
		t.Fatalf("migrated DrainInbound = %+v, %v", inb, err)
	}

	reads1, err := st.PendingReads()
	if err != nil || len(reads1) != 1 || reads1[0].Path != "r-flush.md" {
		t.Fatalf("PendingReads flushing batch = %+v, %v", reads1, err)
	}
	if err := st.ClearPendingReads(); err != nil {
		t.Fatal(err)
	}
	reads2, err := st.PendingReads()
	if err != nil || len(reads2) != 1 || reads2[0].Path != "r-fresh.md" {
		t.Fatalf("PendingReads fresh batch = %+v, %v", reads2, err)
	}

	if gotNote := st.LoadNoteForMount("m1"); gotNote != "mount-note" {
		t.Fatalf("LoadNoteForMount = %q, want mount-note", gotNote)
	}
	if q, err := st.LoadQuarantine("m1"); err != nil || len(q["q.txt"]) != 1 {
		t.Fatalf("LoadQuarantine = %+v, %v", q, err)
	}
	if sec, err := st.LoadSecrets("m1"); err != nil || len(sec["sec.md"]) != 1 {
		t.Fatalf("LoadSecrets = %+v, %v", sec, err)
	}

	// Untouched files remain in volDir; legacy files moved to 0700 legacy-v020.bak.
	for _, keep := range []string{"paused-m2", "lock", "pulled", "daemon.pid", filepath.Join("blobs", "ab", "ab123")} {
		if _, err := os.Stat(filepath.Join(volDir, keep)); err != nil {
			t.Errorf("expected %s to remain untouched: %v", keep, err)
		}
	}
	bakDir := filepath.Join(volDir, "legacy-v020.bak")
	bakInfo, err := os.Stat(bakDir)
	if err != nil {
		t.Fatalf("missing legacy-v020.bak: %v", err)
	}
	if bakInfo.Mode().Perm() != 0o700 {
		t.Errorf("legacy-v020.bak mode = %04o, want 0700", bakInfo.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(bakDir, "sync.json")); err != nil {
		t.Errorf("sync.json not archived: %v", err)
	}

	// CleanOldBackup keeps young backup, deletes old backup.
	if err := st.CleanOldBackup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bakDir); err != nil {
		t.Fatalf("CleanOldBackup deleted young backup: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(bakDir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := st.CleanOldBackup(time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bakDir); !os.IsNotExist(err) {
		t.Fatalf("CleanOldBackup did not remove aged backup: %v", err)
	}
}

func TestReentrantLockAndEnsureMigratedNoDeadlock(t *testing.T) {
	base := t.TempDir()
	volDir := filepath.Join(base, "vol")
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "vol-alias")
	if err := os.Symlink(volDir, alias); err != nil {
		t.Skip("symlinks unavailable")
	}

	for name, fn := range map[string]func(*Store) (func(), error){
		"Lock": func(s *Store) (func(), error) {
			u, err := s.Lock()
			if err != nil {
				return nil, err
			}
			return func() { _ = u() }, nil
		},
		"TryLock": func(s *Store) (func(), error) {
			u, err := s.TryLock()
			if err != nil {
				return nil, err
			}
			if u == nil {
				return nil, fmt.Errorf("TryLock returned nil")
			}
			return func() { _ = u() }, nil
		},
		"LockWithin": func(s *Store) (func(), error) {
			u, ok := s.LockWithin(time.Second)
			if !ok {
				return nil, fmt.Errorf("LockWithin failed")
			}
			return u, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			subDir := filepath.Join(t.TempDir(), "v")
			if err := os.MkdirAll(filepath.Join(subDir, "journal"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := WriteJSONAtomic(filepath.Join(subDir, "sync.json"), SyncState{Device: "d1", Lamport: 1}); err != nil {
				t.Fatal(err)
			}
			s1, err := Open(subDir)
			if err != nil {
				t.Fatal(err)
			}
			defer s1.Close()

			done := make(chan error, 1)
			go func() {
				unlock, err := fn(s1)
				if err != nil {
					done <- err
					return
				}
				defer unlock()
				if err := s1.EnsureMigrated(); err != nil {
					done <- err
					return
				}
				s2, err := Open(subDir)
				if err != nil {
					done <- err
					return
				}
				defer s2.Close()
				_, err = s2.LoadSync()
				done <- err
			}()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s deadlocked inside EnsureMigrated", name)
			}
		})
	}

	// Cross-alias re-entrancy via symlinked path.
	s1, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Close()
	s2, err := Open(alias)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	u, err := s1.Lock()
	if err != nil {
		t.Fatal(err)
	}
	defer u()
	if err := s2.EnsureMigrated(); err != nil {
		t.Fatalf("symlinked EnsureMigrated failed while lock held: %v", err)
	}
}

func TestApplyCacheDeltaAndReadOnlyImmutability(t *testing.T) {
	s := openTestStore(t)

	if err := s.ApplyCacheDelta("m1", map[string]CachedFile{"a.md": {Blob: "1", Size: 10}}, nil); err != nil {
		t.Fatal(err)
	}
	ro1, err := s.LoadCacheReadOnly("m1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ro1) != 1 || ro1["a.md"].Size != 10 {
		t.Fatalf("ro1 = %+v", ro1)
	}

	// Empty delta must not replace or mutate ro1.
	if err := s.ApplyCacheDelta("m1", nil, nil); err != nil {
		t.Fatal(err)
	}
	roSame, err := s.LoadCacheReadOnly("m1")
	if err != nil {
		t.Fatal(err)
	}
	if reflect.ValueOf(roSame).Pointer() != reflect.ValueOf(ro1).Pointer() {
		t.Fatal("empty ApplyCacheDelta swapped immutable map")
	}

	// Non-empty delta must swap a fresh map without mutating ro1.
	if err := s.ApplyCacheDelta("m1", map[string]CachedFile{"b.md": {Blob: "2", Size: 20}}, []string{"a.md"}); err != nil {
		t.Fatal(err)
	}
	ro2, err := s.LoadCacheReadOnly("m1")
	if err != nil {
		t.Fatal(err)
	}
	if len(ro1) != 1 || ro1["a.md"].Size != 10 {
		t.Fatalf("prior immutable map ro1 was mutated: %+v", ro1)
	}
	if len(ro2) != 1 || ro2["b.md"].Size != 20 {
		t.Fatalf("ro2 = %+v, want only b.md", ro2)
	}

	// Ignore fingerprint persistence & MountIDs listing.
	var fp [32]byte
	fp[0] = 42
	s.SetIgnoreFingerprint("m1", fp)
	if !s.IgnoreFingerprintMatches("m1", fp) {
		t.Fatal("IgnoreFingerprintMatches = false")
	}
	ids, err := s.ListMountIDs()
	if err != nil || !slices.Equal(ids, []string{"m1"}) {
		t.Fatalf("ListMountIDs = %v, %v", ids, err)
	}
	s.ClearIgnoreFingerprint("m1")
	if s.IgnoreFingerprintMatches("m1", fp) {
		t.Fatal("IgnoreFingerprintMatches true after clear")
	}
}

func TestSnapshotOpsPruneAndEvictPeers(t *testing.T) {
	s := openTestStore(t)

	// Timestamps outside int64 UnixNano [1678, 2262] must round-trip cleanly via RFC3339Nano text.
	farPast := time.Date(1500, 1, 2, 3, 4, 5, 123456789, time.UTC)
	farFuture := time.Date(2500, 6, 7, 8, 9, 10, 987654321, time.UTC)
	now := time.Now().UTC().Truncate(time.Microsecond)

	snapOps := []journal.Op{
		{Seq: 1, Lamport: 10, Time: farPast, Mtime: farPast, Device: "own-dev", Kind: journal.KindPut, Path: "seeded.txt", Blob: strings.Repeat("1", 64), Size: 5},
		{Seq: 2, Lamport: 20, Time: now.Add(-time.Hour), Mtime: farFuture, Device: "peer-1", Kind: journal.KindPut, Path: "peer.txt", Blob: strings.Repeat("2", 64), Size: 6},
	}
	if err := s.ApplySnapshotOps(snapOps, 42, 20, "own-dev", 5, "tag-snap"); err != nil {
		t.Fatal(err)
	}
	st, err := s.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if !st.SnapshotSeeded || st.AfterSeq != 42 || st.PushedSeq != 5 || st.OwnMaxSeq != 5 || st.ScopeTag != "tag-snap" {
		t.Fatalf("snapshot SyncState = %+v", st)
	}
	if head, err := s.OwnMaxSeq("own-dev"); err != nil || head != 5 {
		t.Fatalf("device_heads[own-dev].max_seq = (%d, %v), want 5", head, err)
	}
	// Seeded own-dev ops have is_remote=1, so OwnUnpushedCount must be 0.
	if cnt, err := s.OwnUnpushedCount("own-dev", 0); err != nil || cnt != 0 {
		t.Fatalf("OwnUnpushedCount after snapshot = (%d, %v), want 0", cnt, err)
	}

	gotSeeded, ok, err := s.LookupWinner("seeded.txt")
	if err != nil || !ok || !gotSeeded.Time.Equal(farPast) || !gotSeeded.Mtime.Equal(farPast) {
		t.Fatalf("farPast roundtrip = (%+v, %v, %v)", gotSeeded, ok, err)
	}
	times, err := s.PathDisplayTimes()
	if err != nil {
		t.Fatal(err)
	}
	// farFuture Mtime is clamped by DisplayTime rules; Op.Time (now-1h) is used.
	if !times["peer.txt"].Equal(now.Add(-time.Hour)) {
		t.Fatalf("PathDisplayTimes[peer.txt] = %v, want %v", times["peer.txt"], now.Add(-time.Hour))
	}

	// Add peer history + unpushed own op + .bdriveignore put, then test PruneOldOps.
	var batch []journal.Op
	for i := int64(3); i <= 15; i++ {
		batch = append(batch, journal.Op{
			Seq: i, Lamport: 20 + i, Time: now, Device: "peer-1", Kind: journal.KindPut,
			Path: "peer.txt", Blob: strings.Repeat("3", 64), Size: 1,
		})
	}
	batch = append(batch, journal.Op{
		Seq: 16, Lamport: 50, Time: now, Device: "peer-1", Kind: journal.KindPut,
		Path: ".bdriveignore", Blob: strings.Repeat("4", 64), Size: 2,
	})
	if err := s.AppendRemoteOps("peer-1", batch); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendOps("own-dev", []journal.Op{{
		Seq: 6, Lamport: 60, Time: now, Device: "own-dev", Kind: journal.KindPut,
		Path: "local.txt", Blob: strings.Repeat("5", 64), Size: 3,
	}}); err != nil {
		t.Fatal(err)
	}

	pruned, err := s.PruneOldOps("own-dev", st.PushedSeq, 3, 5000)
	if err != nil {
		t.Fatal(err)
	}
	if pruned == 0 {
		t.Fatal("expected PruneOldOps to prune superseded peer ops")
	}
	// Unpushed own op, fold_winners, and .bdriveignore must be preserved.
	if cnt, err := s.OwnUnpushedCount("own-dev", st.PushedSeq); err != nil || cnt != 1 {
		t.Fatalf("unpushed own op pruned: cnt=%d err=%v", cnt, err)
	}
	if _, ok, err := s.LookupWinner("peer.txt"); err != nil || !ok {
		t.Fatalf("winner lost after prune: ok=%v err=%v", ok, err)
	}
	if ml, err := s.MaxLamport(); err != nil || ml != 60 {
		t.Fatalf("MaxLamport = (%d, %v), want 60", ml, err)
	}
	if opsForPath, err := s.OpsForPaths([]string{"local.txt"}); err != nil || len(opsForPath) != 1 {
		t.Fatalf("OpsForPaths = %+v, %v", opsForPath, err)
	}

	// PeerCursor & JournalStats & DeviceJournalBytes.
	if err := s.SavePeerCursor(PeerCursor{Device: "peer-1", RemoteSize: 123, RemoteModNS: 456, EndsNewline: true}); err != nil {
		t.Fatal(err)
	}
	if pc, ok, err := s.LoadPeerCursor("peer-1"); err != nil || !ok || pc.RemoteSize != 123 || !pc.EndsNewline {
		t.Fatalf("LoadPeerCursor = (%+v, %v, %v)", pc, ok, err)
	}
	jBytes, jLatest, err := s.DeviceJournalBytes("own-dev")
	if err != nil || len(jBytes) == 0 || jLatest.IsZero() {
		t.Fatalf("DeviceJournalBytes = (len=%d, %v, %v)", len(jBytes), jLatest, err)
	}
	stats, err := s.JournalStats()
	if err != nil || len(stats) == 0 {
		t.Fatalf("JournalStats = %+v, %v", stats, err)
	}

	// EvictPeerJournals deletes peer ops/heads/cursors and rebuilds fold from own-dev.
	s.EvictPeerJournals("own-dev")
	if _, ok, err := s.LoadPeerCursor("peer-1"); err != nil || ok {
		t.Fatalf("peer cursor survived EvictPeerJournals: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.LookupWinner("peer.txt"); err != nil || ok {
		t.Fatalf("peer winner survived EvictPeerJournals: ok=%v err=%v", ok, err)
	}
	if _, ok, err := s.LookupWinner("local.txt"); err != nil || !ok {
		t.Fatalf("own winner missing after EvictPeerJournals: ok=%v err=%v", ok, err)
	}
}

func TestWorktreeAsStoreBlobsAndPolicyPrune(t *testing.T) {
	s := openTestStore(t)
	mountA := t.TempDir()
	mountB := t.TempDir()
	dstDir := t.TempDir()

	body := []byte("worktree-as-store content\n")
	wantSHA := shaHexBytes(body)
	fileA := filepath.Join(mountA, "doc.txt")
	if err := os.WriteFile(fileA, body, 0o600); err != nil {
		t.Fatal(err)
	}

	// HashFileVerified reads without creating a blob in blobs/.
	gotSHA, n, _, _, _, sample, err := HashFileVerified(fileA, 64)
	if err != nil || gotSHA != wantSHA || n != int64(len(body)) || !bytes.Equal(sample, body) {
		t.Fatalf("HashFileVerified = (%s, %d, %q, %v)", gotSHA, n, sample, err)
	}
	if s.HasBlob(wantSHA) {
		t.Fatal("HashFileVerified unexpectedly wrote to blobs/")
	}

	// MaterializeFileVerified verifies OpenRegularUnderRoot + SHA.
	tmpMat, fi, err := s.MaterializeFileVerified(mountA, fileA, dstDir, wantSHA, 0o640)
	if err != nil || fi.Size() != int64(len(body)) {
		t.Fatalf("MaterializeFileVerified = (%s, %v, %v)", tmpMat, fi, err)
	}
	_ = os.Remove(tmpMat)

	// Rejects wrong expected SHA.
	if p, _, err := s.MaterializeFileVerified(mountA, fileA, dstDir, strings.Repeat("0", 64), 0o640); err == nil {
		_ = os.Remove(p)
		t.Fatal("MaterializeFileVerified accepted mismatched SHA")
	}
	// Rejects symlinked source.
	symSrc := filepath.Join(mountA, "sym.txt")
	if err := os.Symlink(fileA, symSrc); err == nil {
		if p, _, err := s.MaterializeFileVerified(mountA, symSrc, dstDir, wantSHA, 0o640); err == nil {
			_ = os.Remove(p)
			t.Fatal("MaterializeFileVerified accepted symlink")
		}
	}

	// Record pushed op + mountA materialization; FindMaterializedBlob & OpenVersionContent resolve via worktree.
	if err := s.SaveSync(SyncState{Device: "dev-a", PushedOps: 1, PushedSeq: 1, Lamport: 1}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendOps("dev-a", []journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: "dev-a",
		Kind: journal.KindPut, Path: "doc.txt", Blob: wantSHA, Size: int64(len(body)),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCache("mA", map[string]CachedFile{"doc.txt": {Blob: wantSHA, Size: int64(len(body))}}); err != nil {
		t.Fatal(err)
	}

	roots := map[string]string{"mA": mountA, "mB": mountB}
	wf, err := s.FindMaterializedBlob(roots, wantSHA)
	if err != nil {
		t.Fatalf("FindMaterializedBlob: %v", err)
	}
	gotBytes, _ := io.ReadAll(wf)
	_ = wf.Close()
	if !bytes.Equal(gotBytes, body) {
		t.Fatalf("FindMaterializedBlob bytes = %q", gotBytes)
	}
	vf, err := s.OpenVersionContent(roots, wantSHA)
	if err != nil {
		t.Fatalf("OpenVersionContent fallback: %v", err)
	}
	_ = vf.Close()

	// StageVerifiedWorktreeBlob stages blob into blobs/, then RemoveUnreferencedBlob reclaims it when active mounts have it.
	if err := s.StageVerifiedWorktreeBlob(mountA, fileA, wantSHA); err != nil {
		t.Fatalf("StageVerifiedWorktreeBlob: %v", err)
	}
	if !s.HasBlob(wantSHA) {
		t.Fatal("StageVerifiedWorktreeBlob did not stage blob")
	}

	// With unmaterialized active sibling mB, RemoveUnreferencedBlob keeps it.
	removed, _, err := s.RemoveUnreferencedBlob(wantSHA, []MountPolicy{
		{MountID: "mA"},
		{MountID: "mB"},
	}, nil, "dev-a", 1)
	if err != nil || removed {
		t.Fatalf("RemoveUnreferencedBlob removed blob still needed by mB: (%v, %v)", removed, err)
	}
	// If mB is paused (or materialized), RemoveUnreferencedBlob reclaims immediately.
	removed, freed, err := s.RemoveUnreferencedBlob(wantSHA, []MountPolicy{
		{MountID: "mA"},
		{MountID: "mB", Paused: true},
	}, nil, "dev-a", 1)
	if err != nil || !removed || freed != int64(len(body)) || s.HasBlob(wantSHA) {
		t.Fatalf("RemoveUnreferencedBlob = (%v, %d, %v), HasBlob=%v", removed, freed, err, s.HasBlob(wantSHA))
	}

	// StageBlobFileVerified + PruneBlobsWithPolicy reclaims old materialized blobs.
	stagedSHA, _, _, _, _, err := s.StageBlobFileVerified(fileA)
	if err != nil || stagedSHA != wantSHA {
		t.Fatalf("StageBlobFileVerified = (%s, %v)", stagedSHA, err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(s.BlobPath(wantSHA), old, old)
	prunedN, prunedBytes, err := s.PruneBlobsWithPolicy("dev-a", []MountPolicy{{MountID: "mA"}}, nil, time.Minute, false)
	if err != nil || prunedN != 1 || prunedBytes != int64(len(body)) {
		t.Fatalf("PruneBlobsWithPolicy = (%d, %d, %v)", prunedN, prunedBytes, err)
	}
	if err := s.Checkpoint("TRUNCATE"); err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
}

func TestNonMigratingVolumeInspectHelpers(t *testing.T) {
	// Unmigrated legacy volume: helpers must not create db/ or trigger migration.
	legacyVol := filepath.Join(t.TempDir(), "legacy-vol")
	if err := os.MkdirAll(filepath.Join(legacyVol, "journal"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := StampVolumeRemote(legacyVol, "https://hub.example/p/legacy"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(legacyVol, "db")); !os.IsNotExist(err) {
		t.Fatalf("StampVolumeRemote created db/ on unmigrated volume")
	}
	rem, err := ReadVolumeRemote(legacyVol)
	if err != nil || rem != "https://hub.example/p/legacy" {
		t.Fatalf("ReadVolumeRemote = (%q, %v)", rem, err)
	}

	// Migrated volume: VolumeHasIgnoreState must recognize worktree .bdriveignore even after blob reclaim.
	migVol := filepath.Join(t.TempDir(), "mig-vol")
	mountRoot := t.TempDir()
	ignoreBody := []byte("*.tmp\n")
	ignoreSHA := shaHexBytes(ignoreBody)
	if err := os.WriteFile(filepath.Join(mountRoot, ".bdriveignore"), ignoreBody, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := Open(migVol)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AppendOps("dev1", []journal.Op{{
		Seq: 1, Lamport: 7, Time: time.Now().UTC(), Device: "dev1",
		Kind: journal.KindPut, Path: ".bdriveignore", Blob: ignoreSHA, Size: int64(len(ignoreBody)),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveSync(SyncState{Device: "dev1", Lamport: 7, PushedOps: 1, PushedSeq: 1}); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	if err := StampVolumeRemote(migVol, "https://hub.example/p/mig"); err != nil {
		t.Fatal(err)
	}
	if rem, err := ReadVolumeRemote(migVol); err != nil || rem != "https://hub.example/p/mig" {
		t.Fatalf("ReadVolumeRemote(migrated) = (%q, %v)", rem, err)
	}
	sum := InspectVolumeSummary(migVol, "dev1")
	if !sum.DirExists || !sum.HasSyncState || !sum.HasJournal || sum.TotalOps != 1 || sum.OwnContiguousSeq != 1 || sum.Lamport != 7 {
		t.Fatalf("InspectVolumeSummary = %+v", sum)
	}
	if !VolumeHasIgnoreState(migVol, []string{mountRoot}) {
		t.Fatal("VolumeHasIgnoreState = false for worktree .bdriveignore")
	}
	if VolumeHasIgnoreState(migVol, nil) {
		t.Fatal("VolumeHasIgnoreState = true without blob or worktree")
	}
}

func TestRemoteDuplicateSeqOpsAndPruneByID(t *testing.T) {
	vdir := t.TempDir()
	s, err := Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now().UTC().Truncate(time.Second)
	op1 := journal.Op{Seq: 7, Lamport: 1, Time: now, Device: "peer", Kind: journal.KindPut, Path: "a.md", Blob: shaHexBytes([]byte("a")), Size: 1}
	op2 := journal.Op{Seq: 7, Lamport: 2, Time: now, Device: "peer", Kind: journal.KindPut, Path: "b.md", Blob: shaHexBytes([]byte("b")), Size: 1}
	op3 := journal.Op{Seq: 8, Lamport: 3, Time: now, Device: "peer", Kind: journal.KindDelete, Path: "a.md"}

	if err := s.AppendRemoteOps("peer", []journal.Op{op1, op2, op3}); err != nil {
		t.Fatalf("AppendRemoteOps: %v", err)
	}
	// Exact re-import must be idempotent.
	if err := s.AppendRemoteOps("peer", []journal.Op{op1, op2}); err != nil {
		t.Fatalf("AppendRemoteOps duplicate: %v", err)
	}

	got, err := s.DeviceOps("peer")
	if err != nil {
		t.Fatalf("DeviceOps: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("DeviceOps len = %d, want 3 (%+v)", len(got), got)
	}
	if got[0].Path != "a.md" || got[1].Path != "b.md" || got[2].Path != "a.md" {
		t.Fatalf("DeviceOps order = %+v", got)
	}

	// b.md (Seq 7) is a fold_winner; a.md (Seq 7) is superseded by Seq 8.
	// PruneOldOps must delete only the superseded a.md row by id, keeping b.md (Seq 7).
	pruned, err := s.PruneOldOps("own", 0, 2, 10)
	if err != nil {
		t.Fatalf("PruneOldOps: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("PruneOldOps = %d, want 1", pruned)
	}
	gotAfter, err := s.DeviceOps("peer")
	if err != nil {
		t.Fatalf("DeviceOps after prune: %v", err)
	}
	if len(gotAfter) != 2 || gotAfter[0].Path != "b.md" || gotAfter[0].Seq != 7 {
		t.Fatalf("DeviceOps after prune = %+v, want [b.md(7), a.md(8)]", gotAfter)
	}
}

func TestRemoveUnreferencedBlobsBatch(t *testing.T) {
	vdir := t.TempDir()
	s, err := Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	put := func(content string) string {
		t.Helper()
		sha, _, err := s.PutBlobReader(strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}

	shaFree1 := put("free-one")
	shaFree2 := put("free-two-longer")
	shaExtra := put("extra-keep")
	shaIgnore := put("*.log\n")
	shaUnpushed := put("unpushed-new")
	shaHistory := put("unpushed-history")
	shaUnmat := put("unmaterialized-winner")
	shaMat := put("materialized-winner")

	now := time.Now().UTC()
	// Pushed ops: ignore put, unpushed-path history, unmaterialized winner, materialized winner.
	if err := s.AppendOps("dev-a", []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: "dev-a", Kind: journal.KindPut, Path: ".bdriveignore", Blob: shaIgnore, Size: 6},
		{Seq: 2, Lamport: 2, Time: now, Device: "dev-a", Kind: journal.KindPut, Path: "doc.md", Blob: shaHistory, Size: int64(len("unpushed-history"))},
		{Seq: 3, Lamport: 3, Time: now, Device: "dev-a", Kind: journal.KindPut, Path: "unmat.md", Blob: shaUnmat, Size: int64(len("unmaterialized-winner"))},
		{Seq: 4, Lamport: 4, Time: now, Device: "dev-a", Kind: journal.KindPut, Path: "mat.md", Blob: shaMat, Size: int64(len("materialized-winner"))},
		// Unpushed op (Seq 5 > pushedSeq 4) touching doc.md.
		{Seq: 5, Lamport: 5, Time: now, Device: "dev-a", Kind: journal.KindPut, Path: "doc.md", Blob: shaUnpushed, Size: int64(len("unpushed-new"))},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCache("mA", map[string]CachedFile{
		"mat.md": {Blob: shaMat, Size: int64(len("materialized-winner"))},
	}); err != nil {
		t.Fatal(err)
	}

	shas := []string{
		"not-a-sha",
		shaFree1,
		shaFree1, // duplicate input should be deduplicated
		shaFree2,
		shaExtra,
		shaIgnore,
		shaUnpushed,
		shaHistory,
		shaUnmat,
		shaMat,
		strings.Repeat("0", 64), // valid sha not on disk
	}
	removed, freed, err := s.RemoveUnreferencedBlobs(
		shas,
		[]MountPolicy{{MountID: "mA"}},
		map[string]bool{shaExtra: true},
		"dev-a",
		4,
	)
	if err != nil {
		t.Fatalf("RemoveUnreferencedBlobs: %v", err)
	}
	wantFreed := int64(len("free-one") + len("free-two-longer") + len("materialized-winner"))
	if removed != 3 || freed != wantFreed {
		t.Fatalf("RemoveUnreferencedBlobs = (%d, %d), want (3, %d)", removed, freed, wantFreed)
	}
	for _, gone := range []string{shaFree1, shaFree2, shaMat} {
		if s.HasBlob(gone) {
			t.Errorf("expected blob %s to be removed", gone)
		}
	}
	for _, kept := range []string{shaExtra, shaIgnore, shaUnpushed, shaHistory, shaUnmat} {
		if !s.HasBlob(kept) {
			t.Errorf("expected blob %s to be kept", kept)
		}
	}
}

func TestStampVolumeRemoteInsertsMissingSyncStateRow(t *testing.T) {
	vdir := t.TempDir()
	s, err := Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureMigrated(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.w.Exec(`DELETE FROM sync_state WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	const want = "https://hub.example/p/restored"
	if err := StampVolumeRemote(vdir, want); err != nil {
		t.Fatalf("StampVolumeRemote: %v", err)
	}
	got, err := ReadVolumeRemote(vdir)
	if err != nil || got != want {
		t.Fatalf("ReadVolumeRemote = (%q, %v), want %q", got, err, want)
	}
}

func TestStoreUnpushedLocalOps(t *testing.T) {
	vdir := t.TempDir()
	s, err := Open(vdir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Fresh store with no Device stamped returns all is_remote=0 ops.
	if err := s.AppendOps("dev-a", []journal.Op{
		{Seq: 1, Lamport: 1, Kind: journal.KindPut, Path: "a.md"},
		{Seq: 2, Lamport: 2, Kind: journal.KindPut, Path: "b.md"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendRemoteOps("peer-1", []journal.Op{
		{Seq: 1, Lamport: 3, Device: "peer-1", Kind: journal.KindPut, Path: "p.md"},
	}); err != nil {
		t.Fatal(err)
	}
	ops, err := s.UnpushedLocalOps()
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 2 || ops[0].Seq != 1 || ops[1].Seq != 2 {
		t.Fatalf("fresh UnpushedLocalOps = %+v, want seq 1,2", ops)
	}

	// Once Device and PushedSeq=1 are saved, only seq > 1 is returned.
	if err := s.SaveSync(SyncState{Device: "dev-a", PushedSeq: 1, Lamport: 3}); err != nil {
		t.Fatal(err)
	}
	ops, err = s.UnpushedLocalOps()
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 1 || ops[0].Seq != 2 || ops[0].Path != "b.md" {
		t.Fatalf("partial UnpushedLocalOps = %+v, want seq 2", ops)
	}

	// When PushedSeq catches up to 2, UnpushedLocalOps is empty.
	if err := s.SaveSync(SyncState{Device: "dev-a", PushedSeq: 2, Lamport: 3}); err != nil {
		t.Fatal(err)
	}
	ops, err = s.UnpushedLocalOps()
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 0 {
		t.Fatalf("synced UnpushedLocalOps = %+v, want empty", ops)
	}
}
