package webapp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"golang.org/x/text/unicode/norm"
)

// Parity harness: runs identical journals + reads against SQLite S2, optional
// Postgres S2 (when BDRIVE_TEST_POSTGRES is set), and Snapshot non-S2 (Ops: nil).
func forEachBrowseBackendHTTP(t *testing.T, opsList []journal.Op, readsFn func(rl *ReadLedger, projID string, now time.Time), check func(t *testing.T, driver string, h http.Handler, projID string, srv *Server)) {
	t.Helper()
	t.Run("snapshot", func(t *testing.T) {
		ctx := context.Background()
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
		p, _, err := db.GetOrCreate(uniqueProject("snap"), "")
		if err != nil {
			t.Fatal(err)
		}
		pbe := remote.Prefixed(be, p.ID)
		var lines []byte
		for _, op := range opsList {
			b, _ := json.Marshal(op)
			lines = append(lines, b...)
			lines = append(lines, '\n')
		}
		if err := pbe.Put(ctx, "journal/d1.jsonl", bytes.NewReader(lines), int64(len(lines))); err != nil {
			t.Fatal(err)
		}
		rl, err := OpenReadLedger(filepath.Join(t.TempDir(), "reads.json"), 0)
		if err != nil {
			t.Fatal(err)
		}
		if readsFn != nil {
			readsFn(rl, p.ID, time.Now().UTC())
		}
		srv := &Server{
			Root: be, Projects: db, Ops: nil,
			Device:  Identity{ID: "hub-snap", Name: "Hub", Author: "alice@x.io"},
			Reads:   rl.WithSessions(OpenSessionReadRepo(filepath.Join(t.TempDir(), "sessions.json")), 0),
			Refresh: 60 * time.Second,
		}
		h := srv.Handler()
		t.Cleanup(func() { _ = srv.Close(context.Background()) })
		check(t, "snapshot", h, p.ID, srv)
	})

	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		srv, h, p, _ := seedBrowseOpStoreHub(t, ops)
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     p.ID,
			JournalDev:  "d1",
			Ops:         opsList,
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("%s CommitOps: %v", driver, err)
		}
		if readsFn != nil {
			rl, err := OpenReadLedger(filepath.Join(t.TempDir(), "reads.json"), 0)
			if err != nil {
				t.Fatal(err)
			}
			readsFn(rl, p.ID, time.Now().UTC())
			srv.Reads = rl.WithSessions(OpenSessionReadRepo(filepath.Join(t.TempDir(), "sessions.json")), 0)
		}
		check(t, driver, h, p.ID, srv)
	})
}

func doGetJSON(t *testing.T, h http.Handler, urlPath string, dst any) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, urlPath, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s -> %d: %s", urlPath, rec.Code, rec.Body.String())
	}
	if dst != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
			t.Fatalf("GET %s decode error: %v (%s)", urlPath, err, rec.Body.String())
		}
	}
	return rec
}

func TestParity_DirNestedPreview5(t *testing.T) {
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var ops []journal.Op
	var seq int64 = 1
	// Folder with 150 files; newest 5 are f146..f150, while alphabetically first is f001.
	for i := 1; i <= 150; i++ {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: base.Add(time.Duration(i) * time.Second),
			Device: "d1", Kind: journal.KindPut,
			Path: fmt.Sprintf("runs/f-%03d.md", i),
			Blob: testSHA(fmt.Sprintf("r-%03d", i)), Size: 10, Mode: 0o644,
		})
		seq++
	}
	// Root also has a file.
	ops = append(ops, journal.Op{
		Seq: seq, Lamport: seq, Time: base, Device: "d1", Kind: journal.KindPut,
		Path: "README.md", Blob: testSHA("readme"), Size: 5, Mode: 0o644,
	})

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		var rs ResolveStatResult
		doGetJSON(t, h, "/api/p/"+projID+"/resolve?stat=1&ancestors=1&nested_limit=5&sort=name&path="+url.QueryEscape("runs/f-001.md"), &rs)
		if rs.Kind != "file" || len(rs.Ancestors) != 2 {
			t.Fatalf("%s unexpected resolve stat: %+v", driver, rs)
		}
		if len(rs.AncestorEntries) != 1 || rs.AncestorEntries[0].Path != "runs" || rs.AncestorEntries[0].ItemCount != 150 {
			t.Fatalf("%s AncestorEntries mismatch: %+v", driver, rs.AncestorEntries)
		}
		rootAnc := rs.Ancestors[0]
		nestedAnc := rs.Ancestors[1]
		if rootAnc.Prefix != "" || nestedAnc.Prefix != "runs/" {
			t.Fatalf("%s ancestor prefixes mismatch: %q %q", driver, rootAnc.Prefix, nestedAnc.Prefix)
		}
		// Nested ancestor returns top 5 newest files even when sort=name is requested.
		if len(nestedAnc.Files) != 5 || nestedAnc.FileCount != 150 || !nestedAnc.HasMore {
			t.Fatalf("%s nested preview mismatch: len=%d file_count=%d has_more=%v", driver, len(nestedAnc.Files), nestedAnc.FileCount, nestedAnc.HasMore)
		}
		got := make([]string, len(nestedAnc.Files))
		for i, f := range nestedAnc.Files {
			got[i] = f.Name
		}
		want := []string{"f-150.md", "f-149.md", "f-148.md", "f-147.md", "f-146.md"}
		if !slices.Equal(got, want) {
			t.Fatalf("%s nested newest 5 = %v, want %v", driver, got, want)
		}
	})
}

func TestParity_DirSystemOnlyAndCount(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var ops []journal.Op
	var seq int64 = 1
	for i := 1; i <= 115; i++ {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: t0.Add(time.Duration(i) * time.Second),
			Device: "d1", Kind: journal.KindPut,
			Path: fmt.Sprintf("notes/note-%03d.md", i),
			Blob: testSHA(fmt.Sprintf("n%d", i)), Size: 4, Mode: 0o644,
		})
		seq++
	}
	for _, sysPath := range []string{
		"notes/.bdriveignore",
		"notes/.bdriveignore.bdrive-conflict-dev2-20261201T100000Z", // folded into .bdriveignore
		"notes/_lint.py",
		"notes/.hidden/cfg.json",
		"sysonly/.env",
		"plainonly/readme.md",
	} {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: t0.Add(time.Duration(seq) * time.Second),
			Device: "d1", Kind: journal.KindPut, Path: sysPath,
			Blob: testSHA(sysPath), Size: 8, Mode: 0o644,
		})
		seq++
	}

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		var pExcl, pOnly, pIncl DirPage
		recExcl := doGetJSON(t, h, "/api/p/"+projID+"/dir?prefix=notes/&limit=10&system=exclude", &pExcl)
		recOnly := doGetJSON(t, h, "/api/p/"+projID+"/dir?prefix=notes/&limit=10&system=only", &pOnly)
		recIncl := doGetJSON(t, h, "/api/p/"+projID+"/dir?prefix=notes/&limit=10&system=include", &pIncl)

		// system_count must equal 3 (.hidden dir + .bdriveignore + _lint.py, conflict folded!)
		for name, pg := range map[string]DirPage{"excl": pExcl, "only": pOnly, "incl": pIncl} {
			if pg.SystemCount != 3 || !pg.HasSystem {
				t.Fatalf("%s %s system_count=%d has_system=%v, want 3, true", driver, name, pg.SystemCount, pg.HasSystem)
			}
		}
		if pOnly.DirCount != 1 || pOnly.FileCount != 2 || len(pOnly.Dirs) != 1 || len(pOnly.Files) != 2 {
			t.Fatalf("%s system=only notes/ mismatch: %+v", driver, pOnly)
		}
		if pIncl.DirCount != 1 || pIncl.FileCount != 117 {
			t.Fatalf("%s system=include notes/ counts = (%d, %d), want (1, 117)", driver, pIncl.DirCount, pIncl.FileCount)
		}
		// Distinct ETags across system modes and fold_conflicts.
		recUnfold := doGetJSON(t, h, "/api/p/"+projID+"/dir?prefix=notes/&limit=10&system=include&fold_conflicts=0", nil)
		etags := map[string]bool{
			recExcl.Header().Get("ETag"):   true,
			recOnly.Header().Get("ETag"):   true,
			recIncl.Header().Get("ETag"):   true,
			recUnfold.Header().Get("ETag"): true,
		}
		if len(etags) != 4 {
			t.Fatalf("%s ETags should differ across system/fold modes, got unique=%d", driver, len(etags))
		}

		// fileCount > 0 guard: plainonly/ has 0 system files, sysonly/ has 1 system file and 0 plain files.
		var pPlainSysOnly, pSysExclude DirPage
		doGetJSON(t, h, "/api/p/"+projID+"/dir?prefix=plainonly/&system=only", &pPlainSysOnly)
		if len(pPlainSysOnly.Files) != 0 || len(pPlainSysOnly.Dirs) != 0 || pPlainSysOnly.SystemCount != 0 {
			t.Fatalf("%s plainonly system=only want empty, got %+v", driver, pPlainSysOnly)
		}
		doGetJSON(t, h, "/api/p/"+projID+"/dir?prefix=sysonly/&system=exclude", &pSysExclude)
		if len(pSysExclude.Files) != 0 || pSysExclude.SystemCount != 1 {
			t.Fatalf("%s sysonly system=exclude want 0 files sys=1, got %+v", driver, pSysExclude)
		}
	})
}

func TestParity_DirCursorBoundaryPrefixCollision(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	names := []string{"foo", "foo bar", "foo-bar", "foo.v2"}
	var ops []journal.Op
	var seq int64 = 1
	for _, d := range names {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: t0, Device: "d1", Kind: journal.KindPut,
			Path: d + "/x.md", Blob: testSHA("d-" + d), Size: 2, Mode: 0o644,
		})
		seq++
	}
	for _, f := range names {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: t0, Device: "d1", Kind: journal.KindPut,
			Path: f + ".txt", Blob: testSHA("f-" + f), Size: 2, Mode: 0o644,
		})
		seq++
	}

	paginateAll := func(t *testing.T, fn func(cur string, limit int) DirPage, limit int) []string {
		t.Helper()
		var got []string
		cur := ""
		for i := 0; i < 32; i++ {
			pg := fn(cur, limit)
			for _, d := range pg.Dirs {
				got = append(got, "d:"+d.Path)
			}
			for _, f := range pg.Files {
				got = append(got, "f:"+f.Path)
			}
			if !pg.HasMore {
				return got
			}
			cur = pg.NextCursor
		}
		t.Fatalf("pagination did not terminate at limit=%d", limit)
		return nil
	}

	wantName := []string{
		"d:foo", "d:foo bar", "d:foo-bar", "d:foo.v2",
		"f:foo bar.txt", "f:foo-bar.txt", "f:foo.txt", "f:foo.v2.txt",
	}

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		for _, limit := range []int{1, 2, 3} {
			got := paginateAll(t, func(cur string, lim int) DirPage {
				var pg DirPage
				u := fmt.Sprintf("/api/p/%s/dir?limit=%d&sort=name", projID, lim)
				if cur != "" {
					u += "&cursor=" + url.QueryEscape(cur)
				}
				doGetJSON(t, h, u, &pg)
				return pg
			}, limit)
			if !slices.Equal(got, wantName) {
				t.Fatalf("%s limit=%d got=%v want=%v", driver, limit, got, wantName)
			}
		}
	})

	// Also verify buildDirPageFromFilesOpts under identical prefix collision data.
	memFiles := make(map[string]FileInfo, len(ops))
	for _, op := range ops {
		memFiles[op.Path] = FileInfo{Blob: op.Blob, Size: op.Size, Mode: op.Mode, Time: op.Time}
	}
	for _, limit := range []int{1, 2, 3} {
		got := paginateAll(t, func(curRaw string, lim int) DirPage {
			var cur dirCursor
			hasCur := false
			if curRaw != "" {
				cur, _ = decodeDirCursor(curRaw)
				hasCur = true
			}
			return buildDirPageFromFilesOpts("", memFiles, lim, cur, hasCur, "name", dirSystemExclude, true)
		}, limit)
		if !slices.Equal(got, wantName) {
			t.Fatalf("mem limit=%d got=%v want=%v", limit, got, wantName)
		}
	}
}

func TestParity_DirSortCaseAndSlashOrder(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ops := []journal.Op{
		{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "foo/1.md", Blob: testSHA("1"), Size: 1, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "foo-bar/1.md", Blob: testSHA("2"), Size: 1, Mode: 0o644},
		{Seq: 3, Lamport: 3, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "Z.md", Blob: testSHA("3"), Size: 1, Mode: 0o644},
		{Seq: 4, Lamport: 4, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: testSHA("4"), Size: 1, Mode: 0o644},
		{Seq: 5, Lamport: 5, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "_lint.py", Blob: testSHA("5"), Size: 1, Mode: 0o644},
	}

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		var pg DirPage
		doGetJSON(t, h, "/api/p/"+projID+"/dir?system=include&sort=name", &pg)
		gotDirs := []string{pg.Dirs[0].Path, pg.Dirs[1].Path}
		if !slices.Equal(gotDirs, []string{"foo", "foo-bar"}) {
			t.Fatalf("%s dir order = %v, want [foo foo-bar]", driver, gotDirs)
		}
		gotFiles := []string{pg.Files[0].Name, pg.Files[1].Name, pg.Files[2].Name}
		// asciiLower("_lint.py") = "_lint.py", asciiLower("a.md") = "a.md", asciiLower("Z.md") = "z.md" -> '_' (95) < 'a' (97) < 'z' (122)
		if !slices.Equal(gotFiles, []string{"_lint.py", "a.md", "Z.md"}) {
			t.Fatalf("%s file order = %v, want [_lint.py a.md Z.md]", driver, gotFiles)
		}
	})

	// Verify SQLite & Postgres query planners actually use the expression/partial indexes.
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("explain-" + driver)
		_, _ = ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: "d1", Ops: opsSlice(opsListForExplain(t0)), MarkBackfil: true})

		if driver == "sqlite" {
			var id, parent, notused int
			var detail string
			rows, err := ops.r.QueryContext(ctx, `EXPLAIN QUERY PLAN SELECT path FROM project_files WHERE project = ? AND deleted = 0 AND parent_dir = '' ORDER BY lower(path) ASC, path ASC LIMIT 10`, proj)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var details []string
			for rows.Next() {
				if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
					t.Fatal(err)
				}
				details = append(details, detail)
			}
			joined := strings.Join(details, " | ")
			if !strings.Contains(joined, "idx_pfiles_live_parent_name_ci") {
				t.Fatalf("sqlite plan did not use idx_pfiles_live_parent_name_ci: %s", joined)
			}
		} else if driver == "postgres" {
			// Force planner visibility on small table using enable_seqscan = off? No: assert index exists and test normal EXPLAIN or check pg_indexes validity + enable_seqscan check.
			tx, err := ops.r.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			_, _ = tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`)
			rows, err := tx.QueryContext(ctx, `EXPLAIN SELECT path FROM project_files WHERE project = $1 AND deleted = 0 AND parent_dir = '' ORDER BY lower(path COLLATE "C") ASC, path ASC LIMIT 10`, proj)
			if err != nil {
				t.Fatal(err)
			}
			var plan []string
			for rows.Next() {
				var line string
				_ = rows.Scan(&line)
				plan = append(plan, line)
			}
			rows.Close()
			joined := strings.Join(plan, "\n")
			if !strings.Contains(joined, "idx_pfiles_live_parent_name_ci") {
				t.Fatalf("postgres plan did not use idx_pfiles_live_parent_name_ci:\n%s", joined)
			}
		}
	})
}

func opsSlice(xs []journal.Op) []journal.Op { return xs }

func opsListForExplain(t0 time.Time) []journal.Op {
	return []journal.Op{
		{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: testSHA("a"), Size: 1, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "b/c.md", Blob: testSHA("b"), Size: 1, Mode: 0o644},
	}
}

func TestParity_DirUnfoldedConflictsAndItemCount(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ops := []journal.Op{
		{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "accounts/a.md", Blob: testSHA("a"), Size: 100, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "accounts/a.md.bdrive-conflict-dev2-20261201T100001Z", Blob: testSHA("ac"), Size: 222, Mode: 0o644},
		{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "accounts/.env", Blob: testSHA("env"), Size: 12, Mode: 0o644},
		{Seq: 4, Lamport: 4, Time: t0.Add(3 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "accounts/_lint.py", Blob: testSHA("lint"), Size: 34, Mode: 0o644},
	}

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		var rootPage, listing DirPage
		doGetJSON(t, h, "/api/p/"+projID+"/dir", &rootPage)
		doGetJSON(t, h, "/api/p/"+projID+"/dir?prefix=accounts/&system=include&fold_conflicts=0", &listing)
		// rootPage accounts item_count == 4 (a.md + conflict + .env + _lint.py), matching listing!
		if rootPage.Dirs[0].ItemCount != int64(listing.DirCount+listing.FileCount) || listing.FileCount != 4 {
			t.Fatalf("%s item_count=%d vs listing=%d+%d", driver, rootPage.Dirs[0].ItemCount, listing.DirCount, listing.FileCount)
		}
		foundConflict := false
		for _, f := range listing.Files {
			if strings.Contains(f.Path, ".bdrive-conflict-") {
				foundConflict = true
				if f.Size != 222 {
					t.Fatalf("%s unfolded conflict size=%d, want 222", driver, f.Size)
				}
			}
		}
		if !foundConflict {
			t.Fatalf("%s unfolded conflict missing from listing: %+v", driver, listing.Files)
		}
	})
}

func TestParity_InsightsVisibilityReadsByFolderAndAllDays(t *testing.T) {
	now := time.Now().UTC()
	ops := []journal.Op{
		{Seq: 1, Lamport: 1, Time: now.Add(-10 * 24 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: "open/live.md", Blob: testSHA("1"), Size: 10, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: now.Add(-40 * 24 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: "open/unread.md", Blob: testSHA("2"), Size: 10, Mode: 0o644},
		{Seq: 3, Lamport: 3, Time: now.Add(-40 * 24 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: "open/old_del.md", Blob: testSHA("3"), Size: 10, Mode: 0o644},
		{Seq: 4, Lamport: 4, Time: now.Add(-5 * 24 * time.Hour), Device: "d1", Kind: journal.KindDelete, Path: "open/old_del.md"},
		{Seq: 5, Lamport: 5, Time: now.Add(-20 * 24 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: "gone/old.md", Blob: testSHA("4"), Size: 10, Mode: 0o644},
		{Seq: 6, Lamport: 6, Time: now.Add(-2 * 24 * time.Hour), Device: "d1", Kind: journal.KindDelete, Path: "gone/old.md"},
		{Seq: 7, Lamport: 7, Time: now.Add(-10 * 24 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: "secret/hidden.md", Blob: testSHA("5"), Size: 10, Mode: 0o644},
		{Seq: 8, Lamport: 8, Time: now.Add(-10 * 24 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: "open/raw\xff_vis.md", Blob: testSHA("6"), Size: 10, Mode: 0o644},
		{Seq: 9, Lamport: 9, Time: now.Add(-40 * 24 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: "open/unread2.md", Blob: testSHA("7"), Size: 10, Mode: 0o644},
	}
	seedReads := func(rl *ReadLedger, projID string, _ time.Time) {
		for _, actor := range []string{"alice@x.io", "carol@x.io", "dave@x.io"} {
			rl.Record(projID, "open/live.md", "human", actor)
		}
		rl.Record(projID, "open/old_del.md", "agent", "bot")
		rl.Record(projID, "open/raw\xff_vis.md", "human", "bob@x.io")
		rl.Record(projID, "gone/old.md", "human", "alice@x.io")
		rl.Record(projID, "secret/hidden.md", "human", "alice@x.io")
	}

	forEachBrowseBackendHTTP(t, ops, seedReads, func(t *testing.T, driver string, _ http.Handler, projID string, srv *Server) {
		// Configure folder-level denial on secret/ via ProjectDB + BuiltinAuth so handleInsights tests real HTTP vis filtering.
		auth, err := OpenBuiltinAuth(filepath.Join(t.TempDir(), "auth.json"), true, nil)
		if err != nil {
			t.Fatal(err)
		}
		srv.Auth = auth
		orgs, err := OpenOrgDB(filepath.Join(t.TempDir(), "orgs.json"))
		if err != nil {
			t.Fatal(err)
		}
		srv.Dir = LocalDirectory{OrgDB: orgs}
		h := srv.Handler()

		org, err := orgs.Create("team", "alice@x.io")
		if err != nil {
			t.Fatal(err)
		}
		if err := orgs.AddMember(org.ID, "bob@x.io", RoleMember); err != nil {
			t.Fatal(err)
		}
		if err := srv.Projects.SetOrg(projID, org.ID); err != nil {
			t.Fatal(err)
		}
		aliceCookie := signupAndSession(t, h, "alice@x.io", "Alice", "password1")
		bobCookie := signupAndSession(t, h, "bob@x.io", "Bob", "password1")
		_ = aliceCookie
		if err := srv.Projects.SetDefault(projID, PermWrite); err != nil {
			t.Fatal(err)
		}
		if err := srv.Projects.SetFolder(projID, FolderRule{Prefix: "secret/", Default: PermNone}); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodGet, "/api/p/"+projID+"/insights?mode=full&days=30", nil)
		req.AddCookie(bobCookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("%s /insights status=%d body=%s", driver, rec.Code, rec.Body.String())
		}
		var res InsightsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}

		// INV-09: secret/hidden.md must not appear in orphans or treemap or reads_by_folder!
		for _, o := range *res.Orphans {
			if strings.HasPrefix(o.Path, "secret/") {
				t.Fatalf("%s orphan leaked restricted path: %+v", driver, o)
			}
		}
		// Raw non-UTF-8 visible file must be counted ONCE, not twice (open has 4 live visible files: live.md, unread.md, unread2.md, raw*_vis.md).
		if res.TotalFiles == nil || *res.TotalFiles != 4 {
			t.Fatalf("%s total_files = %v, want 4 (no raw double-count)", driver, res.TotalFiles)
		}
		// INV-13: reads_by_folder must contain "open" with 5 reads (3 live.md + 1 old_del.md + 1 raw*_vis.md), NOT deleted root "gone"!
		if len(res.ReadsByFolder) != 1 || res.ReadsByFolder[0].Name != "open" || res.ReadsByFolder[0].Reads != 5 {
			t.Fatalf("%s reads_by_folder = %+v, want [{open 5 ...}]", driver, res.ReadsByFolder)
		}
		// INV-15: Treemap "open" has 2 read live files (-10d, reads=4) + 2 unread live files (-40d); sorted allDays=[10,10,40,40] -> median [4/2]=40, readDays=[10,10] -> median 10!
		if len(*res.TreemapFolders) != 1 || (*res.TreemapFolders)[0].Key != "open" {
			t.Fatalf("%s treemap = %+v", driver, *res.TreemapFolders)
		}
		tm := (*res.TreemapFolders)[0]
		if tm.FileCount != 4 || tm.Reads != 4 || tm.Days < 9 || tm.Days > 11 || tm.AllDays < 39 || tm.AllDays > 41 {
			t.Fatalf("%s open metrics = %+v, want count=4 reads=4 days~10 all_days~40", driver, tm)
		}
	})
}

func TestParity_SearchLargeRecallExcludeConflictsAndUnified(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var ops []journal.Op
	var seq int64 = 1
	// 2,100 files alphabetically before "zzz_exact_note.md" to prove Postgres does NOT truncate at arbitrary LIMIT 2000.
	for i := 0; i < 2100; i++ {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: t0, Device: "d1", Kind: journal.KindPut,
			Path: fmt.Sprintf("bulk/note_%04d.md", i),
			Blob: testSHA(fmt.Sprintf("b%d", i)), Size: 5, Mode: 0o644,
		})
		seq++
	}
	special := []string{
		"docs/build_tool.md",
		"folder/alpha_middle_beta.md",
		"orphan_unique_zzz.md.bdrive-conflict-dev2-20261201T100000Z",
		"zzz/exact_note.md",
		"ExactDir/item.md",
	}
	for _, p := range special {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: t0, Device: "d1", Kind: journal.KindPut,
			Path: p, Blob: testSHA(p), Size: 5, Mode: 0o644,
		})
		seq++
	}

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		// 1. Over >2000 files matching "note": exact basename match zzz/exact_note.md must be recalled!
		var sExact SearchResult
		doGetJSON(t, h, "/api/p/"+projID+"/search?q="+url.QueryEscape("exact_note"), &sExact)
		if len(sExact.Files) == 0 || sExact.Files[0].Path != "zzz/exact_note.md" {
			t.Fatalf("%s >2000 recall missed zzz/exact_note.md: %+v", driver, sExact.Files)
		}

		// 2. Multi-token Tier-2 match even with another common prefix.
		var sMulti SearchResult
		doGetJSON(t, h, "/api/p/"+projID+"/search?q="+url.QueryEscape("alpha beta"), &sMulti)
		if len(sMulti.Files) == 0 || sMulti.Files[0].Path != "folder/alpha_middle_beta.md" {
			t.Fatalf("%s multi-token Tier-2 failed: %+v", driver, sMulti.Files)
		}

		// 3. Subsequence Tier-3 match ("bt" -> "docs/build_tool.md").
		var sSubseq SearchResult
		doGetJSON(t, h, "/api/p/"+projID+"/search?q=bt", &sSubseq)
		foundBT := false
		for _, f := range sSubseq.Files {
			if f.Path == "docs/build_tool.md" {
				foundBT = true
			}
		}
		if !foundBT {
			t.Fatalf("%s subsequence Tier-3 failed for bt -> docs/build_tool.md: %+v", driver, sSubseq.Files)
		}

		// 4. exclude_conflicts=1 excludes orphan conflicts; without it includes them.
		var sNoConf, sWithConf SearchResult
		doGetJSON(t, h, "/api/p/"+projID+"/search?q=orphan_unique&exclude_conflicts=1&pool=unified", &sNoConf)
		doGetJSON(t, h, "/api/p/"+projID+"/search?q=orphan_unique", &sWithConf)
		if len(sNoConf.Files) != 0 || len(sWithConf.Files) != 1 {
			t.Fatalf("%s exclude_conflicts mismatch: noConf=%+v withConf=%+v", driver, sNoConf.Files, sWithConf.Files)
		}

		// 5. pool=unified returns mixed dir+file hits bounded by limit_dirs/limit_files, and typo 1-char-drop recalls exact_npte.
		var sUnified, sTypo SearchResult
		doGetJSON(t, h, "/api/p/"+projID+"/search?q=ExactDir&pool=unified&limit_dirs=1&limit_files=1", &sUnified)
		if len(sUnified.Dirs) != 1 || len(sUnified.Files) != 1 || sUnified.Dirs[0].Path != "ExactDir" || sUnified.Files[0].Path != "ExactDir/item.md" {
			t.Fatalf("%s pool=unified mixed ranking mismatch: dirs=%+v files=%+v", driver, sUnified.Dirs, sUnified.Files)
		}
		doGetJSON(t, h, "/api/p/"+projID+"/search?q=exact_npte", &sTypo)
		if len(sTypo.Files) == 0 || sTypo.Files[0].Path != "zzz/exact_note.md" || !sTypo.Files[0].Typo {
			t.Fatalf("%s 5+ rune typo pass missed zzz/exact_note.md: %+v", driver, sTypo.Files)
		}
	})
}

func TestParity_SummaryStrictSincePathsOnlyAndConflicts(t *testing.T) {
	since := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	nfdOrig := norm.NFD.String("café.md")
	nfcConflict := norm.NFC.String("café.md") + ".bdrive-conflict-dev2-20261201T120001Z"
	ops := []journal.Op{
		{Seq: 1, Lamport: 1, Time: since, Device: "d1", Kind: journal.KindPut, Path: "eq/at_since.md", Blob: testSHA("eq"), Size: 10, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: since.Add(time.Nanosecond), Device: "d1", Kind: journal.KindPut, Path: "gt/after_since.md", Blob: testSHA("gt"), Size: 20, Mode: 0o644},
		{Seq: 3, Lamport: 3, Time: since.Add(-time.Hour), Device: "d1", Kind: journal.KindPut, Path: nfdOrig, Blob: testSHA("orig"), Size: 30, Mode: 0o644},
		{Seq: 4, Lamport: 4, Time: since.Add(-time.Minute), Device: "d1", Kind: journal.KindPut, Path: nfcConflict, Blob: testSHA("conf"), Size: 99, Mode: 0o644},
		{Seq: 5, Lamport: 5, Time: since.Add(-time.Minute), Device: "d1", Kind: journal.KindPut, Path: "orphan.md.bdrive-conflict-dev2-20261201T115900Z", Blob: testSHA("orph"), Size: 77, Mode: 0o644},
	}

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		var sumFull, sumPaths SummaryResult
		doGetJSON(t, h, "/api/p/"+projID+"/summary?paths=eq/at_since.md&since="+url.QueryEscape(since.Format(time.RFC3339Nano)), &sumFull)
		doGetJSON(t, h, "/api/p/"+projID+"/summary?paths_only=1&paths=eq/at_since.md", &sumPaths)

		// Strict >: eq/ excluded, gt/ included!
		if (*sumFull.FreshDirs)["eq/"] != 0 || (*sumFull.FreshDirs)["gt/"] != 1 {
			t.Fatalf("%s fresh_dirs strict '>' mismatch: %+v", driver, *sumFull.FreshDirs)
		}
		// SummaryConflict Size + OriginalLive + NFD/NFC match!
		if len(sumFull.Conflicts) != 2 {
			t.Fatalf("%s conflicts = %+v, want 2", driver, sumFull.Conflicts)
		}
		byPath := map[string]SummaryConflict{}
		for _, c := range sumFull.Conflicts {
			byPath[c.Path] = c
		}
		if c := byPath[nfcConflict]; c.Size != 99 || !c.OriginalLive {
			t.Fatalf("%s nfd conflict mismatch: %+v", driver, c)
		}
		if c := byPath["orphan.md.bdrive-conflict-dev2-20261201T115900Z"]; c.Size != 77 || c.OriginalLive {
			t.Fatalf("%s orphan conflict mismatch: %+v", driver, c)
		}

		// paths_only=1 must populate Files only, leaving Conflicts/FreshDirs/LatestTime empty!
		if !sumPaths.Files["eq/at_since.md"].Live || sumPaths.FileCount != 0 || len(sumPaths.Conflicts) != 0 || sumPaths.FreshDirs != nil {
			t.Fatalf("%s paths_only=1 leaked extra work: %+v", driver, sumPaths)
		}
	})
}

func TestParity_WikilinkEntitiesResolveStatVaryAndDrillCap(t *testing.T) {
	// INV-35: HTML entity decoding in extractWikiTargets via html.UnescapeString
	htmlSnippet := `<p><a href="wiki:O&#x27;Connor&#x2F;Note&nbsp;1&amp;2">link</a></p>`
	targets := extractWikiTargets(htmlSnippet)
	if !slices.Equal(targets, []string{"O'Connor/Note\u00a01&2"}) {
		t.Fatalf("extractWikiTargets entities = %#v", targets)
	}

	// INV-36 & INV-40: ResolveStat Vary header + DrillCap 1000
	now := time.Now().UTC()
	var ops []journal.Op
	var seq int64 = 1
	for i := 0; i < 1050; i++ {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: now.Add(-time.Duration(i) * time.Minute),
			Device: "d1", Kind: journal.KindPut,
			Path: fmt.Sprintf("big/f-%04d.md", i),
			Blob: testSHA(fmt.Sprintf("big-%d", i)), Size: 3, Mode: 0o644,
		})
		seq++
	}
	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		rec := doGetJSON(t, h, "/api/p/"+projID+"/resolve?stat=1&path=big/f-0001.md", nil)
		if !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), receiptHeader) {
			t.Fatalf("%s /resolve?stat=1 missing Vary: %v", driver, rec.Header().Values("Vary"))
		}
		var ins InsightsResponse
		doGetJSON(t, h, "/api/p/"+projID+"/insights?mode=full&drill=big", &ins)
		if ins.DrillFiles == nil || len(*ins.DrillFiles) != insightsDrillCap || !ins.DrillTruncated {
			t.Fatalf("%s drill cap mismatch: len=%v truncated=%v", driver, ins.DrillFiles, ins.DrillTruncated)
		}
	})

	// INV-36: nfc_ambiguous dir+file collision & seenNFC deduplication (dir before file, unique paths).
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	dirMixed := "c\u00e9a\u0300"     // NFC + NFD
	fileMixed := "ce\u0301\u00e0"    // NFD + NFC
	queryNFC := norm.NFC.String(dirMixed) // "c\u00e9\u00e0"
	nfcOps := []journal.Op{
		{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: dirMixed + "/sub.md", Blob: testSHA("d"), Size: 1, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: t0, Device: "d1", Kind: journal.KindPut, Path: fileMixed, Blob: testSHA("f1"), Size: 1, Mode: 0o644},
	}
	forEachBrowseBackendHTTP(t, nfcOps, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		var rs ResolveStatResult
		doGetJSON(t, h, "/api/p/"+projID+"/resolve?stat=1&path="+url.QueryEscape(queryNFC), &rs)
		if rs.Kind != "nfc_ambiguous" || len(rs.NFCTwins) != 2 {
			t.Fatalf("%s nfc_ambiguous mismatch: %+v", driver, rs)
		}
		if rs.NFCTwins[0].Kind != "dir" || rs.NFCTwins[0].Path != dirMixed || rs.NFCTwins[1].Kind != "file" || rs.NFCTwins[1].Path != fileMixed {
			t.Fatalf("%s NFCTwins dir-first order mismatch: %+v", driver, rs.NFCTwins)
		}
	})
}

func TestParity_SummaryVisibilityDoesNotStarveBehind25kHiddenFiles(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	since := t0
	var visOps []journal.Op
	for i := int64(1); i <= 3; i++ {
		visOps = append(visOps, journal.Op{
			Seq: i, Lamport: i, Time: t0.Add(time.Duration(i) * time.Second),
			Device: "d1", Kind: journal.KindPut,
			Path: fmt.Sprintf("open/v-%d.md", i), Blob: testSHA(fmt.Sprintf("v-%d", i)), Size: 1, Mode: 0o644,
		})
	}

	forEachOpStoreBackend(t, func(t *testing.T, store *OpStore, driver string) {
		ctx := context.Background()
		srv, _, p, _ := seedBrowseOpStoreHub(t, store)
		if _, err := store.CommitOps(ctx, CommitOpsRequest{Project: p.ID, JournalDev: "d1", Ops: visOps, MarkBackfil: true}); err != nil {
			t.Fatalf("%s CommitOps: %v", driver, err)
		}
		// Seed 25,500 newer inaccessible files in secret/ via single multi-row SQL batches so it completes in <1s under -race.
		tx, err := store.w.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		hiddenUnix := t0.Add(time.Hour).Unix()
		hiddenTS := t0.Add(time.Hour).UTC().Format(time.RFC3339Nano)
		blobH := testSHA("h")
		const totalHidden = 25500
		const chunk = 500
		for start := 1; start <= totalHidden; start += chunk {
			end := min(start+chunk-1, totalHidden)
			var b strings.Builder
			args := make([]any, 0, (end-start+1)*13)
			b.WriteString(`INSERT INTO project_files (project, path, win, blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq, deleted, ever_blob, path_fold, parent_dir, base_fold, op_unix, op_nsec) VALUES `)
			for i := start; i <= end; i++ {
				if i > start {
					b.WriteByte(',')
				}
				pHex := fmt.Sprintf("secret/h-%05d.md", i)
				baseFold := fmt.Sprintf("h-%05d.md", i)
				b.WriteString(`(?, ?, '', ?, 1, 420, '', ?, '', '', '', 'd1', 'd1', ?, ?, 0, 1, ?, 'secret/', ?, ?, ?)`)
				args = append(args, p.ID, pHex, blobH, hiddenTS, int64(i+10), int64(i+10), pHex, baseFold, hiddenUnix, int32(i))
			}
			if _, err := tx.ExecContext(ctx, store.q(b.String()), args...); err != nil {
				t.Fatalf("%s bulk insert hidden batch %d: %v", driver, start, err)
			}
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		if err := srv.Projects.SetFolder(p.ID, FolderRule{Prefix: "secret/", Default: PermNone}); err != nil {
			t.Fatal(err)
		}
		updated, ok := srv.Projects.Get(p.ID)
		if !ok {
			t.Fatal("missing project")
		}
		vis := pathFilter{email: "bob@x.io", base: PermWrite, project: updated, on: true}
		sum, err := store.SummaryOpts(ctx, p.ID, nil, since, true, false, vis)
		if err != nil {
			t.Fatalf("%s SummaryOpts: %v", driver, err)
		}
		if sum.FreshTruncated || sum.FreshDirs == nil || (*sum.FreshDirs)["open/"] != 3 {
			t.Fatalf("%s 25k hidden starvation check failed: truncated=%v dirs=%v", driver, sum.FreshTruncated, sum.FreshDirs)
		}

		// Also verify >5000 visible UTF-8 fresh files + 1 even newer visible non-UTF-8 raw file merges in mtime order (newest raw kept, not dropped after 5000).
		tx2, err := store.w.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx2.Rollback()
		for start := 1; start <= 5005; start += chunk {
			end := min(start+chunk-1, 5005)
			var b strings.Builder
			args := make([]any, 0, (end-start+1)*13)
			b.WriteString(`INSERT INTO project_files (project, path, win, blob, size, mode, link, op_time, user_email, user_name, author, device, device_id, lamport, dev_seq, deleted, ever_blob, path_fold, parent_dir, base_fold, op_unix, op_nsec) VALUES `)
			u := t0.Add(10 * time.Second).Unix()
			ts := t0.Add(10 * time.Second).UTC().Format(time.RFC3339Nano)
			for i := start; i <= end; i++ {
				if i > start {
					b.WriteByte(',')
				}
				pHex := fmt.Sprintf("open/f-%04d.md", i)
				baseFold := fmt.Sprintf("f-%04d.md", i)
				b.WriteString(`(?, ?, '', ?, 1, 420, '', ?, '', '', '', 'd1', 'd1', ?, ?, 0, 1, ?, 'open/', ?, ?, ?)`)
				args = append(args, p.ID, pHex, blobH, ts, int64(30000+i), int64(30000+i), pHex, baseFold, u, int32(i))
			}
			if _, err := tx2.ExecContext(ctx, store.q(b.String()), args...); err != nil {
				t.Fatalf("%s bulk insert 5k visible batch %d: %v", driver, start, err)
			}
		}
		if err := tx2.Commit(); err != nil {
			t.Fatal(err)
		}
		newestRaw := "fresh_raw/new\xff.md"
		if _, err := store.CommitOps(ctx, CommitOpsRequest{
			Project: p.ID, JournalDev: "d1",
			Ops: []journal.Op{{Seq: 40000, Lamport: 40000, Time: t0.Add(2 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: newestRaw, Blob: testSHA("nr"), Size: 1, Mode: 0o644}},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}
		sum2, err := store.SummaryOpts(ctx, p.ID, nil, since, true, false, vis)
		if err != nil {
			t.Fatalf("%s SummaryOpts >5k raw merge: %v", driver, err)
		}
		if !sum2.FreshTruncated || sum2.FreshDirs == nil || (*sum2.FreshDirs)["fresh_raw/"] != 1 || (*sum2.FreshDirs)["open/"] != 4999 {
			t.Fatalf("%s >5k raw merge mismatch: truncated=%v dirs=%v", driver, sum2.FreshTruncated, sum2.FreshDirs)
		}
	})
}

func TestParity_EnsurePGIndexesHealthy(t *testing.T) {
	dsn := os.Getenv("BDRIVE_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("BDRIVE_TEST_POSTGRES not set")
	}
	ops, err := OpenOpStore("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	wantIdx := []string{
		"idx_pdirs_parent_name_ci",
		"idx_pdirs_parent_mtime_v2",
		"idx_pfiles_live_parent_name_ci",
		"idx_pfiles_live_mtime",
		"idx_pfiles_live_parent_mtime_v2",
		"idx_pfiles_live_fold_inc",
		"idx_pfiles_live_base_fold_inc",
	}
	for _, name := range wantIdx {
		var exists bool
		if err := ops.r.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM pg_indexes WHERE indexname = $1)`, name).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			t.Fatalf("postgres missing index %s", name)
		}
	}
}

func TestParity_RawNonUTF8ConflictsAndFreshCap5000AndLegacyIncludeSystem(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	since := t0.Add(-time.Hour)
	rawOrig := "notes/raw\xff.md"
	rawConflict := "notes/raw\xff.md.bdrive-conflict-dev2-20261201T100001Z"

	var ops []journal.Op
	var seq int64 = 1
	// 5,001 fresh files across two folders to hit freshCap = 5000!
	for i := 0; i < 5001; i++ {
		ops = append(ops, journal.Op{
			Seq: seq, Lamport: seq, Time: t0.Add(time.Duration(i) * time.Millisecond),
			Device: "d1", Kind: journal.KindPut,
			Path: fmt.Sprintf("fresh/f-%04d.md", i),
			Blob: testSHA(fmt.Sprintf("fc-%d", i)), Size: 1, Mode: 0o644,
		})
		seq++
	}
	ops = append(ops,
		journal.Op{Seq: seq, Lamport: seq, Time: t0.Add(-2 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: ".hidden_legacy.md", Blob: testSHA("hl"), Size: 1, Mode: 0o644},
		journal.Op{Seq: seq + 1, Lamport: seq + 1, Time: t0.Add(-2 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: rawOrig, Blob: testSHA("ro"), Size: 10, Mode: 0o644},
		journal.Op{Seq: seq + 2, Lamport: seq + 2, Time: t0.Add(-2 * time.Hour), Device: "d1", Kind: journal.KindPut, Path: rawConflict, Blob: testSHA("rc"), Size: 55, Mode: 0o644},
	)

	forEachBrowseBackendHTTP(t, ops, nil, func(t *testing.T, driver string, h http.Handler, projID string, _ *Server) {
		// 1. Fresh cap = 5000
		var sum SummaryResult
		doGetJSON(t, h, "/api/p/"+projID+"/summary?since="+url.QueryEscape(since.Format(time.RFC3339Nano)), &sum)
		if !sum.FreshTruncated || sum.FreshDirs == nil || (*sum.FreshDirs)["fresh/"] != 5000 {
			t.Fatalf("%s fresh_cap mismatch: truncated=%v dirs=%v", driver, sum.FreshTruncated, sum.FreshDirs)
		}
		// 2. Non-UTF-8 raw conflict in Summary.Conflicts (encoding/json maps invalid UTF-8 bytes to U+FFFD over HTTP).
		foundRaw := false
		for _, c := range sum.Conflicts {
			if strings.HasPrefix(c.Path, "notes/raw") && strings.Contains(c.Path, ".bdrive-conflict-") && c.Size == 55 && c.OriginalLive {
				foundRaw = true
			}
		}
		if !foundRaw {
			t.Fatalf("%s missing raw conflict in Summary.Conflicts: %+v", driver, sum.Conflicts)
		}
		// 3. Mixed-rollout legacy ?include_system=1
		var pgLegacy DirPage
		doGetJSON(t, h, "/api/p/"+projID+"/dir?include_system=1", &pgLegacy)
		sawHidden := false
		for _, f := range pgLegacy.Files {
			if f.Path == ".hidden_legacy.md" {
				sawHidden = true
			}
		}
		if !sawHidden || pgLegacy.SystemCount < 1 {
			t.Fatalf("%s legacy include_system=1 mismatch: %+v", driver, pgLegacy)
		}
	})
}
