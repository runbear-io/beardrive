package webapp

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

func testSHA(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func forEachOpStoreBackend(t *testing.T, fn func(t *testing.T, ops *OpStore, driver string)) {
	t.Helper()
	t.Run("sqlite", func(t *testing.T) {
		ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
		if err != nil {
			t.Fatalf("open sqlite opstore: %v", err)
		}
		t.Cleanup(func() { _ = ops.Close() })
		fn(t, ops, "sqlite")
	})
	if dsn := os.Getenv("BDRIVE_TEST_POSTGRES"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			ops, err := OpenOpStore("pgx", dsn)
			if err != nil {
				t.Fatalf("open postgres opstore: %v", err)
			}
			t.Cleanup(func() { _ = ops.Close() })
			fn(t, ops, "postgres")
		})
	}
}

func uniqueProject(prefix string) string {
	return fmt.Sprintf("p-%s-%d", prefix, time.Now().UnixNano())
}

func TestOpStoreCommitCASAndConcurrency(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("cas")
		sha1 := testSHA("v1")
		sha2 := testSHA("v2")
		hubID := Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"}

		// 1. Stamp + commit new file.
		res, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Ops: []journal.Op{{
				Kind:     journal.KindPut,
				Path:     "notes/a.md",
				Blob:     sha1,
				Size:     2,
				User:     "alice@x.io",
				UserName: "Alice",
			}},
		})
		if err != nil {
			t.Fatalf("initial commit: %v", err)
		}
		if res.Seq != 1 || res.Rev != 1 || res.Receipt != "hub01:1" {
			t.Fatalf("unexpected commit result: %+v", res)
		}

		fi, ok, err := ops.LiveFile(ctx, proj, "notes/a.md")
		if err != nil || !ok || fi.Blob != sha1 || fi.Time.IsZero() {
			t.Fatalf("LiveFile mismatch: ok=%v err=%v fi=%+v", ok, err, fi)
		}

		// 2. mustBeAbsent rejects overwrite with different blob.
		_, err = ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Base:        &commitBase{path: "notes/a.md", mustBeAbsent: true, blob: sha2},
			Ops: []journal.Op{{
				Kind: journal.KindPut, Path: "notes/a.md", Blob: sha2, Size: 2,
			}},
		})
		var stale *staleWriteError
		if !errors.As(err, &stale) || stale.head != sha1 {
			t.Fatalf("expected staleWriteError head=%s, got %v", sha1, err)
		}

		// 3. Stale If-Match rejected; matching If-Match succeeds.
		_, err = ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Base:        &commitBase{path: "notes/a.md", sha: testSHA("wrong"), blob: sha2},
			Ops: []journal.Op{{
				Kind: journal.KindPut, Path: "notes/a.md", Blob: sha2, Size: 2,
			}},
		})
		if !errors.As(err, &stale) || stale.head != sha1 {
			t.Fatalf("expected stale base mismatch head=%s, got %v", sha1, err)
		}

		res2, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Base:        &commitBase{path: "notes/a.md", sha: sha1, blob: sha2},
			Ops: []journal.Op{{
				Kind: journal.KindPut, Path: "notes/a.md", Blob: sha2, Base: sha1, Size: 2, User: "alice@x.io",
			}},
		})
		if err != nil || res2.Rev != 2 {
			t.Fatalf("expected v2 commit success, got res=%+v err=%v", res2, err)
		}

		// 4. Symlink mustBeAbsent reports target in staleWriteError.head.
		_, err = ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Ops: []journal.Op{{
				Kind: journal.KindPut, Path: "link.txt", Link: "target.txt", User: "alice@x.io",
			}},
		})
		if err != nil {
			t.Fatalf("commit symlink: %v", err)
		}
		_, err = ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Base:        &commitBase{path: "link.txt", mustBeAbsent: true, writeLink: "other.txt"},
			Ops: []journal.Op{{
				Kind: journal.KindPut, Path: "link.txt", Link: "other.txt",
			}},
		})
		if !errors.As(err, &stale) || stale.head != "target.txt" {
			t.Fatalf("expected symlink stale head='target.txt', got %v", err)
		}

		// 5. Client-stamped op: idempotent replay skips, conflicting redefine rejects.
		clientOp := journal.Op{
			Seq:     1,
			Lamport: 10,
			Time:    time.Now().UTC().Truncate(time.Microsecond),
			Device:  "devA",
			Kind:    journal.KindPut,
			Path:    "docs/b.md",
			Blob:    sha1,
			Size:    2,
			User:    "alice@x.io",
		}
		c1, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "devA", Ops: []journal.Op{clientOp}})
		if err != nil || len(c1.Committed) != 1 || c1.Skipped != 0 {
			t.Fatalf("client push 1 failed: res=%+v err=%v", c1, err)
		}
		c2, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "devA", Ops: []journal.Op{clientOp}})
		if err != nil || len(c2.Committed) != 0 || c2.Skipped != 1 {
			t.Fatalf("idempotent replay expected Skipped=1, got res=%+v err=%v", c2, err)
		}
		tampered := clientOp
		tampered.Blob = sha2
		_, err = ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "devA", Ops: []journal.Op{tampered}})
		if !errors.Is(err, errRedefinesOp) {
			t.Fatalf("expected errRedefinesOp, got %v", err)
		}

		// 6. Concurrent CommitOps across 16 goroutines serialize cleanly.
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for i := range 16 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				_, err := ops.CommitOps(ctx, CommitOpsRequest{
					Project:     proj,
					StampDevice: hubID,
					Ops: []journal.Op{{
						Kind: journal.KindPut,
						Path: fmt.Sprintf("conc/%02d.md", idx),
						Blob: testSHA(fmt.Sprintf("conc-%d", idx)),
						Size: 10,
						User: "alice@x.io",
					}},
				})
				if err != nil {
					errs <- err
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent commit failed: %v", err)
		}
		seq, _, err := ops.ProjectState(ctx, proj)
		if err != nil || seq != 20 { // 4 previous + 16 concurrent
			t.Fatalf("expected seq=20, got seq=%d err=%v", seq, err)
		}
	})
}

func TestOpStoreBackfillPullHistoryAndArchive(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		be, err := remote.Open(ctx, "file://"+t.TempDir())
		if err != nil {
			t.Fatalf("open local backend: %v", err)
		}
		proj := uniqueProject("bf")
		t0 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
		shaA := testSHA("hello world")
		shaB := testSHA("hello world v2")
		shaEmptied := testSHA("emptied source")
		shaEmpty := testSHA("")

		devAOps := []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Device: "devA", DeviceName: "Mac", User: "alice@x.io", Kind: journal.KindPut, Path: "old.md", Blob: shaA, Size: 11},
			{Seq: 2, Lamport: 2, Time: t0.Add(2 * time.Second), Device: "devA", DeviceName: "Mac", User: "alice@x.io", Kind: journal.KindDelete, Path: "old.md"},
			{Seq: 3, Lamport: 3, Time: t0.Add(3 * time.Second), Device: "devA", DeviceName: "Mac", User: "alice@x.io", Kind: journal.KindPut, Path: "new.md", Blob: shaA, Size: 11},
			{Seq: 4, Lamport: 4, Time: t0.Add(5 * time.Second), Device: "devA", DeviceName: "Mac", User: "alice@x.io", Kind: journal.KindPut, Path: "new.md", Blob: shaB, Size: 14, Session: "sess-1"},
			{Seq: 5, Lamport: 5, Time: t0.Add(6 * time.Second), Device: "devA", DeviceName: "Mac", User: "alice@x.io", Kind: journal.KindPut, Path: "secret/hidden.md", Blob: shaB, Size: 14},
			{Seq: 6, Lamport: 6, Time: t0.Add(7 * time.Second), Device: "devA", DeviceName: "Mac", User: "alice@x.io", Kind: journal.KindPut, Path: "emptied.md", Blob: shaEmptied, Size: 14},
			{Seq: 7, Lamport: 7, Time: t0.Add(8 * time.Second), Device: "devA", DeviceName: "Mac", User: "alice@x.io", Kind: journal.KindPut, Path: "emptied.md", Blob: shaEmpty, Size: 0},
		}
		rawA, err := journal.Marshal(devAOps)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.Put(ctx, "journal/devA.jsonl", bytes.NewReader(rawA), int64(len(rawA))); err != nil {
			t.Fatal(err)
		}

		stats, err := ops.BackfillFromBackend(ctx, proj, be)
		if err != nil {
			t.Fatalf("BackfillFromBackend: %v", err)
		}
		if stats.Journals != 1 || stats.Ops != 7 || stats.Files != 3 {
			t.Fatalf("unexpected backfill stats: %+v", stats)
		}
		// EnsureBackfilled is idempotent no-op afterwards.
		if err := ops.EnsureBackfilled(ctx, proj, be); err != nil {
			t.Fatalf("EnsureBackfilled repeat: %v", err)
		}
		stats2, err := ops.BackfillFromBackend(ctx, proj, be)
		if err != nil || stats2.Ops != 0 {
			t.Fatalf("second BackfillFromBackend should be no-op, got %+v err=%v", stats2, err)
		}

		// LiveFiles check.
		live, err := ops.LiveFiles(ctx, proj)
		if err != nil || len(live) != 3 || live["new.md"].Blob != shaB {
			t.Fatalf("LiveFiles mismatch: len=%d new=%+v err=%v", len(live), live["new.md"], err)
		}

		// ChainSegments tracks move from old.md -> new.md.
		segs, err := ops.ChainSegments(ctx, proj, "new.md")
		if err != nil || len(segs) != 2 {
			t.Fatalf("expected 2 segments across rename old.md->new.md, got %+v err=%v", segs, err)
		}

		// QueryHistory across rename chain + cursor pagination.
		h1, err := ops.QueryHistory(ctx, proj, "new.md", "", 2, histFilter{}, journal.Op{}, false, pathFilter{}, nil, nil)
		if err != nil || len(h1.Entries) != 2 || h1.NextCursor == "" {
			t.Fatalf("QueryHistory page 1 mismatch: %+v err=%v", h1, err)
		}
		curOp, derr := decodeCursor(h1.NextCursor)
		if derr != nil {
			t.Fatalf("invalid cursor %q: %v", h1.NextCursor, derr)
		}
		h2, err := ops.QueryHistory(ctx, proj, "new.md", "", 10, histFilter{}, curOp, true, pathFilter{}, nil, nil)
		if err != nil || len(h2.Entries) != 1 || h2.NextCursor != "" {
			t.Fatalf("QueryHistory page 2 mismatch (expected remaining 1 rename hop): %+v err=%v", h2, err)
		}

		// pathFilter hiding secret/ prevents VisibleSHA leak and skips hidden ops in PullOps while advancing NextSeq.
		hiddenFilter := pathFilter{
			project: Project{
				ID:      proj,
				Folders: []FolderRule{{Prefix: "secret/", Perms: map[string]string{"alice@x.io": PermNone}}},
			},
			email: "alice@x.io",
			base:  PermWrite,
			on:    true,
		}
		if vis, err := ops.VisibleSHA(ctx, proj, shaA, hiddenFilter); err != nil || !vis {
			t.Fatalf("VisibleSHA shaA should be true, got %v err=%v", vis, err)
		}
		if vis, err := ops.VisibleSHA(ctx, proj, testSHA("never"), hiddenFilter); err != nil || vis {
			t.Fatalf("VisibleSHA unknown should be false, got %v err=%v", vis, err)
		}
		pull1, err := ops.PullOps(ctx, proj, 0, 4, hiddenFilter)
		if err != nil || !pull1.HasMore || pull1.NextSeq != 4 || len(pull1.Ops) != 4 {
			t.Fatalf("PullOps page 1 mismatch: %+v err=%v", pull1, err)
		}
		pull2, err := ops.PullOps(ctx, proj, pull1.NextSeq, 10, hiddenFilter)
		if err != nil || pull2.HasMore || pull2.NextSeq != 7 || len(pull2.Ops) != 2 {
			t.Fatalf("PullOps page 2 should skip secret/hidden.md (seq 5) & advance NextSeq=7: %+v err=%v", pull2, err)
		}

		// HistoryEmptied detects emptied.md across visible paths.
		emptied, err := ops.HistoryEmptied(ctx, proj, hiddenFilter)
		if err != nil || len(emptied) != 1 || emptied[0] != "emptied.md" {
			t.Fatalf("HistoryEmptied mismatch: %+v err=%v", emptied, err)
		}

		// Legacy backfilled ops are already durable in journal/*.jsonl, so EnsureBackfilled advances
		// the archive watermark past seq 7 without re-archiving them.
		nArch0, err := ops.ArchiveBatch(ctx, proj, be, 100)
		if err != nil || nArch0 != 0 {
			t.Fatalf("ArchiveBatch immediately after backfill should be 0, got %d err=%v", nArch0, err)
		}

		// New ops committed via CommitOps are archived into immutable gzipped JSONL objects.
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: Identity{ID: "hub-bf", Name: "Hub", Author: "alice@x.io"},
			Ops: []journal.Op{{
				Kind: journal.KindPut, Path: "new.md", Blob: shaB, Size: 14, Mode: 0o644,
			}},
		}); err != nil {
			t.Fatalf("CommitOps post-backfill: %v", err)
		}
		nArch, err := ops.ArchiveBatch(ctx, proj, be, 100)
		if err != nil || nArch != 1 {
			t.Fatalf("ArchiveBatch mismatch: n=%d err=%v", nArch, err)
		}
		nArch2, err := ops.ArchiveBatch(ctx, proj, be, 100)
		if err != nil || nArch2 != 0 {
			t.Fatalf("ArchiveBatch second run should be 0, got %d err=%v", nArch2, err)
		}
		rc, err := be.Get(ctx, "archive/ops/000000000008-000000000008.jsonl.gz")
		if err != nil {
			t.Fatalf("open archive object: %v", err)
		}
		gz, err := gzip.NewReader(rc)
		if err != nil {
			rc.Close()
			t.Fatalf("gzip reader: %v", err)
		}
		archRaw, err := io.ReadAll(gz)
		gz.Close()
		rc.Close()
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		archOps, err := journal.Parse(archRaw)
		if err != nil || len(archOps) != 1 || archOps[0].Path != "new.md" {
			t.Fatalf("archive parse mismatch: ops=%+v err=%v", archOps, err)
		}
	})
}

func TestOpStoreDirtyDataPassNonBlocking(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("dirty")
		hubID := Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"}

		_, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Ops: []journal.Op{
				{Kind: journal.KindPut, Path: "a.md", Blob: testSHA("a1"), Size: 2},
				{Kind: journal.KindPut, Path: "b.json", Blob: testSHA("b1"), Size: 2},
				{Kind: journal.KindPut, Path: "c.txt", Blob: testSHA("c1"), Size: 2}, // non-data ignored
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		concurrentDone := make(chan error, 1)
		n, err := ops.RunDirtyDataPass(ctx, proj, 10, func(txPaths []string) ([]string, error) {
			if len(txPaths) != 2 {
				return nil, fmt.Errorf("expected 2 dirty paths (a.md, b.json), got %v", txPaths)
			}
			// Concurrent CommitOps MUST complete immediately while fn is running (no write tx held!).
			go func() {
				_, cerr := ops.CommitOps(ctx, CommitOpsRequest{
					Project:     proj,
					StampDevice: hubID,
					Ops: []journal.Op{
						{Kind: journal.KindPut, Path: "a.md", Blob: testSHA("a2"), Size: 2},
						{Kind: journal.KindPut, Path: "d.md", Blob: testSHA("d1"), Size: 2},
					},
				})
				concurrentDone <- cerr
			}()
			select {
			case cerr := <-concurrentDone:
				if cerr != nil {
					return nil, fmt.Errorf("concurrent commit inside RunDirtyDataPass failed: %w", cerr)
				}
			case <-time.After(3 * time.Second):
				return nil, fmt.Errorf("concurrent CommitOps blocked by RunDirtyDataPass")
			}
			return txPaths, nil
		})
		if err != nil || n != 2 {
			t.Fatalf("RunDirtyDataPass failed: n=%d err=%v", n, err)
		}

		// b.json should be drained; a.md (gen bumped concurrently) and d.md must remain dirty!
		var rem []string
		n2, err := ops.RunDirtyDataPass(ctx, proj, 10, func(txPaths []string) ([]string, error) {
			rem = append([]string(nil), txPaths...)
			return txPaths, nil
		})
		if err != nil || n2 != 2 {
			t.Fatalf("second RunDirtyDataPass failed: n=%d err=%v", n2, err)
		}
		if len(rem) != 2 || rem[0] != "a.md" || rem[1] != "d.md" {
			t.Fatalf("expected remaining dirty [a.md d.md], got %v", rem)
		}
	})
}

func TestOpStoreUnicodePrefixTombstoneAndRawPath(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("utf8tomb")
		hubID := Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"}
		baseT := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

		rawPath := "bad-\xff-name.md"
		rawSHA := testSHA("raw1")
		_, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Ops: []journal.Op{
				{Kind: journal.KindPut, Path: "한글폴더/메모.md", Blob: testSHA("kr1"), Size: 5, Time: baseT},
				{Kind: journal.KindPut, Path: "gone.md", Blob: testSHA("g1"), Size: 4, Time: baseT.Add(time.Second)},
				{Kind: journal.KindDelete, Path: "gone.md", Time: baseT.Add(2 * time.Second)},
				{Kind: journal.KindPut, Path: rawPath, Blob: rawSHA, Size: 3, Time: baseT.Add(3 * time.Second)},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// (a) Multi-byte UTF-8 folder prefix in QueryHistory and HistorySummary.
		loc := time.UTC
		hq, err := ops.QueryHistory(ctx, proj, "", "한글폴더", 20, histFilter{}, journal.Op{}, false, pathFilter{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(hq.Entries) != 1 || hq.Entries[0].Path != "한글폴더/메모.md" {
			t.Fatalf("QueryHistory multibyte prefix mismatch: %+v", hq.Entries)
		}
		stampTime, perr := time.Parse("2006-01-02T15:04:05Z", hq.Entries[0].Time)
		if perr != nil {
			t.Fatalf("parse stamped time %q: %v", hq.Entries[0].Time, perr)
		}
		sum, err := ops.HistorySummary(ctx, proj, "한글폴더", histFilter{}, true, time.Time{}, 7, stampTime.Year(), stampTime.Month(), stampTime.Day(), loc, pathFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if sum.Total != 1 {
			t.Fatalf("HistorySummary multibyte prefix Total=%d, want 1", sum.Total)
		}

		// (c) Non-UTF-8 op.Path roundtrip via PullOps, QueryHistory, and VisibleSHA.
		pullRes, err := ops.PullOps(ctx, proj, 0, 50, pathFilter{})
		if err != nil {
			t.Fatal(err)
		}
		var gotRaw bool
		for _, po := range pullRes.Ops {
			if po.Path == rawPath && po.Blob == rawSHA {
				gotRaw = true
			}
		}
		if !gotRaw {
			t.Fatalf("PullOps did not preserve raw non-UTF-8 path %q: %+v", rawPath, pullRes.Ops)
		}
		hqRaw, err := ops.QueryHistory(ctx, proj, rawPath, "", 10, histFilter{}, journal.Op{}, false, pathFilter{}, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(hqRaw.Entries) != 1 ||
			hqRaw.Entries[0].Path != journal.LossyUTF8(rawPath) ||
			hqRaw.Entries[0].PathRaw != journal.EncodePathRaw(rawPath) ||
			journal.ResolvePathRaw(hqRaw.Entries[0].Path, hqRaw.Entries[0].PathRaw) != rawPath {
			t.Fatalf("QueryHistory raw path mismatch: %+v", hqRaw.Entries)
		}
		visOK, err := ops.VisibleSHA(ctx, proj, rawSHA, pathFilter{})
		if err != nil || !visOK {
			t.Fatalf("VisibleSHA raw path got (%v, %v), want (true, nil)", visOK, err)
		}
		hiddenRawFilter := pathFilter{
			project: Project{
				ID:      proj,
				Folders: []FolderRule{{Prefix: "bad-", Perms: map[string]string{"alice@x.io": PermNone}}},
			},
			email: "alice@x.io",
			base:  PermWrite,
			on:    true,
		}
		if visHidden, err := ops.VisibleSHA(ctx, proj, rawSHA, hiddenRawFilter); err != nil || visHidden {
			t.Fatalf("VisibleSHA hidden raw path should be false, got (%v, %v)", visHidden, err)
		}

		// CAS precondition (checkBaseTx) must use sqlPathKey so non-UTF-8 paths succeed with matching base and return staleWriteError on mismatch.
		var staleErr *staleWriteError
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Ops:         []journal.Op{{Kind: journal.KindPut, Path: rawPath, Blob: testSHA("raw-wrong"), Size: 5, Time: baseT.Add(4 * time.Second)}},
			Base:        &commitBase{path: rawPath, sha: testSHA("other-sha"), blob: testSHA("raw-wrong")},
		}); !errors.As(err, &staleErr) || staleErr.head != rawSHA {
			t.Fatalf("expected staleWriteError(head=%s) on non-UTF-8 CAS mismatch, got err=%v stale=%+v", rawSHA, err, staleErr)
		}
		rawSHA2 := testSHA("raw2")
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: hubID,
			Ops:         []journal.Op{{Kind: journal.KindPut, Path: rawPath, Blob: rawSHA2, Size: 6, Time: baseT.Add(5 * time.Second)}},
			Base:        &commitBase{path: rawPath, sha: rawSHA, blob: rawSHA2},
		}); err != nil {
			t.Fatalf("CAS update on non-UTF-8 path failed: %v", err)
		}
		if vis2, err := ops.VisibleSHA(ctx, proj, rawSHA2, pathFilter{}); err != nil || !vis2 {
			t.Fatalf("VisibleSHA after non-UTF-8 CAS update got (%v, %v), want (true, nil)", vis2, err)
		}

		// (b) Deleted-tombstone project_files metadata parity between CommitOps and EnsureBackfilled.
		liveFi, liveDel, liveOK, liveWin, err := ops.FileRecord(ctx, proj, "gone.md")
		if err != nil || !liveOK || !liveDel {
			t.Fatalf("FileRecord live deleted mismatch: del=%v ok=%v err=%v", liveDel, liveOK, err)
		}

		// Re-backfill the committed ops into a fresh OpStore using file backend.
		be, err := remote.Open(ctx, "file://"+t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		jBytes, err := journal.Marshal(pullRes.Ops)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.Put(ctx, "journal/"+hubID.ID+".jsonl", bytes.NewReader(jBytes), int64(len(jBytes))); err != nil {
			t.Fatal(err)
		}
		freshDSN := "file:" + filepath.Join(t.TempDir(), "fresh.db")
		freshOps, err := OpenOpStore("sqlite", freshDSN)
		if err != nil {
			t.Fatal(err)
		}
		defer freshOps.Close()
		bfProj := uniqueProject("bf-tomb")
		if err := freshOps.EnsureBackfilled(ctx, bfProj, be); err != nil {
			t.Fatal(err)
		}
		bfFi, bfDel, bfOK, bfWin, err := freshOps.FileRecord(ctx, bfProj, "gone.md")
		if err != nil || !bfOK || !bfDel {
			t.Fatalf("FileRecord backfill deleted mismatch: del=%v ok=%v err=%v", bfDel, bfOK, err)
		}
		if !bytes.Equal(liveWin, bfWin) || liveFi.Device != bfFi.Device || liveFi.DeviceID != bfFi.DeviceID ||
			liveFi.Seq != bfFi.Seq || liveFi.Lamport != bfFi.Lamport || liveFi.User != bfFi.User {
			t.Fatalf("tombstone parity mismatch: live=%+v bf=%+v", liveFi, bfFi)
		}
	})
}

func TestOpStoreBatchedBackfillSingleflightSetMaxConnsAndFailClosedGuard(t *testing.T) {
	ctx := context.Background()
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ops.SetMaxConns(2, 2)

		be, err := remote.Open(ctx, "file://"+t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const totalOps = 1250
		baseT := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
		var rawOps []journal.Op
		for i := 1; i <= totalOps; i++ {
			p := fmt.Sprintf("batch/dir-%02d/file-%04d.json", i%10, i)
			rawOps = append(rawOps, journal.Op{
				Seq:     int64(i),
				Lamport: int64(i),
				Time:    baseT.Add(time.Duration(i) * time.Millisecond),
				Device:  "dev-batch",
				User:    "alice@x.io",
				Kind:    journal.KindPut,
				Path:    p,
				Blob:    testSHA(p),
				Size:    12,
			})
		}
		jBytes, err := journal.Marshal(rawOps)
		if err != nil {
			t.Fatal(err)
		}
		if err := be.Put(ctx, "journal/dev-batch.jsonl", bytes.NewReader(jBytes), int64(len(jBytes))); err != nil {
			t.Fatal(err)
		}

		proj := uniqueProject("bf-batch-" + driver)
		var wg sync.WaitGroup
		var okCount atomic.Int32
		for g := 0; g < 6; g++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				c := ctx
				var cancel context.CancelFunc
				if id%2 == 0 {
					c, cancel = context.WithCancel(ctx)
					cancel() // simulate caller HTTP client disconnect
				}
				if err := ops.EnsureBackfilled(c, proj, be); err == nil {
					okCount.Add(1)
				}
			}(g)
		}
		wg.Wait()
		if err := ops.EnsureBackfilled(ctx, proj, be); err != nil {
			t.Fatalf("final EnsureBackfilled: %v", err)
		}
		if got := okCount.Load(); got == 0 {
			t.Fatalf("expected non-canceled callers to succeed, got okCount=0")
		}
		live, err := ops.LiveFiles(ctx, proj)
		if err != nil || len(live) != totalOps {
			t.Fatalf("LiveFiles after batched backfill = %d (%v), want %d", len(live), err, totalOps)
		}
		jobs, err := ops.ListJournals(ctx, proj)
		if err != nil || len(jobs) != 1 || jobs[0].Key != "journal/dev-batch.jsonl" || jobs[0].Size != int64(len(jBytes)) {
			t.Fatalf("ListJournals mismatch: jobs=%+v len(jBytes)=%d err=%v", jobs, len(jBytes), err)
		}
	})

	if dsn := os.Getenv("BDRIVE_TEST_POSTGRES"); dsn != "" {
		dx, err := OpenDataIndex("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer dx.Close()
		meta, err := OpenSQLStore("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer meta.Close()
		projDB, err := NewProjectDB(meta.Projects())
		if err != nil {
			t.Fatal(err)
		}
		be, err := remote.Open(ctx, "file://"+t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		srv := &Server{
			Root:     be,
			Projects: projDB,
			Data:     dx,
		}
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			srv.Handler()
		}()
		if !panicked {
			t.Fatalf("expected Handler() with Postgres DataIndex and nil Ops to fail closed")
		}
	}
}

func TestOpStorePrefixRangeFilteringAndExplain(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	ctx := context.Background()
	proj := uniqueProject("pfxrange")
	now := time.Now().UTC().Truncate(time.Second)

	commit := []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: "d1", Kind: journal.KindPut, Path: "dir/a.md", Blob: testSHA("1"), Size: 1},
		{Seq: 2, Lamport: 2, Time: now, Device: "d1", Kind: journal.KindPut, Path: "dir/sub/b.md", Blob: testSHA("2"), Size: 1},
		{Seq: 3, Lamport: 3, Time: now, Device: "d1", Kind: journal.KindPut, Path: "dir/한글.md", Blob: testSHA("3"), Size: 1},
		{Seq: 4, Lamport: 4, Time: now, Device: "d1", Kind: journal.KindPut, Path: "dir-2/a.md", Blob: testSHA("4"), Size: 1},
		{Seq: 5, Lamport: 5, Time: now, Device: "d1", Kind: journal.KindPut, Path: "dir0/a.md", Blob: testSHA("5"), Size: 1},
		{Seq: 6, Lamport: 6, Time: now, Device: "d1", Kind: journal.KindPut, Path: "dir.md", Blob: testSHA("6"), Size: 1},
		{Seq: 7, Lamport: 7, Time: now, Device: "d1", Kind: journal.KindPut, Path: "di/a.md", Blob: testSHA("7"), Size: 1},
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d1", Ops: commit}); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}

	hq, err := ops.QueryHistory(ctx, proj, "", "dir", 50, histFilter{}, journal.Op{}, false, pathFilter{}, nil, nil)
	if err != nil {
		t.Fatalf("QueryHistory: %v", err)
	}
	got := map[string]bool{}
	for _, e := range hq.Entries {
		got[e.Path] = true
	}
	for _, want := range []string{"dir/a.md", "dir/sub/b.md", "dir/한글.md"} {
		if !got[want] {
			t.Fatalf("missing expected prefix path %q in %+v", want, hq.Entries)
		}
	}
	if len(got) != 3 {
		t.Fatalf("unexpected paths returned for prefix 'dir': %+v", hq.Entries)
	}

	sum, err := ops.HistorySummary(ctx, proj, "dir", histFilter{}, true, time.Time{}, 7, now.Year(), now.Month(), now.Day(), time.UTC, pathFilter{})
	if err != nil {
		t.Fatalf("HistorySummary: %v", err)
	}
	if sum.Total != 3 {
		t.Fatalf("HistorySummary total = %d, want 3", sum.Total)
	}

	// Verify SQLite chooses idx_jops_path_win/idx_jops_path range scan over project+path.
	lo, hi, ok := slashPrefixRange("dir")
	if !ok {
		t.Fatal("slashPrefixRange returned false")
	}
	rows, err := ops.r.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT path FROM journal_ops WHERE project = ? AND path >= ? AND path < ? ORDER BY op_unix DESC, op_nsec DESC, win DESC`, proj, lo, hi)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var plans []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, detail)
	}
	joined := strings.Join(plans, "\n")
	if !strings.Contains(joined, "idx_jops_path") {
		t.Fatalf("expected idx_jops_path range scan in EXPLAIN QUERY PLAN, got:\n%s", joined)
	}
}

func TestOpStoreProjectSeqMaxLamportBackfillAndMonotonicity(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-ops.db")
	ops, err := OpenOpStore("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	proj := uniqueProject("maxlam")
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: proj, JournalDev: "devA",
		Ops: []journal.Op{
			{Seq: 1, Lamport: 42, Time: now, Device: "devA", Kind: journal.KindPut, Path: "a.md", Blob: testSHA("a"), Size: 1},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate pre-migration project_seq table lacking the max_lamport column.
	if _, err := ops.w.Exec(`DROP TABLE project_seq`); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.w.Exec(`CREATE TABLE project_seq (project TEXT PRIMARY KEY, seq BIGINT NOT NULL DEFAULT 0, rev BIGINT NOT NULL DEFAULT 0, backfilled INTEGER NOT NULL DEFAULT 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := ops.w.Exec(`INSERT INTO project_seq (project, seq, rev, backfilled) VALUES (?, 1, 1, 1)`, proj); err != nil {
		t.Fatal(err)
	}
	_ = ops.Close()

	// Reopening runs migrate(), adds max_lamport, and backfills existing MAX(lamport) == 42.
	ops2, err := OpenOpStore("sqlite", dbPath)
	if err != nil {
		t.Fatalf("reopen migrate: %v", err)
	}
	defer ops2.Close()

	var maxLam int64
	if err := ops2.r.QueryRow(`SELECT max_lamport FROM project_seq WHERE project = ?`, proj).Scan(&maxLam); err != nil {
		t.Fatalf("select max_lamport: %v", err)
	}
	if maxLam != 42 {
		t.Fatalf("backfilled max_lamport = %d, want 42", maxLam)
	}

	// Next hub-stamped op must stamp 43, not 1.
	hubOp := []journal.Op{{Kind: journal.KindPut, Path: "b.md", Blob: testSHA("b"), Size: 1}}
	if _, err := ops2.CommitOps(ctx, CommitOpsRequest{
		Project: proj, StampDevice: Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"}, Ops: hubOp,
	}); err != nil {
		t.Fatalf("CommitOps hub: %v", err)
	}
	pull1, err := ops2.PullOps(ctx, proj, 1, 10, pathFilter{})
	if err != nil || len(pull1.Ops) != 1 || pull1.Ops[0].Lamport != 43 {
		t.Fatalf("hub op after migration backfill = %+v (err=%v), want Lamport 43", pull1.Ops, err)
	}

	// High-lamport device push advances max_lamport so subsequent hub write stamps 5001.
	if _, err := ops2.CommitOps(ctx, CommitOpsRequest{
		Project: proj, JournalDev: "devB",
		Ops: []journal.Op{{Seq: 1, Lamport: 5000, Time: now, Device: "devB", Kind: journal.KindPut, Path: "c.md", Blob: testSHA("c"), Size: 1}},
	}); err != nil {
		t.Fatalf("CommitOps high device lamport: %v", err)
	}
	hubOp2 := []journal.Op{{Kind: journal.KindPut, Path: "d.md", Blob: testSHA("d"), Size: 1}}
	if _, err := ops2.CommitOps(ctx, CommitOpsRequest{
		Project: proj, StampDevice: Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"}, Ops: hubOp2,
	}); err != nil {
		t.Fatalf("CommitOps hub2: %v", err)
	}
	pull2, err := ops2.PullOps(ctx, proj, 3, 10, pathFilter{})
	if err != nil || len(pull2.Ops) != 1 || pull2.Ops[0].Lamport != 5001 {
		t.Fatalf("hub op after device push 5000 = %+v (err=%v), want Lamport 5001", pull2.Ops, err)
	}

	// BackfillFromBackend also updates project_seq.max_lamport.
	beDir := t.TempDir()
	be, err := remote.Open(ctx, "file://"+beDir)
	if err != nil {
		t.Fatal(err)
	}
	var jBuf bytes.Buffer
	line, _ := marshalOpLine(journal.Op{Seq: 1, Lamport: 7777, Time: now, Device: "legacy1", Kind: journal.KindPut, Path: "e.md", Blob: testSHA("e"), Size: 1})
	jBuf.Write(line)
	if err := be.Put(ctx, "journal/legacy1.jsonl", bytes.NewReader(jBuf.Bytes()), int64(jBuf.Len())); err != nil {
		t.Fatal(err)
	}
	bfProj := uniqueProject("bfmaxlam")
	if _, err := ops2.BackfillFromBackend(ctx, bfProj, be); err != nil {
		t.Fatalf("BackfillFromBackend: %v", err)
	}
	var bfMaxLam int64
	if err := ops2.r.QueryRow(`SELECT max_lamport FROM project_seq WHERE project = ?`, bfProj).Scan(&bfMaxLam); err != nil {
		t.Fatalf("select backfilled max_lamport: %v", err)
	}
	if bfMaxLam != 7777 {
		t.Fatalf("backfilled project_seq.max_lamport = %d, want 7777", bfMaxLam)
	}
}

func TestOpStoreMaxLamportTriggerMixedRevisionWrites(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("mixlam")
		now := time.Now().UTC().Truncate(time.Millisecond)

		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj,
			StampDevice: Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"},
			Ops:     []journal.Op{{Kind: journal.KindPut, Path: "a.md", Blob: testSHA("a"), Size: 1}},
		}); err != nil {
			t.Fatalf("initial hub commit: %v", err)
		}

		// Simulate an older revision instance during rolling deployment: inserts into journal_ops
		// and updates project_seq without updating max_lamport.
		tx, err := ops.w.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		const oldRevisionLamport = int64(9000)
		if _, err := tx.ExecContext(ctx, ops.q(`INSERT INTO journal_ops (
			project, server_seq, journal_dev, device, dev_seq, lamport, op_time, op_unix, op_nsec,
			kind, path, blob, size, mode, win
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
			proj, 2, "old-dev", "old-dev", 1, oldRevisionLamport, now.Format(time.RFC3339Nano),
			now.Unix(), int32(now.Nanosecond()), journal.KindPut, "a.md", testSHA("old-rev"), 3, 0o644,
			[]byte{0, 0, 0, 1},
		); err != nil {
			t.Fatalf("old-revision insert journal_ops: %v", err)
		}
		if _, err := tx.ExecContext(ctx, ops.q(`UPDATE project_seq SET seq = 2, rev = 2 WHERE project = ?`), proj); err != nil {
			t.Fatalf("old-revision update project_seq: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("old-revision commit: %v", err)
		}

		var gotMax int64
		if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT max_lamport FROM project_seq WHERE project = ?`), proj).Scan(&gotMax); err != nil {
			t.Fatal(err)
		}
		if gotMax != oldRevisionLamport {
			t.Fatalf("after old-revision insert, max_lamport = %d, want %d", gotMax, oldRevisionLamport)
		}

		// Next hub-stamped write on the new revision must stamp 9001, beating oldRevisionLamport.
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"},
			Ops:         []journal.Op{{Kind: journal.KindPut, Path: "b.md", Blob: testSHA("b"), Size: 1}},
		}); err != nil {
			t.Fatalf("subsequent hub commit: %v", err)
		}
		pulled, err := ops.PullOps(ctx, proj, 2, 10, pathFilter{})
		if err != nil || len(pulled.Ops) != 1 || pulled.Ops[0].Lamport != oldRevisionLamport+1 {
			t.Fatalf("hub op after old-revision write = %+v (err=%v), want Lamport %d", pulled.Ops, err, oldRevisionLamport+1)
		}
	})
}

func TestOpStoreMigrateWithConcurrentLowLamportOldRevisionWrite(t *testing.T) {
	run := func(t *testing.T, driver, dsn string) {
		t.Helper()
		ops, err := OpenOpStore(driver, dsn)
		if err != nil {
			t.Fatalf("initial OpenOpStore(%s): %v", driver, err)
		}
		ctx := context.Background()
		proj := uniqueProject("migmix")
		now := time.Now().UTC().Truncate(time.Millisecond)
		const historicalLamport = int64(500)
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj, JournalDev: "hist-dev",
			Ops: []journal.Op{{
				Seq: 1, Lamport: historicalLamport, Time: now, Device: "hist-dev",
				Kind: journal.KindPut, Path: "hist.md", Blob: testSHA("hist"), Size: 4,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		// Reset project row and trigger/column to simulate a pre-migration DB with existing max_lamport=500.
		if driver == "pgx" {
			if _, err := ops.w.Exec(`DROP TRIGGER IF EXISTS trg_jops_max_lamport ON journal_ops`); err != nil {
				t.Fatal(err)
			}
			if _, err := ops.w.Exec(`UPDATE project_seq SET max_lamport = -1 WHERE project = $1`, proj); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := ops.w.Exec(`DROP TRIGGER IF EXISTS trg_jops_max_lamport`); err != nil {
				t.Fatal(err)
			}
			if _, err := ops.w.Exec(`UPDATE project_seq SET max_lamport = -1 WHERE project = ?`, proj); err != nil {
				t.Fatal(err)
			}
		}

		// Hammer the project with low-lamport old-revision style writes while another instance runs OpenOpStore/migrate().
		var wg sync.WaitGroup
		errs := make(chan error, 12)
		startGate := make(chan struct{})
		for i := 0; i < 6; i++ {
			devSeq := int64(i + 1)
			srvSeq := int64(i + 2)
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				tx, err := ops.w.BeginTx(ctx, nil)
				if err != nil {
					errs <- err
					return
				}
				defer tx.Rollback()
				if driver == "pgx" {
					var curSeq int64
					if err := tx.QueryRowContext(ctx, `SELECT seq FROM project_seq WHERE project = $1 FOR UPDATE`, proj).Scan(&curSeq); err != nil {
						errs <- err
						return
					}
				}
				if _, err := tx.ExecContext(ctx, ops.q(`INSERT INTO journal_ops (
					project, server_seq, journal_dev, device, dev_seq, lamport, op_time, op_unix, op_nsec,
					kind, path, blob, size, mode, win
				) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
					proj, srvSeq, "legacy-low", "legacy-low", devSeq, devSeq+1, now.Format(time.RFC3339Nano),
					now.Unix(), int32(now.Nanosecond()), journal.KindPut, fmt.Sprintf("low-%d.md", devSeq),
					testSHA(fmt.Sprintf("low-%d", devSeq)), 3, 0o644, []byte{0, 0, 0, byte(devSeq)},
				); err != nil {
					errs <- err
					return
				}
				if _, err := tx.ExecContext(ctx, ops.q(`UPDATE project_seq SET seq = CASE WHEN seq < ? THEN ? ELSE seq END, rev = rev + 1 WHERE project = ?`), srvSeq, srvSeq, proj); err != nil {
					errs <- err
					return
				}
				errs <- tx.Commit()
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate
			ops2, err := OpenOpStore(driver, dsn)
			if err == nil {
				_ = ops2.Close()
			}
			errs <- err
		}()
		close(startGate)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent migrate/old-write error: %v", err)
			}
		}
		_ = ops.Close()

		ops3, err := OpenOpStore(driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer ops3.Close()
		var maxLam int64
		if err := ops3.r.QueryRowContext(ctx, ops3.q(`SELECT max_lamport FROM project_seq WHERE project = ?`), proj).Scan(&maxLam); err != nil {
			t.Fatal(err)
		}
		if maxLam != historicalLamport {
			t.Fatalf("max_lamport after concurrent low-lamport migration = %d, want %d", maxLam, historicalLamport)
		}
		res, err := ops3.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			StampDevice: Identity{ID: "hub01", Name: "Hub", Author: "alice@x.io"},
			Ops:         []journal.Op{{Kind: journal.KindPut, Path: "post-mig.md", Blob: testSHA("post"), Size: 4}},
		})
		if err != nil {
			t.Fatalf("hub commit after migration: %v", err)
		}
		pulled, err := ops3.PullOps(ctx, proj, res.Seq-1, 5, pathFilter{})
		if err != nil || len(pulled.Ops) != 1 || pulled.Ops[0].Lamport != historicalLamport+1 {
			t.Fatalf("hub op after migration = %+v (err=%v), want Lamport %d", pulled.Ops, err, historicalLamport+1)
		}
	}

	t.Run("sqlite", func(t *testing.T) {
		run(t, "sqlite", filepath.Join(t.TempDir(), "ops.db"))
	})
	if dsn := os.Getenv("BDRIVE_TEST_POSTGRES"); dsn != "" {
		t.Run("postgres", func(t *testing.T) {
			run(t, "pgx", dsn)
		})
	}
}

func TestOpStoreFollowFilesBatchParity(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("follow")
		t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC) // exact second ("Z", no fractional digits)
		bLive := testSHA("live-body")
		bMoved := testSHA("moved-body")
		bRecreated := testSHA("recreated-body")
		bDeleted := testSHA("deleted-body")

		commit := []journal.Op{
			// 1. Plain untouched live file.
			{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "plain.md", Blob: bLive, Size: 9},
			// 2. Two-hop move a.md -> b.md -> c.md at t0+0.5s and t0+10s.
			{Seq: 2, Lamport: 2, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: bMoved, Size: 10},
			{Seq: 3, Lamport: 3, Time: t0.Add(500 * time.Millisecond), Device: "d1", Kind: journal.KindDelete, Path: "a.md"},
			{Seq: 4, Lamport: 4, Time: t0.Add(600 * time.Millisecond), Device: "d1", Kind: journal.KindPut, Path: "b.md", Blob: bMoved, Size: 10},
			{Seq: 5, Lamport: 5, Time: t0.Add(10 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "b.md"},
			{Seq: 6, Lamport: 6, Time: t0.Add(11 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "c.md", Blob: bMoved, Size: 10},
			// 3. Deleted then recreated at same path: comment at t0 must see Missing=true (tombstone stops follow).
			{Seq: 7, Lamport: 7, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "recreated.md", Blob: bDeleted, Size: 12},
			{Seq: 8, Lamport: 8, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "recreated.md"},
			{Seq: 9, Lamport: 9, Time: t0.Add(5 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "recreated.md", Blob: bRecreated, Size: 14},
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj, JournalDev: "d1", Ops: commit,
		}); err != nil {
			t.Fatalf("CommitOps: %v", err)
		}

		// Verify 100% parity against in-memory followFile(MoveIndex, LiveFiles, ...).
		files, err := ops.LiveFiles(ctx, proj)
		if err != nil {
			t.Fatal(err)
		}
		moves, err := ops.MoveIndex(ctx, proj)
		if err != nil {
			t.Fatal(err)
		}

		reqs := []FollowFileReq{
			{Path: "plain.md", Since: t0},
			{Path: "a.md", Since: t0},
			{Path: "b.md", Since: t0.Add(time.Second)},
			{Path: "recreated.md", Since: t0},
			{Path: "missing.md", Since: t0},
		}
		got, err := ops.FollowFilesBatch(ctx, proj, reqs)
		if err != nil {
			t.Fatalf("FollowFilesBatch: %v", err)
		}
		if len(got) != len(reqs) {
			t.Fatalf("len(got)=%d, want %d", len(got), len(reqs))
		}
		for i, req := range reqs {
			wantLast, wantChain, wantLive := followFile(moves, files, req.Path, req.Since)
			wantBlob := ""
			if wantLive {
				wantBlob = files[wantLast].Blob
			}
			if got[i].Last != wantLast || got[i].Live != wantLive || got[i].Blob != wantBlob || len(got[i].Chain) != len(wantChain) {
				t.Fatalf("req[%d] %+v: got=%+v, want last=%q chain=%v live=%v blob=%q",
					i, req, got[i], wantLast, wantChain, wantLive, wantBlob)
			}
			for j := range wantChain {
				if got[i].Chain[j] != wantChain[j] {
					t.Fatalf("req[%d] chain[%d]=%q, want %q", i, j, got[i].Chain[j], wantChain[j])
				}
			}
		}
	})
}

func TestOpStoreMoveIndexCTEAndEditedDeleteTombstone(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("mcte")
		t0 := time.Date(2026, 7, 1, 10, 0, 0, 0, time.UTC)
		b1, b2, b3 := testSHA("v1"), testSHA("v2"), testSHA("v3")

		// Edited before deletion -> C half has b1, D half has b2, and recreating uses b3:
		// CTE returns 1 D row and 0 C rows (len(creates)==0); MoveIndex must still emit tombstone.
		commit := []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "doc.md", Blob: b1, Size: 2},
			{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "doc.md", Blob: b2, Size: 2},
			{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "doc.md"},
			{Seq: 4, Lamport: 4, Time: t0.Add(3 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "doc.md", Blob: b3, Size: 2},
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d1", Ops: commit}); err != nil {
			t.Fatal(err)
		}
		mi, err := ops.MoveIndex(ctx, proj)
		if err != nil {
			t.Fatal(err)
		}
		evs := mi["doc.md"]
		if len(evs) != 1 || evs[0].To != "" || !evs[0].At.Equal(t0.Add(2*time.Second)) {
			t.Fatalf("MoveIndex for edited+deleted file = %+v, want 1 empty-To tombstone event", evs)
		}

		if driver == "sqlite" {
			rows, err := ops.r.QueryContext(ctx, `EXPLAIN QUERY PLAN WITH del_keys AS (
				SELECT DISTINCT dev, blob FROM project_move_halves WHERE project = ? AND half_kind = 'D'
			)
			SELECT m.half_kind, m.path, m.blob, m.dev, m.op_time
			FROM del_keys d
			JOIN project_move_halves m ON m.project = ? AND m.blob = d.blob AND m.dev = d.dev`, proj, proj)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var plans []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				plans = append(plans, detail)
			}
			joined := strings.Join(plans, "\n")
			if !strings.Contains(joined, "idx_mhalves_blob_cover") {
				t.Fatalf("expected idx_mhalves_blob_cover covering index scan in EXPLAIN QUERY PLAN, got:\n%s", joined)
			}
		}
	})
}

func TestOpStoreLoadSnapshotDelta(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("delta")
		t0 := time.Date(2026, 7, 2, 10, 0, 0, 0, time.UTC)
		bA1, bA2, bB := testSHA("a1"), testSHA("a2"), testSHA("b")

		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj, JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: bA1, Size: 2},
				{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "b.md", Blob: bB, Size: 1},
			},
		}); err != nil {
			t.Fatal(err)
		}

		// 1. Cold load -> FullLoad = true.
		d1, err := ops.LoadSnapshotDelta(ctx, proj, 0, 0, nil, nil, nil)
		if err != nil || !d1.FullLoad || len(d1.Files) != 2 {
			t.Fatalf("cold LoadSnapshotDelta = %+v err=%v", d1, err)
		}

		// 2. Unchanged -> Unchanged = true, reuses Files map.
		dSame, err := ops.LoadSnapshotDelta(ctx, proj, d1.Seq, d1.Rev, d1.Files, d1.Moves, d1.Cov)
		if err != nil || !dSame.Unchanged {
			t.Fatalf("unchanged LoadSnapshotDelta = %+v err=%v", dSame, err)
		}

		// 3. Forward overwrite of existing regular file: incremental, does NOT mutate d1.Files.
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj, JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: bA2, Size: 3},
			},
		}); err != nil {
			t.Fatal(err)
		}
		d2, err := ops.LoadSnapshotDelta(ctx, proj, d1.Seq, d1.Rev, d1.Files, d1.Moves, d1.Cov)
		if err != nil || d2.FullLoad || d2.Unchanged {
			t.Fatalf("overwrite LoadSnapshotDelta = %+v err=%v", d2, err)
		}
		if d1.Files["a.md"].Blob != bA1 {
			t.Fatalf("LoadSnapshotDelta mutated prevFiles in place! prev=%s", d1.Files["a.md"].Blob)
		}
		if d2.Files["a.md"].Blob != bA2 || d2.Files["b.md"].Blob != bB {
			t.Fatalf("updated d2.Files mismatch: %+v", d2.Files)
		}

		// 4. Delete moves trigger MoveIndex recomputation and remove file from newFiles.
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj, JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 4, Lamport: 4, Time: t0.Add(3 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "b.md"},
			},
		}); err != nil {
			t.Fatal(err)
		}
		d3, err := ops.LoadSnapshotDelta(ctx, proj, d2.Seq, d2.Rev, d2.Files, d2.Moves, d2.Cov)
		if err != nil || d3.FullLoad {
			t.Fatalf("delete LoadSnapshotDelta = %+v err=%v", d3, err)
		}
		if _, exists := d3.Files["b.md"]; exists {
			t.Fatalf("deleted b.md still present in d3.Files")
		}
		if len(d3.Moves["b.md"]) != 1 {
			t.Fatalf("expected b.md move/delete event in d3.Moves, got %+v", d3.Moves)
		}

		// 5. Regressed seq falls back cleanly to FullLoad.
		dReg, err := ops.LoadSnapshotDelta(ctx, proj, d3.Seq+10, d3.Rev, d3.Files, d3.Moves, d3.Cov)
		if err != nil || !dReg.FullLoad || len(dReg.Files) != 1 {
			t.Fatalf("regressed LoadSnapshotDelta = %+v err=%v", dReg, err)
		}
	})
}

func TestOpStorePostgresMigrateConcurrency(t *testing.T) {
	dsn := os.Getenv("BDRIVE_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("BDRIVE_TEST_POSTGRES is unset")
	}
	seedOps, err := OpenOpStore("pgx", dsn)
	if err != nil {
		t.Fatalf("seed OpenOpStore: %v", err)
	}
	ctx := context.Background()
	proj := fmt.Sprintf("proj-pg-mig-%d", time.Now().UnixNano())
	t0 := time.Now().UTC()
	var batch []journal.Op
	for i := 1; i <= 200; i++ {
		batch = append(batch, journal.Op{
			Seq: int64(i), Lamport: int64(i), Time: t0.Add(time.Duration(i) * time.Millisecond),
			Device: "d1", Kind: journal.KindPut, Path: fmt.Sprintf("folder/file-%03d.md", i),
			Blob: testSHA(fmt.Sprintf("body-%d", i)), Size: 10,
		})
	}
	if _, err := seedOps.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d1", Ops: batch}); err != nil {
		_ = seedOps.Close()
		t.Fatalf("seed CommitOps: %v", err)
	}
	if _, err := seedOps.w.ExecContext(ctx, `DROP INDEX IF EXISTS idx_pfiles_live_fold`); err != nil {
		_ = seedOps.Close()
		t.Fatalf("drop fold index: %v", err)
	}

	const openers = 12
	const writers = 4
	start := make(chan struct{})
	errs := make(chan error, openers+writers)
	var wg sync.WaitGroup
	for i := 0; i < openers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ops, err := OpenOpStore("pgx", dsn)
			if err == nil {
				_ = ops.Close()
			}
			errs <- err
		}()
	}
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			dev := fmt.Sprintf("writer-%d", id)
			for j := 1; j <= 5; j++ {
				if _, cerr := seedOps.CommitOps(ctx, CommitOpsRequest{
					Project:    proj,
					JournalDev: dev,
					Ops: []journal.Op{{
						Seq: int64(j), Lamport: int64(200 + id*10 + j), Time: time.Now().UTC(),
						Device: dev, Kind: journal.KindPut, Path: fmt.Sprintf("concurrent/w%d-%d.md", id, j),
						Blob: testSHA(fmt.Sprintf("w%d-%d", id, j)), Size: 12,
					}},
				}); cerr != nil {
					errs <- cerr
					return
				}
			}
			errs <- nil
		}(w)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			_ = seedOps.Close()
			t.Fatalf("concurrent Postgres OpenOpStore / CommitOps failed: %v", err)
		}
	}
	// Ensure one final OpenOpStore leaves idx_pfiles_live_fold present and valid even
	// when concurrent non-blocking OpenOpStore callers returned while build was in flight.
	finalOps, err := OpenOpStore("pgx", dsn)
	if err != nil {
		_ = seedOps.Close()
		t.Fatalf("final OpenOpStore: %v", err)
	}
	defer finalOps.Close()
	defer seedOps.Close()
	var valid bool
	if err := finalOps.r.QueryRowContext(ctx, `SELECT i.indisvalid
		FROM pg_index i
		JOIN pg_class c ON c.oid = i.indexrelid
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = current_schema() AND c.relname = 'idx_pfiles_live_fold'`).Scan(&valid); err != nil {
		t.Fatalf("query idx_pfiles_live_fold indisvalid: %v", err)
	}
	if !valid {
		t.Fatal("expected idx_pfiles_live_fold indisvalid=true after concurrent migrations")
	}
}

func TestOpStoreFollowFilesBatchSnapshotIsolation(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("follow-snap")
		blobA := testSHA("secret-content")
		blobB := testSHA("recreated-public")
		t0 := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)

		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "public/doc.md", Blob: blobA, Size: 10},
			},
		}); err != nil {
			t.Fatal(err)
		}

		// Concurrently move public/doc.md (blobA) -> secret/doc.md and recreate public/doc.md (blobB)
		// after hop-0 delete scan has started, before the live project_files lookup runs.
		hookRan := false
		resSnap, err := ops.followFilesBatch(ctx, proj, []FollowFileReq{{Path: "public/doc.md", Since: t0}}, func() {
			hookRan = true
			if _, cerr := ops.CommitOps(ctx, CommitOpsRequest{
				Project:    proj,
				JournalDev: "d1",
				Ops: []journal.Op{
					{Seq: 2, Lamport: 2, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "public/doc.md"},
					{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "secret/doc.md", Blob: blobA, Size: 10},
					{Seq: 4, Lamport: 4, Time: t0.Add(3 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "public/doc.md", Blob: blobB, Size: 12},
				},
			}); cerr != nil {
				t.Fatalf("concurrent CommitOps: %v", cerr)
			}
		})
		if err != nil {
			t.Fatalf("followFilesBatch: %v", err)
		}
		if !hookRan || len(resSnap) != 1 {
			t.Fatalf("unexpected follow result: hookRan=%v res=%+v", hookRan, resSnap)
		}
		// Must observe the pre-move snapshot consistently (never mix pre-move chain ["public/doc.md"] with post-move blobB).
		if resSnap[0].Blob == blobB && len(resSnap[0].Chain) == 1 {
			t.Fatalf("snapshot isolation violated: pre-move chain paired with recreated blobB: %+v", resSnap[0])
		}
		if resSnap[0].Last != "public/doc.md" || !resSnap[0].Live || resSnap[0].Blob != blobA {
			t.Fatalf("expected consistent pre-move snapshot (blobA), got %+v", resSnap[0])
		}

		// Subsequent FollowFilesBatch sees the committed move chain including secret/doc.md.
		resPost, err := ops.FollowFilesBatch(ctx, proj, []FollowFileReq{{Path: "public/doc.md", Since: t0}})
		if err != nil {
			t.Fatal(err)
		}
		if resPost[0].Last != "secret/doc.md" || !resPost[0].Live || resPost[0].Blob != blobA ||
			len(resPost[0].Chain) != 2 || resPost[0].Chain[1] != "secret/doc.md" {
			t.Fatalf("expected post-move chain to secret/doc.md, got %+v", resPost[0])
		}
	})
}

func TestOpStoreYDocHeadsAndHasBlob(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		ctx := context.Background()
		proj := uniqueProject("ydoc-heads")
		path := "notes/sub.md"

		if _, _, found, err := ops.GetYDocHead(ctx, proj, path); err != nil || found {
			t.Fatalf("initial GetYDocHead = (found=%v, err=%v), want false/nil", found, err)
		}

		// Monotonic insert & advance.
		ok, err := ops.UpsertYDocHeadMonotonic(ctx, proj, path, "sha1", "0001")
		if err != nil || !ok {
			t.Fatalf("UpsertYDocHeadMonotonic initial = (%v, %v)", ok, err)
		}
		// Stale win must be rejected.
		ok, err = ops.UpsertYDocHeadMonotonic(ctx, proj, path, "sha0", "0000")
		if err != nil || ok {
			t.Fatalf("stale UpsertYDocHeadMonotonic = (%v, %v), want false/nil", ok, err)
		}
		// Equal win + different sha must be rejected.
		ok, err = ops.UpsertYDocHeadMonotonic(ctx, proj, path, "sha-other", "0001")
		if err != nil || ok {
			t.Fatalf("equal-win UpsertYDocHeadMonotonic = (%v, %v), want false/nil", ok, err)
		}
		// Higher win advances.
		ok, err = ops.UpsertYDocHeadMonotonic(ctx, proj, path, "sha2", "0002")
		if err != nil || !ok {
			t.Fatalf("advance UpsertYDocHeadMonotonic = (%v, %v)", ok, err)
		}
		// Advance to A@0003, then verify delayed A@0001 cannot regress fence to 0001
		// and allow a stale B@0002 to overwrite A@0003.
		ok, err = ops.UpsertYDocHeadMonotonic(ctx, proj, path, "sha1", "0003")
		if err != nil || !ok {
			t.Fatalf("re-advance to sha1@0003 = (%v, %v)", ok, err)
		}
		if regressed, rerr := ops.UpsertYDocHeadMonotonic(ctx, proj, path, "sha1", "0001"); rerr != nil || regressed {
			t.Fatalf("delayed same-sha downgrade UpsertYDocHeadMonotonic(sha1@0001) = (%v, %v), want false/nil", regressed, rerr)
		}
		if overwrote, oerr := ops.UpsertYDocHeadMonotonic(ctx, proj, path, "sha2", "0002"); oerr != nil || overwrote {
			t.Fatalf("delayed sha2@0002 after delayed sha1@0001 = (%v, %v), want false/nil", overwrote, oerr)
		}
		sha, win, found, err := ops.GetYDocHead(ctx, proj, path)
		if err != nil || !found || sha != "sha1" || win != "0003" {
			t.Fatalf("GetYDocHead = (%q, %q, %v, %v), want (sha1, 0003, true, nil)", sha, win, found, err)
		}

		// Empty-win CAS path.
		ins, err := ops.InsertYDocHeadIfAbsent(ctx, proj, "cas.md", "c1", "")
		if err != nil || !ins {
			t.Fatalf("InsertYDocHeadIfAbsent = (%v, %v)", ins, err)
		}
		swappedBad, err := ops.CompareAndSwapYDocHead(ctx, proj, "cas.md", "wrong", "", "c2", "")
		if err != nil || swappedBad {
			t.Fatalf("wrong expected CAS = (%v, %v), want false/nil", swappedBad, err)
		}
		swappedOK, err := ops.CompareAndSwapYDocHead(ctx, proj, "cas.md", "c1", "", "c2", "")
		if err != nil || !swappedOK {
			t.Fatalf("valid CAS = (%v, %v), want true/nil", swappedOK, err)
		}

		// Fill empty win for same sha via UpsertYDocHeadMonotonic.
		ok, err = ops.UpsertYDocHeadMonotonic(ctx, proj, "cas.md", "c2", "0005")
		if err != nil || !ok {
			t.Fatalf("fill empty win for same sha = (%v, %v)", ok, err)
		}

		// HasBlob checks journal_ops via idx_jops_blob.
		blobH := testSHA("blob-present")
		if has, err := ops.HasBlob(ctx, proj, blobH); err != nil || has {
			t.Fatalf("HasBlob before commit = (%v, %v)", has, err)
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{{
				Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: "d1",
				Kind: journal.KindPut, Path: path, Blob: blobH, Size: 5,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		if has, err := ops.HasBlob(ctx, proj, blobH); err != nil || !has {
			t.Fatalf("HasBlob after commit = (%v, %v), want true/nil", has, err)
		}
	})
}

func TestOpStorePathFoldAndTargetedQueries(t *testing.T) {
	// Verify Go pathFold matches Unicode SimpleFold equivalence classes and NOT PG LOWER().
	if pathFold("K") != pathFold("k") || pathFold("K") != pathFold("\u212a") {
		t.Fatalf("pathFold Kelvin equivalence mismatch: %q %q %q", pathFold("K"), pathFold("k"), pathFold("\u212a"))
	}
	if pathFold("S") != pathFold("s") || pathFold("S") != pathFold("\u017f") {
		t.Fatalf("pathFold long-s equivalence mismatch: %q %q %q", pathFold("S"), pathFold("s"), pathFold("\u017f"))
	}
	if pathFold("ß") == pathFold("ss") {
		t.Fatalf("pathFold should not fold ß to ss (Go strings.EqualFold keeps them distinct)")
	}
	if pathFold("Cafe\u0301.md") != pathFold("Café.md") {
		t.Fatalf("pathFold NFC normalization mismatch: %q vs %q", pathFold("Cafe\u0301.md"), pathFold("Café.md"))
	}

	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := fmt.Sprintf("proj-b2-%s-%d", driver, time.Now().UnixNano())
		baseT := time.Now().UTC().Add(-time.Hour)

		seedOps := []journal.Op{
			{Seq: 1, Lamport: 1, Time: baseT, Device: "d1", Kind: journal.KindPut, Path: "Docs/Plan.md", Blob: testSHA("plan"), Size: 10},
			{Seq: 2, Lamport: 2, Time: baseT.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "Docs/Café.md", Blob: testSHA("cafe"), Size: 12},
			{Seq: 3, Lamport: 3, Time: baseT.Add(2 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "Docs/kelvin.md", Blob: testSHA("kelvin"), Size: 8},
			{Seq: 4, Lamport: 4, Time: baseT.Add(3 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "Docs/ß.md", Blob: testSHA("eszett"), Size: 6},
			{Seq: 5, Lamport: 5, Time: baseT.Add(4 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "sub/a/b/deep.md", Blob: testSHA("deep"), Size: 4},
			{Seq: 6, Lamport: 6, Time: baseT.Add(5 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "sub/top.md", Blob: testSHA("top"), Size: 3},
			{Seq: 7, Lamport: 7, Time: baseT.Add(6 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "zdir/inside.md", Blob: testSHA("inside"), Size: 6},
			{Seq: 8, Lamport: 8, Time: baseT.Add(7 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "secret/hidden.md", Blob: testSHA("hidden"), Size: 6},
			{Seq: 9, Lamport: 9, Time: baseT.Add(8 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "Docs/old-share.md"},
			{Seq: 10, Lamport: 10, Time: baseT.Add(8*time.Second + 100*time.Millisecond), Device: "d1", Kind: journal.KindPut, Path: "Docs/moved-share.md", Blob: testSHA("share"), Size: 42},
		}
		// Seed Docs/old-share.md first so the move leaves it live at Docs/moved-share.md.
		shareSeed := journal.Op{Seq: 1, Lamport: 1, Time: baseT.Add(-time.Minute), Device: "d0", Kind: journal.KindPut, Path: "Docs/old-share.md", Blob: testSHA("share"), Size: 42}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d0", Ops: []journal.Op{shareSeed}}); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d1", Ops: seedOps}); err != nil {
			t.Fatal(err)
		}

		// Simulate pre-B.2 legacy rows with empty path_fold to exercise lazy chunked backfill.
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_files SET path_fold = '' WHERE project = ? AND path IN (?, ?)`),
			proj, "Docs/Plan.md", "Docs/kelvin.md"); err != nil {
			t.Fatalf("clear path_fold: %v", err)
		}

		cases := []struct {
			probe string
			want  string
		}{
			{"Docs/Plan.md", ""},
			{"docs/plan.md", "Docs/Plan.md"},
			{"Docs/PLAN.MD", "Docs/Plan.md"},
			{"Docs/Cafe\u0301.md", "Docs/Café.md"},
			{"Docs/\u212aelvin.md", "Docs/kelvin.md"},
			{"Docs/SS.md", ""},
		}
		for _, tc := range cases {
			got, err := ops.FindLiveTwin(ctx, proj, tc.probe)
			if err != nil {
				t.Fatalf("FindLiveTwin(%q): %v", tc.probe, err)
			}
			if got != tc.want {
				t.Fatalf("FindLiveTwin(%q) = %q, want %q", tc.probe, got, tc.want)
			}
		}

		// Folder visibility filter hiding secret/.
		vis := pathFilter{
			project: Project{
				ID: proj,
				Folders: []FolderRule{{
					Prefix:  "secret/",
					Default: PermNone,
				}},
			},
			email: "reader@example.com",
			base:  PermRead,
			on:    true,
		}

		if first, fi, ok, err := ops.FirstLiveFileUnder(ctx, proj, "secret/", vis); err != nil || ok || first != "" || fi.Blob != "" {
			t.Fatalf("FirstLiveFileUnder(secret/) = (%q, %v, %v), want empty/false", first, ok, err)
		}
		if first, fi, ok, err := ops.FirstLiveFileUnder(ctx, proj, "sub/", vis); err != nil || !ok || first != "sub/a/b/deep.md" || fi.Size != 4 {
			t.Fatalf("FirstLiveFileUnder(sub/) = (%q, size=%d, %v, %v)", first, fi.Size, ok, err)
		}

		// FollowFileResult.File for shares.
		fres, err := ops.FollowFilesBatch(ctx, proj, []FollowFileReq{{Path: "Docs/old-share.md", Since: baseT.Add(-2 * time.Minute)}})
		if err != nil || len(fres) != 1 || !fres[0].Live || fres[0].Last != "Docs/moved-share.md" || fres[0].File.Blob != testSHA("share") || fres[0].File.Size != 42 {
			t.Fatalf("FollowFilesBatch = %+v, err=%v", fres, err)
		}

		// LiveFilesBatch & HasLivePrefix respect visibility.
		batch, err := ops.LiveFilesBatch(ctx, proj, []string{"Docs/Plan.md", "secret/hidden.md", "missing.md"}, vis)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) != 1 || batch["Docs/Plan.md"].Size != 10 {
			t.Fatalf("LiveFilesBatch = %+v", batch)
		}
		if hasSec, err := ops.HasLivePrefix(ctx, proj, "secret/", vis); err != nil || hasSec {
			t.Fatalf("HasLivePrefix(secret/) = (%v, %v), want false", hasSec, err)
		}
		if hasSub, err := ops.HasLivePrefix(ctx, proj, "sub/", vis); err != nil || !hasSub {
			t.Fatalf("HasLivePrefix(sub/) = (%v, %v), want true", hasSub, err)
		}

		// ListLiveDir skip-scan across depth=1 and depth=2.
		dirs, entries, trunc, err := ops.ListLiveDir(ctx, proj, "", 1, 100, vis)
		if err != nil {
			t.Fatal(err)
		}
		if trunc || len(entries) != 0 || strings.Join(dirs, ",") != "Docs/,sub/,zdir/" {
			t.Fatalf("ListLiveDir(root, depth=1) = dirs=%v entries=%v trunc=%v", dirs, entries, trunc)
		}
		dirs2, entries2, _, err := ops.ListLiveDir(ctx, proj, "sub/", 1, 100, vis)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Join(dirs2, ",") != "a/" || len(entries2) != 1 || entries2[0].Name != "top.md" {
			t.Fatalf("ListLiveDir(sub/, depth=1) = dirs=%v entries=%+v", dirs2, entries2)
		}

		// MaxEntries truncation still discovers later subdirs (zdir/).
		dirsT, entriesT, truncT, err := ops.ListLiveDir(ctx, proj, "", 1, 1, vis)
		if err != nil {
			t.Fatal(err)
		}
		if truncT || len(entriesT) != 0 || strings.Join(dirsT, ",") != "Docs/,sub/,zdir/" {
			t.Fatalf("ListLiveDir(root, max=1) = dirs=%v entries=%v trunc=%v", dirsT, entriesT, truncT)
		}

		// ScanLiveFilesKeyset respects visibility and stops early.
		var seen []string
		if err := ops.ScanLiveFilesKeyset(ctx, proj, "", vis, func(path string, fi FileInfo) (bool, error) {
			seen = append(seen, path)
			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, p := range seen {
			if strings.HasPrefix(p, "secret/") {
				t.Fatalf("ScanLiveFilesKeyset leaked hidden path %q", p)
			}
		}
	})
}

func TestOpStoreNonUTF8PrefixQueries(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := fmt.Sprintf("proj-nonutf8-%s-%d", driver, time.Now().UnixNano())
		baseT := time.Now().UTC().Add(-time.Hour)

		opsIn := []journal.Op{
			{Seq: 1, Lamport: 1, Time: baseT, Device: "d1", Kind: journal.KindPut, Path: "docs/a.md", Blob: testSHA("a"), Size: 1},
			{Seq: 2, Lamport: 2, Time: baseT.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "docs/\xff.txt", Blob: testSHA("raw1"), Size: 2},
			{Seq: 3, Lamport: 3, Time: baseT.Add(2 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "docs/sub\xfe/leaf.md", Blob: testSHA("rawsub"), Size: 3},
			{Seq: 4, Lamport: 4, Time: baseT.Add(3 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "docs/z.md", Blob: testSHA("z"), Size: 4},
			{Seq: 5, Lamport: 5, Time: baseT.Add(4 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "onlyraw/\xff.txt", Blob: testSHA("onlyraw"), Size: 5},
			{Seq: 6, Lamport: 6, Time: baseT.Add(5 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "secret/\xff.txt", Blob: testSHA("secraw"), Size: 6},
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d1", Ops: opsIn}); err != nil {
			t.Fatal(err)
		}

		vis := pathFilter{
			project: Project{
				ID:      proj,
				Folders: []FolderRule{{Prefix: "secret/", Default: PermNone}},
			},
			email: "reader@example.com",
			base:  PermRead,
			on:    true,
		}

		if has, err := ops.HasLivePrefix(ctx, proj, "onlyraw/", vis); err != nil || !has {
			t.Fatalf("HasLivePrefix(onlyraw/) = (%v, %v), want true", has, err)
		}
		if has, err := ops.HasLivePrefix(ctx, proj, "secret/", vis); err != nil || has {
			t.Fatalf("HasLivePrefix(secret/) = (%v, %v), want false", has, err)
		}

		if first, _, ok, err := ops.FirstLiveFileUnder(ctx, proj, "onlyraw/", vis); err != nil || !ok || first != "onlyraw/\xff.txt" {
			t.Fatalf("FirstLiveFileUnder(onlyraw/) = (%q, %v, %v)", first, ok, err)
		}

		paths, err := ops.ListLivePathsPrefix(ctx, proj, "docs/", vis)
		if err != nil {
			t.Fatal(err)
		}
		wantDocs := []string{"docs/a.md", "docs/sub\xfe/leaf.md", "docs/z.md", "docs/\xff.txt"}
		if strings.Join(paths, "|") != strings.Join(wantDocs, "|") {
			t.Fatalf("ListLivePathsPrefix(docs/) = %q, want %q", paths, wantDocs)
		}

		dirs, entries, _, err := ops.ListLiveDir(ctx, proj, "docs/", 1, 100, vis)
		if err != nil {
			t.Fatal(err)
		}
		if len(dirs) != 1 || dirs[0] != "sub\xfe/" {
			t.Fatalf("ListLiveDir(docs/) dirs = %q, want [sub\\xfe/]", dirs)
		}
		if len(entries) != 3 || entries[0].Name != "a.md" || entries[1].Name != "z.md" || entries[2].Name != "\xff.txt" {
			t.Fatalf("ListLiveDir(docs/) entries = %+v", entries)
		}

		times, err := ops.ListLivePathTimesPrefix(ctx, proj, "docs", vis)
		if err != nil {
			t.Fatal(err)
		}
		if len(times) != 4 || times[3].Path != "docs/\xff.txt" {
			t.Fatalf("ListLivePathTimesPrefix(docs) = %+v", times)
		}

		var scanned []string
		if err := ops.ScanLiveFilesKeyset(ctx, proj, "docs", vis, func(path string, _ FileInfo) (bool, error) {
			scanned = append(scanned, path)
			return false, nil
		}); err != nil {
			t.Fatal(err)
		}
		if strings.Join(scanned, "|") != strings.Join(wantDocs, "|") {
			t.Fatalf("ScanLiveFilesKeyset(docs) = %q, want %q", scanned, wantDocs)
		}
	})
}

func TestOpStore_HistorySummaryPushdownMatchesGoScan(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := fmt.Sprintf("proj-hsum-%s-%d", driver, time.Now().UnixNano())
		locNY, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		locSeoul, err := time.LoadLocation("Asia/Seoul")
		if err != nil {
			t.Fatal(err)
		}

		// Anchor around US DST fall-back / spring-forward + regular UTC/Seoul days + future op.
		opsBatch := []journal.Op{
			// Outside 7-day window (older, counted only under all=1).
			{Seq: 1, Lamport: 1, Time: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC), Device: "dev-a", Kind: journal.KindPut, Path: "docs/old.md", Blob: testSHA("old"), Size: 3, Mode: 0o644, User: "alice@x.io"},
			// Inside DST transition week (2026-03-08 07:30Z = 03:30 EDT; 06:30Z = 01:30 EST).
			{Seq: 2, Lamport: 2, Time: time.Date(2026, 3, 8, 4, 30, 0, 123000000, time.UTC), Device: "dev-a", Kind: journal.KindPut, Path: "docs/a.md", Blob: testSHA("a1"), Size: 2, Mode: 0o644, User: "alice@x.io", Session: "sess-1"},
			{Seq: 3, Lamport: 3, Time: time.Date(2026, 3, 8, 8, 15, 0, 0, time.UTC), Device: "dev-b", Kind: journal.KindPut, Path: "notes/sub/b.md", Blob: testSHA("b1"), Size: 2, Mode: 0o644, User: "bob@x.io"},
			{Seq: 4, Lamport: 4, Time: time.Date(2026, 3, 10, 23, 59, 59, 500000000, locNY), Device: "dev-b", Kind: journal.KindDelete, Path: "notes/sub/b.md", User: "bob@x.io", Session: "sess-2"},
			{Seq: 5, Lamport: 5, Time: time.Date(2026, 3, 11, 0, 0, 0, 0, locSeoul), Device: "dev-c", Kind: journal.KindPut, Path: "docs/c.md", Blob: testSHA("c1"), Size: 2, Mode: 0o644, User: "alice@x.io"},
			// Future op past window end (must be excluded even under allTime=true).
			{Seq: 6, Lamport: 6, Time: time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC), Device: "dev-a", Kind: journal.KindPut, Path: "docs/future.md", Blob: testSHA("fut"), Size: 3, Mode: 0o644, User: "alice@x.io"},
		}
		for _, dev := range []string{"dev-a", "dev-b", "dev-c"} {
			var sub []journal.Op
			for _, op := range opsBatch {
				if op.Device == dev {
					op.Seq = int64(len(sub) + 1)
					sub = append(sub, op)
				}
			}
			if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: dev, MarkBackfil: true, Ops: sub}); err != nil {
				t.Fatalf("CommitOps %s: %v", dev, err)
			}
		}

		// Force the existing Go scan path via a pathFilter rule that hides an unused folder,
		// so every test op remains readable and pushdown vs Go-scan output must be 100% identical.
		forceGoVis := pathFilter{
			project: Project{ID: proj, Folders: []FolderRule{{Prefix: "__never_exists__/", Default: PermNone}}},
			email:   "alice@x.io",
			base:    PermRead,
			on:      true,
		}
		y, m, d := 2026, time.March, 12
		cases := []struct {
			name    string
			prefix  string
			f       histFilter
			allTime bool
			days    int
			loc     *time.Location
		}{
			{"utc_all", "", histFilter{}, true, 7, time.UTC},
			{"utc_7d", "", histFilter{}, false, 7, time.UTC},
			{"ny_dst_all", "", histFilter{}, true, 7, locNY},
			{"seoul_prefix_docs", "docs", histFilter{}, true, 7, locSeoul},
			{"actor_agent", "", histFilter{actor: "agent"}, true, 7, locNY},
			{"actor_human_dev", "", histFilter{actor: "human", device: "dev-a"}, true, 7, time.UTC},
			{"user_bob_since_until", "", histFilter{user: "bob@x.io", since: time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC), until: time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC)}, false, 6, time.UTC},
			{"zero_days_all", "", histFilter{}, true, 0, time.UTC},
		}
		checkCases := func(phase string) {
			for _, tc := range cases {
				start := time.Date(y, m, d-tc.days+1, 0, 0, 0, 0, tc.loc)
				gotPush, err := ops.HistorySummary(ctx, proj, tc.prefix, tc.f, tc.allTime, start, tc.days, y, m, d, tc.loc, pathFilter{})
				if err != nil {
					t.Fatalf("%s/%s pushdown: %v", phase, tc.name, err)
				}
				gotGo, err := ops.HistorySummary(ctx, proj, tc.prefix, tc.f, tc.allTime, start, tc.days, y, m, d, tc.loc, forceGoVis)
				if err != nil {
					t.Fatalf("%s/%s go scan: %v", phase, tc.name, err)
				}
				if fmt.Sprintf("%+v", gotPush) != fmt.Sprintf("%+v", gotGo) {
					t.Fatalf("%s/%s mismatch:\npush=%+v\ngo  =%+v", phase, tc.name, gotPush, gotGo)
				}
			}
		}
		checkCases("incremental")

		// Simulate pre-existing project before rollup migration (history_buckets_seq = -1),
		// verify lazy rebuild restores exact rollup results cleanly.
		if _, err := ops.w.ExecContext(ctx, ops.q(`DELETE FROM project_history_buckets WHERE project = ?`), proj); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_seq SET history_buckets_seq = -1 WHERE project = ?`), proj); err != nil {
			t.Fatal(err)
		}
		checkCases("lazy_rebuild")

		// Simulate partial lag (mixed-version vN pod committed extra ops without updating rollup).
		var maxSSeq int64
		if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT seq FROM project_seq WHERE project = ?`), proj).Scan(&maxSSeq); err != nil {
			t.Fatal(err)
		}
		extra := journal.Op{
			Seq: 99, Lamport: 999, Time: time.Date(2026, 3, 9, 12, 5, 0, 0, time.UTC),
			Device: "d-old", User: "old@x.io", UserName: "Old", Author: "old@x.io",
			Session: "sess-old", Kind: journal.KindPut, Path: "oldpod.md", Blob: testSHA("oldpod"), Size: 6, Mode: 0o644,
		}
		epUTF8, epRaw := encodeOpPath(extra.Path)
		if _, err := ops.w.ExecContext(ctx, ops.q(`INSERT INTO journal_ops (
			project, server_seq, journal_dev, device, dev_seq, lamport, op_time, op_unix, op_nsec,
			kind, path, blob, base, size, mode, link, user_email, user_name, author,
			note, session, device_name, mtime, path_raw, win, hist_kind, hist_prev, end_offset, prefix_sha
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`),
			proj, maxSSeq+1, "d-old", extra.Device, extra.Seq, extra.Lamport,
			extra.Time.Format(time.RFC3339Nano), extra.Time.Unix(), int32(extra.Time.Nanosecond()),
			extra.Kind, epUTF8, extra.Blob, "", extra.Size, int64(extra.Mode), "",
			extra.User, extra.UserName, extra.Author, "", extra.Session, "", "", epRaw,
			winKey(extra), int(histKindAdd), "", int64(0), "",
		); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_seq SET seq = ?, history_buckets_seq = ? WHERE project = ?`), maxSSeq+1, maxSSeq, proj); err != nil {
			t.Fatal(err)
		}
		checkCases("watermark_catchup")
	})
}

func TestOpStore_HistoryEmptiedMoveChainAndDeletedRecreate(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := fmt.Sprintf("proj-empty-%s-%d", driver, time.Now().UnixNano())
		t0 := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
		emptySHA := testSHA("")
		nonEmptySHA := testSHA("content")
		hiddenSHA := testSHA("secret content")

		// Build scenarios:
		// 1. always-empty.md: created empty -> NOT emptied
		// 2. emptied-direct.md: non-empty -> emptied -> EMPTIED
		// 3. moved-old.md (non-empty) -> moved-new.md -> emptied at moved-new.md -> EMPTIED (at moved-new.md)
		// 4. del-recreate.md: non-empty -> deleted -> recreated empty -> NOT emptied
		// 5. secret/orig.md (hidden, non-empty) -> public-after-secret.md (emptied):
		//    owner sees it as emptied; restricted reader must NOT see hidden origin so NOT emptied.
		batch := []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "always-empty.md", Blob: emptySHA, Size: 0, Mode: 0o644},
			{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "emptied-direct.md", Blob: nonEmptySHA, Size: 7, Mode: 0o644},
			{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "emptied-direct.md", Blob: emptySHA, Size: 0, Mode: 0o644},

			{Seq: 4, Lamport: 4, Time: t0.Add(3 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "moved-old.md", Blob: nonEmptySHA, Size: 7, Mode: 0o644},
			{Seq: 5, Lamport: 5, Time: t0.Add(4 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "moved-old.md"},
			{Seq: 6, Lamport: 6, Time: t0.Add(4 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "moved-new.md", Blob: nonEmptySHA, Size: 7, Mode: 0o644},
			{Seq: 7, Lamport: 7, Time: t0.Add(5 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "moved-new.md", Blob: emptySHA, Size: 0, Mode: 0o644},

			{Seq: 8, Lamport: 8, Time: t0.Add(6 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "del-recreate.md", Blob: nonEmptySHA, Size: 7, Mode: 0o644},
			{Seq: 9, Lamport: 9, Time: t0.Add(7 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "del-recreate.md"},
			{Seq: 10, Lamport: 10, Time: t0.Add(8 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "del-recreate.md", Blob: emptySHA, Size: 0, Mode: 0o644},

			{Seq: 11, Lamport: 11, Time: t0.Add(9 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "secret/orig.md", Blob: hiddenSHA, Size: 14, Mode: 0o644},
			{Seq: 12, Lamport: 12, Time: t0.Add(10 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "secret/orig.md"},
			{Seq: 13, Lamport: 13, Time: t0.Add(10 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "public-after-secret.md", Blob: hiddenSHA, Size: 14, Mode: 0o644},
			{Seq: 14, Lamport: 14, Time: t0.Add(11 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "public-after-secret.md", Blob: emptySHA, Size: 0, Mode: 0o644},
			{Seq: 15, Lamport: 15, Time: t0.Add(12 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "secret/emptied.md", Blob: hiddenSHA, Size: 14, Mode: 0o644},
			{Seq: 16, Lamport: 16, Time: t0.Add(13 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "secret/emptied.md", Blob: emptySHA, Size: 0, Mode: 0o644},
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d1", MarkBackfil: true, Ops: batch}); err != nil {
			t.Fatalf("CommitOps: %v", err)
		}

		gotOwner, err := ops.HistoryEmptied(ctx, proj, pathFilter{})
		if err != nil {
			t.Fatalf("HistoryEmptied owner: %v", err)
		}
		wantOwner := "emptied-direct.md|moved-new.md|public-after-secret.md|secret/emptied.md"
		if strings.Join(gotOwner, "|") != wantOwner {
			t.Fatalf("HistoryEmptied owner = %q, want %q", gotOwner, wantOwner)
		}

		visRestricted := pathFilter{
			project: Project{ID: proj, Folders: []FolderRule{{Prefix: "secret/", Default: PermNone}}},
			email:   "bob@x.io",
			base:    PermRead,
			on:      true,
		}
		gotRestricted, err := ops.HistoryEmptied(ctx, proj, visRestricted)
		if err != nil {
			t.Fatalf("HistoryEmptied restricted: %v", err)
		}
		wantRestricted := "emptied-direct.md|moved-new.md|public-after-secret.md"
		if strings.Join(gotRestricted, "|") != wantRestricted {
			t.Fatalf("HistoryEmptied restricted = %q, want %q", gotRestricted, wantRestricted)
		}
	})
}

func TestOpStore_ProjectStateAndCoversReceiptsAndSkipMoves(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := fmt.Sprintf("proj-cov-%s-%d", driver, time.Now().UnixNano())
		t0 := time.Now().UTC()
		b1 := testSHA("v1")
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj, JournalDev: "d1", MarkBackfil: true,
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "old.md", Blob: b1, Size: 2, Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindDelete, Path: "old.md"},
				{Seq: 3, Lamport: 3, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "new.md", Blob: b1, Size: 2, Mode: 0o644},
			},
		}); err != nil {
			t.Fatal(err)
		}

		seq, rev, covered, err := ops.ProjectStateAndCoversReceipts(ctx, proj, []journalReceipt{{dev: "d1", seq: 3}})
		if err != nil || !covered || seq != 3 || rev != 1 {
			t.Fatalf("covered receipt = (%d, %d, %v, %v), want (3, 1, true, nil)", seq, rev, covered, err)
		}
		_, _, coveredMissing, err := ops.ProjectStateAndCoversReceipts(ctx, proj, []journalReceipt{{dev: "d1", seq: 4}})
		if err != nil || coveredMissing {
			t.Fatalf("uncovered receipt = (%v, %v), want (false, nil)", coveredMissing, err)
		}

		dNoMoves, err := ops.LoadSnapshotDeltaWithMoves(ctx, proj, 0, 0, nil, nil, nil, false)
		if err != nil || dNoMoves.Moves != nil || len(dNoMoves.Files) != 1 {
			t.Fatalf("LoadSnapshotDeltaWithMoves(false) = (%+v, %v), want nil Moves and 1 file", dNoMoves, err)
		}
	})
}

func TestOpStore_BackfillOverlapAndNonMatKindPutParity(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		t0 := time.Date(2026, 4, 2, 12, 0, 0, 0, time.UTC)

		// 1) Partial CommitOps before BackfillFromBackend must not double-count history buckets.
		projOverlap := fmt.Sprintf("proj-bf-overlap-%s-%d", driver, time.Now().UnixNano())
		b1 := testSHA("v1")
		b2 := testSHA("v2")
		op1 := journal.Op{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: b1, Size: 2, Mode: 0o644}
		op2 := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "b.md", Blob: b2, Size: 2, Mode: 0o644, Session: "s1"}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: projOverlap, JournalDev: "d1", Ops: []journal.Op{op1}}); err != nil {
			t.Fatal(err)
		}
		l1, err := marshalOpLine(op1)
		if err != nil {
			t.Fatal(err)
		}
		l2, err := marshalOpLine(op2)
		if err != nil {
			t.Fatal(err)
		}
		raw := append(l1, l2...)
		memBe, err := remote.Open(ctx, "file://"+t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		if err := memBe.Put(ctx, "journal/d1.jsonl", bytes.NewReader(raw), int64(len(raw))); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.BackfillFromBackend(ctx, projOverlap, memBe); err != nil {
			t.Fatal(err)
		}
		sum, err := ops.HistorySummary(ctx, projOverlap, "", histFilter{}, true, time.Time{}, 1, t0.Year(), t0.Month(), t0.Day(), time.UTC, pathFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if sum.Total != 2 || sum.Agent != 1 {
			t.Fatalf("HistorySummary after overlap backfill = (total=%d agent=%d), want (2, 1)", sum.Total, sum.Agent)
		}

		// 2) Non-blob/non-link KindPut followed by regular KindPut matches opPathAccum hist_kind/hist_prev.
		projNonMat := fmt.Sprintf("proj-nonmat-%s-%d", driver, time.Now().UnixNano())
		nonMatFirst := journal.Op{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "p1.md", Blob: "inline-note", Size: 11, Mode: 0o644}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: projNonMat, JournalDev: "d1", MarkBackfil: true, Ops: []journal.Op{nonMatFirst}}); err != nil {
			t.Fatal(err)
		}
		validAfter := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "p1.md", Blob: b1, Size: 2, Mode: 0o644}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: projNonMat, JournalDev: "d1", Ops: []journal.Op{validAfter}}); err != nil {
			t.Fatal(err)
		}
		var hk int
		var hp string
		if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT hist_kind, hist_prev FROM journal_ops WHERE project = ? AND dev_seq = 2`), projNonMat).Scan(&hk, &hp); err != nil {
			t.Fatal(err)
		}
		if hk != int(histKindEdit) || hp != "inline-note" {
			t.Fatalf("p1.md op2 hist=(kind=%d, prev=%q), want (edit=%d, %q)", hk, hp, histKindEdit, "inline-note")
		}

		// Clear dirty data path via both dialects cleanly.
		if err := ops.clearDirtyDataPaths(ctx, projOverlap, []string{"a.md", "b.md"}, map[string]int64{"a.md": 1, "b.md": 1}, func(string) int64 { return 0 }); err != nil {
			t.Fatalf("clearDirtyDataPaths: %v", err)
		}
	})
}
