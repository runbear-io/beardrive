package syncer

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
	_ "modernc.org/sqlite"
)

func dirSizeBytes(t *testing.T, root string) int64 {
	t.Helper()
	var total int64
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if fi, serr := d.Info(); serr == nil {
			total += fi.Size()
		}
		return nil
	})
	return total
}

func dbFilesSizes(t *testing.T, s *store.Store) (total, dbBytes, walBytes, shmBytes int64) {
	t.Helper()
	stat := func(name string) int64 {
		fi, err := os.Stat(filepath.Join(s.Dir(), "db", name))
		if err != nil {
			return 0
		}
		return fi.Size()
	}
	dbBytes = stat("volume.db")
	walBytes = stat("volume.db-wal")
	shmBytes = stat("volume.db-shm")
	total = dbBytes + walBytes + shmBytes
	return total, dbBytes, walBytes, shmBytes
}

func openTestSQLiteRO(t *testing.T, s *store.Store) *sql.DB {
	t.Helper()
	p := filepath.ToSlash(filepath.Join(s.Dir(), "db", "volume.db"))
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=query_only(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func queryCacheGen(t *testing.T, s *store.Store, mountID string) int64 {
	t.Helper()
	db := openTestSQLiteRO(t, s)
	defer db.Close()
	var gen int64
	if err := db.QueryRow(`SELECT cache_gen FROM mount_meta WHERE mount_id = ?`, mountID).Scan(&gen); err != nil {
		if err == sql.ErrNoRows {
			return 0
		}
		t.Fatal(err)
	}
	return gen
}

func queryFoldGen(t *testing.T, s *store.Store) int64 {
	t.Helper()
	meta, err := s.FoldMeta()
	if err != nil {
		t.Fatal(err)
	}
	return meta.FoldGen
}

func querySecretsJSON(t *testing.T, s *store.Store, mountID, relPath string) string {
	t.Helper()
	db := openTestSQLiteRO(t, s)
	defer db.Close()
	var raw string
	if err := db.QueryRow(`SELECT findings_json FROM secrets WHERE mount_id = ? AND path = ?`, mountID, relPath).Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return ""
		}
		t.Fatal(err)
	}
	return raw
}

func dropSQLiteTable(t *testing.T, s *store.Store, table string) {
	t.Helper()
	p := filepath.ToSlash(filepath.Join(s.Dir(), "db", "volume.db"))
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`DROP TABLE ` + table); err != nil {
		t.Fatal(err)
	}
}

func TestStorageV2_Scale10kWriteAmplificationAnd1xDisk(t *testing.T) {
	be := sharedRemote(t)
	a := newDevice(t, "deva", be)
	b := newDevice(t, "devb", be)

	const nFiles = 10000
	payload := strings.Repeat("a", 512)
	for i := 0; i < nFiles; i++ {
		write(t, a.Folder, fmt.Sprintf("d%02d/f%04d.txt", i/1000, i%1000), payload+fmt.Sprintf("%05d", i))
	}
	cycle(t, a)
	cycle(t, b)

	if err := a.Store.Checkpoint("TRUNCATE"); err != nil {
		t.Fatalf("a Checkpoint: %v", err)
	}
	if err := b.Store.Checkpoint("TRUNCATE"); err != nil {
		t.Fatalf("b Checkpoint: %v", err)
	}

	aTotalBefore, aDBBefore, aWALBefore, aSHMBefore := dbFilesSizes(t, a.Store)
	bTotalBefore, bDBBefore, bWALBefore, bSHMBefore := dbFilesSizes(t, b.Store)

	// Measure single-file edit write amplification across push + peer pull.
	editedBody := payload + "edited"
	write(t, a.Folder, "d00/f0000.txt", editedBody)
	resA := cycle(t, a)
	if resA.LocalOps != 1 || !resA.Pushed {
		t.Fatalf("a edit cycle = %+v, want LocalOps=1 Pushed=true", resA)
	}
	resB := cycle(t, b)
	if resB.PulledOps != 1 || resB.Materialized != 1 {
		t.Fatalf("b pull cycle = %+v, want PulledOps=1 Materialized=1", resB)
	}

	aTotalAfter, aDBAfter, aWALAfter, aSHMAfter := dbFilesSizes(t, a.Store)
	bTotalAfter, bDBAfter, bWALAfter, bSHMAfter := dbFilesSizes(t, b.Store)

	aDelta := aTotalAfter - aTotalBefore
	bDelta := bTotalAfter - bTotalBefore
	aWALDelta := aWALAfter - aWALBefore
	bWALDelta := bWALAfter - bWALBefore
	aBlobsBytes := dirSizeBytes(t, filepath.Join(a.Store.Dir(), "blobs"))
	bBlobsBytes := dirSizeBytes(t, filepath.Join(b.Store.Dir(), "blobs"))

	t.Logf("10k scale metrics: push dbDelta=%d (db %d->%d wal %d->%d shm %d->%d) blobs=%d; pull dbDelta=%d (db %d->%d wal %d->%d shm %d->%d) blobs=%d",
		aDelta, aDBBefore, aDBAfter, aWALBefore, aWALAfter, aSHMBefore, aSHMAfter, aBlobsBytes,
		bDelta, bDBBefore, bDBAfter, bWALBefore, bWALAfter, bSHMBefore, bSHMAfter, bBlobsBytes)

	if aDelta >= 128<<10 || aWALDelta >= 128<<10 {
		t.Fatalf("push 1-file edit db/WAL delta too high: dbDelta=%d walDelta=%d (want < %d)", aDelta, aWALDelta, 128<<10)
	}
	if bDelta >= 128<<10 || bWALDelta >= 128<<10 {
		t.Fatalf("pull 1-file edit db/WAL delta too high: dbDelta=%d walDelta=%d (want < %d)", bDelta, bWALDelta, 128<<10)
	}
	if aBlobsBytes > 64<<10 {
		t.Fatalf("a .bdrive/blobs retains %d bytes (want <= %d)", aBlobsBytes, 64<<10)
	}
	if bBlobsBytes > 64<<10 {
		t.Fatalf("b .bdrive/blobs retains %d bytes (want <= %d)", bBlobsBytes, 64<<10)
	}
	if got := read(t, b.Folder, "d00/f0000.txt"); got != editedBody {
		t.Fatalf("peer edited content mismatch: len=%d, want len=%d", len(got), len(editedBody))
	}
	if got := read(t, b.Folder, "d09/f0999.txt"); got != payload+"09999" {
		t.Fatalf("peer untouched file mismatch: %q", got)
	}
}

type byteCountingBackend struct {
	remote.Backend
	mu        sync.Mutex
	gets      map[string]int
	bytesRead map[string]int64
}

func newByteCountingBackend(inner remote.Backend) *byteCountingBackend {
	return &byteCountingBackend{
		Backend:   inner,
		gets:      make(map[string]int),
		bytesRead: make(map[string]int64),
	}
}

func (b *byteCountingBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := b.Backend.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.gets[key]++
	b.mu.Unlock()
	return &qaByteCountingReadCloser{
		ReadCloser: rc,
		onRead: func(n int64) {
			b.mu.Lock()
			b.bytesRead[key] += n
			b.mu.Unlock()
		},
	}, nil
}

func (b *byteCountingBackend) reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gets = make(map[string]int)
	b.bytesRead = make(map[string]int64)
}

func (b *byteCountingBackend) chunkStats() (chunkGets int, chunkBytes int64, blobGets int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, c := range b.gets {
		if strings.HasPrefix(k, "chunks/") {
			chunkGets += c
			chunkBytes += b.bytesRead[k]
		} else if strings.HasPrefix(k, "blobs/") {
			blobGets += c
		}
	}
	return chunkGets, chunkBytes, blobGets
}

type qaByteCountingReadCloser struct {
	io.ReadCloser
	onRead func(int64)
}

func (c *qaByteCountingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	if n > 0 && c.onRead != nil {
		c.onRead(int64(n))
	}
	return n, err
}

func TestStorageV2_FetchChunkedUsesWorktreeBasis(t *testing.T) {
	shared := sharedRemote(t)
	a := newDevice(t, "deva", shared)
	bc := newByteCountingBackend(shared)
	b := newDevice(t, "devb", bc)

	rng := rand.New(rand.NewSource(901))
	v1 := make([]byte, 8<<20) // > chunkThreshold (4 MiB)
	rng.Read(v1)
	v1SHA := shaHex(v1)

	write(t, a.Folder, "large.bin", string(v1))
	cycle(t, a)
	cycle(t, b)

	if got := read(t, b.Folder, "large.bin"); got != string(v1) {
		t.Fatalf("initial large.bin mismatch (%d bytes)", len(got))
	}
	if a.Store.HasBlob(v1SHA) || b.Store.HasBlob(v1SHA) {
		t.Fatalf("Worktree-as-Store did not reclaim v1 from .bdrive/blobs: a=%v b=%v",
			a.Store.HasBlob(v1SHA), b.Store.HasBlob(v1SHA))
	}

	// Edit a single byte inside one chunk on peer A.
	v2 := append([]byte(nil), v1...)
	v2[len(v2)/2] ^= 0xff
	v2SHA := shaHex(v2)

	write(t, a.Folder, "large.bin", string(v2))
	cycle(t, a)

	spansV2, err := a.chunkSpans(v2SHA)
	if err != nil {
		t.Fatal(err)
	}
	if len(spansV2) < 2 {
		t.Fatalf("expected >= 2 chunks for 8 MiB file, got %d", len(spansV2))
	}

	bc.reset()
	cycle(t, b)

	chunkGets, chunkBytes, blobGets := bc.chunkStats()
	t.Logf("chunked pull with worktree basis: totalChunks=%d fetchedChunks=%d fetchedBytes=%d blobGets=%d",
		len(spansV2), chunkGets, chunkBytes, blobGets)

	if blobGets != 0 {
		t.Fatalf("fetched whole blob %d times instead of chunked delta", blobGets)
	}
	if chunkGets == 0 || chunkGets >= len(spansV2) {
		t.Fatalf("chunkGets = %d (total=%d), expected only changed chunk(s) downloaded", chunkGets, len(spansV2))
	}
	if chunkBytes >= int64(len(v2))/2 {
		t.Fatalf("chunkBytes = %d, expected < %d (reused unchanged chunks from worktree basis)", chunkBytes, len(v2)/2)
	}
	if got := read(t, b.Folder, "large.bin"); got != string(v2) {
		t.Fatalf("updated large.bin mismatch (%d bytes)", len(got))
	}
	if a.Store.HasBlob(v2SHA) || b.Store.HasBlob(v2SHA) {
		t.Fatalf("v2 unexpectedly retained in .bdrive/blobs after cycle: a=%v b=%v",
			a.Store.HasBlob(v2SHA), b.Store.HasBlob(v2SHA))
	}
}

func TestStorageV2_MergeAndReadoptUseWorktreeAndHubOnDemand(t *testing.T) {
	t.Run("three_way_merge_evicted_pristine_base", func(t *testing.T) {
		be := sharedRemote(t)
		a := newDevice(t, "deva", be)
		b := newDevice(t, "devb", be)

		var lines []string
		for i := 1; i <= 20; i++ {
			lines = append(lines, fmt.Sprintf("line %02d", i))
		}
		base := strings.Join(lines, "\n") + "\n"
		baseSHA := sha(base)
		write(t, a.Folder, "notes.txt", base)
		cycle(t, a)
		cycle(t, b)
		if a.Store.HasBlob(baseSHA) || b.Store.HasBlob(baseSHA) {
			t.Fatalf("pristine base unexpectedly retained in .bdrive/blobs")
		}

		// Both edit disjoint lines concurrently before syncing.
		linesA := append([]string(nil), lines...)
		linesA[0] = "A edited line 01"
		linesB := append([]string(nil), lines...)
		linesB[len(linesB)-1] = "B edited line 20"

		write(t, a.Folder, "notes.txt", strings.Join(linesA, "\n")+"\n")
		write(t, b.Folder, "notes.txt", strings.Join(linesB, "\n")+"\n")

		cycle(t, a)
		resB := cycle(t, b)
		if resB.Merged != 1 || resB.Conflicts != 0 {
			t.Fatalf("b merge cycle = %+v, want Merged=1 Conflicts=0", resB)
		}
		cycle(t, a)

		linesWant := append([]string(nil), linesA...)
		linesWant[len(linesWant)-1] = "B edited line 20"
		want := strings.Join(linesWant, "\n") + "\n"
		if got := read(t, a.Folder, "notes.txt"); got != want {
			t.Fatalf("a notes.txt = %q, want %q", got, want)
		}
		if got := read(t, b.Folder, "notes.txt"); got != want {
			t.Fatalf("b notes.txt = %q, want %q", got, want)
		}
		if cf := conflictFiles(t, b.Folder); len(cf) != 0 {
			t.Fatalf("unexpected conflict files: %v", cf)
		}
	})

	t.Run("kept_over_empty_note_with_evicted_blob", func(t *testing.T) {
		be := sharedRemote(t)
		a := newDevice(t, "deva", be)
		b := newDevice(t, "devb", be)

		write(t, a.Folder, "keep.txt", "seed")
		cycle(t, a)
		cycle(t, b)

		// Advance A's Lamport clock so A's empty write beats B's concurrent non-empty write.
		for i := 0; i < 4; i++ {
			write(t, a.Folder, fmt.Sprintf("tick%d.txt", i), fmt.Sprintf("t%d", i))
			cycle(t, a)
		}

		// B writes non-empty content offline; simulate its blob evicted from .bdrive/blobs
		// while remaining in B's worktree (under another path or keep.txt itself).
		bBody := "important work that must survive empty overwrite"
		bSHA := sha(bBody)
		b.Backend = nil
		write(t, b.Folder, "keep.txt", bBody)
		cycle(t, b)
		if err := os.Remove(b.Store.BlobPath(bSHA)); err != nil {
			t.Fatalf("remove staged blob to simulate eviction: %v", err)
		}
		if b.Store.HasBlob(bSHA) {
			t.Fatal("blob should be absent from .bdrive/blobs")
		}

		// A concurrently truncates keep.txt to empty and pushes.
		write(t, a.Folder, "keep.txt", "")
		cycle(t, a)

		// B pulls A's winning empty write; keptOverEmptyNote must recover B's bytes from worktree.
		b.Backend = be
		resB := cycle(t, b)
		if resB.Merged == 0 {
			t.Fatalf("expected keptOverEmptyNote merge on b, got %+v", resB)
		}
		cycle(t, a)
		if got := read(t, a.Folder, "keep.txt"); got != bBody {
			t.Fatalf("a keep.txt = %q, want %q", got, bBody)
		}
		if got := read(t, b.Folder, "keep.txt"); got != bBody {
			t.Fatalf("b keep.txt = %q, want %q", got, bBody)
		}
		ops, err := b.Store.DeviceOps("devb")
		if err != nil {
			t.Fatal(err)
		}
		var sawNote bool
		for _, op := range ops {
			if op.Path == "keep.txt" && op.Note == keptOverEmptyNote {
				sawNote = true
			}
		}
		if !sawNote {
			t.Fatalf("expected op with Note=%q in devb ops: %+v", keptOverEmptyNote, ops)
		}
	})

	t.Run("readopt_uses_worktree_when_blob_evicted", func(t *testing.T) {
		be := sharedRemote(t)
		a := newDevice(t, "deva", be)
		b := newDevice(t, "devb", be)

		const body = "peer-published content held in worktree"
		bodySHA := sha(body)
		write(t, a.Folder, "shared.txt", body)
		cycle(t, a)
		cycle(t, b)

		if b.Store.HasBlob(bodySHA) {
			t.Fatal("Worktree-as-Store should have reclaimed shared.txt blob from .bdrive/blobs")
		}
		if got := read(t, b.Folder, "shared.txt"); got != body {
			t.Fatalf("b shared.txt = %q", got)
		}

		// Peer withdraws its op by rewriting deva's journal at the same count with a different path.
		otherBody := "replacement"
		otherSHA, otherSize, err := a.Store.PutBlobBytes([]byte(otherBody))
		if err != nil {
			t.Fatal(err)
		}
		if err := be.Put(context.Background(), "blobs/"+otherSHA, strings.NewReader(otherBody), otherSize); err != nil {
			t.Fatal(err)
		}
		line, err := json.Marshal(journal.Op{
			Seq: 2, Lamport: 2, Time: time.Now().UTC(),
			Device: "deva", DeviceName: "deva",
			Kind: journal.KindPut, Path: "other.txt", Blob: otherSHA, Size: otherSize, Mode: 0o644,
		})
		if err != nil {
			t.Fatal(err)
		}
		wire := append(line, '\n')
		if err := be.Put(context.Background(), "journal/deva.jsonl", bytes.NewReader(wire), int64(len(wire))); err != nil {
			t.Fatal(err)
		}

		resB := cycle(t, b)
		if resB.LocalOps == 0 {
			t.Fatalf("expected b to reassert withdrawn shared.txt from worktree, got %+v", resB)
		}
		if got := read(t, b.Folder, "shared.txt"); got != body {
			t.Fatalf("b shared.txt = %q, want %q", got, body)
		}
		ops, err := b.Store.DeviceOps("devb")
		if err != nil {
			t.Fatal(err)
		}
		var sawReassert bool
		for _, op := range ops {
			if op.Path == "shared.txt" && op.Note == reassertNote && op.Blob == bodySHA {
				sawReassert = true
			}
		}
		if !sawReassert {
			t.Fatalf("expected reasserted op for shared.txt in devb ops: %+v", ops)
		}
	})
}

type mockSnapshotSyncBackend struct {
	remote.Backend
	mu       sync.Mutex
	snapFn   func(afterPath string, limit int) (remote.SyncSnapshotPage, error)
	pullFn   func(afterSeq int64, limit int) (remote.PullOpsPage, error)
	pushFn   func(device string, ops []journal.Op) (remote.PushOpsResult, error)
	pushed   []journal.Op
}

func (m *mockSnapshotSyncBackend) PullSnapshot(_ context.Context, afterPath string, limit int) (remote.SyncSnapshotPage, error) {
	m.mu.Lock()
	fn := m.snapFn
	m.mu.Unlock()
	return fn(afterPath, limit)
}

func (m *mockSnapshotSyncBackend) PullOps(_ context.Context, afterSeq int64, limit int) (remote.PullOpsPage, error) {
	m.mu.Lock()
	fn := m.pullFn
	m.mu.Unlock()
	return fn(afterSeq, limit)
}

func (m *mockSnapshotSyncBackend) PushOps(_ context.Context, device string, ops []journal.Op) (remote.PushOpsResult, error) {
	m.mu.Lock()
	fn := m.pushFn
	m.pushed = append(m.pushed, ops...)
	m.mu.Unlock()
	if fn == nil {
		return remote.PushOpsResult{Committed: len(ops), Seq: 100 + int64(len(ops)), Rev: 1}, nil
	}
	return fn(device, ops)
}

func TestStorageV2_ColdSnapshotJoinAndConcurrentMutations(t *testing.T) {
	base := sharedRemote(t)
	sha1, sz1 := putMockBlob(t, base, "snapshot page 1 hub version\n")
	sha2, sz2 := putMockBlob(t, base, "snapshot page 2 hub version\n")
	shaConcurrent, szConcurrent := putMockBlob(t, base, "concurrent push during snapshot join\n")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	mb := &mockSnapshotSyncBackend{
		Backend: base,
		snapFn: func(afterPath string, _ int) (remote.SyncSnapshotPage, error) {
			if afterPath == "" {
				return remote.SyncSnapshotPage{
					Ops: []journal.Op{{
						Seq: 1, Lamport: 5, Time: t0, Device: "peer-1", Author: "a@test",
						Kind: journal.KindPut, Path: "docs/a.md", Blob: sha1, Size: sz1, Mode: 0o644,
					}},
					NextPath:   "docs/a.md",
					HasMore:    true,
					Seq:        10,
					MaxLamport: 8,
					ScopeTag:   "tag-snap",
				}, nil
			}
			return remote.SyncSnapshotPage{
				Ops: []journal.Op{{
					Seq: 2, Lamport: 8, Time: t0.Add(time.Second), Device: "peer-1", Author: "a@test",
					Kind: journal.KindPut, Path: "docs/b.md", Blob: sha2, Size: sz2, Mode: 0o644,
				}},
				HasMore:    false,
				Seq:        10,
				MaxLamport: 8,
				ScopeTag:   "tag-snap",
			}, nil
		},
		pullFn: func(afterSeq int64, _ int) (remote.PullOpsPage, error) {
			if afterSeq != 10 {
				t.Fatalf("expected PullOps to resume from snapshot anchorSeq=10, got afterSeq=%d", afterSeq)
			}
			return remote.PullOpsPage{
				Ops: []journal.Op{{
					Seq: 3, Lamport: 11, Time: t0.Add(2 * time.Second), Device: "peer-2", Author: "b@test",
					Kind: journal.KindPut, Path: "docs/concurrent.md", Blob: shaConcurrent, Size: szConcurrent, Mode: 0o644,
				}},
				NextSeq:  11,
				HasMore:  false,
				ScopeTag: "tag-snap",
			}, nil
		},
	}

	joiner := newDevice(t, "joiner", mb)
	// Pre-existing divergent local copy at snapshot path docs/a.md must be adopted
	// (hub version wins, no conflict copy, joiner copy preserved as superseded op).
	write(t, joiner.Folder, "docs/a.md", "joiner stale local version\n")
	if err := base.Put(context.Background(), "blobs/"+sha("joiner stale local version\n"),
		strings.NewReader("joiner stale local version\n"), int64(len("joiner stale local version\n"))); err != nil {
		t.Fatal(err)
	}

	res := cycle(t, joiner)
	if res.Adopted != 1 || res.Conflicts != 0 {
		t.Fatalf("cold snapshot join = %+v, want Adopted=1 Conflicts=0", res)
	}
	if got := read(t, joiner.Folder, "docs/a.md"); got != "snapshot page 1 hub version\n" {
		t.Fatalf("docs/a.md = %q, want hub snapshot version", got)
	}
	if got := read(t, joiner.Folder, "docs/b.md"); got != "snapshot page 2 hub version\n" {
		t.Fatalf("docs/b.md = %q", got)
	}
	if got := read(t, joiner.Folder, "docs/concurrent.md"); got != "concurrent push during snapshot join\n" {
		t.Fatalf("docs/concurrent.md = %q", got)
	}
	if cf := conflictFiles(t, joiner.Folder); len(cf) != 0 {
		t.Fatalf("snapshot join created unexpected conflict files: %v", cf)
	}

	st, err := joiner.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if !st.SnapshotSeeded || st.AfterSeq != 11 || st.ScopeTag != "tag-snap" {
		t.Fatalf("SyncState after snapshot join = %+v", st)
	}
	mb.mu.Lock()
	pushedCount := len(mb.pushed)
	mb.mu.Unlock()
	if pushedCount != 1 {
		t.Fatalf("expected 1 adopted superseded op pushed, got %d", pushedCount)
	}
}

func TestStorageV2_UpgradePrunesOldMirroredBlobs(t *testing.T) {
	be := sharedRemote(t)
	volDir := filepath.Join(t.TempDir(), "volume")
	folder := t.TempDir()
	const mountID = "m-upgrade"
	if err := os.MkdirAll(filepath.Join(volDir, "journal"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := config.SaveProject(folder, config.Project{ID: mountID}); err != nil {
		t.Fatal(err)
	}

	const nFiles = 20
	ops := make([]journal.Op, 0, nFiles)
	cache := make(map[string]store.CachedFile, nFiles)
	shas := make([]string, 0, nFiles)
	old := time.Now().Add(-2 * time.Hour)
	now := time.Now().UTC()

	for i := 0; i < nFiles; i++ {
		rel := fmt.Sprintf("notes/file-%02d.txt", i)
		body := fmt.Sprintf("legacy mirrored file %02d ", i) + strings.Repeat("z", 4096)
		write(t, folder, rel, body)
		fi, err := os.Stat(filepath.Join(folder, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha(body)
		shas = append(shas, sum)

		// Put on remote + write legacy mirrored blob under <volDir>/blobs/<hh>/<sha>.
		if err := be.Put(context.Background(), "blobs/"+sum, strings.NewReader(body), fi.Size()); err != nil {
			t.Fatal(err)
		}
		blobPath := filepath.Join(volDir, "blobs", sum[:2], sum)
		if err := os.MkdirAll(filepath.Dir(blobPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(blobPath, []byte(body), 0o400); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(blobPath, old, old); err != nil {
			t.Fatal(err)
		}

		dev, ino, _ := store.FileIdentity(fi)
		cache[rel] = store.CachedFile{
			Blob:    sum,
			Size:    fi.Size(),
			Mode:    uint32(fi.Mode().Perm()),
			MTimeNS: fi.ModTime().UnixNano(),
			Dev:     dev,
			Ino:     ino,
		}
		ops = append(ops, journal.Op{
			Seq:        int64(i + 1),
			Lamport:    int64(i + 1),
			Time:       now,
			Device:     "deva",
			DeviceName: "deva",
			Kind:       journal.KindPut,
			Path:       rel,
			Blob:       sum,
			Size:       fi.Size(),
			Mode:       0o644,
		})
	}

	jBytes, err := journal.Marshal(ops)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volDir, "journal", "deva.jsonl"), jBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := be.Put(context.Background(), "journal/deva.jsonl", bytes.NewReader(jBytes), int64(len(jBytes))); err != nil {
		t.Fatal(err)
	}
	stateBytes, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volDir, "state-"+mountID+".json"), stateBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	syncBytes, err := json.Marshal(store.SyncState{
		Device:    "deva",
		Lamport:   nFiles,
		PushedOps: nFiles,
		PushedSeq: nFiles,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(volDir, "sync.json"), syncBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	preUpgradeBlobs := dirSizeBytes(t, filepath.Join(volDir, "blobs"))
	if preUpgradeBlobs <= 64<<10 {
		t.Fatalf("pre-upgrade mirrored blobs = %d bytes, want > 64 KiB", preUpgradeBlobs)
	}

	// Open v0.21 store (triggers v0.20 -> v0.21 SQLite migration), run Cycle + PruneBlobsWithPolicy.
	st, err := store.Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sess := &Session{
		Folder:  folder,
		MountID: mountID,
		Store:   st,
		Device:  config.Device{ID: "deva", Name: "deva", Author: "deva@test"},
		Backend: be,
	}
	res := cycle(t, sess)
	if res.LocalOps != 0 || res.PulledOps != 0 {
		t.Fatalf("upgraded quiet cycle unexpectedly produced activity: %+v", res)
	}

	removed, freed, err := st.PruneBlobsWithPolicy("deva", []store.MountPolicy{{MountID: mountID}}, nil, time.Minute, false)
	if err != nil {
		t.Fatal(err)
	}
	if removed != nFiles || freed != preUpgradeBlobs {
		t.Fatalf("PruneBlobsWithPolicy = (%d, %d), want (%d, %d)", removed, freed, nFiles, preUpgradeBlobs)
	}
	postBlobs := dirSizeBytes(t, filepath.Join(volDir, "blobs"))
	if postBlobs != 0 {
		t.Fatalf("post-upgrade .bdrive/blobs = %d bytes, want 0", postBlobs)
	}
	for i, sum := range shas {
		if st.HasBlob(sum) {
			t.Fatalf("old mirrored blob %s still present", sum)
		}
		f, err := st.OpenVersionContent(sess.activeMountRoots(), sum)
		if err != nil {
			t.Fatalf("worktree version content missing for file %d: %v", i, err)
		}
		f.Close()
	}
	if _, err := os.Stat(filepath.Join(volDir, "legacy-v020.bak")); err != nil {
		t.Fatalf("expected legacy-v020.bak archive: %v", err)
	}
}

func TestStorageV2_PruneOldOpsPersistsPushedSeq(t *testing.T) {
	base := sharedRemote(t)
	sha1, sz1 := putMockBlob(t, base, "v1\n")
	sha2, sz2 := putMockBlob(t, base, "v2\n")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	mb := &mockSnapshotSyncBackend{
		Backend: base,
		pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
			return remote.PullOpsPage{NextSeq: afterSeq, HasMore: false}, nil
		},
	}

	s := newDevice(t, "devp", mb)
	if err := s.Store.AppendOps("devp", []journal.Op{
		{Seq: 10, Lamport: 10, Time: t0, Device: "devp", Kind: journal.KindPut, Path: "p1.txt", Blob: sha1, Size: sz1, Mode: 0o644},
		{Seq: 20, Lamport: 20, Time: t0.Add(time.Second), Device: "devp", Kind: journal.KindPut, Path: "p2.txt", Blob: sha2, Size: sz2, Mode: 0o644},
	}); err != nil {
		t.Fatal(err)
	}
	write(t, s.Folder, "p1.txt", "v1\n")
	write(t, s.Folder, "p2.txt", "v2\n")
	fi1, _ := os.Lstat(filepath.Join(s.Folder, "p1.txt"))
	fi2, _ := os.Lstat(filepath.Join(s.Folder, "p2.txt"))
	dev1, ino1, _ := store.FileIdentity(fi1)
	dev2, ino2, _ := store.FileIdentity(fi2)
	if err := s.Store.ApplyCacheDelta(s.mountID(), map[string]store.CachedFile{
		"p1.txt": {Blob: sha1, Size: fi1.Size(), Mode: 0o644, MTimeNS: fi1.ModTime().UnixNano(), Dev: dev1, Ino: ino1},
		"p2.txt": {Blob: sha2, Size: fi2.Size(), Mode: 0o644, MTimeNS: fi2.ModTime().UnixNano(), Dev: dev2, Ino: ino2},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.SaveSync(store.SyncState{
		Device:         "devp",
		Lamport:        20,
		OwnMaxSeq:      20,
		PushedOps:      2,
		PushedSeq:      0,
		SnapshotSeeded: true,
		AfterSeq:       5,
	}); err != nil {
		t.Fatal(err)
	}

	cycle(t, s)

	st, err := s.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if st.PushedSeq != 20 {
		t.Fatalf("LoadSync().PushedSeq = %d, want 20 persisted before PruneOldOps", st.PushedSeq)
	}
}

func TestStorageV2_SnapshotCursorInvalidRestartsFromPage1(t *testing.T) {
	base := sharedRemote(t)
	sha1, sz1 := putMockBlob(t, base, "page-1\n")
	sha2, sz2 := putMockBlob(t, base, "page-2\n")
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	attempt := 0
	mb := &mockSnapshotSyncBackend{
		Backend: base,
		snapFn: func(afterPath string, limit int) (remote.SyncSnapshotPage, error) {
			mu.Lock()
			defer mu.Unlock()
			if afterPath == "" {
				attempt++
				if attempt == 1 {
					return remote.SyncSnapshotPage{
						Ops:        []journal.Op{{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "docs/a.md", Blob: sha1, Size: sz1, Mode: 0o644}},
						NextPath:   "cur-1",
						HasMore:    true,
						Seq:        10,
						MaxLamport: 1,
						ScopeTag:   "tag-1",
					}, nil
				}
				return remote.SyncSnapshotPage{
					Ops: []journal.Op{
						{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "docs/a.md", Blob: sha1, Size: sz1, Mode: 0o644},
						{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "", Kind: journal.KindPut, Path: "docs/b.md", Blob: sha2, Size: sz2, Mode: 0o644},
					},
					HasMore:    false,
					Seq:        11,
					MaxLamport: 2,
					ScopeTag:   "tag-2",
				}, nil
			}
			return remote.SyncSnapshotPage{}, remote.ErrSnapshotCursorInvalid
		},
		pullFn: func(afterSeq int64, limit int) (remote.PullOpsPage, error) {
			return remote.PullOpsPage{NextSeq: afterSeq, HasMore: false, ScopeTag: "tag-2"}, nil
		},
	}

	joiner := newDevice(t, "joiner-400", mb)
	cycle(t, joiner)

	if attempt != 2 {
		t.Fatalf("snapshot restart count = %d, want 2", attempt)
	}
	if got := read(t, joiner.Folder, "docs/a.md"); got != "page-1\n" {
		t.Fatalf("docs/a.md = %q", got)
	}
	if got := read(t, joiner.Folder, "docs/b.md"); got != "page-2\n" {
		t.Fatalf("docs/b.md = %q", got)
	}
	st, err := joiner.Store.LoadSync()
	if err != nil {
		t.Fatal(err)
	}
	if !st.SnapshotSeeded || st.ScopeTag != "tag-2" || st.AfterSeq != 11 {
		t.Fatalf("SyncState = %+v", st)
	}
	devs, err := joiner.Store.Devices()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range devs {
		if d == "" {
			t.Fatalf("empty device inserted by snapshot op: %v", devs)
		}
	}
}

type mockHistoryBackend struct {
	remote.Backend
	mu   sync.Mutex
	reqs []remote.HistoryRequest
	fn   func(remote.HistoryRequest) (remote.HistoryPage, error)
}

func (m *mockHistoryBackend) GetHistory(_ context.Context, req remote.HistoryRequest) (remote.HistoryPage, error) {
	m.mu.Lock()
	m.reqs = append(m.reqs, req)
	fn := m.fn
	m.mu.Unlock()
	return fn(req)
}

func TestStorageV2_SessionLogEntriesSingleFileUsesExactPathAndPrefixFallback(t *testing.T) {
	base := sharedRemote(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			if req.Path == "docs/spec.md" {
				return remote.HistoryPage{
					Ops:             []journal.Op{{Seq: 1, Lamport: 1, Time: t0, Device: "peer", Kind: journal.KindPut, Path: "docs/spec.md"}},
					HasCausalOrder:  true,
					HasDisplayOrder: true,
				}, nil
			}
			if req.Prefix == "docs" {
				return remote.HistoryPage{
					Ops:             []journal.Op{{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "peer", Kind: journal.KindPut, Path: "docs/sub.md"}},
					HasCausalOrder:  true,
					HasDisplayOrder: true,
				}, nil
			}
			return remote.HistoryPage{}, nil
		},
	}

	s := newDevice(t, "dev-log", hb)
	write(t, s.Folder, "docs/spec.md", "spec")

	// limit == 0 single-file lookup (restore / MCP) uses Path= only and does not query Prefix=.
	gotFile, err := SessionLogEntries(context.Background(), s, "docs/spec.md", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotFile) != 1 || gotFile[0].Path != "docs/spec.md" {
		t.Fatalf("single file ops = %+v", gotFile)
	}
	hb.mu.Lock()
	if len(hb.reqs) != 1 || hb.reqs[0].Path != "docs/spec.md" || hb.reqs[0].Prefix != "" {
		hb.mu.Unlock()
		t.Fatalf("unexpected requests for single file: %+v", hb.reqs)
	}
	hb.reqs = nil
	hb.mu.Unlock()

	// Exact path returning 0 ops falls back to Prefix= (e.g., removed folder name).
	gotPrefix, err := SessionLogEntries(context.Background(), s, "docs", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotPrefix) != 1 || gotPrefix[0].Path != "docs/sub.md" {
		t.Fatalf("prefix fallback ops = %+v", gotPrefix)
	}
	hb.mu.Lock()
	if len(hb.reqs) != 2 || hb.reqs[0].Path != "docs" || hb.reqs[1].Prefix != "docs" {
		hb.mu.Unlock()
		t.Fatalf("unexpected requests for fallback: %+v", hb.reqs)
	}
	hb.mu.Unlock()
}

func TestStorageV2_UnpushedDeletedDirectoryHistoryMatchedWithPathFlag(t *testing.T) {
	base := sharedRemote(t)
	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			return remote.HistoryPage{HasCausalOrder: true, HasDisplayOrder: true}, nil
		},
	}
	s := newDevice(t, "dev-unpushed-dir", hb)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if err := s.Store.AppendOps("dev-unpushed-dir", []journal.Op{
		{Seq: 1, Lamport: 1, Time: t0, Mtime: t0, Device: "dev-unpushed-dir", Kind: journal.KindPut, Path: "docs/a.md", Blob: sha("v1"), Size: 2},
		{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Mtime: t0.Add(time.Second), Device: "dev-unpushed-dir", Kind: journal.KindDelete, Path: "docs/a.md"},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := SessionLogEntries(context.Background(), s, "docs", false, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Kind != journal.KindDelete || got[0].Path != "docs/a.md" {
		t.Fatalf("unpushed deleted directory ops with isPrefix=false = %+v, want [delete docs/a.md, put docs/a.md]", got)
	}
}

func TestStorageV2_FileReplacedByDirMergesRemoteExactAndPrefixPlusLocalUnpushed(t *testing.T) {
	base := sharedRemote(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	opHistFile := journal.Op{Seq: 1, Lamport: 1, Time: t0, Mtime: t0, Device: "peer", Kind: journal.KindPut, Path: "docs", Blob: sha("file"), Size: 4}
	opPeerChild := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Mtime: t0.Add(time.Second), Device: "peer", Kind: journal.KindPut, Path: "docs/remote.md", Blob: sha("rem"), Size: 3}
	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			if req.Path == "docs" {
				return remote.HistoryPage{Ops: []journal.Op{opHistFile}, HasCausalOrder: true, HasDisplayOrder: true}, nil
			}
			if req.Prefix == "docs" {
				return remote.HistoryPage{Ops: []journal.Op{opPeerChild}, HasCausalOrder: true, HasDisplayOrder: true}, nil
			}
			return remote.HistoryPage{HasCausalOrder: true, HasDisplayOrder: true}, nil
		},
	}
	s := newDevice(t, "dev-file-to-dir", hb)
	// Local device replaced "docs" with a directory, wrote docs/local.md, and deleted it unpushed.
	if err := s.Store.AppendOps("dev-file-to-dir", []journal.Op{
		{Seq: 1, Lamport: 3, Time: t0.Add(2 * time.Second), Mtime: t0.Add(2 * time.Second), Device: "dev-file-to-dir", Kind: journal.KindPut, Path: "docs/local.md", Blob: sha("loc"), Size: 3},
		{Seq: 2, Lamport: 4, Time: t0.Add(3 * time.Second), Mtime: t0.Add(3 * time.Second), Device: "dev-file-to-dir", Kind: journal.KindDelete, Path: "docs/local.md"},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := SessionLogEntries(context.Background(), s, "docs", false, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d ops (%+v), want all 4 (docs file + docs/remote.md + 2 unpushed docs/local.md)", len(got), got)
	}
}

func TestStorageV2_DirReplacedByRegularFileStillIncludesHubChildrenOnLog(t *testing.T) {
	base := sharedRemote(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	opPriorChild := journal.Op{Seq: 1, Lamport: 1, Time: t0, Mtime: t0, Device: "peer", Kind: journal.KindPut, Path: "docs/old.md", Blob: sha("child"), Size: 5}
	opNewFile := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Mtime: t0.Add(time.Second), Device: "peer", Kind: journal.KindPut, Path: "docs", Blob: sha("now-file"), Size: 8}
	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			if req.Path == "docs" {
				return remote.HistoryPage{Ops: []journal.Op{opNewFile}, HasCausalOrder: true, HasDisplayOrder: true}, nil
			}
			if req.Prefix == "docs" {
				return remote.HistoryPage{Ops: []journal.Op{opPriorChild}, HasCausalOrder: true, HasDisplayOrder: true}, nil
			}
			return remote.HistoryPage{HasCausalOrder: true, HasDisplayOrder: true}, nil
		},
	}
	s := newDevice(t, "dev-dir-to-file", hb)
	// Write a regular file named "docs" on disk: display log must still query and merge prefix children.
	write(t, s.Folder, "docs", "now-file")

	got, err := SessionLogEntries(context.Background(), s, "docs", false, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Path != "docs" || got[1].Path != "docs/old.md" {
		t.Fatalf("got %+v, want both regular file docs and prior child docs/old.md", got)
	}
}

func TestStorageV2_PrefixLookupFailureFallsBackInsteadOfPartialSuccess(t *testing.T) {
	base := sharedRemote(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			if req.Path == "docs" {
				return remote.HistoryPage{
					Ops:             []journal.Op{{Seq: 1, Lamport: 1, Time: t0, Mtime: t0, Device: "peer", Kind: journal.KindPut, Path: "docs", Blob: sha("rem")}},
					HasCausalOrder:  true,
					HasDisplayOrder: true,
				}, nil
			}
			if req.Prefix == "docs" {
				return remote.HistoryPage{}, fmt.Errorf("temporary 502")
			}
			return remote.HistoryPage{HasCausalOrder: true, HasDisplayOrder: true}, nil
		},
	}
	s := newDevice(t, "dev-pfx-err", hb)
	if err := s.Store.AppendOps("dev-pfx-err", []journal.Op{
		{Seq: 1, Lamport: 1, Time: t0, Mtime: t0, Device: "dev-pfx-err", Kind: journal.KindPut, Path: "docs/local-fallback.md", Blob: sha("loc"), Size: 3},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := SessionLogEntries(context.Background(), s, "docs", false, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "docs/local-fallback.md" {
		t.Fatalf("expected fallback to full local journal when prefix query failed, got %+v", got)
	}
}

func TestStorageV2_LogPathExcludesHubRenameAncestorsAndPagesPastFiltered(t *testing.T) {
	base := sharedRemote(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	opOldAncestor := journal.Op{Seq: 1, Lamport: 1, Time: t0.Add(time.Minute), Mtime: t0.Add(time.Minute), Device: "peer", Kind: journal.KindPut, Path: "old.md", Blob: sha("old"), Size: 3}
	opTarget := journal.Op{Seq: 2, Lamport: 2, Time: t0, Mtime: t0, Device: "peer", Kind: journal.KindPut, Path: "new.md", Blob: sha("new"), Size: 3}

	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			if req.Path == "new.md" {
				if req.Cursor == "" {
					// Hub returns rename-chain ancestor first (newer timestamp), with next page holding new.md.
					return remote.HistoryPage{
						Ops:             []journal.Op{opOldAncestor},
						NextCursor:      "p2",
						HasCausalOrder:  true,
						HasDisplayOrder: true,
					}, nil
				}
				return remote.HistoryPage{
					Ops:             []journal.Op{opTarget},
					HasCausalOrder:  true,
					HasDisplayOrder: true,
				}, nil
			}
			return remote.HistoryPage{HasCausalOrder: true, HasDisplayOrder: true}, nil
		},
	}
	s := newDevice(t, "dev-rename-filter", hb)
	got, err := SessionLogEntries(context.Background(), s, "new.md", false, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Path != "new.md" || got[0].Blob != sha("new") {
		t.Fatalf("filtered online log -n 1 = %+v, want [new.md] (excluding old.md rename ancestor)", got)
	}
}

func TestStorageV2_UnlimitedDisplayLogMergesExactAndPrefix(t *testing.T) {
	base := sharedRemote(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	opNowFile := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Mtime: t0.Add(time.Second), Device: "peer", Kind: journal.KindPut, Path: "docs", Blob: sha("now-file"), Size: 8}
	opPriorChild := journal.Op{Seq: 1, Lamport: 1, Time: t0, Mtime: t0, Device: "peer", Kind: journal.KindPut, Path: "docs/a.md", Blob: sha("old-child"), Size: 9}
	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			switch {
			case req.Path == "docs":
				return remote.HistoryPage{Ops: []journal.Op{opNowFile}, HasCausalOrder: true, HasDisplayOrder: true}, nil
			case req.Prefix == "docs":
				return remote.HistoryPage{Ops: []journal.Op{opPriorChild}, HasCausalOrder: true, HasDisplayOrder: true}, nil
			default:
				return remote.HistoryPage{HasCausalOrder: true, HasDisplayOrder: true}, nil
			}
		},
	}
	s := newDevice(t, "dev-unlim-disp", hb)
	write(t, s.Folder, "docs", "now-file")

	// limit == 0 (`bdrive log -n 0 --path docs`) must merge BOTH exact "docs" and prefix "docs/a.md".
	got, err := SessionDisplayLogEntries(context.Background(), s, "docs", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Path != "docs" || got[1].Path != "docs/a.md" {
		t.Fatalf("unlimited display log = %+v, want [docs, docs/a.md]", got)
	}
}

func TestStorageV2_SiblingMountRecoversReclaimedWritableBlobOffline(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	be := sharedRemote(t)
	volDir := filepath.Join(t.TempDir(), "shared")
	f1 := t.TempDir()
	f2 := t.TempDir()
	f1, _ = filepath.EvalSymlinks(f1)
	f2, _ = filepath.EvalSymlinks(f2)

	const (
		m1ID = "m-shared-1"
		m2ID = "m-shared-2"
	)
	if _, err := config.SaveProject(f1, config.Project{ID: m1ID, Volume: "shared"}); err != nil {
		t.Fatal(err)
	}
	if _, err := config.SaveProject(f2, config.Project{ID: m2ID, Volume: "shared"}); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveMounts(map[string]config.MountInfo{
		m1ID: {Path: f1, VolumeID: "shared"},
		m2ID: {Path: f2, VolumeID: "shared"},
	}); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Pause m2 while m1 writes, pushes, and reclaims the blob.
	if err := store.SetPausedMount(volDir, m2ID, true); err != nil {
		t.Fatal(err)
	}
	body := "reclaimed from m1 worktree\n" + strings.Repeat("k", 2048)
	write(t, f1, "shared/doc.txt", body)
	s1 := &Session{
		Folder:  f1,
		MountID: m1ID,
		Store:   st,
		Device:  config.Device{ID: "dev-s", Name: "s", Author: "s@test"},
		Backend: be,
	}
	cycle(t, s1)
	if st.HasBlob(sha(body)) {
		t.Fatalf("expected blob reclaimed after m1 cycle")
	}

	// Unpause m2 and run completely offline (Backend == nil).
	if err := store.SetPausedMount(volDir, m2ID, false); err != nil {
		t.Fatal(err)
	}
	s2 := &Session{
		Folder:  f2,
		MountID: m2ID,
		Store:   st,
		Device:  config.Device{ID: "dev-s", Name: "s", Author: "s@test"},
	}
	res := cycle(t, s2)
	if res.Materialized == 0 {
		t.Fatalf("expected m2 offline cycle to materialize from m1 worktree: %+v", res)
	}
	if got := read(t, f2, "shared/doc.txt"); got != body {
		t.Fatalf("f2 shared/doc.txt = %q, want %q", got, body)
	}
}

func TestStorageV2_ColdJoin501SnapshotWithHeaderFallsBackToPull(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	body := "pulled via fallback when snapshot returns 501 with X-Bdrive-Snapshot\n"
	blobSHA := sha(body)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	const hubID = "11112222-3333-4444-8555-666677770501"
	var mu sync.Mutex
	var snapHits, pullHits int
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/" + hubID + "/scope":
			http.NotFound(w, r)
		case "/api/p/" + hubID + "/sync/snapshot":
			mu.Lock()
			snapHits++
			mu.Unlock()
			w.Header().Set("X-Bdrive-Snapshot", "1")
			http.Error(w, "op store unavailable on this server", http.StatusNotImplemented)
		case "/api/p/" + hubID + "/sync/pull":
			mu.Lock()
			pullHits++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(remote.PullOpsPage{
				Ops: []journal.Op{{
					Seq:     1,
					Lamport: 1,
					Time:    t0,
					Device:  "peer-1",
					Kind:    journal.KindPut,
					Path:    "fallback.md",
					Blob:    blobSHA,
					Size:    int64(len(body)),
					Mode:    0o644,
				}},
				NextSeq: 5,
				HasMore: false,
			})
		case "/api/p/" + hubID + "/store/object":
			if r.URL.Query().Get("key") == "blobs/"+blobSHA {
				_, _ = w.Write([]byte(body))
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-snap501"}); err != nil {
		t.Fatal(err)
	}
	be, err := remote.Open(context.Background(), hub.URL+"/p/"+hubID)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	joiner := newDevice(t, "joiner-501", be)
	res := cycle(t, joiner)
	if res.Offline {
		t.Fatalf("expected /sync/pull fallback instead of offline: %v", res.OfflineErr)
	}
	if res.PulledOps != 1 {
		t.Fatalf("PulledOps = %d, want 1", res.PulledOps)
	}
	if got := read(t, joiner.Folder, "fallback.md"); got != body {
		t.Fatalf("fallback.md = %q, want %q", got, body)
	}
	mu.Lock()
	defer mu.Unlock()
	if snapHits != 1 || pullHits != 1 {
		t.Fatalf("snapHits=%d pullHits=%d, want 1 and 1", snapHits, pullHits)
	}
}

func TestStorageV2_SessionLogEntriesOrdering_CausalVsDisplay(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	t.Run("OnlineCausalOrderForRestoreRespectsLamportOverSkewedClock", func(t *testing.T) {
		base := sharedRemote(t)
		shaA := sha("version A")
		shaB := sha("version B")
		shaC := sha("version C")

		// A has a skewed clock +10m in the future, B and C follow causally via Lamport.
		opA := journal.Op{Seq: 1, Lamport: 1, Time: t0.Add(10 * time.Minute), Device: "dev-skewed", Kind: journal.KindPut, Path: "doc.md", Blob: shaA, Size: 9}
		opB := journal.Op{Seq: 1, Lamport: 2, Time: t0.Add(1 * time.Minute), Device: "dev-peer", Kind: journal.KindPut, Path: "doc.md", Blob: shaB, Size: 9}
		opC := journal.Op{Seq: 2, Lamport: 3, Time: t0.Add(2 * time.Minute), Device: "dev-peer", Kind: journal.KindPut, Path: "doc.md", Blob: shaC, Size: 9}

		hb := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				// Return hub wall-clock newest-first order: A, C, B.
				return remote.HistoryPage{Ops: []journal.Op{opA, opC, opB}, HasCausalOrder: true}, nil
			},
		}
		s := newDevice(t, "dev-local", hb)
		got, err := SessionLogEntries(context.Background(), s, "doc.md", false, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 3 || got[0].Blob != shaC || got[1].Blob != shaB || got[2].Blob != shaA {
			t.Fatalf("causal restore order = [%s, %s, %s], want [C=%s, B=%s, A=%s]",
				shortSha(got[0].Blob), shortSha(got[1].Blob), shortSha(got[2].Blob), shortSha(shaC), shortSha(shaB), shortSha(shaA))
		}
	})

	t.Run("OfflineFallbackLimitAppliesAfterDisplaySort", func(t *testing.T) {
		s := newDevice(t, "dev-off", nil)
		shaOlderClock := sha("higher lamport, older clock")
		shaNewerClock := sha("lower lamport, newer clock")

		if err := s.Store.AppendOps("dev-off", []journal.Op{
			// Lamport 1 but newest wall-clock & edit time.
			{Seq: 1, Lamport: 1, Time: t0.Add(10 * time.Minute), Mtime: t0.Add(10 * time.Minute), Device: "dev-off", Kind: journal.KindPut, Path: "newest-display.md", Blob: shaNewerClock, Size: 5},
			// Lamport 2 but older wall-clock & edit time.
			{Seq: 2, Lamport: 2, Time: t0.Add(1 * time.Minute), Mtime: t0.Add(1 * time.Minute), Device: "dev-off", Kind: journal.KindPut, Path: "older-display.md", Blob: shaOlderClock, Size: 5},
		}); err != nil {
			t.Fatal(err)
		}

		got, err := SessionLogEntries(context.Background(), s, "", false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Path != "newest-display.md" {
			t.Fatalf("offline log -n 1 = %+v, want newest-display.md", got)
		}
	})

	t.Run("SameLamportSameSecondNanoTieBreakAndLegacyFallback", func(t *testing.T) {
		base := sharedRemote(t)
		shaEarly := sha("same second earlier ns")
		shaLate := sha("same second later ns")

		// Same Lamport and same whole second, only nanoseconds break ties (zzz comes before aaa in time,
		// so device-id order would invert it if nanoseconds were lost).
		opEarly := journal.Op{Seq: 1, Lamport: 5, Time: t0.Add(100 * time.Millisecond), Device: "dev-zzz", Kind: journal.KindPut, Path: "ns.md", Blob: shaEarly, Size: 2}
		opLate := journal.Op{Seq: 1, Lamport: 5, Time: t0.Add(500 * time.Millisecond), Device: "dev-aaa", Kind: journal.KindPut, Path: "ns.md", Blob: shaLate, Size: 2}

		hb := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				return remote.HistoryPage{Ops: []journal.Op{opEarly, opLate}, HasCausalOrder: true}, nil
			},
		}
		s := newDevice(t, "dev-ns", hb)
		got, err := SessionLogEntries(context.Background(), s, "ns.md", false, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Blob != shaLate || got[1].Blob != shaEarly {
			t.Fatalf("nano tie-break = [%s, %s], want [late=%s, early=%s]",
				shortSha(got[0].Blob), shortSha(got[1].Blob), shortSha(shaLate), shortSha(shaEarly))
		}

		// Legacy v0.20 hub (Lamport=0, HasCausalOrder=false) with limit==0 must fall back to local journal.
		legacyHB := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				return remote.HistoryPage{
					Ops: []journal.Op{
						{Seq: 1, Lamport: 0, Time: t0.Add(10 * time.Minute), Device: "dev-skewed", Kind: journal.KindPut, Path: "ns.md", Blob: shaEarly, Size: 2},
					},
					HasCausalOrder: false,
				}, nil
			},
		}
		sLegacy := newDevice(t, "dev-leg", legacyHB)
		if err := sLegacy.Store.AppendOps("dev-leg", []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0.Add(10 * time.Minute), Device: "dev-skewed", Kind: journal.KindPut, Path: "ns.md", Blob: shaEarly, Size: 2},
			{Seq: 2, Lamport: 2, Time: t0.Add(1 * time.Minute), Device: "dev-leg", Kind: journal.KindPut, Path: "ns.md", Blob: shaLate, Size: 2},
		}); err != nil {
			t.Fatal(err)
		}
		gotFallback, err := SessionLogEntries(context.Background(), sLegacy, "ns.md", false, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotFallback) != 2 || gotFallback[0].Blob != shaLate {
			t.Fatalf("legacy fallback causal order = [%s, %s], want local Lamport winner first",
				shortSha(gotFallback[0].Blob), shortSha(gotFallback[1].Blob))
		}
	})

	t.Run("PartialLamportWithoutOpTimeFallsBackForRestore", func(t *testing.T) {
		base := sharedRemote(t)
		shaEarly := sha("partial lamport early")
		shaLate := sha("partial lamport late")

		// Hub omitted op_time/header so HasCausalOrder is false even though Lamport > 0 is populated.
		// Remote order returned wrong device tie-break because whole-second Time lost nanoseconds.
		partialHB := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				return remote.HistoryPage{
					Ops: []journal.Op{
						{Seq: 1, Lamport: 5, Time: t0, Device: "dev-zzz", Kind: journal.KindPut, Path: "partial.md", Blob: shaEarly, Size: 2},
						{Seq: 1, Lamport: 5, Time: t0, Device: "dev-aaa", Kind: journal.KindPut, Path: "partial.md", Blob: shaLate, Size: 2},
					},
					HasCausalOrder: false,
				}, nil
			},
		}
		s := newDevice(t, "dev-part", partialHB)
		if err := s.Store.AppendOps("dev-part", []journal.Op{
			{Seq: 1, Lamport: 5, Time: t0.Add(100 * time.Millisecond), Device: "dev-zzz", Kind: journal.KindPut, Path: "partial.md", Blob: shaEarly, Size: 2},
			{Seq: 1, Lamport: 5, Time: t0.Add(500 * time.Millisecond), Device: "dev-aaa", Kind: journal.KindPut, Path: "partial.md", Blob: shaLate, Size: 2},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := SessionLogEntries(context.Background(), s, "partial.md", false, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Blob != shaLate || got[1].Blob != shaEarly {
			t.Fatalf("partial fallback order = [%s, %s], want local sub-second winner [late=%s, early=%s]",
				shortSha(got[0].Blob), shortSha(got[1].Blob), shortSha(shaLate), shortSha(shaEarly))
		}
	})

	t.Run("OnlineLimitSortsSameCommitSecondByMtimeAcrossPages", func(t *testing.T) {
		base := sharedRemote(t)
		shaOlderMtime := sha("older mtime committed last")
		shaNewerMtime := sha("newer mtime same commit second")

		// Page 1 returns ops committed at t0 (hub orders dev-zzz before dev-aaa by reverse journal.Less).
		// Page 2 holds another op in the same commit-second whose Mtime is actually newest!
		opCommittedAfter := journal.Op{
			Seq: 2, Lamport: 2, Time: t0, Mtime: t0.Add(-5 * time.Minute),
			Device: "dev-zzz", Kind: journal.KindPut, Path: "old-edit.md", Blob: shaOlderMtime, Size: 3,
		}
		opNewerWriteSameSec := journal.Op{
			Seq: 1, Lamport: 1, Time: t0, Mtime: t0.Add(-10 * time.Second),
			Device: "dev-aaa", Kind: journal.KindPut, Path: "new-edit.md", Blob: shaNewerMtime, Size: 3,
		}
		opPrevSec := journal.Op{
			Seq: 1, Lamport: 0, Time: t0.Add(-2 * time.Second), Mtime: t0.Add(-2 * time.Second),
			Device: "dev-aaa", Kind: journal.KindPut, Path: "older.md", Blob: sha("prev sec"), Size: 3,
		}

		hb := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				if req.Limit < 500 {
					return remote.HistoryPage{}, fmt.Errorf("expected full lookahead page limit 500, got %d", req.Limit)
				}
				switch req.Cursor {
				case "":
					return remote.HistoryPage{
						Ops:             []journal.Op{opCommittedAfter},
						NextCursor:      "p2",
						HasCausalOrder:  true,
						HasDisplayOrder: true,
					}, nil
				case "p2":
					return remote.HistoryPage{
						Ops:             []journal.Op{opNewerWriteSameSec, opPrevSec},
						NextCursor:      "p3",
						HasCausalOrder:  true,
						HasDisplayOrder: true,
					}, nil
				default:
					return remote.HistoryPage{}, fmt.Errorf("unexpected extra page fetch cursor=%q after leaving commit-second", req.Cursor)
				}
			},
		}
		s := newDevice(t, "dev-log-mtime", hb)
		got, err := SessionLogEntries(context.Background(), s, "", false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Path != "new-edit.md" {
			t.Fatalf("online log -n 1 = %+v, want new-edit.md ordered first by Mtime", got)
		}
	})

	t.Run("LegacyHubLimitFallsBackToLocalDisplayOrder", func(t *testing.T) {
		base := sharedRemote(t)
		// Legacy hub omits op_time/mtime/header so HasCausalOrder == false, and sorts wrong at same commit second.
		legacyHB := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				return remote.HistoryPage{
					Ops: []journal.Op{
						{Seq: 1, Lamport: 0, Time: t0, Device: "dev-zzz", Kind: journal.KindPut, Path: "old-edit.md", Blob: sha("old")},
						{Seq: 1, Lamport: 0, Time: t0, Device: "dev-aaa", Kind: journal.KindPut, Path: "new-edit.md", Blob: sha("new")},
					},
					HasCausalOrder: false,
				}, nil
			},
		}
		s := newDevice(t, "dev-legacy-limit", legacyHB)
		if err := s.Store.AppendOps("dev-legacy-limit", []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Mtime: t0.Add(-5 * time.Minute), Device: "dev-zzz", Kind: journal.KindPut, Path: "old-edit.md", Blob: sha("old")},
			{Seq: 2, Lamport: 2, Time: t0, Mtime: t0.Add(-10 * time.Second), Device: "dev-aaa", Kind: journal.KindPut, Path: "new-edit.md", Blob: sha("new")},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := SessionLogEntries(context.Background(), s, "", false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Path != "new-edit.md" {
			t.Fatalf("legacy limit=1 fallback = %+v, want new-edit.md by local Mtime", got)
		}
	})

	t.Run("PaginationCapReturnsErrorInsteadOfPartialHistory", func(t *testing.T) {
		base := sharedRemote(t)
		var pages int
		capHB := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				pages++
				return remote.HistoryPage{
					Ops:            []journal.Op{{Seq: int64(pages), Lamport: int64(pages), Time: t0.Add(-time.Duration(pages) * time.Second), Device: "peer", Kind: journal.KindPut, Path: "huge.md"}},
					NextCursor:     fmt.Sprintf("cur-%d", pages),
					HasCausalOrder: true,
				}, nil
			},
		}
		s := newDevice(t, "dev-cap", capHB)
		if err := s.Store.AppendOps("dev-cap", []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Device: "dev-cap", Kind: journal.KindPut, Path: "huge.md", Blob: sha("local")},
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := SessionLogEntries(context.Background(), s, "huge.md", false, 0); err == nil {
			t.Fatalf("expected explicit pagination error when NextCursor exceeds maxHistoryPages, got nil")
		}
	})

	t.Run("CausalWithoutDisplayMetadataFallsBackForPositiveLimit", func(t *testing.T) {
		base := sharedRemote(t)
		hb := &mockHistoryBackend{
			Backend: base,
			fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
				return remote.HistoryPage{
					Ops: []journal.Op{
						{Seq: 1, Lamport: 1, Time: t0, Device: "dev-zzz", Kind: journal.KindPut, Path: "old-edit.md", Blob: sha("old")},
						{Seq: 2, Lamport: 2, Time: t0, Device: "dev-aaa", Kind: journal.KindPut, Path: "new-edit.md", Blob: sha("new")},
					},
					HasCausalOrder:  true,
					HasDisplayOrder: false,
				}, nil
			},
		}
		s := newDevice(t, "dev-disp-fb", hb)
		if err := s.Store.AppendOps("dev-disp-fb", []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Mtime: t0.Add(-5 * time.Minute), Device: "dev-zzz", Kind: journal.KindPut, Path: "old-edit.md", Blob: sha("old")},
			{Seq: 2, Lamport: 2, Time: t0, Mtime: t0.Add(-10 * time.Second), Device: "dev-aaa", Kind: journal.KindPut, Path: "new-edit.md", Blob: sha("new")},
		}); err != nil {
			t.Fatal(err)
		}
		got, err := SessionLogEntries(context.Background(), s, "", false, 1)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 || got[0].Path != "new-edit.md" {
			t.Fatalf("positive limit without HasDisplayOrder = %+v, want local Mtime winner new-edit.md", got)
		}
	})
}

func TestStorageV2_OpenVersionBytesVerifiesDigest(t *testing.T) {
	be := sharedRemote(t)
	s := newDevice(t, "dev-ovb", be)
	wantBytes := []byte("authentic version content")
	wantSHA := sha(string(wantBytes))

	// Upload authentic blob remotely ONLY (not in local .bdrive/blobs yet).
	if err := be.Put(context.Background(), "blobs/"+wantSHA, bytes.NewReader(wantBytes), int64(len(wantBytes))); err != nil {
		t.Fatal(err)
	}

	// Plant a corrupted file at the local blob path; OpenVersionBytes must reject the corrupt
	// local file (and still fail closed because OpenBlob hits the corrupt file unless replaced).
	blobPath := s.Store.BlobPath(wantSHA)
	if err := os.MkdirAll(filepath.Dir(blobPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(blobPath, []byte("tampered mid-read"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := s.OpenVersionBytes(context.Background(), "doc.md", wantSHA, 1<<20); err == nil {
		t.Fatalf("expected hash mismatch error on tampered blob, got %q", got)
	}

	// Removing the tampered blob lets OpenVersionBytes fetch and verify authentic bytes from the hub.
	_ = os.Remove(blobPath)
	got, err := s.OpenVersionBytes(context.Background(), "doc.md", wantSHA, 1<<20)
	if err != nil {
		t.Fatalf("OpenVersionBytes authentic: %v", err)
	}
	if !bytes.Equal(got, wantBytes) {
		t.Fatalf("OpenVersionBytes = %q, want %q", got, wantBytes)
	}
}

func TestStorageV2_MergeReadBlobVerifiesDigest(t *testing.T) {
	want := []byte("authentic three-way merge base\n")
	wantSHA := sha(string(want))
	be := sharedRemote(t)
	s := newDevice(t, "dev-mrb", be)

	if err := be.Put(context.Background(), "blobs/"+wantSHA, bytes.NewReader(want), int64(len(want))); err != nil {
		t.Fatal(err)
	}
	// Worktree holds corrupted content while .bdrive/blobs/ lacks wantSHA.
	write(t, s.Folder, "note.md", "corrupted worktree content")
	if err := s.Store.AppendOps("dev-mrb", []journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: "dev-mrb",
		Kind: journal.KindPut, Path: "note.md", Blob: wantSHA, Size: int64(len(want)), Mode: 0o644,
	}}); err != nil {
		t.Fatal(err)
	}

	// (a) Offline: worktree hash mismatch must refuse corrupted local bytes.
	savedBE := s.Backend
	s.Backend = nil
	if got, ok := s.readBlob(wantSHA, 1<<20); ok {
		t.Fatalf("offline readBlob accepted hash-mismatched worktree bytes: %q", got)
	}

	// (a2) Online: falls through to hub and returns SHA-256 verified bytes.
	s.Backend = savedBE
	got, ok := s.readBlob(wantSHA, 1<<20)
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("online readBlob after worktree mismatch = (%q, %v), want (%q, true)", got, ok, want)
	}

	// (b) Worktree overwritten past max (without immutable .bdrive/blobs entry): falls through to hub's small blob.
	write(t, s.Folder, "note.md", strings.Repeat("X", 256))
	got, ok = s.readBlob(wantSHA, int64(len(want)))
	if !ok || !bytes.Equal(got, want) {
		t.Fatalf("online readBlob after oversized worktree = (%q, %v), want (%q, true)", got, ok, want)
	}

	// (c) Immutable local blob exceeding max returns false cleanly.
	big := bytes.Repeat([]byte("Z"), 128)
	bigSHA, _, err := s.Store.PutBlobBytes(big)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := s.readBlob(bigSHA, 64); ok {
		t.Fatalf("readBlob should reject immutable blob exceeding max, got %d bytes", len(got))
	}
}

func TestStorageV2_SnapshotPreservesDeleteTombstoneAgainstStaleOfflinePut(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	keepBody := "live file kept on hub\n"
	keepSHA := sha(keepBody)
	staleBody := "stale offline resurrection attempt\n"
	staleSHA := sha(staleBody)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	const hubID = "11112222-3333-4444-8555-666677770502"
	var mu sync.Mutex
	var deliverStalePull bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/" + hubID + "/scope":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"scope":"tag-tomb"}`)
		case "/api/p/" + hubID + "/sync/snapshot":
			w.Header().Set("X-Bdrive-Snapshot", "1")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(remote.SyncSnapshotPage{
				Ops: []journal.Op{
					{Seq: 9, Lamport: 9, Time: t0, Device: "peer-a", Kind: journal.KindPut, Path: "keep.md", Blob: keepSHA, Size: int64(len(keepBody)), Mode: 0o644},
					{Seq: 10, Lamport: 10, Time: t0.Add(time.Second), Device: "peer-a", Kind: journal.KindDelete, Path: "gone.md"},
				},
				Seq:        10,
				MaxLamport: 10,
				ScopeTag:   "tag-tomb",
				HasMore:    false,
			})
		case "/api/p/" + hubID + "/sync/pull":
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			sendStale := deliverStalePull
			mu.Unlock()
			var ops []journal.Op
			nextSeq := int64(10)
			if sendStale {
				nextSeq = 11
				ops = []journal.Op{{
					Seq: 1, Lamport: 2, Time: t0.Add(2 * time.Minute),
					Device: "peer-offline", Kind: journal.KindPut, Path: "gone.md",
					Blob: staleSHA, Size: int64(len(staleBody)), Mode: 0o644,
				}}
			}
			_ = json.NewEncoder(w).Encode(remote.PullOpsPage{Ops: ops, NextSeq: nextSeq, HasMore: false, ScopeTag: "tag-tomb"})
		case "/api/p/" + hubID + "/store/object":
			switch r.URL.Query().Get("key") {
			case "blobs/" + keepSHA:
				_, _ = w.Write([]byte(keepBody))
			case "blobs/" + staleSHA:
				_, _ = w.Write([]byte(staleBody))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-tomb"}); err != nil {
		t.Fatal(err)
	}
	be, err := remote.Open(context.Background(), hub.URL+"/p/"+hubID)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	joiner := newDevice(t, "joiner-tomb", be)
	res1 := cycle(t, joiner)
	if res1.Offline {
		t.Fatalf("snapshot join offline: %v", res1.OfflineErr)
	}
	if read(t, joiner.Folder, "keep.md") != keepBody {
		t.Fatalf("keep.md mismatch after snapshot")
	}
	if exists(t, joiner.Folder, "gone.md") {
		t.Fatalf("gone.md exists right after snapshot join")
	}

	// Now offline peer pushes a lower-Lamport put (Lamport 2 < delete Lamport 10).
	mu.Lock()
	deliverStalePull = true
	mu.Unlock()
	res2 := cycle(t, joiner)
	if res2.Offline {
		t.Fatalf("second cycle offline: %v", res2.OfflineErr)
	}
	if exists(t, joiner.Folder, "gone.md") {
		t.Fatalf("stale offline put resurrected deleted file gone.md")
	}
	if read(t, joiner.Folder, "keep.md") != keepBody {
		t.Fatalf("keep.md changed unexpectedly")
	}
}

func TestStorageV2_ColdJoinPreservesMtimeForStale(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	refBody := "reference spec content\n"
	guideBody := "guide referencing src/ref.md\n"
	refSHA := sha(refBody)
	guideSHA := sha(guideBody)

	now := time.Now().UTC().Truncate(time.Second)
	// Commit order is inverted from Mtime: src/ref.md was committed later (now-1h)
	// than docs/guide.md (now-2h), while its file Mtime is older (now-10d < now-5d).
	ops := []journal.Op{
		{
			Seq: 1, Lamport: 1, Time: now.Add(-2 * time.Hour), Mtime: now.Add(-5 * 24 * time.Hour),
			Device: "peer-a", Kind: journal.KindPut, Path: "docs/guide.md",
			Blob: guideSHA, Size: int64(len(guideBody)), Mode: 0o644,
		},
		{
			Seq: 2, Lamport: 2, Time: now.Add(-1 * time.Hour), Mtime: now.Add(-10 * 24 * time.Hour),
			Device: "peer-a", Kind: journal.KindPut, Path: "src/ref.md",
			Blob: refSHA, Size: int64(len(refBody)), Mode: 0o644,
		},
	}

	const hubID = "11112222-3333-4444-8555-666677770503"
	var serveSnapshot atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/" + hubID + "/scope":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"scope":"tag-mtime"}`)
		case "/api/p/" + hubID + "/sync/snapshot":
			if !serveSnapshot.Load() {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("X-Bdrive-Snapshot", "1")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(remote.SyncSnapshotPage{
				Ops:        ops,
				Seq:        2,
				MaxLamport: 2,
				ScopeTag:   "tag-mtime",
				HasMore:    false,
			})
		case "/api/p/" + hubID + "/sync/pull":
			w.Header().Set("Content-Type", "application/json")
			afterSeq := r.URL.Query().Get("after_seq")
			var out []journal.Op
			if afterSeq == "" || afterSeq == "0" {
				out = ops
			}
			_ = json.NewEncoder(w).Encode(remote.PullOpsPage{Ops: out, NextSeq: 2, HasMore: false, ScopeTag: "tag-mtime"})
		case "/api/p/" + hubID + "/store/object":
			switch r.URL.Query().Get("key") {
			case "blobs/" + refSHA:
				_, _ = w.Write([]byte(refBody))
			case "blobs/" + guideSHA:
				_, _ = w.Write([]byte(guideBody))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()

	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "tok-mtime"}); err != nil {
		t.Fatal(err)
	}
	be, err := remote.Open(context.Background(), hub.URL+"/p/"+hubID)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	// 1. Incremental pull joiner (no /sync/snapshot header -> /sync/pull).
	puller := newDevice(t, "joiner-pull", be)
	if res := cycle(t, puller); res.Offline {
		t.Fatalf("pull join offline: %v", res.OfflineErr)
	}

	// 2. Snapshot cold-joiner (/sync/snapshot enabled).
	serveSnapshot.Store(true)
	snapper := newDevice(t, "joiner-snap", be)
	if res := cycle(t, snapper); res.Offline {
		t.Fatalf("snapshot join offline: %v", res.OfflineErr)
	}

	pullTimes, err := puller.Store.PathDisplayTimes()
	if err != nil {
		t.Fatalf("pull PathDisplayTimes: %v", err)
	}
	snapTimes, err := snapper.Store.PathDisplayTimes()
	if err != nil {
		t.Fatalf("snap PathDisplayTimes: %v", err)
	}
	for _, p := range []string{"src/ref.md", "docs/guide.md"} {
		if !pullTimes[p].Equal(snapTimes[p]) {
			t.Fatalf("PathDisplayTimes[%s]: pull=%v snap=%v, want equal", p, pullTimes[p], snapTimes[p])
		}
	}
	if !snapTimes["src/ref.md"].Before(snapTimes["docs/guide.md"]) {
		t.Fatalf("expected src/ref.md (%v) before docs/guide.md (%v) so guide is not marked stale",
			snapTimes["src/ref.md"], snapTimes["docs/guide.md"])
	}
}

func TestStorageV2_SessionLogEntriesSendsExactForPath(t *testing.T) {
	base := sharedRemote(t)
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	opPreMove := journal.Op{Seq: 1, Lamport: 1, Time: t0, Mtime: t0, Device: "peer", Kind: journal.KindPut, Path: "new.md", Link: "pre-link", Mode: 0o777}
	opAncestor := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Minute), Mtime: t0.Add(time.Minute), Device: "peer", Kind: journal.KindPut, Path: "old.md", Blob: sha("old"), Size: 3}
	opMovedIn := journal.Op{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Minute), Mtime: t0.Add(2 * time.Minute), Device: "peer", Kind: journal.KindPut, Path: "new.md", Blob: sha("old"), Size: 3}

	var sawExact bool
	hb := &mockHistoryBackend{
		Backend: base,
		fn: func(req remote.HistoryRequest) (remote.HistoryPage, error) {
			if req.Path == "new.md" {
				if req.ExactPath {
					sawExact = true
					return remote.HistoryPage{
						Ops:             []journal.Op{opMovedIn, opPreMove},
						HasCausalOrder:  true,
						HasDisplayOrder: true,
					}, nil
				}
				return remote.HistoryPage{
					Ops:             []journal.Op{opMovedIn, opAncestor},
					HasCausalOrder:  true,
					HasDisplayOrder: true,
				}, nil
			}
			return remote.HistoryPage{HasCausalOrder: true, HasDisplayOrder: true}, nil
		},
	}
	s := newDevice(t, "dev-exact-path", hb)

	dispOps, err := SessionDisplayLogEntries(context.Background(), s, "new.md", 0)
	if err != nil {
		t.Fatalf("SessionDisplayLogEntries: %v", err)
	}
	if !sawExact {
		t.Fatalf("expected HistoryRequest.ExactPath=true for path query")
	}
	if len(dispOps) != 2 || dispOps[0].Seq != 3 || dispOps[1].Seq != 1 {
		t.Fatalf("display exact log ops = %+v, want [Seq 3, Seq 1]", dispOps)
	}

	sawExact = false
	sessOps, err := SessionLogEntries(context.Background(), s, "new.md", false, 0)
	if err != nil {
		t.Fatalf("SessionLogEntries: %v", err)
	}
	if !sawExact {
		t.Fatalf("expected SessionLogEntries to send ExactPath=true for path query")
	}
	if len(sessOps) != 2 || sessOps[0].Seq != 3 || sessOps[1].Seq != 1 {
		t.Fatalf("session exact log ops = %+v, want [Seq 3, Seq 1]", sessOps)
	}
}
