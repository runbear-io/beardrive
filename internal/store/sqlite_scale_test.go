package store

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

func TestScale_Migrate146kFiles22kOpsUnder15s(t *testing.T) {
	const (
		fileCount = 146026
		opCount   = 22000
		pushedOps = 21500
		seqStride = 3
		mountID   = "m-scale"
		devID     = "dev-scale"
	)

	volDir := filepath.Join(t.TempDir(), "vol-scale")
	journalDir := filepath.Join(volDir, "journal")
	if err := os.MkdirAll(journalDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Non-archived volume marker must remain untouched in volDir after migration.
	pausedPath := filepath.Join(volDir, "paused")
	const pausedContent = "paused by user\n"
	if err := os.WriteFile(pausedPath, []byte(pausedContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// Realistic v0.20 sync.json with pushed_ops > 0 (and no pushed_seq yet).
	if err := WriteJSONAtomic(filepath.Join(volDir, "sync.json"), SyncState{
		Device:    devID,
		Remote:    "https://hub.example/p/scale",
		Lamport:   opCount,
		PushedOps: pushedOps,
		ScopeTag:  "scale-scope",
	}); err != nil {
		t.Fatal(err)
	}

	// Stream 22,000 realistic journal ops (sparse seqs, updates, deletes, .bdriveignore).
	jPath := filepath.Join(journalDir, devID+".jsonl")
	jf, err := os.OpenFile(jPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	jbw := bufio.NewWriterSize(jf, 256<<10)

	t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	expectedWinners := make(map[string]journal.Op, 16000)
	var expectedIgnorePut journal.Op
	var hasIgnorePut bool
	var expectedPushedSeq int64

	for i := 0; i < opCount; i++ {
		seq := int64((i + 1) * seqStride)
		lamport := int64(i + 1)
		opTime := t0.Add(time.Duration(i) * time.Millisecond)

		var rel, kind, blob string
		var size int64
		var mode uint32 = 0o644

		switch {
		case i == 100:
			rel = ".bdriveignore"
			kind = journal.KindPut
			blob = shaHexBytes([]byte("*.tmp\n"))
			size = 6
		case i >= 15000 && i%25 == 0:
			rel = fmt.Sprintf("dir-%02d/file-%05d.md", (i%15000)%32, i%15000)
			kind = journal.KindDelete
		default:
			idx := i % 15000
			rel = fmt.Sprintf("dir-%02d/file-%05d.md", idx%32, idx)
			kind = journal.KindPut
			sum := sha256.Sum256([]byte(fmt.Sprintf("op-%d", i)))
			blob = hex.EncodeToString(sum[:])
			size = int64(128 + (i % 4096))
		}

		op := journal.Op{
			Seq:     seq,
			Lamport: lamport,
			Time:    opTime,
			Device:  devID,
			Kind:    kind,
			Path:    rel,
			Blob:    blob,
			Size:    size,
			Mode:    mode,
		}
		raw, merr := json.Marshal(op)
		if merr != nil {
			_ = jf.Close()
			t.Fatal(merr)
		}
		if _, werr := jbw.Write(raw); werr != nil {
			_ = jf.Close()
			t.Fatal(werr)
		}
		if werr := jbw.WriteByte('\n'); werr != nil {
			_ = jf.Close()
			t.Fatal(werr)
		}

		if i+1 == pushedOps {
			expectedPushedSeq = seq
		}
		if rel == ".bdriveignore" && kind == journal.KindPut && (!hasIgnorePut || journal.Less(expectedIgnorePut, op)) {
			hasIgnorePut = true
			expectedIgnorePut = op
		}
		if prev, ok := expectedWinners[rel]; !ok || !journal.Less(op, prev) {
			expectedWinners[rel] = op
		}
	}
	if err := jbw.Flush(); err != nil {
		_ = jf.Close()
		t.Fatal(err)
	}
	if err := jf.Close(); err != nil {
		t.Fatal(err)
	}

	expectedTarget := make(map[string]journal.FileState, len(expectedWinners))
	for rel, op := range expectedWinners {
		if op.Kind == journal.KindPut {
			expectedTarget[rel] = journal.FileState{
				Blob: op.Blob,
				Size: op.Size,
				Mode: op.Mode,
				Link: op.Link,
			}
		}
	}

	// Stream 146,026 cached files into state-<mount>.json.
	sPath := filepath.Join(volDir, "state-"+mountID+".json")
	sf, err := os.OpenFile(sPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	sbw := bufio.NewWriterSize(sf, 256<<10)
	if _, err := sbw.WriteString("{\n"); err != nil {
		_ = sf.Close()
		t.Fatal(err)
	}
	sampleBlob := shaHexBytes([]byte("cached-file-body"))
	for i := 0; i < fileCount; i++ {
		rel := fmt.Sprintf("tree/%03d/f-%06d.txt", i%256, i)
		sep := ",\n"
		if i == fileCount-1 {
			sep = "\n"
		}
		if _, err := fmt.Fprintf(
			sbw,
			`  %q: {"blob":%q,"size":%d,"mode":420,"mtime_ns":%d,"dev":1,"ino":%d}%s`,
			rel, sampleBlob, 100+(i%2048), int64(1700000000000000000+i), uint64(1000+i), sep,
		); err != nil {
			_ = sf.Close()
			t.Fatal(err)
		}
	}
	if _, err := sbw.WriteString("}\n"); err != nil {
		_ = sf.Close()
		t.Fatal(err)
	}
	if err := sbw.Flush(); err != nil {
		_ = sf.Close()
		t.Fatal(err)
	}
	if err := sf.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	start := time.Now()
	if err := st.EnsureMigrated(); err != nil {
		t.Fatalf("EnsureMigrated: %v", err)
	}
	elapsed := time.Since(start)
	t.Logf("EnsureMigrated(%d files, %d ops) elapsed = %s (race=%v)", fileCount, opCount, elapsed, testRaceEnabled)
	if !testRaceEnabled && elapsed >= 15*time.Second {
		t.Fatalf("EnsureMigrated took %s, want < 15s", elapsed)
	}

	// Verify pushed_seq backfill and sync state.
	gotSync, err := st.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if gotSync.Device != devID || gotSync.Remote != "https://hub.example/p/scale" {
		t.Fatalf("SyncState device/remote = (%q, %q)", gotSync.Device, gotSync.Remote)
	}
	if gotSync.PushedOps != pushedOps || gotSync.PushedSeq != expectedPushedSeq {
		t.Fatalf("SyncState pushed = (ops=%d, seq=%d), want (%d, %d)", gotSync.PushedOps, gotSync.PushedSeq, pushedOps, expectedPushedSeq)
	}
	if unpushed, err := st.OwnUnpushedCount(devID, gotSync.PushedSeq); err != nil || unpushed != opCount-pushedOps {
		t.Fatalf("OwnUnpushedCount = (%d, %v), want %d", unpushed, err, opCount-pushedOps)
	}

	// Verify FoldMeta matches.
	meta, err := st.FoldMeta()
	if err != nil {
		t.Fatal(err)
	}
	if meta.TotalOps != opCount || meta.MaxLamport != opCount {
		t.Fatalf("FoldMeta = (TotalOps=%d, MaxLamport=%d), want (%d, %d)", meta.TotalOps, meta.MaxLamport, opCount, opCount)
	}
	if !meta.HasIgnorePut || meta.LatestIgnorePut.Blob != expectedIgnorePut.Blob || meta.LatestIgnorePut.Seq != expectedIgnorePut.Seq {
		t.Fatalf("FoldMeta ignore put = (%v, %+v), want (%v, %+v)", meta.HasIgnorePut, meta.LatestIgnorePut, hasIgnorePut, expectedIgnorePut)
	}

	// Verify ReplayFold matches.
	fold, err := st.ReplayFold()
	if err != nil {
		t.Fatal(err)
	}
	if fold.TotalOps != opCount || fold.MaxLamport != opCount || len(fold.Target) != len(expectedTarget) {
		t.Fatalf("ReplayFold = (TotalOps=%d, MaxLamport=%d, Target=%d), want (%d, %d, %d)",
			fold.TotalOps, fold.MaxLamport, len(fold.Target), opCount, opCount, len(expectedTarget))
	}
	for rel, wantFS := range expectedTarget {
		gotFS, ok := fold.Target[rel]
		if !ok || gotFS != wantFS {
			t.Fatalf("ReplayFold.Target[%q] = (%+v, %v), want (%+v, true)", rel, gotFS, ok, wantFS)
		}
	}

	// Verify HasCache + LoadCache match 146,026 entries.
	if !st.HasCache(mountID) {
		t.Fatal("HasCache = false after migration")
	}
	cache, err := st.LoadCache(mountID)
	if err != nil {
		t.Fatal(err)
	}
	if len(cache) != fileCount {
		t.Fatalf("LoadCache len = %d, want %d", len(cache), fileCount)
	}
	for _, idx := range []int{0, fileCount / 2, fileCount - 1} {
		rel := fmt.Sprintf("tree/%03d/f-%06d.txt", idx%256, idx)
		cf, ok := cache[rel]
		if !ok || cf.Blob != sampleBlob || cf.Size != int64(100+(idx%2048)) || cf.Ino != uint64(1000+idx) {
			t.Fatalf("cache[%q] = (%+v, %v)", rel, cf, ok)
		}
	}

	// Verify legacy-v020.bak contains archived legacy files and originals are moved.
	bakDir := filepath.Join(volDir, "legacy-v020.bak")
	for _, rel := range []string{"sync.json", "state-" + mountID + ".json", filepath.Join("journal", devID+".jsonl")} {
		if _, err := os.Stat(filepath.Join(bakDir, rel)); err != nil {
			t.Errorf("missing archived %s in legacy-v020.bak: %v", rel, err)
		}
		if _, err := os.Stat(filepath.Join(volDir, rel)); !os.IsNotExist(err) {
			t.Errorf("expected %s to be moved out of volDir (err=%v)", rel, err)
		}
	}

	// Verify paused stayed untouched in volDir.
	gotPaused, err := os.ReadFile(pausedPath)
	if err != nil || string(gotPaused) != pausedContent {
		t.Fatalf("paused file altered or missing: content=%q err=%v", gotPaused, err)
	}
}

func TestSQLite_WALConcurrentReadersAndWriters(t *testing.T) {
	s := openTestStore(t)
	if err := s.EnsureMigrated(); err != nil {
		t.Fatal(err)
	}

	const (
		writerOpsIters   = 40
		writerCacheIters = 40
		writerSpoolIters = 40
		readerIters      = 60
	)

	// Seed initial state so readers immediately observe valid rows too.
	seedBlob := shaHexBytes([]byte("seed"))
	if err := s.AppendOps("dev-seed", []journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: "dev-seed",
		Kind: journal.KindPut, Path: "seed.md", Blob: seedBlob, Size: 4, Mode: 0o644,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ApplyCacheDelta("m-concurrent", map[string]CachedFile{
		"seed.md": {Blob: seedBlob, Size: 4, Mode: 0o644},
	}, nil); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	reportErr := func(err error) {
		if err != nil {
			errCh <- err
		}
	}

	// Writer 1 & 2: AppendOps on distinct devices.
	for w := 0; w < 2; w++ {
		dev := fmt.Sprintf("dev-w-%d", w)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 1; i <= writerOpsIters; i++ {
				p := fmt.Sprintf("concurrent/%s/%03d.md", dev, i%10)
				op := journal.Op{
					Seq:     int64(i),
					Lamport: int64(w*1000 + i + 1),
					Time:    time.Now().UTC(),
					Device:  dev,
					Kind:    journal.KindPut,
					Path:    p,
					Blob:    shaHexBytes([]byte(fmt.Sprintf("%s-%d", dev, i))),
					Size:    int64(i),
					Mode:    0o644,
				}
				if err := s.AppendOps(dev, []journal.Op{op}); err != nil {
					reportErr(fmt.Errorf("AppendOps %s #%d: %w", dev, i, err))
					return
				}
			}
		}()
	}

	// Writer 3 & 4: ApplyCacheDelta on shared mount and separate mount.
	for w := 0; w < 2; w++ {
		mountID := "m-concurrent"
		if w == 1 {
			mountID = "m-concurrent-2"
		}
		wg.Add(1)
		go func(mid string, wid int) {
			defer wg.Done()
			for i := 1; i <= writerCacheIters; i++ {
				rel := fmt.Sprintf("cache/%d/f-%02d.txt", wid, i%8)
				var deletes []string
				if i > 8 && i%4 == 0 {
					deletes = []string{fmt.Sprintf("cache/%d/f-%02d.txt", wid, (i-1)%8)}
				}
				puts := map[string]CachedFile{
					rel: {Blob: seedBlob, Size: int64(i), Mode: 0o644, MTimeNS: int64(i)},
				}
				if err := s.ApplyCacheDelta(mid, puts, deletes); err != nil {
					reportErr(fmt.Errorf("ApplyCacheDelta %s #%d: %w", mid, i, err))
					return
				}
			}
		}(mountID, w)
	}

	// Writer 5: LogRead.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= writerSpoolIters; i++ {
			if err := s.LogRead(fmt.Sprintf("read/%02d.md", i%12), fmt.Sprintf("sess-%d", i%3)); err != nil {
				reportErr(fmt.Errorf("LogRead #%d: %w", i, err))
				return
			}
		}
	}()

	// Writer 6: LogInboundForMount.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 1; i <= writerSpoolIters; i++ {
			if err := s.LogInboundForMount("m-concurrent", fmt.Sprintf("inb/%02d.md", i%10), i%5 == 0); err != nil {
				reportErr(fmt.Errorf("LogInboundForMount #%d: %w", i, err))
				return
			}
		}
	}()

	// Readers: LoadCacheReadOnly, ReplayFoldReadOnly, LookupWinner, PendingReads.
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func(rid int) {
			defer wg.Done()
			for i := 0; i < readerIters; i++ {
				cache, err := s.LoadCacheReadOnly("m-concurrent")
				if err != nil {
					reportErr(fmt.Errorf("LoadCacheReadOnly #%d: %w", i, err))
					return
				}
				// Iterate immutable snapshot while writers swap snapshots.
				for k, v := range cache {
					if k == "" || v.Blob == "" {
						reportErr(fmt.Errorf("corrupt cache entry: %q -> %+v", k, v))
						return
					}
				}

				fold, err := s.ReplayFoldReadOnly()
				if err != nil {
					reportErr(fmt.Errorf("ReplayFoldReadOnly #%d: %w", i, err))
					return
				}
				if _, ok := fold.Target["seed.md"]; !ok {
					reportErr(errors.New("ReplayFoldReadOnly missing seed.md"))
					return
				}
				for k, fs := range fold.Target {
					if k == "" || fs.Blob == "" {
						reportErr(fmt.Errorf("corrupt fold target entry: %q -> %+v", k, fs))
						return
					}
				}

				if op, ok, err := s.LookupWinner("seed.md"); err != nil || !ok || op.Blob != seedBlob {
					reportErr(fmt.Errorf("LookupWinner(seed.md) = (%+v, %v, %v)", op, ok, err))
					return
				}

				if _, err := s.PendingReads(); err != nil {
					reportErr(fmt.Errorf("PendingReads #%d: %w", i, err))
					return
				}
			}
		}(r)
	}

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	// Verify post-concurrency integrity.
	for _, dev := range []string{"dev-w-0", "dev-w-1"} {
		cnt, err := s.OwnOpCount(dev)
		if err != nil || cnt != writerOpsIters {
			t.Fatalf("OwnOpCount(%s) = (%d, %v), want %d", dev, cnt, err, writerOpsIters)
		}
	}
	if err := s.ClearPendingReads(); err != nil {
		t.Fatal(err)
	}
	if inb, err := s.DrainInboundForMount("m-concurrent"); err != nil || len(inb) == 0 {
		t.Fatalf("DrainInboundForMount = (len=%d, %v), want non-empty", len(inb), err)
	}
}

func assertDBPermissions(t *testing.T, dbDir string) {
	t.Helper()
	dirInfo, err := os.Stat(dbDir)
	if err != nil {
		t.Fatalf("stat dbDir %s: %v", dbDir, err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("dbDir %s mode = %04o, want 0700", dbDir, dirInfo.Mode().Perm())
	}
	entries, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dbDir, err)
	}
	var sawMainDB bool
	for _, e := range entries {
		name := e.Name()
		if name == "volume.db" {
			sawMainDB = true
		}
		if name == "volume.db" || name == "volume.db-wal" || name == "volume.db-shm" || name == "volume.db-journal" {
			fi, err := os.Lstat(filepath.Join(dbDir, name))
			if err != nil {
				t.Fatalf("lstat %s: %v", name, err)
			}
			if fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode = %04o, want 0600", name, fi.Mode().Perm())
			}
		}
	}
	if !sawMainDB {
		t.Fatalf("volume.db missing from %s", dbDir)
	}
}

func TestSQLite_PermissionsAndSidecarsAcrossCloseReopen(t *testing.T) {
	volDir := filepath.Join(t.TempDir(), "vol-perms")
	dbDir := filepath.Join(volDir, "db")

	st, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	assertDBPermissions(t, dbDir)

	// Write activity creates/updates WAL and SHM sidecars; permissions must stay 0600.
	if err := st.LogRead("doc/a.md", "sess-1"); err != nil {
		t.Fatal(err)
	}
	if err := st.LogInboundForMount("m1", "doc/b.md", false); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveNoteForMount("m1", "active note", time.Hour); err != nil {
		t.Fatal(err)
	}
	assertDBPermissions(t, dbDir)

	if err := st.Checkpoint("TRUNCATE"); err != nil {
		t.Fatalf("Checkpoint(TRUNCATE): %v", err)
	}
	assertDBPermissions(t, dbDir)

	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertDBPermissions(t, dbDir)

	// Simulate lax pre-existing permissions on db/ and volume.db; Open must tighten them.
	if err := os.Chmod(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dbDir, "volume.db"), 0o644); err != nil {
		t.Fatal(err)
	}

	st2, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	assertDBPermissions(t, dbDir)

	if err := st2.LogRead("doc/c.md", "sess-2"); err != nil {
		t.Fatal(err)
	}
	if err := st2.LogInboundForMount("m1", "doc/d.md", true); err != nil {
		t.Fatal(err)
	}
	if err := st2.SaveNoteForMount("m1", "reopened note", time.Hour); err != nil {
		t.Fatal(err)
	}
	assertDBPermissions(t, dbDir)

	if got := st2.LoadNoteForMount("m1"); got != "reopened note" {
		t.Fatalf("LoadNoteForMount = %q, want %q", got, "reopened note")
	}
}

func TestSQLite_PartialCrashRecoveryAndSpoolRetry(t *testing.T) {
	// 1. Crash recovery when schema_meta['migrated']='1' and 'legacy_archived'='0'.
	t.Run("partial_migration_archive_recovery", func(t *testing.T) {
		volDir := filepath.Join(t.TempDir(), "vol-crash")
		journalDir := filepath.Join(volDir, "journal")
		if err := os.MkdirAll(journalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSONAtomic(filepath.Join(volDir, "sync.json"), SyncState{
			Device:    "dev1",
			Remote:    "https://hub.example/p/crash",
			Lamport:   5,
			PushedOps: 3,
		}); err != nil {
			t.Fatal(err)
		}
		t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		var ops []journal.Op
		for i := 1; i <= 5; i++ {
			ops = append(ops, journal.Op{
				Seq:     int64(i),
				Lamport: int64(i),
				Time:    t0.Add(time.Duration(i) * time.Second),
				Device:  "dev1",
				Kind:    journal.KindPut,
				Path:    fmt.Sprintf("f-%d.md", i),
				Blob:    shaHexBytes([]byte(fmt.Sprintf("body-%d", i))),
				Size:    6,
				Mode:    0o644,
			})
		}
		rawOps, err := journal.Marshal(ops)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(journalDir, "dev1.jsonl"), rawOps, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := WriteJSONAtomic(filepath.Join(volDir, "state-m1.json"), map[string]CachedFile{
			"f-1.md": {Blob: ops[0].Blob, Size: 6, Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(volDir, "inbound.jsonl"), []byte(`{"path":"inb.md","time":"2026-12-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(volDir, "reads.jsonl"), []byte(`{"path":"read.md","session":"s1","time":"2026-12-01T00:00:00Z"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		st, err := Open(volDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.EnsureMigrated(); err != nil {
			t.Fatal(err)
		}

		// Rewind archival state to simulate a crash right after migrated='1' commit
		// and before archiveLegacyFilesLocked() completed.
		bakDir := filepath.Join(volDir, "legacy-v020.bak")
		for _, name := range []string{"sync.json", "journal", "state-m1.json", "inbound.jsonl", "reads.jsonl"} {
			if err := os.Rename(filepath.Join(bakDir, name), filepath.Join(volDir, name)); err != nil {
				t.Fatalf("restore %s from backup: %v", name, err)
			}
		}
		if err := os.RemoveAll(bakDir); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.w.Exec(`UPDATE schema_meta SET val = '0' WHERE key = 'legacy_archived'`); err != nil {
			t.Fatal(err)
		}
		if err := st.Close(); err != nil {
			t.Fatal(err)
		}

		// Reopen and run EnsureMigrated(): must archive legacy files without duplicating ops/spools.
		st2, err := Open(volDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st2.Close()
		if err := st2.EnsureMigrated(); err != nil {
			t.Fatalf("EnsureMigrated recovery: %v", err)
		}

		mig, arch, err := st2.readMigrationMeta()
		if err != nil || !mig || !arch {
			t.Fatalf("schema_meta = (migrated=%v, archived=%v, err=%v), want (true, true, nil)", mig, arch, err)
		}
		gotOps, err := st2.DeviceOps("dev1")
		if err != nil || len(gotOps) != 5 {
			t.Fatalf("DeviceOps after recovery = (len=%d, %v), want 5", len(gotOps), err)
		}
		if meta, err := st2.FoldMeta(); err != nil || meta.TotalOps != 5 {
			t.Fatalf("FoldMeta.TotalOps = (%d, %v), want 5", meta.TotalOps, err)
		}
		if inb, err := st2.DrainInbound(); err != nil || len(inb) != 1 || inb[0].Path != "inb.md" {
			t.Fatalf("DrainInbound after recovery = (%+v, %v), want [inb.md]", inb, err)
		}
		if reads, err := st2.PendingReads(); err != nil || len(reads) != 1 || reads[0].Path != "read.md" {
			t.Fatalf("PendingReads after recovery = (%+v, %v), want [read.md]", reads, err)
		}
		for _, name := range []string{"sync.json", "journal", "state-m1.json", "inbound.jsonl", "reads.jsonl"} {
			if _, err := os.Stat(filepath.Join(bakDir, name)); err != nil {
				t.Errorf("missing %s in legacy-v020.bak after recovery: %v", name, err)
			}
			if _, err := os.Stat(filepath.Join(volDir, name)); !os.IsNotExist(err) {
				t.Errorf("legacy %s still present in volDir after recovery", name)
			}
		}
	})

	// 2. Failed ReportReads (draining=1 left behind) + new LogRead + next PendingReads.
	t.Run("read_spool_retry_same_and_new_keys", func(t *testing.T) {
		s := openTestStore(t)

		if err := s.LogRead("shared.md", "sess-1"); err != nil {
			t.Fatal(err)
		}
		batch1, err := s.PendingReads()
		if err != nil || len(batch1) != 1 || batch1[0].Path != "shared.md" {
			t.Fatalf("batch1 = (%+v, %v), want [shared.md]", batch1, err)
		}
		firstTS := batch1[0].Time

		// Simulate failed ReportReads: ClearPendingReads is NOT called (draining=1 remains).
		// New read arrives for the SAME (path, session) and a new path.
		time.Sleep(2 * time.Millisecond)
		if err := s.LogRead("shared.md", "sess-1"); err != nil {
			t.Fatalf("LogRead same key while draining=1: %v", err)
		}
		if err := s.LogRead("extra.md", "sess-1"); err != nil {
			t.Fatalf("LogRead extra key while draining=1: %v", err)
		}

		// Retry PendingReads must still return the uncleared draining=1 batch without error.
		retryBatch, err := s.PendingReads()
		if err != nil || len(retryBatch) != 1 || retryBatch[0].Path != "shared.md" {
			t.Fatalf("retryBatch = (%+v, %v), want [shared.md]", retryBatch, err)
		}

		// Now ReportReads succeeds and clears draining=1.
		if err := s.ClearPendingReads(); err != nil {
			t.Fatal(err)
		}

		// Next PendingReads promotes draining=0 rows (shared.md + extra.md) with zero PK conflict.
		batch2, err := s.PendingReads()
		if err != nil {
			t.Fatalf("batch2 PendingReads: %v", err)
		}
		if len(batch2) != 2 {
			t.Fatalf("batch2 len = %d (%+v), want 2", len(batch2), batch2)
		}
		gotPaths := []string{batch2[0].Path, batch2[1].Path}
		slices.Sort(gotPaths)
		if !slices.Equal(gotPaths, []string{"extra.md", "shared.md"}) {
			t.Fatalf("batch2 paths = %v, want [extra.md shared.md]", gotPaths)
		}
		for _, ev := range batch2 {
			if ev.Path == "shared.md" && !ev.Time.After(firstTS) {
				t.Fatalf("second shared.md read time %v was not after first %v", ev.Time, firstTS)
			}
		}
	})

	// 3. Batched PruneOldOps preserves OwnUnpushedOps, fold_winners, and MaxLamport.
	t.Run("batched_prune_old_ops", func(t *testing.T) {
		s := openTestStore(t)
		t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		// Push 200 peer ops across 10 paths (190 superseded + 10 winners), plus .bdriveignore.
		var peerOps []journal.Op
		var lamport int64
		for i := 1; i <= 200; i++ {
			lamport++
			peerOps = append(peerOps, journal.Op{
				Seq:     int64(i),
				Lamport: lamport,
				Time:    t0.Add(time.Duration(i) * time.Second),
				Device:  "peer-1",
				Kind:    journal.KindPut,
				Path:    fmt.Sprintf("shared/f-%02d.md", i%10),
				Blob:    shaHexBytes([]byte(fmt.Sprintf("peer-%d", i))),
				Size:    8,
				Mode:    0o644,
			})
		}
		lamport++
		ignoreBlob := shaHexBytes([]byte("*.bak\n"))
		peerOps = append(peerOps, journal.Op{
			Seq: 201, Lamport: lamport, Time: t0.Add(201 * time.Second),
			Device: "peer-1", Kind: journal.KindPut, Path: ".bdriveignore", Blob: ignoreBlob, Size: 6, Mode: 0o644,
		})
		if err := s.AppendRemoteOps("peer-1", peerOps); err != nil {
			t.Fatal(err)
		}

		// Add 60 own ops: 40 pushed (seq <= 40) + 20 unpushed (seq 41..60).
		var ownOps []journal.Op
		for i := 1; i <= 60; i++ {
			lamport++
			ownOps = append(ownOps, journal.Op{
				Seq:     int64(i),
				Lamport: lamport,
				Time:    t0.Add(time.Duration(300+i) * time.Second),
				Device:  "own-dev",
				Kind:    journal.KindPut,
				Path:    fmt.Sprintf("own/f-%02d.md", i%5),
				Blob:    shaHexBytes([]byte(fmt.Sprintf("own-%d", i))),
				Size:    7,
				Mode:    0o644,
			})
		}
		if err := s.AppendOps("own-dev", ownOps); err != nil {
			t.Fatal(err)
		}
		const pushedSeq = int64(40)
		wantMaxLamport := lamport

		preFold, err := s.ReplayFold()
		if err != nil {
			t.Fatal(err)
		}
		wantUnpushed, err := s.OwnUnpushedOps("own-dev", pushedSeq)
		if err != nil || len(wantUnpushed) != 20 {
			t.Fatalf("pre-prune OwnUnpushedOps = (%d, %v), want 20", len(wantUnpushed), err)
		}

		// Batched pruning with batchLimit=50 and keepRecent=30.
		var totalPruned int64
		var batches int
		for {
			n, err := s.PruneOldOps("own-dev", pushedSeq, 30, 50)
			if err != nil {
				t.Fatalf("PruneOldOps batch %d: %v", batches, err)
			}
			if n > 50 {
				t.Fatalf("batch %d pruned %d > batchLimit 50", batches, n)
			}
			if n == 0 {
				break
			}
			totalPruned += n
			batches++
			if batches > 20 {
				t.Fatal("PruneOldOps did not converge")
			}
		}
		if totalPruned == 0 || batches < 2 {
			t.Fatalf("expected multi-batch prune, got totalPruned=%d batches=%d", totalPruned, batches)
		}

		// Verify OwnUnpushedOps, fold_winners, MaxLamport, and monotonic device heads.
		gotUnpushed, err := s.OwnUnpushedOps("own-dev", pushedSeq)
		if err != nil || len(gotUnpushed) != len(wantUnpushed) {
			t.Fatalf("post-prune OwnUnpushedOps = (%d, %v), want %d", len(gotUnpushed), err, len(wantUnpushed))
		}
		for i := range wantUnpushed {
			if gotUnpushed[i].Seq != wantUnpushed[i].Seq || gotUnpushed[i].Blob != wantUnpushed[i].Blob {
				t.Fatalf("unpushed[%d] = %+v, want %+v", i, gotUnpushed[i], wantUnpushed[i])
			}
		}

		postFold, err := s.ReplayFold()
		if err != nil {
			t.Fatal(err)
		}
		if len(postFold.Target) != len(preFold.Target) {
			t.Fatalf("post-prune fold target len = %d, want %d", len(postFold.Target), len(preFold.Target))
		}
		for rel, wantFS := range preFold.Target {
			if gotFS, ok := postFold.Target[rel]; !ok || gotFS != wantFS {
				t.Fatalf("post-prune fold[%q] = (%+v, %v), want %+v", rel, gotFS, ok, wantFS)
			}
			if _, ok, err := s.LookupWinner(rel); err != nil || !ok {
				t.Fatalf("LookupWinner(%q) after prune = (%v, %v)", rel, ok, err)
			}
		}

		if ml, err := s.MaxLamport(); err != nil || ml != wantMaxLamport {
			t.Fatalf("MaxLamport after prune = (%d, %v), want %d", ml, err, wantMaxLamport)
		}
		if ownMax, err := s.OwnMaxSeq("own-dev"); err != nil || ownMax != 60 {
			t.Fatalf("OwnMaxSeq(own-dev) = (%d, %v), want 60", ownMax, err)
		}
		if peerMax, err := s.OwnMaxSeq("peer-1"); err != nil || peerMax != 201 {
			t.Fatalf("OwnMaxSeq(peer-1) = (%d, %v), want 201", peerMax, err)
		}
	})
}

func TestMigrate_RetryClearsPartialMigrationState(t *testing.T) {
	t.Run("PartialRowsClearedBeforeRetry", func(t *testing.T) {
		shaOf := func(s string) string {
			sum := sha256.Sum256([]byte(s))
			return hex.EncodeToString(sum[:])
		}
		volDir := filepath.Join(t.TempDir(), "vol-retry")
		journalDir := filepath.Join(volDir, "journal")
		if err := os.MkdirAll(journalDir, 0o755); err != nil {
			t.Fatal(err)
		}

		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		writeJ := func(dev string, ops []journal.Op) {
			f, err := os.Create(filepath.Join(journalDir, dev+".jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			for _, op := range ops {
				raw, err := json.Marshal(op)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Fprintf(f, "%s\n", raw); err != nil {
					t.Fatal(err)
				}
			}
		}
		writeJ("dev-a", []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Device: "dev-a", Kind: journal.KindPut, Path: "a.md", Blob: shaOf("a1"), Size: 2, Mode: 0o644},
			{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "dev-a", Kind: journal.KindPut, Path: "b.md", Blob: shaOf("b1"), Size: 2, Mode: 0o644},
			{Seq: 3, Lamport: 5, Time: t0.Add(4 * time.Second), Device: "dev-a", Kind: journal.KindPut, Path: "c.md", Blob: shaOf("c1"), Size: 2, Mode: 0o644},
		})
		writeJ("dev-b", []journal.Op{
			{Seq: 1, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "dev-b", Kind: journal.KindPut, Path: "d.md", Blob: shaOf("d1"), Size: 2, Mode: 0o644},
			{Seq: 2, Lamport: 4, Time: t0.Add(3 * time.Second), Device: "dev-b", Kind: journal.KindPut, Path: "e.md", Blob: shaOf("e1"), Size: 2, Mode: 0o644},
		})
		syncRaw, _ := json.Marshal(SyncState{Device: "dev-a", PushedOps: 2, Lamport: 5})
		if err := os.WriteFile(filepath.Join(volDir, "sync.json"), syncRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		inRaw1, _ := json.Marshal(InboundEvent{Path: "d.md", Time: t0})
		inRaw2, _ := json.Marshal(InboundEvent{Path: "e.md", Time: t0})
		if err := os.WriteFile(filepath.Join(volDir, "inbound-m1.jsonl"), append(append(inRaw1, '\n'), append(inRaw2, '\n')...), 0o600); err != nil {
			t.Fatal(err)
		}

		st, err := Open(volDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		// Simulate partial rows committed during a crashed earlier migration attempt.
		if _, err := st.db.w.Exec(`INSERT INTO ops(device, seq, dedup_key, is_remote, lamport, op_time_str, kind, path, blob, base, size, mode, link, user_email, user_name, author, note, session, device_name, mtime_str)
			VALUES ('dev-a', 1, 'L', 0, 1, '2026-12-10T12:00:00Z', 'put', 'a.md', ?, '', 2, 420, '', '', '', '', '', '', '', '')`, shaOf("a1")); err != nil {
			t.Fatal(err)
		}
		if _, err := st.db.w.Exec(`INSERT INTO inbound_spool(mount_id, path, deleted, ts_ns, draining) VALUES ('m1', 'd.md', 0, ?, 0)`, t0.UnixNano()); err != nil {
			t.Fatal(err)
		}

		if err := st.EnsureMigrated(); err != nil {
			t.Fatalf("EnsureMigrated: %v", err)
		}
		meta, err := st.FoldMeta()
		if err != nil {
			t.Fatal(err)
		}
		if meta.TotalOps != 5 || meta.MaxLamport != 5 {
			t.Fatalf("FoldMeta = %+v, want TotalOps=5 MaxLamport=5", meta)
		}
		fold, err := st.ReplayFold()
		if err != nil {
			t.Fatal(err)
		}
		if len(fold.Target) != 5 {
			t.Fatalf("Target len = %d, want 5", len(fold.Target))
		}
		gotSync, err := st.LoadSync()
		if err != nil {
			t.Fatal(err)
		}
		if gotSync.PushedSeq != 2 {
			t.Fatalf("PushedSeq = %d, want 2", gotSync.PushedSeq)
		}
		inEvs, err := st.DrainInboundForMount("m1")
		if err != nil {
			t.Fatal(err)
		}
		if len(inEvs) != 2 {
			t.Fatalf("DrainInboundForMount count = %d, want 2 (no duplicates)", len(inEvs))
		}
	})

	t.Run("EmptyLocalDeviceKeepsPeerOpsRemote", func(t *testing.T) {
		sum := sha256.Sum256([]byte("p1"))
		pBlob := hex.EncodeToString(sum[:])
		volDir := filepath.Join(t.TempDir(), "vol-empty-dev")
		journalDir := filepath.Join(volDir, "journal")
		if err := os.MkdirAll(journalDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		raw, _ := json.Marshal(journal.Op{Seq: 1, Lamport: 1, Time: t0, Device: "peer-x", Kind: journal.KindPut, Path: "p.md", Blob: pBlob, Size: 2, Mode: 0o644})
		if err := os.WriteFile(filepath.Join(journalDir, "peer-x.jsonl"), append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		st, err := Open(volDir)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.EnsureMigrated(); err != nil {
			t.Fatal(err)
		}
		var isRemote int
		if err := st.db.r.QueryRow(`SELECT is_remote FROM ops WHERE device = 'peer-x' AND seq = 1`).Scan(&isRemote); err != nil {
			t.Fatal(err)
		}
		if isRemote != 1 {
			t.Fatalf("is_remote = %d, want 1 when local sync device is empty", isRemote)
		}
	})
}
