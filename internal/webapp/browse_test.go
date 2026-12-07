package webapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

func seedBrowseOpStoreHub(t *testing.T, ops *OpStore) (*Server, http.Handler, Project, remote.Backend) {
	t.Helper()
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
	p, _, err := db.GetOrCreate(uniqueProject("browse"), "")
	if err != nil {
		t.Fatal(err)
	}
	if ops != nil {
		if err := ops.EnsureBackfilled(ctx, p.ID, remote.Prefixed(be, p.ID)); err != nil {
			t.Fatal(err)
		}
	}
	readsLedger, err := OpenReadLedger(filepath.Join(t.TempDir(), "reads.json"), 0)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Root: be, Projects: db, Ops: ops,
		Device:  Identity{ID: "hub-browse", Name: "Hub", Author: "alice@x.io"},
		Reads:   readsLedger.WithSessions(OpenSessionReadRepo(filepath.Join(t.TempDir(), "sessions.json")), 0),
		Refresh: 60 * time.Second, Upload: UploadConfig{Enabled: true},
	}
	h := srv.Handler()
	t.Cleanup(func() {
		_ = srv.Close(context.Background())
		if ops == nil {
			_ = srv.CloseOps()
		}
	})
	return srv, h, p, be
}

func TestBrowse_ProjectDirsIncrementalAndDeletes(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("pdirs-" + driver)
		t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		// 1. Seed a/b/old.md (t0), a/b/new.md (t0+10s), a/top.md (t0+5s), root.md (t0+1s).
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "a/b/old.md", Blob: testSHA("old"), Size: 3, Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0.Add(10 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "a/b/new.md", Blob: testSHA("new"), Size: 3, Mode: 0o644},
				{Seq: 3, Lamport: 3, Time: t0.Add(5 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "a/top.md", Blob: testSHA("top"), Size: 3, Mode: 0o644},
				{Seq: 4, Lamport: 4, Time: t0.Add(1 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "root.md", Blob: testSHA("root"), Size: 4, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("seed ops: %v", err)
		}

		rootPage, err := ops.ListDirPage(ctx, proj, "", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatalf("root ListDirPage: %v", err)
		}
		if rootPage.DirCount != 1 || len(rootPage.Dirs) != 1 || rootPage.Dirs[0].Path != "a" || rootPage.Dirs[0].ItemCount != 2 || !rootPage.Dirs[0].Time.Equal(t0.Add(10*time.Second)) {
			t.Fatalf("root dir mismatch: %+v", rootPage)
		}
		aPage, err := ops.ListDirPage(ctx, proj, "a/", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatalf("a/ ListDirPage: %v", err)
		}
		if aPage.DirCount != 1 || aPage.Dirs[0].Path != "a/b" || aPage.Dirs[0].ItemCount != 2 || !aPage.Dirs[0].Time.Equal(t0.Add(10*time.Second)) || aPage.FileCount != 1 {
			t.Fatalf("a/ page mismatch: %+v", aPage)
		}

		// 2. Delete newest file a/b/new.md -> latest_time on a/b/ drops back to t0, and on a/ drops to t0+5s (from a/top.md)!
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 5, Lamport: 5, Time: t0.Add(20 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "a/b/new.md"},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("delete newest: %v", err)
		}
		aPage, err = ops.ListDirPage(ctx, proj, "a/", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if aPage.Dirs[0].ItemCount != 1 || !aPage.Dirs[0].Time.Equal(t0) {
			t.Fatalf("after deleting newest in a/b/: dir=%+v want count=1 time=%v", aPage.Dirs[0], t0)
		}
		rootPage, err = ops.ListDirPage(ctx, proj, "", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if !rootPage.Dirs[0].Time.Equal(t0.Add(5 * time.Second)) {
			t.Fatalf("after deleting newest, a/ time = %v, want %v", rootPage.Dirs[0].Time, t0.Add(5*time.Second))
		}

		// 3. Delete remaining file in a/b/ AND a/top.md -> both a/b/ and a/ must be pruned cleanly!
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 6, Lamport: 6, Time: t0.Add(30 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "a/b/old.md"},
				{Seq: 7, Lamport: 7, Time: t0.Add(31 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "a/top.md"},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("delete remaining: %v", err)
		}
		rootPage, err = ops.ListDirPage(ctx, proj, "", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if rootPage.DirCount != 0 || len(rootPage.Dirs) != 0 || rootPage.FileCount != 1 {
			t.Fatalf("expected pruned empty dirs, got: %+v", rootPage)
		}

		// 4. Force full rebuild (dirs_seq = -1) after another nested insert and confirm parity.
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 8, Lamport: 8, Time: t0.Add(40 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "x/y/z.md", Blob: testSHA("z"), Size: 1, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_seq SET dirs_seq = -1 WHERE project = ?`), proj); err != nil {
			t.Fatal(err)
		}
		rootPage, err = ops.ListDirPage(ctx, proj, "", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatal(err)
		}
		if rootPage.DirCount != 1 || rootPage.Dirs[0].Path != "x" || !rootPage.Dirs[0].Time.Equal(t0.Add(40*time.Second)) {
			t.Fatalf("after rebuild: %+v", rootPage)
		}
	})
}

func TestBrowse_DirPaginationSortSystemConflictsAndETag(t *testing.T) {
	srv, h, p, _ := seedBrowseOpStoreHub(t, nil)
	base := "/api/p/" + p.ID + "/"

	// Upload dirs, files, conflict copies, and system files via HTTP upload API so ETag/receipts are exercised end-to-end.
	uploads := []struct{ path, body string }{
		{"d1/f.md", "d1"},
		{"d2/f.md", "d2"},
		{"alpha.md", "a"},
		{"beta.md", "b"},
		{"gamma.md", "g"},
		{"alpha.md.bdrive-conflict-dev2-20261201T000000Z", "conflict"},
		{"orphan.md.bdrive-conflict-dev2-20261201T000000Z", "orphan conflict"},
		{".obsidian/app.json", "{}"},
	}
	for _, u := range uploads {
		if rec := putContent(t, h, base+"upload/content?path="+url.QueryEscape(u.path), u.body, ""); rec.Code != 200 {
			t.Fatalf("upload %s: %d %s", u.path, rec.Code, rec.Body)
		}
	}

	// Paginate root with limit=2 (without include_system).
	var allDirs []string
	var allFiles []DirListFile
	cursor := ""
	var firstPage DirPage
	var firstETag string
	for pageNum := 0; pageNum < 10; pageNum++ {
		q := "dir?limit=2"
		if cursor != "" {
			q += "&cursor=" + url.QueryEscape(cursor)
		}
		rec := get(t, h, base+q)
		if rec.Code != 200 {
			t.Fatalf("page %d: %d %s", pageNum, rec.Code, rec.Body)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" {
			t.Fatalf("dir Cache-Control = %q, want private, no-cache", cc)
		}
		if !strings.Contains(strings.Join(rec.Header().Values("Vary"), ","), receiptHeader) {
			t.Fatalf("dir Vary missing %s: %v", receiptHeader, rec.Header().Values("Vary"))
		}
		var page DirPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		if pageNum == 0 {
			firstPage = page
			firstETag = rec.Header().Get("ETag")
		}
		for _, d := range page.Dirs {
			allDirs = append(allDirs, d.Name)
		}
		allFiles = append(allFiles, page.Files...)
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	if firstPage.DirCount != 2 || firstPage.FileCount != 4 || !firstPage.HasSystem {
		t.Fatalf("unexpected root counts/has_system: %+v", firstPage)
	}
	if !slices.Equal(allDirs, []string{"d1", "d2"}) {
		t.Fatalf("dirs = %v, want [d1 d2]", allDirs)
	}
	var gotPaths []string
	var alphaConflictCount int
	for _, f := range allFiles {
		gotPaths = append(gotPaths, f.Path)
		if f.Path == "alpha.md" {
			alphaConflictCount = f.ConflictCount
		}
	}
	// alpha.md's conflict is folded into conflict_count=1; orphan conflict stays visible.
	wantPaths := []string{"alpha.md", "beta.md", "gamma.md", "orphan.md.bdrive-conflict-dev2-20261201T000000Z"}
	if !slices.Equal(gotPaths, wantPaths) || alphaConflictCount != 1 {
		t.Fatalf("files=%v (alpha conflicts=%d), want %v (conflicts=1)", gotPaths, alphaConflictCount, wantPaths)
	}

	// If-None-Match 304 fast-path!
	if firstETag == "" {
		t.Fatal("missing dir ETag")
	}
	rec304 := secfixDo(t, h, "GET", base+"dir?limit=2", nil, nil, map[string]string{"If-None-Match": firstETag})
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("dir 304: got %d %s", rec304.Code, rec304.Body)
	}

	// Upload another file -> ETag must change!
	if rec := putContent(t, h, base+"upload/content?path=zeta.md", "z", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	rec200 := secfixDo(t, h, "GET", base+"dir?limit=2", nil, nil, map[string]string{"If-None-Match": firstETag})
	if rec200.Code != 200 || rec200.Header().Get("ETag") == firstETag {
		t.Fatalf("after write expected 200 & new ETag: code=%d old=%q new=%q", rec200.Code, firstETag, rec200.Header().Get("ETag"))
	}

	// include_system=1 reveals .obsidian dir and .DS_Store file.
	recSys := get(t, h, base+"dir?include_system=1")
	if recSys.Code != 200 {
		t.Fatal(recSys.Code)
	}
	var sysPage DirPage
	if err := json.Unmarshal(recSys.Body.Bytes(), &sysPage); err != nil {
		t.Fatal(err)
	}
	if sysPage.DirCount != 3 || sysPage.FileCount != 5 {
		t.Fatalf("include_system counts: dirs=%d files=%d", sysPage.DirCount, sysPage.FileCount)
	}

	// sort=recent pagination should still return every file once cleanly.
	var recentNames []string
	curR := ""
	for i := 0; i < 10; i++ {
		q := "dir?sort=recent&limit=2"
		if curR != "" {
			q += "&cursor=" + url.QueryEscape(curR)
		}
		rec := get(t, h, base+q)
		if rec.Code != 200 {
			t.Fatal(rec.Code)
		}
		var page DirPage
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, f := range page.Files {
			recentNames = append(recentNames, f.Name)
		}
		if !page.HasMore {
			break
		}
		curR = page.NextCursor
	}
	if len(recentNames) != 5 || !slices.Contains(recentNames, "zeta.md") {
		t.Fatalf("recent sort files = %v, want 5 files incl zeta.md", recentNames)
	}
	_ = srv
}

func TestBrowse_VisibilityIsolationOnAllEndpoints(t *testing.T) {
	h, _, c, p, _ := hiddenHub(t)
	base := "/api/p/" + p.ID + "/"

	// Seed a nested granted folder inside hidden vault/ AND another hidden folder private/.
	if rec := doAs(t, h, "PUT", base+"upload/content?path=vault/public/hello.md", []byte("hi\n"), c["alice"]); rec.Code != 200 {
		t.Fatalf("seed vault/public/hello.md: %d", rec.Code)
	}
	if rec := doAs(t, h, "PUT", base+"upload/content?path=private/topsecret.md", []byte("nope\n"), c["alice"]); rec.Code != 200 {
		t.Fatalf("seed private/topsecret.md: %d", rec.Code)
	}
	if rec := doAs(t, h, "PUT", base+"folders", map[string]any{"prefix": "vault/public", "default": PermRead}, c["alice"]); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if rec := doAs(t, h, "PUT", base+"folders", map[string]any{"prefix": "private", "default": PermNone}, c["alice"]); rec.Code != 200 {
		t.Fatal(rec.Code)
	}

	// Bob: private/ completely absent; vault/ appears ONLY because vault/public/ is readable, with item_count=1 (no secret.md count leak!).
	rec := doAs(t, h, "GET", base+"dir", nil, c["bob"])
	if rec.Code != 200 {
		t.Fatalf("bob /dir: %d %s", rec.Code, rec.Body)
	}
	var root DirPage
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body.String(), "private") || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("bob /dir leaked hidden dir/file: %s", rec.Body)
	}
	vaultItemCount := int64(-1)
	for _, d := range root.Dirs {
		if d.Path == "vault" {
			vaultItemCount = d.ItemCount
		}
	}
	if vaultItemCount != 1 {
		t.Fatalf("bob vault/ item_count = %d, want 1 (only public/ subdir): %+v", vaultItemCount, root.Dirs)
	}

	// Bob /dir?prefix=vault/ sees public/ only, NOT secret.md!
	recV := doAs(t, h, "GET", base+"dir?prefix=vault/", nil, c["bob"])
	var vPage DirPage
	_ = json.Unmarshal(recV.Body.Bytes(), &vPage)
	if vPage.DirCount != 1 || vPage.FileCount != 0 || strings.Contains(recV.Body.String(), "secret") {
		t.Fatalf("bob /dir?prefix=vault/ leaked: %s", recV.Body)
	}

	// Bob /search, /summary, /resolve?stat=1 must NOT leak hidden paths.
	recS := doAs(t, h, "GET", base+"search?q=secret", nil, c["bob"])
	if recS.Code != 200 {
		t.Fatalf("bob /search status: %d %s", recS.Code, recS.Body)
	}
	var bobSearch SearchResult
	_ = json.Unmarshal(recS.Body.Bytes(), &bobSearch)
	if len(bobSearch.Files) != 0 || len(bobSearch.Dirs) != 0 {
		t.Fatalf("bob /search leaked: %s", recS.Body)
	}
	recSum := doAs(t, h, "GET", base+"summary?paths=vault/secret.md,private/topsecret.md,notes/open.md", nil, c["bob"])
	var sumOut SummaryResult
	_ = json.Unmarshal(recSum.Body.Bytes(), &sumOut)
	if sumOut.FileCount != 2 || sumOut.Files["vault/secret.md"].Live || sumOut.Files["private/topsecret.md"].Live || !sumOut.Files["notes/open.md"].Live {
		t.Fatalf("bob /summary leaked counts or hidden files: %+v", sumOut)
	}
	recRes := doAs(t, h, "GET", base+"resolve?stat=1&path=vault/secret.md", nil, c["bob"])
	var rs ResolveStatResult
	_ = json.Unmarshal(recRes.Body.Bytes(), &rs)
	if rs.Kind != "missing" {
		t.Fatalf("bob /resolve?stat=1 on hidden file = %+v, want missing", rs)
	}

	// Carol (granted vault/) DOES see vault/secret.md!
	recC := doAs(t, h, "GET", base+"search?q=secret", nil, c["carol"])
	if !strings.Contains(recC.Body.String(), "vault/secret.md") {
		t.Fatalf("carol should see vault/secret.md in search: %s", recC.Body)
	}
}

func TestBrowse_ResolveStatAllKindsAndForward(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		_, h, p, _ := seedBrowseOpStoreHub(t, ops)
		base := "/api/p/" + p.ID + "/"
		t0 := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

		// Seed:
		// - live file + conflict copy
		// - live dir (docs/sub/a.md)
		// - symlinks (inside vs outside project)
		// - moved file (old/moved.md -> docs/sub/moved.md) + re-created stale-then-live test
		// - moved folder (olddir/1.md -> newdir/1.md)
		// - NFC twin & case twin
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    p.ID,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "docs/sub/a.md", Blob: testSHA("a"), Size: 5, Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "docs/sub/a.md.bdrive-conflict-d2-20261201T000000Z", Blob: testSHA("a-conf"), Size: 6, Mode: 0o644},
				{Seq: 3, Lamport: 3, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "links/in.link", Blob: testSHA("sym1"), Size: 14, Mode: uint32(fs.ModeSymlink | 0o777), Link: "../docs/sub/a.md"},
				{Seq: 4, Lamport: 4, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "links/out.link", Blob: testSHA("sym2"), Size: 10, Mode: uint32(fs.ModeSymlink | 0o777), Link: "/etc/passwd"},
				{Seq: 5, Lamport: 5, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "old/moved.md", Blob: testSHA("mv"), Size: 2, Mode: 0o644},
				{Seq: 6, Lamport: 6, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "docs/sub/moved.md", Blob: testSHA("mv"), Size: 2, Mode: 0o644},
				{Seq: 7, Lamport: 7, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "old/moved.md"},
				{Seq: 8, Lamport: 8, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "olddir/one.md", Blob: testSHA("f1"), Size: 2, Mode: 0o644},
				{Seq: 9, Lamport: 9, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "newdir/one.md", Blob: testSHA("f1"), Size: 2, Mode: 0o644},
				{Seq: 10, Lamport: 10, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "olddir/one.md"},
				// Case twins: Docs/README.md vs docs/readme.md
				{Seq: 11, Lamport: 11, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "docs/README.md", Blob: testSHA("r1"), Size: 2, Mode: 0o644},
				{Seq: 12, Lamport: 12, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "docs/readme.md", Blob: testSHA("r2"), Size: 2, Mode: 0o644},
				// NFC redirect target ("caf\u00e9.md") queried with NFD ("cafe\u0301.md")
				{Seq: 13, Lamport: 13, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "caf\u00e9.md", Blob: testSHA("cafe"), Size: 4, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("seed ops (%s): %v", driver, err)
		}

		decodeRes := func(rec *httptest.ResponseRecorder) ResolveStatResult {
			t.Helper()
			var out ResolveStatResult
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode resolve: %v (%s)", err, rec.Body)
			}
			return out
		}

		// 1. Live file + conflict copies.
		rec := get(t, h, base+"resolve?stat=1&path="+url.QueryEscape("docs/sub/a.md"))
		if rec.Code != 200 {
			t.Fatalf("resolve file: %d %s", rec.Code, rec.Body)
		}
		res := decodeRes(rec)
		if res.Kind != "file" || len(res.ConflictCopies) != 1 || res.ConflictCopies[0] != "docs/sub/a.md.bdrive-conflict-d2-20261201T000000Z" {
			t.Fatalf("unexpected file resolve: %+v", res)
		}

		// 2. Live dir with ancestors=1 MUST include docs/sub/'s own page 1 AND docs/ AND root!
		rec = get(t, h, base+"resolve?stat=1&path=docs/sub&ancestors=1")
		if rec.Code != 200 {
			t.Fatal(rec.Code)
		}
		res = decodeRes(rec)
		if res.Kind != "dir" || len(res.Ancestors) != 3 || res.Ancestors[0].Prefix != "" || res.Ancestors[1].Prefix != "docs/" || res.Ancestors[2].Prefix != "docs/sub/" {
			t.Fatalf("dir ancestors mismatch: kind=%s prefixes=%v", res.Kind, func() []string {
				var ps []string
				for _, a := range res.Ancestors {
					ps = append(ps, a.Prefix)
				}
				return ps
			}())
		}

		// 3. Symlinks (in-project vs outside-project).
		res = decodeRes(get(t, h, base+"resolve?stat=1&path=links/in.link"))
		if res.Kind != "symlink" || res.LinkInProject == nil || !*res.LinkInProject {
			t.Fatalf("in-project symlink: %+v", res)
		}
		res = decodeRes(get(t, h, base+"resolve?stat=1&path=links/out.link"))
		if res.Kind != "symlink" || res.LinkInProject == nil || *res.LinkInProject {
			t.Fatalf("outside-project symlink: %+v", res)
		}

		// 4. Moved file + default !stat=1 parity.
		rec = get(t, h, base+"resolve?path=old/moved.md")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"docs/sub/moved.md"`) {
			t.Fatalf("default !stat=1 file resolve: %d %s", rec.Code, rec.Body)
		}
		res = decodeRes(get(t, h, base+"resolve?stat=1&path=old/moved.md&ancestors=1"))
		if res.Kind != "moved" || res.MovedTo != "docs/sub/moved.md" || res.MovedKind != "file" || len(res.Ancestors) == 0 {
			t.Fatalf("stat=1 moved file: %+v", res)
		}

		// 5. Moved folder + default !stat=1 parity.
		rec = get(t, h, base+"resolve?path=olddir")
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"kind":"folder"`) || !strings.Contains(rec.Body.String(), `"to":"newdir"`) {
			t.Fatalf("default !stat=1 folder resolve: %d %s", rec.Code, rec.Body)
		}
		res = decodeRes(get(t, h, base+"resolve?stat=1&path=olddir"))
		if res.Kind != "moved" || res.MovedTo != "newdir" || res.MovedKind != "folder" {
			t.Fatalf("stat=1 moved folder: %+v", res)
		}

		// 6. NFC redirect (NFD query -> NFC path).
		res = decodeRes(get(t, h, base+"resolve?stat=1&path="+url.QueryEscape("cafe\u0301.md")))
		if res.Kind != "nfc_redirect" || res.CanonicalPath != "caf\u00e9.md" || res.TargetKind != "file" {
			t.Fatalf("nfc_redirect mismatch: %+v", res)
		}

		// 7. Case twins on missing path that collides case-insensitively with existing files.
		res = decodeRes(get(t, h, base+"resolve?stat=1&path=docs/Readme.md"))
		if res.Kind != "missing" || len(res.CaseTwins) != 2 || res.CaseTwins[0].Path != "docs/README.md" || res.CaseTwins[1].Path != "docs/readme.md" {
			t.Fatalf("case_twins mismatch: %+v", res)
		}

		// 8. Missing path.
		res = decodeRes(get(t, h, base+"resolve?stat=1&path=docs/nope.md&ancestors=1"))
		if res.Kind != "missing" || len(res.Ancestors) < 2 {
			t.Fatalf("missing mismatch: %+v", res)
		}
	})
}

func TestBrowse_SearchSummaryAndWikilinks(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		_, h, p, be := seedBrowseOpStoreHub(t, ops)
		base := "/api/p/" + p.ID + "/"
		pb := remote.Prefixed(be, p.ID)

		// Put blobs for /render test.
		docWiki := []byte("See [[target]] and [[ambig]] and [[notes/ambig]] and [[missing]].\n")
		docPlain := []byte("# Plain\nNo links.\n")
		shaWiki := testSHA(string(docWiki))
		shaPlain := testSHA(string(docPlain))
		putBlob := func(sha string, data []byte) {
			if err := pb.Put(ctx, "blobs/"+sha, bytes.NewReader(data), int64(len(data))); err != nil {
				t.Fatal(err)
			}
		}
		putBlob(shaWiki, docWiki)
		putBlob(shaPlain, docPlain)

		t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    p.ID,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: "readme.md", Blob: shaWiki, Size: int64(len(docWiki)), Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0.Add(time.Minute), Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: "plain.md", Blob: shaPlain, Size: int64(len(docPlain)), Mode: 0o644},
				{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Minute), Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: "notes/target.md", Blob: testSHA("t"), Size: 1, Mode: 0o644},
				{Seq: 4, Lamport: 4, Time: t0.Add(3 * time.Minute), Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: "notes/ambig.md", Blob: testSHA("a1"), Size: 2, Mode: 0o644},
				{Seq: 5, Lamport: 5, Time: t0.Add(4 * time.Minute), Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: "other/ambig.md", Blob: testSHA("a2"), Size: 2, Mode: 0o644},
				{Seq: 6, Lamport: 6, Time: t0.Add(5 * time.Minute), Device: "d1", User: "bob@x.io", Kind: journal.KindPut, Path: "notes/target.md.bdrive-conflict-d2-20261201T000000Z", Blob: testSHA("tc"), Size: 2, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}

		// Search: target.md conflict copy folded away; dir hit works; prefix narrows scope.
		rec := get(t, h, base+"search?q=target")
		if rec.Code != 200 {
			t.Fatalf("search target: %d %s", rec.Code, rec.Body)
		}
		var sres SearchResult
		if err := json.Unmarshal(rec.Body.Bytes(), &sres); err != nil {
			t.Fatal(err)
		}
		if len(sres.Files) != 1 || sres.Files[0].Path != "notes/target.md" || len(sres.Files[0].Ranges) == 0 {
			t.Fatalf("search target files mismatch: %+v", sres.Files)
		}

		// Summary with paths + since.
		sinceStr := t0.Add(90 * time.Second).UTC().Format(time.RFC3339)
		rec = get(t, h, base+"summary?paths=notes/target.md,notes,nope.md&since="+url.QueryEscape(sinceStr))
		if rec.Code != 200 {
			t.Fatalf("summary: %d %s", rec.Code, rec.Body)
		}
		var sumRes SummaryResult
		if err := json.Unmarshal(rec.Body.Bytes(), &sumRes); err != nil {
			t.Fatal(err)
		}
		if sumRes.FileCount != 6 || len(sumRes.Conflicts) != 1 || !sumRes.Files["notes/target.md"].Live || !sumRes.Files["notes"].Dir || sumRes.Files["nope.md"].Live {
			t.Fatalf("summary mismatch: %+v", sumRes)
		}
		if sumRes.FreshDirs == nil || (*sumRes.FreshDirs)["notes/"] < 2 {
			t.Fatalf("fresh_dirs mismatch: %+v", sumRes.FreshDirs)
		}
		// Reject > 50 paths in /summary.
		many := make([]string, 51)
		for i := range many {
			many[i] = fmt.Sprintf("f%d.md", i)
		}
		if rec51 := get(t, h, base+"summary?paths="+strings.Join(many, ",")); rec51.Code != http.StatusBadRequest {
			t.Fatalf(">50 paths summary: got %d, want 400", rec51.Code)
		}

		// Render wikilinks + ETag:
		// 1) plain.md has w0 ETag (unrelated project write must NOT invalidate 304).
		recPlain1 := get(t, h, base+"render?path=plain.md")
		if recPlain1.Code != 200 || strings.Contains(recPlain1.Body.String(), `"wikilinks"`) {
			t.Fatalf("plain render: %d %s", recPlain1.Code, recPlain1.Body)
		}
		plainETag := recPlain1.Header().Get("ETag")

		// 2) readme.md resolves unique "target" & full path "notes/ambig", skips ambiguous "ambig" & missing.
		recWiki1 := get(t, h, base+"render?path=readme.md")
		if recWiki1.Code != 200 {
			t.Fatalf("wiki render: %d %s", recWiki1.Code, recWiki1.Body)
		}
		var wDoc map[string]any
		_ = json.Unmarshal(recWiki1.Body.Bytes(), &wDoc)
		wl, _ := wDoc["wikilinks"].(map[string]any)
		if wl["target"] != "notes/target.md" || wl["notes/ambig"] != "notes/ambig.md" || wl["ambig"] != nil || wl["missing"] != nil {
			t.Fatalf("wikilinks mismatch: %v", wl)
		}
		wikiETag := recWiki1.Header().Get("ETag")

		// Matching If-None-Match -> 304 on both.
		if rec := secfixDo(t, h, "GET", base+"render?path=readme.md", nil, nil, map[string]string{"If-None-Match": wikiETag}); rec.Code != 304 {
			t.Fatalf("wiki render 304: %d", rec.Code)
		}

		// Delete one ambiguous file -> now "ambig" resolves! AND project seq incremented -> wiki ETag invalidates while plain ETag stays 304!
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     p.ID,
			JournalDev:  "d1",
			Ops:         []journal.Op{{Seq: 7, Lamport: 7, Time: t0.Add(6 * time.Minute), Device: "d1", Kind: journal.KindDelete, Path: "other/ambig.md"}},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}
		if rec := secfixDo(t, h, "GET", base+"render?path=plain.md", nil, nil, map[string]string{"If-None-Match": plainETag}); rec.Code != 304 {
			t.Fatalf("plain render should remain 304 across unrelated project seq bump, got %d", rec.Code)
		}
		recWiki2 := secfixDo(t, h, "GET", base+"render?path=readme.md", nil, nil, map[string]string{"If-None-Match": wikiETag})
		if recWiki2.Code != 200 || recWiki2.Header().Get("ETag") == wikiETag {
			t.Fatalf("wiki render should invalidate after target delete: code=%d oldETag=%q newETag=%q", recWiki2.Code, wikiETag, recWiki2.Header().Get("ETag"))
		}
		_ = json.Unmarshal(recWiki2.Body.Bytes(), &wDoc)
		wl, _ = wDoc["wikilinks"].(map[string]any)
		if wl["ambig"] != "notes/ambig.md" {
			t.Fatalf("expected resolved ambig after delete, got %v", wl)
		}

		// renderVersion (/render?sha=...&path=...) also carries wikilinks!
		recVer := get(t, h, base+"render?sha="+shaWiki+"&path=readme.md")
		if recVer.Code != 200 || !strings.Contains(recVer.Body.String(), `"wikilinks"`) {
			t.Fatalf("renderVersion wikilinks: %d %s", recVer.Code, recVer.Body)
		}
	})
}

func TestBrowse_InsightsHistoryCommentsAndHeatDeleted(t *testing.T) {
	srv, h, p, _ := seedBrowseOpStoreHub(t, nil)
	base := "/api/p/" + p.ID + "/"

	// Upload two files, comment on one, report reads via /reads with a session, then delete one!
	if rec := putContent(t, h, base+"upload/content?path=notes/keep.md", "keep\n", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	if rec := putContent(t, h, base+"upload/content?path=notes/gone.md", "gone\n", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	recComment := doAs(t, h, "POST", base+"comments", map[string]any{
		"path":   "notes/keep.md",
		"anchor": map[string]any{"quote": "keep"},
		"body":   "nice note",
	}, nil)
	if recComment.Code != 200 {
		t.Fatalf("create comment: %d %s", recComment.Code, recComment.Body)
	}

	// Report read on dev1, then remove notes/gone.md.
	if rec := secfixDo(t, h, "POST", base+"reads", map[string]any{
		"reads": []map[string]string{{"path": "notes/keep.md", "session": "s-1"}, {"path": "notes/gone.md", "session": "s-1"}},
	}, nil, map[string]string{"X-Bdrive-Device": "dev1"}); rec.Code != 200 {
		t.Fatalf("report reads: %d %s", rec.Code, rec.Body)
	}
	if rec := doAs(t, h, "POST", base+"remove", map[string]any{"path": "notes/gone.md"}, nil); rec.Code != 200 {
		t.Fatalf("remove gone.md: %d %s", rec.Code, rec.Body)
	}

	// 1. /comments includes file_user when author/user set.
	recCList := get(t, h, base+"comments?status=all")
	if recCList.Code != 200 {
		t.Fatal(recCList.Code)
	}
	var cList struct {
		Comments []CommentThread `json:"comments"`
	}
	_ = json.Unmarshal(recCList.Body.Bytes(), &cList)
	if len(cList.Comments) != 1 || cList.Comments[0].Path != "notes/keep.md" {
		t.Fatalf("unexpected comments list: %+v", cList.Comments)
	}

	// 2. /history includes live=true for keep.md and live=false for gone.md.
	recH := get(t, h, base+"history?n=20")
	if recH.Code != 200 {
		t.Fatal(recH.Code)
	}
	var hOut struct {
		Entries []HistoryEntry `json:"entries"`
	}
	_ = json.Unmarshal(recH.Body.Bytes(), &hOut)
	sawKeep, sawGone := false, false
	for _, e := range hOut.Entries {
		if e.Path == "notes/keep.md" {
			sawKeep = true
			if !e.Live {
				t.Fatalf("expected keep.md live=true, got %+v", e)
			}
		}
		if e.Path == "notes/gone.md" {
			sawGone = true
			if e.Live {
				t.Fatalf("expected gone.md live=false, got %+v", e)
			}
		}
	}
	if !sawKeep || !sawGone {
		t.Fatalf("missing history entries: %+v", hOut.Entries)
	}

	// 3. /heat?session=s-1&device=dev1 reports deleted: ["notes/gone.md"].
	recHeatSess := get(t, h, base+"heat?session=s-1&device=dev1")
	if recHeatSess.Code != 200 {
		t.Fatal(recHeatSess.Code)
	}
	var hs struct {
		Paths   []string `json:"paths"`
		Deleted []string `json:"deleted"`
	}
	_ = json.Unmarshal(recHeatSess.Body.Bytes(), &hs)
	if !slices.Equal(hs.Deleted, []string{"notes/gone.md"}) {
		t.Fatalf("session deleted = %v, want [notes/gone.md]", hs.Deleted)
	}

	// 4. /insights mode=home and mode=full return valid metrics.
	recHome := get(t, h, base+"insights?mode=home")
	if recHome.Code != 200 {
		t.Fatalf("insights home: %d %s", recHome.Code, recHome.Body)
	}
	var insHome InsightsResponse
	if err := json.Unmarshal(recHome.Body.Bytes(), &insHome); err != nil {
		t.Fatal(err)
	}
	if len(insHome.ReadsByFolder) == 0 {
		t.Fatalf("expected reads_by_folder in insights home: %+v", insHome)
	}

	recFull := get(t, h, base+"insights?mode=full&scope=notes&drill=notes")
	if recFull.Code != 200 {
		t.Fatalf("insights full: %d %s", recFull.Code, recFull.Body)
	}
	var insFull InsightsResponse
	if err := json.Unmarshal(recFull.Body.Bytes(), &insFull); err != nil {
		t.Fatal(err)
	}
	if insFull.TotalFiles == nil || *insFull.TotalFiles != 1 || insFull.DrillFiles == nil || len(*insFull.DrillFiles) != 1 {
		t.Fatalf("unexpected insights full: %+v", insFull)
	}
	_ = srv
}

func TestBrowse_BackfillMissingDirFieldsAndDirSource(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("bfdir-" + driver)
		t0 := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "folder/sub/note.md", Blob: testSHA("note"), Size: 4, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}
		// Null out parent_dir, base_fold, op_unix, op_nsec to simulate pre-C1 rows during Deploy A.
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_files SET parent_dir = NULL, base_fold = NULL, op_unix = NULL, op_nsec = NULL WHERE project = ?`), proj); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`DELETE FROM project_dirs WHERE project = ?`), proj); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_seq SET dirs_seq = -1 WHERE project = ?`), proj); err != nil {
			t.Fatal(err)
		}

		page, err := ops.ListDirPage(ctx, proj, "folder/sub/", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatalf("ListDirPage after lazy self-heal: %v", err)
		}
		if page.FileCount != 1 || page.Files[0].Path != "folder/sub/note.md" {
			t.Fatalf("self-healed page mismatch: %+v", page)
		}
		sres, err := ops.SearchPaths(ctx, proj, "note", "", "all", 40, 40, false, pathFilter{})
		if err != nil || len(sres.Files) != 1 {
			t.Fatalf("SearchPaths after self-heal: %+v err=%v", sres, err)
		}
	})

	// DirSource parity for /dir, /search, /summary, /resolve?stat=1, /render wikilinks.
	dh := dirServer(t, map[string]string{
		"README.md":     "# Hi\n[[plan]]\n",
		"notes/plan.md": "# Plan\n",
	})
	if rec := get(t, dh, "/api/dir?prefix=notes/"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "notes/plan.md") {
		t.Fatalf("DirSource /api/dir: %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, dh, "/api/search?q=plan"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "notes/plan.md") {
		t.Fatalf("DirSource /api/search: %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, dh, "/api/summary?paths=notes/plan.md"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"live":true`) {
		t.Fatalf("DirSource /api/summary: %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, dh, "/api/resolve?stat=1&path=notes&ancestors=1"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"kind":"dir"`) {
		t.Fatalf("DirSource /api/resolve?stat=1: %d %s", rec.Code, rec.Body)
	}
	if rec := get(t, dh, "/api/render?path=README.md"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"notes/plan.md"`) {
		t.Fatalf("DirSource /api/render wikilinks: %d %s", rec.Code, rec.Body)
	}
}

func TestBrowse_ResolveForwardSemanticsAndCollabWikilinks(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("fwd-" + driver)
		t0 := time.Date(2026, 12, 1, 16, 0, 0, 0, time.UTC)

		// Case A: Last delete wins: a.md -> b.md (deleted), recreated a.md, a.md -> c.md (live).
		// Case B: Stop immediately if To is live even if an older delete existed at To:
		// x.md -> y.md (y.md had been moved to z.md earlier, then y.md re-created!).
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: testSHA("ab"), Size: 2, Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "b.md", Blob: testSHA("ab"), Size: 2, Mode: 0o644},
				{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "a.md"},
				{Seq: 4, Lamport: 4, Time: t0.Add(10 * time.Minute), Device: "d1", Kind: journal.KindDelete, Path: "b.md"},
				{Seq: 5, Lamport: 5, Time: t0.Add(20 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: testSHA("ac"), Size: 2, Mode: 0o644},
				{Seq: 6, Lamport: 6, Time: t0.Add(20*time.Minute + time.Second), Device: "d1", Kind: journal.KindPut, Path: "c.md", Blob: testSHA("ac"), Size: 2, Mode: 0o644},
				{Seq: 7, Lamport: 7, Time: t0.Add(20*time.Minute + 2*time.Second), Device: "d1", Kind: journal.KindDelete, Path: "a.md"},

				{Seq: 8, Lamport: 8, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "x.md", Blob: testSHA("xy"), Size: 2, Mode: 0o644},
				{Seq: 9, Lamport: 9, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "y.md", Blob: testSHA("xy"), Size: 2, Mode: 0o644},
				{Seq: 10, Lamport: 10, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "x.md"},
				{Seq: 11, Lamport: 11, Time: t0.Add(10 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "y.md", Blob: testSHA("yz"), Size: 2, Mode: 0o644},
				{Seq: 12, Lamport: 12, Time: t0.Add(10*time.Minute + time.Second), Device: "d1", Kind: journal.KindPut, Path: "z.md", Blob: testSHA("yz"), Size: 2, Mode: 0o644},
				{Seq: 13, Lamport: 13, Time: t0.Add(10*time.Minute + 2*time.Second), Device: "d1", Kind: journal.KindDelete, Path: "y.md"},
				{Seq: 14, Lamport: 14, Time: t0.Add(20 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "y.md", Blob: testSHA("y-live"), Size: 6, Mode: 0o644},

				// Folder mismatch: one file went elsewhere, so ResolveFolder must reject partial rename.
				{Seq: 15, Lamport: 15, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "mix/1.md", Blob: testSHA("m1"), Size: 2, Mode: 0o644},
				{Seq: 16, Lamport: 16, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "mix/2.md", Blob: testSHA("m2"), Size: 2, Mode: 0o644},
				{Seq: 17, Lamport: 17, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "dstA/1.md", Blob: testSHA("m1"), Size: 2, Mode: 0o644},
				{Seq: 18, Lamport: 18, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "dstB/2.md", Blob: testSHA("m2"), Size: 2, Mode: 0o644},
				{Seq: 19, Lamport: 19, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "mix/1.md"},
				{Seq: 20, Lamport: 20, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindDelete, Path: "mix/2.md"},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}

		toA, okA, err := ops.ResolveForward(ctx, proj, "a.md")
		if err != nil || !okA || toA != "c.md" {
			t.Fatalf("ResolveForward(a.md) = (%q, %v, %v), want (c.md, true)", toA, okA, err)
		}
		toX, okX, err := ops.ResolveForward(ctx, proj, "x.md")
		if err != nil || !okX || toX != "y.md" {
			t.Fatalf("ResolveForward(x.md) = (%q, %v, %v), want (y.md, true)", toX, okX, err)
		}
		if toMix, okMix, err := ops.ResolveFolder(ctx, proj, "mix"); err != nil || okMix {
			t.Fatalf("ResolveFolder(mix) should reject divergent suffixes, got (%q, %v, %v)", toMix, okMix, err)
		}
	})

	// ycollab/sync?render=1 includes resolved wikilinks in resp["render"], while shares stay pure.
	srvC, p, _ := newHub(t, true, nil)
	shDB, err := OpenShareDB(filepath.Join(t.TempDir(), "shares.json"))
	if err != nil {
		t.Fatal(err)
	}
	srvC.Shares = shDB
	h := srvC.Handler()
	base := "/api/p/" + p.ID + "/"
	if rec := putContent(t, h, base+"upload/content?path=notes/target.md", "# Target\n", ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	collabBody := "# Collab\n[[target]]\n"
	if rec := putContent(t, h, base+"upload/content?path=notes/collab.md", collabBody, ""); rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	payload, err := json.Marshal(map[string]any{
		"base":      testSHA(collabBody),
		"base_text": collabBody,
		"text":      "# Collab\nSee [[target]]\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	reqSync := httptest.NewRequest(http.MethodPost, base+"ycollab/sync?path=notes/collab.md&render=1", bytes.NewReader(payload))
	reqSync = withUser(reqSync, User{Email: "alice@x.io", Name: "Alice"})
	recSync := httptest.NewRecorder()
	h.ServeHTTP(recSync, reqSync)
	if recSync.Code != 200 {
		t.Fatalf("ycollab/sync render=1: %d %s", recSync.Code, recSync.Body)
	}
	var syncOut struct {
		OK     bool           `json:"ok"`
		Render map[string]any `json:"render"`
	}
	if err := json.Unmarshal(recSync.Body.Bytes(), &syncOut); err != nil {
		t.Fatal(err)
	}
	wl, _ := syncOut.Render["wikilinks"].(map[string]any)
	if wl["target"] != "notes/target.md" {
		t.Fatalf("ycollab/sync render wikilinks = %v, want notes/target.md", wl)
	}

	// Shared document page still keeps RenderMarkdown pure (does not inject resolved project wikilinks).
	recShare := doAs(t, h, "POST", base+"shares", map[string]any{"path": "notes/collab.md"}, nil)
	if recShare.Code != 200 {
		t.Fatalf("create share: %d %s", recShare.Code, recShare.Body)
	}
	var sh struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(recShare.Body.Bytes(), &sh)
	recShared := get(t, h, "/s/"+sh.Token)
	if recShared.Code != 200 || strings.Contains(recShared.Body.String(), "notes/target.md") {
		t.Fatalf("shared page leaked internal path or failed: code=%d body=%s", recShared.Code, recShared.Body)
	}
}

func TestBrowse_ReviewRegressions(t *testing.T) {
	// Coverage for P1-P3 code-review findings:
	// 1. Summary fresh_dirs / fresh_truncated must not be starved or tripped by hidden ops, deletes, or >1000 edits to one file.
	// 2. Summary FileCount must exclude hidden non-UTF-8 raw paths while counting visible raw paths.
	// 3. Mixed Deploy-A older-pod ON CONFLICT DO UPDATE (op_time newer than stale op_unix/op_nsec with non-null parent_dir) + NULL op_unix healing + PG NULLS LAST ordering.
	// 4. Summary LatestTime & Dir.Time parity under vis.hides() (live-only max time, ignores deleted latest & hidden newer files).
	// 5. ResolveStat dir ItemCount/Time under vis.hides() ignores limit=100 cap and includes system entries.
	// 6. SearchPaths with non-UTF-8 prefix matches snapshot fallback.
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("revreg-" + driver)
		t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

		// --- Part A: fresh_dirs starvation, FileCount raw hidden, LatestTime & Dir.Time, ResolveStat >100 visible, non-UTF-8 search prefix ---
		var seedOps []journal.Op
		var seq int64 = 1
		addOp := func(kind, path, blob string, at time.Time) {
			seedOps = append(seedOps, journal.Op{
				Seq: seq, Lamport: seq, Time: at, Device: "d1", Kind: kind,
				Path: path, Blob: blob, Size: 2, Mode: 0o644,
			})
			seq++
		}

		// Visible files in notes/: oldest a-oldest.md (t0+1m), hot.md edited 1050 times (t0+10m..), z-newest.md (t0+30m),
		// plus 105 files notes/item-000.md..item-104.md and system file notes/.obsidian/cfg.
		addOp(journal.KindPut, "notes/a-oldest.md", testSHA("a-old"), t0.Add(1*time.Minute))
		addOp(journal.KindPut, "notes/z-newest.md", testSHA("z-new"), t0.Add(30*time.Minute))
		for i := 0; i < 105; i++ {
			addOp(journal.KindPut, fmt.Sprintf("notes/item-%03d.md", i), testSHA(fmt.Sprintf("item-%d", i)), t0.Add(2*time.Minute))
		}
		addOp(journal.KindPut, "notes/.obsidian/cfg", testSHA("obs"), t0.Add(35*time.Minute))
		// 1050 repeated edits to notes/hot.md AFTER since=t0+15m -> still only 1 distinct live file!
		for i := 0; i < 1050; i++ {
			addOp(journal.KindPut, "notes/hot.md", testSHA(fmt.Sprintf("hot-%d", i)), t0.Add(20*time.Minute+time.Duration(i)*time.Millisecond))
		}
		// Deleted file that had the LATEST op timestamp across the entire project (t0+1h).
		addOp(journal.KindPut, "notes/deleted-latest.md", testSHA("del"), t0.Add(59*time.Minute))
		addOp(journal.KindDelete, "notes/deleted-latest.md", "", t0.Add(1*time.Hour))

		// Hidden folder secret/ with 1050 files AFTER since (newest at t0+2h) + non-UTF-8 raw hidden file.
		for i := 0; i < 1050; i++ {
			addOp(journal.KindPut, fmt.Sprintf("secret/h-%04d.md", i), testSHA(fmt.Sprintf("sec-%d", i)), t0.Add(2*time.Hour+time.Duration(i)*time.Millisecond))
		}
		addOp(journal.KindPut, "secret/\xff\xfe-hidden.md", testSHA("rawh"), t0.Add(2*time.Hour))
		// Hidden nested dir inside notes/ (even newer at t0+3h) + visible non-UTF-8 raw file inside notes/\xff/.
		addOp(journal.KindPut, "notes/hidden/secret.md", testSHA("nh"), t0.Add(3*time.Hour))
		addOp(journal.KindPut, "notes/\xff/raw-target.md", testSHA("rawv"), t0.Add(25*time.Minute))

		const chunk = 500
		for off := 0; off < len(seedOps); off += chunk {
			end := min(off+chunk, len(seedOps))
			if _, err := ops.CommitOps(ctx, CommitOpsRequest{
				Project: proj, JournalDev: "d1", Ops: seedOps[off:end], MarkBackfil: true,
			}); err != nil {
				t.Fatalf("seed batch %d (%s): %v", off, driver, err)
			}
		}

		// Restricted visibility: bob@x.io cannot see secret/ or notes/hidden/.
		vis := pathFilter{
			on:    true,
			email: "bob@x.io",
			base:  PermRead,
			tag:   "bob-restricted",
			project: Project{
				ID: proj,
				Folders: []FolderRule{
					{Prefix: "secret/", Default: PermNone},
					{Prefix: "notes/hidden/", Default: PermNone},
				},
			},
		}

		since := t0.Add(15 * time.Minute)
		sumRes, err := ops.Summary(ctx, proj, []string{"notes"}, since, true, vis)
		if err != nil {
			t.Fatalf("Summary (%s): %v", driver, err)
		}
		// Expected visible live files: a-oldest (1) + z-newest (1) + item-000..104 (105) + .obsidian/cfg (1) + hot.md (1) + notes/\xff/raw-target.md (1) = 110.
		if sumRes.FileCount != 110 {
			t.Fatalf("FileCount (%s) = %d, want 110 (must exclude hidden raw & utf8 files)", driver, sumRes.FileCount)
		}
		// LatestTime must equal notes/.obsidian/cfg (t0+35m) — NOT deleted-latest (t0+1h) and NOT secret/ or notes/hidden/ (t0+2h/3h).
		wantLatest := t0.Add(35 * time.Minute)
		if sumRes.LatestTime == nil || !sumRes.LatestTime.Equal(wantLatest) {
			t.Fatalf("LatestTime (%s) = %v, want %v", driver, sumRes.LatestTime, wantLatest)
		}
		// notes dir time must also equal max visible time (t0+35m), not lex-first a-oldest (t0+1m) and not notes/hidden (t0+3h).
		if !sumRes.Files["notes"].Live || !sumRes.Files["notes"].Dir || !sumRes.Files["notes"].Time.Equal(wantLatest) {
			t.Fatalf("Summary Files[notes] (%s) = %+v, want dir live time=%v", driver, sumRes.Files["notes"], wantLatest)
		}
		// fresh_dirs since t0+15m: ONLY 4 distinct live visible files (z-newest, .obsidian/cfg, hot, raw-target).
		// Must NOT be truncated or starved by 1050 repeated edits or 1050 hidden files!
		if sumRes.FreshTruncated {
			t.Fatalf("FreshTruncated (%s) = true, want false", driver)
		}
		if sumRes.FreshDirs == nil || (*sumRes.FreshDirs)["notes/"] != 4 {
			t.Fatalf("FreshDirs (%s) = %+v, want notes/:4", driver, sumRes.FreshDirs)
		}

		// Verify ResolveStat on notes under vis.hides():
		// Direct children of notes/: a-oldest, z-newest, hot, item-000..104 (108 files) + .obsidian subdir + \xff subdir (2 dirs) = 110 direct items (notes/hidden/ excluded!).
		rstat, err := ops.ResolveStat(ctx, proj, "notes", false, "name", vis)
		if err != nil {
			t.Fatalf("ResolveStat (%s): %v", driver, err)
		}
		entryBytes, _ := json.Marshal(rstat.Entry)
		var dEntry DirListDir
		_ = json.Unmarshal(entryBytes, &dEntry)
		if dEntry.ItemCount != 110 || !dEntry.Time.Equal(wantLatest) {
			t.Fatalf("ResolveStat notes (%s): item_count=%d time=%v, want 110, %v", driver, dEntry.ItemCount, dEntry.Time, wantLatest)
		}

		// Verify SearchPaths with non-UTF-8 prefix finds notes/\xff/raw-target.md cleanly.
		sRaw, err := ops.SearchPaths(ctx, proj, "raw-target", "notes/\xff/", "all", 40, 40, false, vis)
		if err != nil {
			t.Fatalf("SearchPaths non-UTF-8 prefix (%s): %v", driver, err)
		}
		if len(sRaw.Files) != 1 || sRaw.Files[0].Path != "notes/\xff/raw-target.md" {
			t.Fatalf("SearchPaths non-UTF-8 prefix (%s) files = %+v, want [notes/\\xff/raw-target.md]", driver, sRaw.Files)
		}

		// --- Part B: Mixed Deploy-A stale op_unix/op_nsec + NULL op_unix + fullRebuild recovery ---
		projMix := uniqueProject("mix-" + driver)
		tBase := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
		tNew := tBase.Add(2 * time.Hour)
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    projMix,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: tBase, Device: "d1", Kind: journal.KindPut, Path: "mix/a.md", Blob: testSHA("ma1"), Size: 2, Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: tBase.Add(time.Minute), Device: "d1", Kind: journal.KindPut, Path: "mix/b.md", Blob: testSHA("mb1"), Size: 2, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}
		// Simulate older Deploy-A pod updating mix/a.md's op_time without updating op_unix/op_nsec (leaving parent_dir non-NULL and op_unix stale),
		// AND another row having NULL op_unix/op_nsec so NULLS LAST / backfillMissingDirFields is exercised too.
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_files SET op_time = ? WHERE project = ? AND path = ?`), tNew.Format(time.RFC3339Nano), projMix, sqlPathKey("mix/a.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_files SET op_unix = NULL, op_nsec = NULL WHERE project = ? AND path = ?`), projMix, sqlPathKey("mix/b.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_seq SET dirs_seq = -1 WHERE project = ?`), projMix); err != nil {
			t.Fatal(err)
		}

		page, err := ops.ListDirPage(ctx, projMix, "", 100, "", "name", false, pathFilter{})
		if err != nil {
			t.Fatalf("ListDirPage mixed Deploy-A (%s): %v", driver, err)
		}
		if page.DirCount != 1 || !page.Dirs[0].Time.Equal(tNew) {
			t.Fatalf("mixed Deploy-A dir time (%s) = %v, want %v", driver, page.Dirs[0].Time, tNew)
		}
		// Verify both project_files rows were self-healed to non-NULL authoritative op_unix.
		var nullCnt int
		if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT COUNT(*) FROM project_files WHERE project = ? AND (op_unix IS NULL OR op_nsec IS NULL)`), projMix).Scan(&nullCnt); err != nil || nullCnt != 0 {
			t.Fatalf("expected 0 NULL op_unix/op_nsec after self-heal (%s), got %d (err=%v)", driver, nullCnt, err)
		}
		var healedUnix int64
		if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT op_unix FROM project_files WHERE project = ? AND path = ?`), projMix, sqlPathKey("mix/a.md")).Scan(&healedUnix); err != nil || healedUnix != tNew.Unix() {
			t.Fatalf("expected stale op_unix healed to %d (%s), got %d (err=%v)", tNew.Unix(), driver, healedUnix, err)
		}
	})
}

func TestBrowse_SearchTier3MultiTokenFallback(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("tier3-" + driver)
		t0 := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)

		var seedOps []journal.Op
		var seq int64 = 1
		for i := 1; i <= 10; i++ {
			p := fmt.Sprintf("docs/alpha-%02d.md", i)
			seedOps = append(seedOps, journal.Op{
				Seq: seq, Lamport: seq, Time: t0, Device: "d1", Kind: journal.KindPut,
				Path: p, Blob: testSHA(p), Size: 4, Mode: 0o644,
			})
			seq++
		}
		// Matches "alpha beta" via Tier-3 subsequence ("a_l_p_h_a") even though Tier-1+2
		// already returns 10 files (>= limitFiles=5) containing only "alpha".
		targetPath := "notes/a_l_p_h_a_beta.md"
		seedOps = append(seedOps, journal.Op{
			Seq: seq, Lamport: seq, Time: t0.Add(time.Minute), Device: "d1", Kind: journal.KindPut,
			Path: targetPath, Blob: testSHA(targetPath), Size: 4, Mode: 0o644,
		})
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project: proj, JournalDev: "d1", Ops: seedOps, MarkBackfil: true,
		}); err != nil {
			t.Fatalf("seed tier3 (%s): %v", driver, err)
		}

		sres, err := ops.SearchPaths(ctx, proj, "alpha beta", "", "file", 40, 5, false, pathFilter{})
		if err != nil {
			t.Fatalf("SearchPaths (%s): %v", driver, err)
		}
		if len(sres.Files) != 1 || sres.Files[0].Path != targetPath || sres.FileCount != 1 {
			t.Fatalf("Tier-3 multi-token search (%s) = %+v, want [%s]", driver, sres, targetPath)
		}
	})
}

func TestBrowse_RenderWikilinksTransientErrorAndConcurrentRace(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		srv, h, p, be := seedBrowseOpStoreHub(t, ops)
		base := "/api/p/" + p.ID + "/"
		pb := remote.Prefixed(be, p.ID)

		docBytes := []byte("# Index\nLinks to [[target]] and [[later]].\n")
		docSHA := testSHA(string(docBytes))
		if err := pb.Put(ctx, "blobs/"+docSHA, bytes.NewReader(docBytes), int64(len(docBytes))); err != nil {
			t.Fatal(err)
		}
		targetBytes := []byte("# Target\n")
		targetSHA := testSHA(string(targetBytes))
		if err := pb.Put(ctx, "blobs/"+targetSHA, bytes.NewReader(targetBytes), int64(len(targetBytes))); err != nil {
			t.Fatal(err)
		}

		t0 := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    p.ID,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "index.md", Blob: docSHA, Size: int64(len(docBytes)), Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "notes/target.md", Blob: targetSHA, Size: int64(len(targetBytes)), Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("seed (%s): %v", driver, err)
		}

		// (a) Transient wikilink lookup failure -> response MUST have NO ETag and Cache-Control: no-store.
		srv.testWikiHook = func(stage string) error {
			if stage == "before" {
				return errors.New("simulated transient db error")
			}
			return nil
		}
		for _, urlPath := range []string{
			base + "render?path=index.md",
			base + "render?sha=" + docSHA + "&path=index.md",
		} {
			recErr := get(t, h, urlPath)
			if recErr.Code != http.StatusOK {
				t.Fatalf("transient error %s (%s): code=%d body=%s", urlPath, driver, recErr.Code, recErr.Body)
			}
			if et := recErr.Header().Get("ETag"); et != "" {
				t.Fatalf("transient error %s (%s): leaked ETag %q", urlPath, driver, et)
			}
			if cc := recErr.Header().Get("Cache-Control"); cc != "no-store" {
				t.Fatalf("transient error %s (%s): Cache-Control = %q, want no-store", urlPath, driver, cc)
			}
			if strings.Contains(recErr.Body.String(), `"wikilinks"`) {
				t.Fatalf("transient error %s (%s): unexpected wikilinks in body: %s", urlPath, driver, recErr.Body)
			}
		}

		// Clear transient error: recovery serves wikilinks + valid ETag, then If-None-Match returns 304.
		srv.testWikiHook = nil
		recOK := get(t, h, base+"render?path=index.md")
		if recOK.Code != http.StatusOK {
			t.Fatalf("recovery render (%s): %d %s", driver, recOK.Code, recOK.Body)
		}
		etag1 := recOK.Header().Get("ETag")
		if etag1 == "" || recOK.Header().Get("Cache-Control") != "no-cache" {
			t.Fatalf("recovery render (%s): etag=%q cc=%q", driver, etag1, recOK.Header().Get("Cache-Control"))
		}
		if rec304 := secfixDo(t, h, "GET", base+"render?path=index.md", nil, nil, map[string]string{"If-None-Match": etag1}); rec304.Code != http.StatusNotModified {
			t.Fatalf("recovery 304 (%s): got %d", driver, rec304.Code)
		}

		// (b) Concurrent commit race AFTER wikilinks snapshot read BEFORE response ETag generation:
		// First render must stamp the OLDER snapshot's (seq, rev) ETag matching its resolved wikilinks (without "later"),
		// and a follow-up request with that ETag must NOT get 304 — it must get 200 OK with "later" resolved!
		laterBytes := []byte("# Later\n")
		laterSHA := testSHA(string(laterBytes))
		if err := pb.Put(ctx, "blobs/"+laterSHA, bytes.NewReader(laterBytes), int64(len(laterBytes))); err != nil {
			t.Fatal(err)
		}
		// Reset wikiLinkCache to force full render + attachWikilinks even if If-None-Match wasn't sent.
		srv.wikiLinkCache.Clear()
		committedConcurrent := false
		srv.testWikiHook = func(stage string) error {
			if stage == "after" && !committedConcurrent {
				committedConcurrent = true
				_, cerr := ops.CommitOps(ctx, CommitOpsRequest{
					Project:     p.ID,
					JournalDev:  "d1",
					Ops:         []journal.Op{{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Second), Device: "d1", Kind: journal.KindPut, Path: "notes/later.md", Blob: laterSHA, Size: int64(len(laterBytes)), Mode: 0o644}},
					MarkBackfil: true,
				})
				return cerr
			}
			return nil
		}

		recRace := get(t, h, base+"render?path=index.md")
		if recRace.Code != http.StatusOK {
			t.Fatalf("race render (%s): %d %s", driver, recRace.Code, recRace.Body)
		}
		if !committedConcurrent {
			t.Fatalf("race hook never triggered (%s)", driver)
		}
		var doc1 map[string]any
		_ = json.Unmarshal(recRace.Body.Bytes(), &doc1)
		wl1, _ := doc1["wikilinks"].(map[string]any)
		if wl1["target"] != "notes/target.md" || wl1["later"] != nil {
			t.Fatalf("race render (%s) should reflect pre-commit snapshot wikilinks, got %v", driver, wl1)
		}
		raceETag := recRace.Header().Get("ETag")
		if raceETag != etag1 {
			t.Fatalf("race render (%s): ETag = %q, want snapshot-consistent %q (must NOT use newer seq)", driver, raceETag, etag1)
		}

		// Follow-up request carrying raceETag must miss 304 and return 200 OK with "later" resolved.
		srv.testWikiHook = nil
		recFollow := secfixDo(t, h, "GET", base+"render?path=index.md", nil, nil, map[string]string{"If-None-Match": raceETag})
		if recFollow.Code != http.StatusOK {
			t.Fatalf("post-race follow-up (%s): got %d (stale 304!), want 200 OK", driver, recFollow.Code)
		}
		var doc2 map[string]any
		_ = json.Unmarshal(recFollow.Body.Bytes(), &doc2)
		wl2, _ := doc2["wikilinks"].(map[string]any)
		if wl2["later"] != "notes/later.md" {
			t.Fatalf("post-race follow-up (%s) wikilinks = %v, want notes/later.md", driver, wl2)
		}
	})
}

func TestBrowse_SearchExactMatchFiniteJSON(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		_, h, p, _ := seedBrowseOpStoreHub(t, ops)
		base := "/api/p/" + p.ID + "/"
		t0 := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)

		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    p.ID,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", Kind: journal.KindPut, Path: "sec13/notes.md", Blob: testSHA("sec13"), Size: 5, Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "exact", Blob: testSHA("exact"), Size: 5, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("seed (%s): %v", driver, err)
		}

		for _, q := range []string{"sec13", "exact", "sec13/notes.md", "notes.md sec13"} {
			rec := get(t, h, base+"search?q="+url.QueryEscape(q))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET search?q=%s (%s): status=%d body=%s", q, driver, rec.Code, rec.Body)
			}
			var sr SearchResult
			if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil {
				t.Fatalf("GET search?q=%s (%s): invalid JSON (%v): %q", q, driver, err, rec.Body.String())
			}
			if len(sr.Dirs) == 0 && len(sr.Files) == 0 {
				t.Fatalf("GET search?q=%s (%s): expected hits, got %+v", q, driver, sr)
			}
			for _, d := range sr.Dirs {
				if math.IsInf(d.Score, 0) || math.IsNaN(d.Score) {
					t.Fatalf("non-finite dir score %v for %s", d.Score, d.Path)
				}
			}
			for _, f := range sr.Files {
				if math.IsInf(f.Score, 0) || math.IsNaN(f.Score) {
					t.Fatalf("non-finite file score %v for %s", f.Score, f.Path)
				}
			}
		}
	})
}

func TestBrowse_BackfillDoesNotClobberConcurrentUpdate(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("bf-race-" + driver)
		tOld := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
		tNew := time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)

		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			JournalDev:  "d1",
			Ops:         []journal.Op{{Seq: 1, Lamport: 1, Time: tOld, Device: "d1", Kind: journal.KindPut, Path: "notes/race.md", Blob: testSHA("old"), Size: 3, Mode: 0o644}},
			MarkBackfil: true,
		}); err != nil {
			t.Fatalf("seed (%s): %v", driver, err)
		}
		// Force row into pre-backfill state (NULL dir columns + stale dirs_seq) so ensureDirsReady runs backfill.
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_files SET parent_dir = NULL, base_fold = NULL, op_unix = NULL, op_nsec = NULL WHERE project = ? AND path = ?`), proj, sqlPathKey("notes/race.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := ops.w.ExecContext(ctx, ops.q(`UPDATE project_seq SET dirs_seq = -1 WHERE project = ?`), proj); err != nil {
			t.Fatal(err)
		}

		fired := false
		ops.testBackfillHook = func() {
			if fired {
				return
			}
			fired = true
			// Simulate concurrent CommitOps updating notes/race.md to tNew after backfill read tOld.
			if _, err := ops.CommitOps(ctx, CommitOpsRequest{
				Project:     proj,
				JournalDev:  "d1",
				Ops:         []journal.Op{{Seq: 2, Lamport: 2, Time: tNew, Device: "d1", Kind: journal.KindPut, Path: "notes/race.md", Blob: testSHA("new"), Size: 3, Mode: 0o644}},
				MarkBackfil: true,
			}); err != nil {
				t.Errorf("concurrent CommitOps (%s): %v", driver, err)
			}
		}
		defer func() { ops.testBackfillHook = nil }()

		page, err := ops.ListDirPage(ctx, proj, "notes/", 50, "", "recent", false, pathFilter{})
		if err != nil {
			t.Fatalf("ListDirPage (%s): %v", driver, err)
		}
		if !fired {
			t.Fatalf("testBackfillHook never fired (%s)", driver)
		}
		if len(page.Files) != 1 || !page.Files[0].Time.Equal(tNew) {
			t.Fatalf("backfill clobbered concurrent update (%s): files=%+v, want Time=%v", driver, page.Files, tNew)
		}
		var gotUnix int64
		if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT op_unix FROM project_files WHERE project = ? AND path = ?`), proj, sqlPathKey("notes/race.md")).Scan(&gotUnix); err != nil || gotUnix != tNew.Unix() {
			t.Fatalf("project_files.op_unix (%s) = %d (err=%v), want %d", driver, gotUnix, err, tNew.Unix())
		}
	})
}

func TestBrowse_SummaryPreservesCommasAndSpaces(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		_, h, p, _ := seedBrowseOpStoreHub(t, ops)
		base := "/api/p/" + p.ID + "/"
		t0 := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)

		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    p.ID,
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 1, Lamport: 1, Time: t0, Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: "notes, v2.md", Blob: testSHA("c1"), Size: 2, Mode: 0o644},
				{Seq: 2, Lamport: 2, Time: t0.Add(time.Minute), Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: " spaced.md ", Blob: testSHA("c2"), Size: 2, Mode: 0o644},
				{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Minute), Device: "d1", User: "alice@x.io", Kind: journal.KindPut, Path: "plain.md", Blob: testSHA("c3"), Size: 2, Mode: 0o644},
			},
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}

		q := url.Values{}
		q.Add("path", "notes, v2.md")
		q.Add("path", " spaced.md ")
		q.Add("paths", " plain.md , missing.md ")
		rec := get(t, h, base+"summary?"+q.Encode())
		if rec.Code != 200 {
			t.Fatalf("summary (%s): status=%d body=%s", driver, rec.Code, rec.Body)
		}
		var res SummaryResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		for _, wantLive := range []string{"notes, v2.md", " spaced.md ", "plain.md"} {
			if !res.Files[wantLive].Live {
				t.Fatalf("summary (%s) expected %q live, got %+v", driver, wantLive, res.Files)
			}
		}
		if res.Files["missing.md"].Live {
			t.Fatalf("summary (%s) missing.md unexpectedly live: %+v", driver, res.Files["missing.md"])
		}
	})
}

func TestBrowse_DirRecentInterleavesAcrossPages(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	seedOps := []journal.Op{
		{Seq: 1, Lamport: 1, Time: t0.Add(1 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "dir-a/old.md", Blob: testSHA("da"), Size: 1, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: t0.Add(2 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "dir-b/old.md", Blob: testSHA("db"), Size: 1, Mode: 0o644},
		{Seq: 3, Lamport: 3, Time: t0.Add(2 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "dir-b-sub/old.md", Blob: testSHA("dbs"), Size: 1, Mode: 0o644},
		{Seq: 4, Lamport: 4, Time: t0.Add(3 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "dir-c/old.md", Blob: testSHA("dc"), Size: 1, Mode: 0o644},
		{Seq: 5, Lamport: 5, Time: t0.Add(5 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "tie-dir/x.md", Blob: testSHA("td"), Size: 1, Mode: 0o644},
		{Seq: 6, Lamport: 6, Time: t0.Add(5 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "tie-file.md", Blob: testSHA("tf"), Size: 1, Mode: 0o644},
		{Seq: 7, Lamport: 7, Time: t0.Add(10 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "new1.md", Blob: testSHA("n1"), Size: 1, Mode: 0o644},
		{Seq: 8, Lamport: 8, Time: t0.Add(11 * time.Minute), Device: "d1", Kind: journal.KindPut, Path: "new2.md", Blob: testSHA("n2"), Size: 1, Mode: 0o644},
	}

	collectOrder := func(p DirPage) []string {
		type item struct {
			key string
			ts  time.Time
			dir bool
		}
		var all []item
		for _, d := range p.Dirs {
			all = append(all, item{key: "d:" + d.Path, ts: d.Time, dir: true})
		}
		for _, f := range p.Files {
			all = append(all, item{key: "f:" + f.Path, ts: f.Time, dir: false})
		}
		slices.SortFunc(all, func(a, b item) int {
			if !a.ts.Equal(b.ts) {
				if a.ts.After(b.ts) {
					return -1
				}
				return 1
			}
			if a.dir != b.dir {
				if a.dir {
					return -1
				}
				return 1
			}
			return strings.Compare(a.key, b.key)
		})
		out := make([]string, len(all))
		for i, it := range all {
			out[i] = it.key
		}
		return out
	}

	// Expected interleaved order across all pages (equal ts: dir-b-sub/ < dir-b/ in ASCII path key because '-' < '/'; dirs before files on equal ts).
	wantAll := []string{"f:new2.md", "f:new1.md", "d:tie-dir", "f:tie-file.md", "d:dir-c", "d:dir-b-sub", "d:dir-b", "d:dir-a"}

	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := uniqueProject("recent-interleave-" + driver)
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:     proj,
			JournalDev:  "d1",
			Ops:         seedOps,
			MarkBackfil: true,
		}); err != nil {
			t.Fatal(err)
		}

		for _, limit := range []int{1, 2, 3} {
			var got []string
			cur := ""
			for pageIdx := 0; pageIdx < 16; pageIdx++ {
				p, err := ops.ListDirPage(ctx, proj, "", limit, cur, "recent", false, pathFilter{})
				if err != nil {
					t.Fatalf("%s limit=%d page=%d: %v", driver, limit, pageIdx, err)
				}
				items := collectOrder(p)
				if pageIdx == 0 && limit == 2 {
					if !slices.Equal(items, []string{"f:new2.md", "f:new1.md"}) {
						t.Fatalf("%s page 1 with limit=2 got %v, want newer files before older dirs", driver, items)
					}
				}
				got = append(got, items...)
				if !p.HasMore {
					break
				}
				if p.NextCursor == "" {
					t.Fatalf("%s limit=%d page=%d has_more without cursor", driver, limit, pageIdx)
				}
				cur = p.NextCursor
			}
			if !slices.Equal(got, wantAll) {
				t.Fatalf("%s limit=%d interleaved order = %v, want %v", driver, limit, got, wantAll)
			}
		}
	})

	// Also verify buildDirPageFromFiles (visibility-filtered / DirSource fallback) produces the identical pagination.
	memFiles := make(map[string]FileInfo, len(seedOps))
	for _, op := range seedOps {
		memFiles[op.Path] = FileInfo{Blob: op.Blob, Size: op.Size, Mode: op.Mode, Time: op.Time}
	}
	for _, limit := range []int{1, 2, 3} {
		var got []string
		var cur dirCursor
		hasCur := false
		for pageIdx := 0; pageIdx < 16; pageIdx++ {
			p := buildDirPageFromFiles("", memFiles, limit, cur, hasCur, "recent", false)
			got = append(got, collectOrder(p)...)
			if !p.HasMore {
				break
			}
			var err error
			cur, err = decodeDirCursor(p.NextCursor)
			if err != nil {
				t.Fatalf("buildDirPageFromFiles decode cursor: %v", err)
			}
			hasCur = true
		}
		if !slices.Equal(got, wantAll) {
			t.Fatalf("buildDirPageFromFiles limit=%d interleaved order = %v, want %v", limit, got, wantAll)
		}
	}
}
