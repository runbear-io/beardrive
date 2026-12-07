package webapp

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/reearth/ygo/crdt"
	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/syncer"
)

func benchStats(durs []time.Duration) (p50, p95, maxD float64) {
	s := slices.Clone(durs)
	slices.Sort(s)
	n := len(s)
	if n == 0 {
		return 0, 0, 0
	}
	p50 = s[n/2].Seconds() * 1000
	p95 = s[(n*95)/100].Seconds() * 1000
	maxD = s[n-1].Seconds() * 1000
	return p50, p95, maxD
}

func (b *countBackend) totals() (gets, puts, lists int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.gets {
		gets += c
	}
	for _, c := range b.puts {
		puts += c
	}
	return gets, puts, b.lists
}

// Bench-V2-2: 10,000 files / 500,000 ops / 1,000 moves large-project read path
// under S2 SQL-authoritative OpStore. Measures tree (cold + 304 + after push),
// history (n=7 after push), file read, render (200 + 304), alloc_kb_per_op,
// and object-storage calls (expect 0 journal gets/lists after backfill).
func TestBenchV2_LargeProjectReadsAndMemory(t *testing.T) {
	if os.Getenv("BDRIVE_RUN_BENCH") == "" {
		t.Skip("set BDRIVE_RUN_BENCH=1 to run")
	}
	const (
		numFiles   = 10000
		numOps     = 500000
		numMoves   = 1000
		numDevices = 8
	)

	var cb *countBackend
	srv, p, root := newHub(t, true, func(be remote.Backend) remote.Backend {
		cb = newCountBackend(be)
		return cb
	})
	dir := filepath.Join(root, p.ID)
	_ = newFakeRemoteAt(t, dir)
	content := "# Retro\n\nretro file content line\n"
	blob := testSHA(content)
	if err := os.WriteFile(filepath.Join(dir, "blobs", blob), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	perDev := make([][]journal.Op, numDevices)
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	var lam int64
	seq := make([]int64, numDevices)
	for i := 0; i < numOps; i++ {
		d := i % numDevices
		lam++
		seq[d]++
		path := fmt.Sprintf("projects/dir-%03d/file-%05d.md", (i%numFiles)/50, i%numFiles)
		op := journal.Op{
			Seq: seq[d], Lamport: lam, Time: t0.Add(time.Duration(i) * time.Millisecond),
			Device: fmt.Sprintf("dev%d", d), Author: "bench@test",
			Kind: journal.KindPut, Path: path, Blob: blob, Size: int64(len(content)), Mode: 0o644,
		}
		if i > numFiles && i < numFiles+numMoves {
			oldP := fmt.Sprintf("projects/dir-%03d/old-%05d.md", (i%numFiles)/50, i%numFiles)
			perDev[d] = append(perDev[d], journal.Op{
				Seq: seq[d], Lamport: lam, Time: op.Time, Device: op.Device, Author: op.Author,
				Kind: journal.KindDelete, Path: oldP,
			})
			lam++
			seq[d]++
			op.Seq, op.Lamport = seq[d], lam
			op.Time = op.Time.Add(500 * time.Microsecond)
		}
		perDev[d] = append(perDev[d], op)
	}
	targetPath := "projects/incident/retro.md"
	for i := 0; i < 30; i++ {
		lam++
		seq[0]++
		perDev[0] = append(perDev[0], journal.Op{
			Seq: seq[0], Lamport: lam, Time: t0.Add(time.Duration(numOps+i) * time.Second),
			Device: "dev0", Author: "bench@test", Kind: journal.KindPut,
			Path: targetPath, Blob: blob, Size: int64(len(content)), Mode: 0o644,
		})
	}
	for d := 0; d < numDevices; d++ {
		data, err := journal.Marshal(perDev[d])
		if err != nil {
			t.Fatal(err)
		}
		writeFileT(t, filepath.Join(dir, "journal", fmt.Sprintf("dev%d.jsonl", d)), data)
	}

	h := srv.Handler()
	treeURL := "/api/p/" + p.ID + "/tree?slim=1"
	histURL := "/api/p/" + p.ID + "/history?path=" + targetPath + "&n=7"
	fileURL := "/api/p/" + p.ID + "/file?path=" + targetPath
	renderURL := "/api/p/" + p.ID + "/render?path=" + targetPath

	// Trigger initial backfill once, then measure warm S2 operations.
	bfStart := time.Now()
	rec0 := get(t, h, treeURL)
	if rec0.Code != 200 {
		t.Fatalf("warm tree: %d %s", rec0.Code, rec0.Body.String())
	}
	bfDur := time.Since(bfStart)
	treeBytes := rec0.Body.Len()
	etag := rec0.Header().Get("ETag")
	if recH0 := get(t, h, histURL); recH0.Code != 200 {
		t.Fatalf("warm history: %d %s", recH0.Code, recH0.Body.String())
	}

	var pushSeq int64 = seq[1]
	pushTail := func(path string) {
		lam++
		pushSeq++
		raw, _ := journal.Marshal([]journal.Op{{
			Seq: pushSeq, Lamport: lam, Time: t0.Add(time.Duration(lam) * time.Second),
			Device: "dev1", Author: "bench@test", Kind: journal.KindPut,
			Path: path, Blob: blob, Size: int64(len(content)), Mode: 0o644,
		}})
		req := httptest.NewRequest("POST", "/api/p/"+p.ID+"/sync/push", bytes.NewReader(jsonlToSyncPushBody(string(raw))))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Bdrive-Device", "dev1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("sync/push tail: %d %s", rec.Code, rec.Body.String())
		}
	}

	srv.bgWG.Wait()

	measureWithSetup := func(label string, iters int, setup, fn func(i int)) {
		runtime.GC()
		var ms0, ms1 runtime.MemStats
		runtime.ReadMemStats(&ms0)
		var fnGets, fnLists int
		durs := make([]time.Duration, iters)
		for i := 0; i < iters; i++ {
			if setup != nil {
				setup(i)
			}
			gStart, _, lStart := cb.totals()
			st := time.Now()
			fn(i)
			durs[i] = time.Since(st)
			gEnd, _, lEnd := cb.totals()
			fnGets += gEnd - gStart
			fnLists += lEnd - lStart
		}
		runtime.ReadMemStats(&ms1)
		p50, p95, maxD := benchStats(durs)
		allocKB := float64(ms1.TotalAlloc-ms0.TotalAlloc) / float64(iters) / 1024.0
		t.Logf("BENCHV2_2 metric=%s iters=%d p50_ms=%.2f p95_ms=%.2f max_ms=%.2f alloc_kb_per_op=%.1f obj_gets=%d obj_lists=%d",
			label, iters, p50, p95, maxD, allocKB, fnGets, fnLists)
	}

	measureWithSetup("tree_slim_304_steady", 10, nil, func(i int) {
		req := httptest.NewRequest("GET", treeURL, nil)
		req.Header.Set("If-None-Match", etag)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("tree 304: %d", rec.Code)
		}
	})

	measureWithSetup("tree_slim_200_after_push", 10, func(i int) {
		pushTail(fmt.Sprintf("projects/dir-000/file-%05d.md", 1))
	}, func(i int) {
		rec := get(t, h, treeURL)
		if rec.Code != 200 {
			t.Fatalf("tree after push: %d", rec.Code)
		}
	})

	measureWithSetup("history_path_n7_after_push", 10, func(i int) {
		pushTail(fmt.Sprintf("projects/dir-001/file-%05d.md", 100+i))
	}, func(i int) {
		rec := get(t, h, histURL)
		if rec.Code != 200 {
			t.Fatalf("history: %d %s", rec.Code, rec.Body.String())
		}
	})

	measureWithSetup("file_read_10k_proj", 10, nil, func(i int) {
		rec := get(t, h, fileURL)
		if rec.Code != 200 {
			t.Fatalf("file read: %d", rec.Code)
		}
	})

	var renderTag string
	measureWithSetup("render_cold_200_10k_proj", 10, nil, func(i int) {
		rec := get(t, h, renderURL)
		if rec.Code != 200 {
			t.Fatalf("render cold: %d", rec.Code)
		}
		renderTag = rec.Header().Get("ETag")
	})

	measureWithSetup("render_304_etag_hit", 10, nil, func(i int) {
		req := httptest.NewRequest("GET", renderURL, nil)
		req.Header.Set("If-None-Match", renderTag)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotModified {
			t.Fatalf("render 304: %d", rec.Code)
		}
	})

	t.Logf("BENCHV2_2 dataset files=%d ops=%d moves=%d tree_json_bytes=%d initial_backfill_ms=%.1f",
		numFiles, numOps, numMoves, treeBytes, bfDur.Seconds()*1000)
}

// Bench-V2-3: Full syncer.Session.Cycle over real httptest.NewServer + HTTP OpSyncer
// with real blob uploads/downloads, measuring both initial 10k-op peer bootstrap
// and 5x20 incremental push+pull cycles vs archive IO.
func TestBenchV2_SyncV2PushPullAndStorageIO(t *testing.T) {
	if os.Getenv("BDRIVE_RUN_BENCH") == "" {
		t.Skip("set BDRIVE_RUN_BENCH=1 to run")
	}
	var cb *countBackend
	srv, p, root := newHub(t, true, func(be remote.Backend) remote.Backend {
		cb = newCountBackend(be)
		return cb
	})
	ops := srv.opStore()
	if ops == nil {
		t.Fatal("opStore is nil")
	}
	ctx := context.Background()
	const seedBlobCount = 10
	seedBlobs := make([]string, seedBlobCount)
	seedSizes := make([]int64, seedBlobCount)
	if err := os.MkdirAll(filepath.Join(root, p.ID, "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	for b := 0; b < seedBlobCount; b++ {
		body := fmt.Sprintf("seed payload blob #%d for sync_v2_bootstrap_10k\n", b)
		sha := testSHA(body)
		seedBlobs[b] = sha
		seedSizes[b] = int64(len(body))
		if err := os.WriteFile(filepath.Join(root, p.ID, "blobs", sha), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Seed 10,000 ops into OpStore cleanly before measuring peer bootstrap & incremental sync.
	t0 := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	seedOps := make([]journal.Op, 10000)
	for i := range seedOps {
		bIdx := i % seedBlobCount
		seedOps[i] = journal.Op{
			Seq: int64(i + 1), Lamport: int64(i + 1), Time: t0.Add(time.Duration(i) * time.Millisecond),
			Device: "seed-dev", Author: "bench@test", Kind: journal.KindPut,
			Path: fmt.Sprintf("docs/doc-%04d.md", i%500), Blob: seedBlobs[bIdx], Size: seedSizes[bIdx], Mode: 0o644,
		}
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: p.ID, JournalDev: "seed-dev", Ops: seedOps, MarkBackfil: true,
	}); err != nil {
		t.Fatal(err)
	}

	var wireIn, wireOut atomic.Int64
	mux := srv.Handler()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = &countingReader{r: r.Body, n: &wireIn}
		cw := &countingRW{ResponseWriter: w, n: &wireOut}
		mux.ServeHTTP(cw, r)
	})
	ts := httptest.NewServer(h)
	defer ts.Close()

	mkPeer := func(devID string) *syncer.Session {
		be, err := remote.Open(ctx, ts.URL+"/p/"+p.ID)
		if err != nil {
			t.Fatalf("remote.Open %s: %v", devID, err)
		}
		t.Cleanup(func() { _ = be.Close() })
		st, err := store.Open(filepath.Join(t.TempDir(), "volume"))
		if err != nil {
			t.Fatalf("store.Open %s: %v", devID, err)
		}
		return &syncer.Session{
			Folder:  t.TempDir(),
			Store:   st,
			Device:  config.Device{ID: devID, Name: devID, Author: devID + "@test"},
			Backend: be,
		}
	}

	peerA := mkPeer("cli-writer")
	peerB := mkPeer("cli-reader")

	// Phase 1: sync_v2_bootstrap_10k — fresh peer pulls all 10,000 ops + real blobs via Cycle().
	wireIn.Store(0)
	wireOut.Store(0)
	bg0, bp0, bl0 := cb.totals()
	tBoot := time.Now()
	bootRes, err := peerB.Cycle(ctx)
	bootDur := time.Since(tBoot)
	if err != nil {
		t.Fatalf("peerB bootstrap Cycle: %v", err)
	}
	if bootRes.PulledOps != 10000 || bootRes.Offline {
		t.Fatalf("peerB bootstrap unexpected result: %+v", bootRes)
	}
	bg1, bp1, bl1 := cb.totals()
	t.Logf("BENCHV2_3_BOOTSTRAP seed_ops=10000 pulled_ops=%d ms=%.2f wire_in_bytes=%d wire_out_bytes=%d obj_gets=%d obj_puts=%d obj_lists=%d",
		bootRes.PulledOps, bootDur.Seconds()*1000, wireIn.Load(), wireOut.Load(), bg1-bg0, bp1-bp0, bl1-bl0)

	// Bootstrap peerA cleanly before measuring incremental cycles.
	if _, err := peerA.Cycle(ctx); err != nil {
		t.Fatalf("peerA initial Cycle: %v", err)
	}
	srv.bgWG.Wait()

	// Phase 2: sync_v2_incremental_5x20 — 5 rounds of 20 edits pushed by peerA + pulled by peerB.
	wireIn.Store(0)
	wireOut.Store(0)
	g0, p0, l0 := cb.totals()
	var durs []time.Duration
	const cycles = 5
	const opsPerCycle = 20
	totalPulled := 0

	for c := 0; c < cycles; c++ {
		for i := 0; i < opsPerCycle; i++ {
			rel := fmt.Sprintf("notes/edit-%02d.md", i)
			abs := filepath.Join(peerA.Folder, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				t.Fatal(err)
			}
			body := fmt.Sprintf("cycle %d note %d content\n", c, i)
			if err := os.WriteFile(abs, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		tStart := time.Now()
		pushRes, err := peerA.Cycle(ctx)
		if err != nil {
			t.Fatalf("peerA push cycle %d: %v", c, err)
		}
		if !pushRes.Pushed || pushRes.LocalOps != opsPerCycle || pushRes.Offline {
			t.Fatalf("peerA cycle %d unexpected push result: %+v", c, pushRes)
		}
		pullRes, err := peerB.Cycle(ctx)
		if err != nil {
			t.Fatalf("peerB pull cycle %d: %v", c, err)
		}
		if pullRes.PulledOps != opsPerCycle || pullRes.Offline {
			t.Fatalf("peerB cycle %d pulled %d ops (offline=%v), want %d", c, pullRes.PulledOps, pullRes.Offline, opsPerCycle)
		}
		totalPulled += pullRes.PulledOps
		durs = append(durs, time.Since(tStart))
	}

	srv.bgWG.Wait()
	g1, p1, l1 := cb.totals()
	syncJournalPuts := cb.putsTo(p.ID + "/journal/cli-writer.jsonl")
	// Verify async archiver packs all committed ops into immutable archive/ops/*.jsonl.gz objects.
	for {
		n, aerr := ops.ArchiveBatch(ctx, p.ID, remote.Prefixed(srv.Root, p.ID), 50000)
		if aerr != nil {
			t.Fatalf("ArchiveBatch: %v", aerr)
		}
		if n == 0 {
			break
		}
	}
	var archived int64
	if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT COALESCE(archived_seq, 0) FROM ops_archive_cursor WHERE project = ?`), p.ID).Scan(&archived); err != nil {
		t.Fatalf("query ops_archive_cursor: %v", err)
	}
	wantSeq := int64(10000 + cycles*opsPerCycle)
	if archived != wantSeq {
		t.Fatalf("archived_seq = %d, want %d", archived, wantSeq)
	}
	archivePuts := 0
	cb.mu.Lock()
	for k, v := range cb.puts {
		if strings.HasPrefix(k, p.ID+"/archive/ops/") {
			archivePuts += v
		}
	}
	cb.mu.Unlock()
	p50, p95, _ := benchStats(durs)
	t.Logf("BENCHV2_3_INCREMENTAL seed_ops=10000 cycles=%d ops_per_cycle=%d pulled_ops=%d p50_ms=%.2f p95_ms=%.2f wire_in_bytes=%d wire_out_bytes=%d obj_gets=%d obj_puts=%d obj_lists=%d sync_journal_puts=%d archive_puts=%d archived_seq=%d",
		cycles, opsPerCycle, totalPulled, p50, p95, wireIn.Load(), wireOut.Load(), g1-g0, p1-p0, l1-l0, syncJournalPuts, archivePuts, archived)
}

// Bench-V2-4: Co-editing snapshotIdle (750ms) flush latency, room eviction cleanup,
// and /render ETag 304 skipping blob open while still recording read telemetry.
func TestBenchV2_CollabFlushEvictionAndRender304(t *testing.T) {
	if os.Getenv("BDRIVE_RUN_BENCH") == "" {
		t.Skip("set BDRIVE_RUN_BENCH=1 to run")
	}
	var cb *countBackend
	srv, p, _ := newHub(t, true, func(be remote.Backend) remote.Backend {
		cb = newCountBackend(be)
		return cb
	})
	reads, _ := openTestLedger(t, 0)
	srv.Reads = reads
	var reportCalls atomic.Int64
	srv.ReportRead = func(string, string) { reportCalls.Add(1) }
	h := srv.Handler()
	if rec := putContent(t, h, "/api/p/"+p.ID+"/upload/content?path=collab.md", "# Title\n\ninitial\n", ""); rec.Code != 200 {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}

	// 1. Measure idle auto-flush latency at production snapshotIdle (750ms).
	room := p.ID + "/collab.md"
	t.Cleanup(func() { srv.dropRoom(room) })
	srv.rooms().writer(room, coEditor)
	tEdit := time.Now()
	if err := srv.ydocs().Apply(context.Background(), room, func(doc *crdt.Doc, transact func(func(*crdt.Transaction))) {
		txt := doc.GetText("body")
		transact(func(txn *crdt.Transaction) { txt.Insert(txn, txt.Len(), "edited by collab\n", nil) })
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var flushMs float64
	for time.Now().Before(deadline) {
		rec := get(t, h, "/api/p/"+p.ID+"/file?path=collab.md")
		if rec.Code == 200 && strings.Contains(rec.Body.String(), "edited by collab") {
			flushMs = time.Since(tEdit).Seconds() * 1000
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if flushMs == 0 {
		t.Fatal("collab idle flush did not land within 5s")
	}

	// 2. Measure clean room close/eviction.
	tEvict := time.Now()
	if err := srv.ydocs().CloseRoom(room, false); err != nil {
		t.Fatalf("CloseRoom: %v", err)
	}
	srv.rooms().settle()
	evictMs := time.Since(tEvict).Seconds() * 1000
	srv.rooms().mu.Lock()
	remainingRooms := len(srv.rooms().docs)
	srv.rooms().mu.Unlock()
	if remainingRooms != 0 {
		t.Fatalf("remaining rooms = %d, want 0", remainingRooms)
	}

	// 3. Measure /render 200 vs 304 ETag (zero blob GET + recordRead active on 304).
	renderURL := "/api/p/" + p.ID + "/render?path=collab.md"
	rec200 := get(t, h, renderURL)
	if rec200.Code != 200 {
		t.Fatalf("render 200: %d %s", rec200.Code, rec200.Body.String())
	}
	etag := rec200.Header().Get("ETag")
	readsBefore := reads.Heat(p.ID, "", time.Time{})["collab.md"].Human
	// Reset debounce once before the 304 loop so the first 304 records a human read
	// while reportCalls tracks all 20 recordRead invocations.
	reads.mu.Lock()
	clear(reads.seen)
	reads.mu.Unlock()
	reportCalls.Store(0)
	gBefore, _, _ := cb.totals()

	var durs304 []time.Duration
	for i := 0; i < 20; i++ {
		req := httptest.NewRequest("GET", renderURL, nil)
		req.Header.Set("If-None-Match", etag)
		req.RemoteAddr = fmt.Sprintf("10.0.0.%d:1234", i+2)
		rec := httptest.NewRecorder()
		t0 := time.Now()
		h.ServeHTTP(rec, req)
		durs304 = append(durs304, time.Since(t0))
		if rec.Code != http.StatusNotModified {
			t.Fatalf("expected 304, got %d", rec.Code)
		}
	}
	gAfter, _, _ := cb.totals()
	readsAfter := reads.Heat(p.ID, "", time.Time{})["collab.md"].Human
	if gAfter-gBefore != 0 {
		t.Fatalf("render304_obj_gets = %d, want 0", gAfter-gBefore)
	}
	if readsAfter != readsBefore+1 {
		t.Fatalf("readsAfter = %d, want %d (readsBefore+1 after debounce reset)", readsAfter, readsBefore+1)
	}
	if reportCalls.Load() != 20 {
		t.Fatalf("reportCalls = %d, want 20", reportCalls.Load())
	}
	p50, p95, _ := benchStats(durs304)
	t.Logf("BENCHV2_4 snapshot_idle_ms=%.0f measured_flush_ms=%.1f evict_ms=%.2f remaining_rooms=%d render304_p50_ms=%.3f render304_p95_ms=%.3f render304_obj_gets=%d reads_before=%d reads_after=%d report_read_calls=%d",
		float64(snapshotIdle/time.Millisecond), flushMs, evictMs, remainingRooms, p50, p95, gAfter-gBefore, readsBefore, readsAfter, reportCalls.Load())
}

func benchIsPGDeadlock(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "40p01") || strings.Contains(s, "deadlock detected")
}

// Bench-V2-5: Shared PostgreSQL 16 contention (0 deadlocks 40P01) + multi-instance RYOW.
func TestBenchV2_MultiInstancePostgresRYOWAndContention(t *testing.T) {
	if os.Getenv("BDRIVE_RUN_BENCH") == "" {
		t.Skip("set BDRIVE_RUN_BENCH=1 to run")
	}
	dsn := os.Getenv("BDRIVE_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("BDRIVE_TEST_POSTGRES not set")
	}
	ctx := context.Background()
	ops, err := OpenOpStore("pgx", dsn)
	if err != nil {
		t.Fatalf("open pgx opstore: %v", err)
	}
	t.Cleanup(func() { _ = ops.Close() })
	dx, err := OpenDataIndex("pgx", dsn)
	if err != nil {
		t.Fatalf("open pgx data index: %v", err)
	}
	t.Cleanup(func() { _ = dx.Close() })
	dx.SetMaxConns(8, 2)

	// Part A: 6-worker x 10-round Postgres write contention across OpStore + DataIndex.
	projContend := fmt.Sprintf("benchv2-pg-contend-%d", time.Now().UnixNano())
	const workers, rounds = 6, 10
	var deadlocks, otherErrs, totalBatches atomic.Int64
	var mu sync.Mutex
	var batchDurs []time.Duration
	tStart := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(wid int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(uint64(wid+1), 42))
			for r := 0; r < rounds; r++ {
				perm := rng.Perm(200)
				rows := make([]dataRow, 0, 120)
				win := make([]byte, 32)
				win[0], win[1] = byte(r+1), byte(wid+1)
				for _, idx := range perm[:120] {
					rows = append(rows, dataRow{
						path: fmt.Sprintf("notes/item-%03d.md", idx), win: win, sha: testSHA("pg"),
						changedAt: time.Now().UTC(), changedBy: "bench", deleted: idx%5 == 0,
						doc: []byte(`{"status":"open"}`),
					})
				}
				opT0 := time.Now()
				_, werr := dx.write(ctx, projContend, rows)
				if werr == nil {
					_, werr = ops.CommitOps(ctx, CommitOpsRequest{
						Project:     projContend,
						StampDevice: Identity{ID: fmt.Sprintf("hub-%d", wid), Name: "hub", Author: "bench@test"},
						Ops: []journal.Op{{
							Kind: journal.KindPut, Path: fmt.Sprintf("notes/item-%03d.md", perm[0]),
							Blob: testSHA(fmt.Sprintf("%d-%d", wid, r)), Size: 4, Mode: 0o644,
						}},
						MarkBackfil: true,
					})
				}
				dur := time.Since(opT0)
				totalBatches.Add(1)
				mu.Lock()
				batchDurs = append(batchDurs, dur)
				mu.Unlock()
				if werr != nil {
					if benchIsPGDeadlock(werr) {
						deadlocks.Add(1)
					} else {
						otherErrs.Add(1)
						t.Logf("pg worker %d err: %v", wid, werr)
					}
				}
			}
		}(w)
	}
	wg.Wait()
	elapsedContend := time.Since(tStart)
	cp50, cp95, _ := benchStats(batchDurs)

	// Part B: Cross-instance RYOW (hubA write -> immediate hubB read with NO receipt header).
	fs, err := remote.Open(ctx, "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	lcb := &listCountingBackend{casBackend: &casBackend{Backend: fs, ver: map[string]int{}}}
	db, err := OpenProjectDB(filepath.Join(t.TempDir(), "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := db.GetOrCreate("pg-ryow-proj", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.EnsureBackfilled(ctx, p.ID, remote.Prefixed(lcb, p.ID)); err != nil {
		t.Fatal(err)
	}
	mkHub := func(id string) (*Server, http.Handler) {
		s := &Server{
			Root: lcb, Projects: db, Ops: ops,
			Device:  Identity{ID: id, Name: id, Author: id + "@test"},
			Refresh: 60 * time.Second, Upload: UploadConfig{Enabled: true},
		}
		h := s.Handler()
		t.Cleanup(func() { _ = s.Close(context.Background()) })
		return s, h
	}
	_, ha := mkHub("pg-hub-a")
	_, hb := mkHub("pg-hub-b")

	const ryowIters = 20
	var ryowDurs []time.Duration
	staleReads := 0
	lBefore := lcb.journalLists.Load()
	for i := 0; i < ryowIters; i++ {
		body := fmt.Sprintf("pg ryow version %d", i)
		if rec := putContent(t, ha, "/api/p/"+p.ID+"/upload/content?path=ryow.md", body, ""); rec.Code != 200 {
			t.Fatalf("hubA write %d: %d %s", i, rec.Code, rec.Body.String())
		}
		rt0 := time.Now()
		rec := get(t, hb, "/api/p/"+p.ID+"/file?path=ryow.md")
		ryowDurs = append(ryowDurs, time.Since(rt0))
		if rec.Code != 200 || rec.Body.String() != body {
			staleReads++
			t.Fatalf("hubB stale read %d: code=%d got=%q want=%q", i, rec.Code, rec.Body.String(), body)
		}
	}
	lAfter := lcb.journalLists.Load()
	rp50, rp95, _ := benchStats(ryowDurs)

	t.Logf("BENCHV2_5 pg_batches=%d pg_elapsed_ms=%.1f deadlocks_40P01=%d other_errs=%d pg_p50_ms=%.2f pg_p95_ms=%.2f ryow_iters=%d stale_reads=%d ryow_p50_ms=%.2f ryow_p95_ms=%.2f journal_lists=%d",
		totalBatches.Load(), elapsedContend.Seconds()*1000, deadlocks.Load(), otherErrs.Load(), cp50, cp95,
		ryowIters, staleReads, rp50, rp95, lAfter-lBefore)

	// Part C: PG16 10,000-op project tree?slim=1 and history?path=...&n=7 read latency.
	pRead, _, err := db.GetOrCreate("pg-reads-10k", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.EnsureBackfilled(ctx, pRead.ID, remote.Prefixed(lcb, pRead.ID)); err != nil {
		t.Fatal(err)
	}
	const pgReadOps = 10000
	const pgBatchSize = 2000
	baseT := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	seedSha := testSHA("pg-10k-read")
	var pgSeq int64
	for off := 0; off < pgReadOps; off += pgBatchSize {
		chunk := make([]journal.Op, pgBatchSize)
		for j := 0; j < pgBatchSize; j++ {
			idx := off + j
			pgSeq++
			path := fmt.Sprintf("projects/dir-%02d/file-%04d.md", (idx%1000)/50, idx%1000)
			if idx >= pgReadOps-30 {
				path = "projects/incident/retro.md"
			}
			chunk[j] = journal.Op{
				Seq: pgSeq, Lamport: pgSeq, Time: baseT.Add(time.Duration(idx) * time.Millisecond),
				Device: "pg-seed", Author: "bench@test", Kind: journal.KindPut,
				Path: path, Blob: seedSha, Size: 12, Mode: 0o644,
			}
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: pRead.ID, JournalDev: "pg-seed", Ops: chunk, MarkBackfil: true,
		}); err != nil {
			t.Fatalf("seed PG16 10k batch: %v", err)
		}
	}
	_, hRead := mkHub("pg-hub-read")
	pgTreeURL := "/api/p/" + pRead.ID + "/tree?slim=1"
	pgHistURL := "/api/p/" + pRead.ID + "/history?path=projects/incident/retro.md&n=7"
	if rec := get(t, hRead, pgTreeURL); rec.Code != 200 {
		t.Fatalf("pg warm tree: %d %s", rec.Code, rec.Body.String())
	}
	if rec := get(t, hRead, pgHistURL); rec.Code != 200 {
		t.Fatalf("pg warm hist: %d %s", rec.Code, rec.Body.String())
	}

	const pgReadIters = 20
	var treeDurs, histDurs []time.Duration
	for i := 0; i < pgReadIters; i++ {
		rt := time.Now()
		if rec := get(t, hRead, pgTreeURL); rec.Code != 200 {
			t.Fatalf("pg tree read %d: %d", i, rec.Code)
		}
		treeDurs = append(treeDurs, time.Since(rt))

		rh := time.Now()
		if rec := get(t, hRead, pgHistURL); rec.Code != 200 {
			t.Fatalf("pg hist read %d: %d", i, rec.Code)
		}
		histDurs = append(histDurs, time.Since(rh))
	}
	tp50, tp95, _ := benchStats(treeDurs)
	hp50, hp95, _ := benchStats(histDurs)
	t.Logf("BENCHV2_5_PG_READS ops=10000 iters=%d pg_tree_slim_p50_ms=%.2f pg_tree_slim_p95_ms=%.2f pg_history_n7_p50_ms=%.2f pg_history_n7_p95_ms=%.2f",
		pgReadIters, tp50, tp95, hp50, hp95)
}

func TestBenchV2_136kBrowse(t *testing.T) {
	if os.Getenv("BDRIVE_RUN_BENCH") == "" {
		t.Skip("set BDRIVE_RUN_BENCH=1 to run")
	}

	const totalFiles = 136000
	const areas = 10
	const projects = 20
	const groups = 17
	// 10 * 20 * 17 * 40 = 136,000 files
	const filesPerGroup = 40
	const measureIters = 15

	benchPath := func(idx int) string {
		gIdx := idx / filesPerGroup
		f := idx % filesPerGroup
		a := gIdx / (projects * groups)
		rem := gIdx % (projects * groups)
		p := rem / groups
		g := rem % groups
		return fmt.Sprintf("area-%02d/project-%02d/group-%02d/doc-%04d.md", a, p, g, f)
	}

	runServerBench := func(t *testing.T, label string, h http.Handler, base string) {
		t.Helper()
		dirRootURL := base + "dir"
		dirLeafURL := base + "dir?prefix=area-00/project-00/group-00/&sort=recent"
		searchURL := base + "search?q=doc-0039"
		summaryURL := base + "summary?paths=area-00/project-00/group-00/doc-0000.md,area-00/project-00&since=2026-11-30T00:00:00Z"
		resolveURL := base + "resolve?stat=1&path=area-00/project-00/group-00/doc-0000.md&ancestors=1"
		treeURL := base + "tree?slim=1"

		// Warm up.
		var rootETag string
		for _, u := range []string{dirRootURL, dirLeafURL, searchURL, summaryURL, resolveURL, treeURL} {
			rec := get(t, h, u)
			if rec.Code != 200 {
				t.Fatalf("%s warm %s: %d %s", label, u, rec.Code, rec.Body)
			}
			if u == dirRootURL {
				rootETag = rec.Header().Get("ETag")
			}
		}

		measure := func(u string, headers map[string]string, wantCode int) (p50, p95 float64, bodyBytes int) {
			durs := make([]time.Duration, 0, measureIters)
			for i := 0; i < measureIters; i++ {
				t0 := time.Now()
				rec := secfixDo(t, h, "GET", u, nil, nil, headers)
				durs = append(durs, time.Since(t0))
				if rec.Code != wantCode {
					t.Fatalf("%s %s iter %d: code=%d want=%d body=%s", label, u, i, rec.Code, wantCode, rec.Body)
				}
				bodyBytes = rec.Body.Len()
			}
			p50, p95, _ = benchStats(durs)
			return p50, p95, bodyBytes
		}

		dRoot50, dRoot95, dRootB := measure(dirRootURL, nil, 200)
		d304_50, d304_95, _ := measure(dirRootURL, map[string]string{"If-None-Match": rootETag}, 304)
		dLeaf50, dLeaf95, dLeafB := measure(dirLeafURL, nil, 200)
		srch50, srch95, srchB := measure(searchURL, nil, 200)
		sum50, sum95, sumB := measure(summaryURL, nil, 200)
		res50, res95, resB := measure(resolveURL, nil, 200)
		tree50, tree95, treeB := measure(treeURL, nil, 200)

		t.Logf("BENCHV2_136K backend=%s files=%d dir_root_p50=%.2fms dir_root_p95=%.2fms dir_root_bytes=%d dir_304_p50=%.2fms dir_304_p95=%.2fms dir_leaf_p50=%.2fms dir_leaf_p95=%.2fms dir_leaf_bytes=%d search_p50=%.2fms search_p95=%.2fms search_bytes=%d summary_p50=%.2fms summary_p95=%.2fms summary_bytes=%d resolve_p50=%.2fms resolve_p95=%.2fms resolve_bytes=%d tree_slim_p50=%.2fms tree_slim_p95=%.2fms tree_slim_bytes=%d",
			label, totalFiles,
			dRoot50, dRoot95, dRootB,
			d304_50, d304_95,
			dLeaf50, dLeaf95, dLeafB,
			srch50, srch95, srchB,
			sum50, sum95, sumB,
			res50, res95, resB,
			tree50, tree95, treeB,
		)
	}

	runOpStoreBackendBench := func(t *testing.T, label, driver, dsn string) {
		t.Helper()
		ctx := context.Background()
		ops, err := OpenOpStore(driver, dsn)
		if err != nil {
			t.Fatalf("%s OpenOpStore: %v", label, err)
		}
		t.Cleanup(func() { _ = ops.Close() })

		root := t.TempDir()
		be, err := remote.Open(ctx, "file://"+root)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = be.Close() })
		db, err := OpenProjectDB(filepath.Join(t.TempDir(), "projects.json"))
		if err != nil {
			t.Fatal(err)
		}
		p, _, err := db.GetOrCreate(fmt.Sprintf("bench-136k-%s-%d", label, time.Now().UnixNano()), "")
		if err != nil {
			t.Fatal(err)
		}
		if err := ops.EnsureBackfilled(ctx, p.ID, remote.Prefixed(be, p.ID)); err != nil {
			t.Fatal(err)
		}

		seedT := time.Now()
		baseT := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		sha := testSHA("136k")
		const batchSize = 4000
		var seq int64
		for off := 0; off < totalFiles; off += batchSize {
			end := min(off+batchSize, totalFiles)
			chunk := make([]journal.Op, end-off)
			for i := 0; i < len(chunk); i++ {
				seq++
				chunk[i] = journal.Op{
					Seq: seq, Lamport: seq, Time: baseT.Add(time.Duration(off+i) * time.Millisecond),
					Device: "seed", Author: "bench@test", Kind: journal.KindPut,
					Path: benchPath(off + i), Blob: sha, Size: 64, Mode: 0o644,
				}
			}
			if _, err := ops.CommitOps(ctx, CommitOpsRequest{
				Project: p.ID, JournalDev: "seed", Ops: chunk, MarkBackfil: true,
			}); err != nil {
				t.Fatalf("%s seed chunk %d: %v", label, off, err)
			}
		}
		t.Logf("BENCHV2_136K_SEED backend=%s files=%d elapsed_ms=%.1f", label, totalFiles, time.Since(seedT).Seconds()*1000)

		srv := &Server{
			Root: be, Projects: db, Ops: ops,
			Device:  Identity{ID: "bench-hub-" + label, Name: "Hub", Author: "bench@test"},
			Refresh: 60 * time.Second, Upload: UploadConfig{Enabled: true},
		}
		h := srv.Handler()
		t.Cleanup(func() { _ = srv.Close(context.Background()) })
		runServerBench(t, label, h, "/api/p/"+p.ID+"/")
	}

	t.Run("sqlite", func(t *testing.T) {
		runOpStoreBackendBench(t, "sqlite", "sqlite", filepath.Join(t.TempDir(), "bench136k.db"))
	})

	if dsn := os.Getenv("BDRIVE_TEST_POSTGRES"); dsn != "" {
		t.Run("pg16", func(t *testing.T) {
			runOpStoreBackendBench(t, "pg16", "pgx", dsn)
		})
	}

	t.Run("dirsource", func(t *testing.T) {
		dirRoot := t.TempDir()
		// Create directories first cleanly, then touch 136k files using parallel workers.
		for a := 0; a < areas; a++ {
			for p := 0; p < projects; p++ {
				for g := 0; g < groups; g++ {
					if err := os.MkdirAll(filepath.Join(dirRoot, fmt.Sprintf("area-%02d/project-%02d/group-%02d", a, p, g)), 0o755); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		var nextIdx atomic.Int64
		var wg sync.WaitGroup
		workers := min(runtime.GOMAXPROCS(0), 8)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					idx := int(nextIdx.Add(1) - 1)
					if idx >= totalFiles {
						return
					}
					if err := os.WriteFile(filepath.Join(dirRoot, filepath.FromSlash(benchPath(idx))), []byte("x"), 0o644); err != nil {
						t.Error(err)
						return
					}
				}
			}()
		}
		wg.Wait()
		ds := &Server{Source: &DirSource{Root: dirRoot}, Volume: "local-136k", Refresh: 60 * time.Second}
		dh := ds.Handler()
		runServerBench(t, "dirsource", dh, "/api/")
	})
}
