package webapp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

func getSnapshotAs(t *testing.T, h http.Handler, project, dev, afterPath string, limit int, c *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/p/" + project + "/sync/snapshot"
	sep := "?"
	if afterPath != "" {
		target += sep + "after_path=" + url.QueryEscape(afterPath)
		sep = "&"
	}
	if limit > 0 {
		target += sep + "limit=" + strings.TrimSpace(jsonInt(limit))
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if dev != "" {
		req.Header.Set("X-Bdrive-Device", dev)
	}
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func jsonInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestSyncSnapshot_PaginationHeadersAndRawPaths(t *testing.T) {
	h, _, c, p := permHub(t)
	aliceDev := "alice-snap-1"
	bobDev := "bob-snap-1"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")
	secRegisterDevice(t, h, p.ID, c["bob"], bobDev, "Bob Box", "linux")

	// Empty project returns empty ops, seq=0, max_lamport=0, own_max_seq=0, and X-Bdrive-Snapshot: 1.
	rec := getSnapshotAs(t, h, p.ID, aliceDev, "", 10, c["alice"])
	if rec.Code != http.StatusOK {
		t.Fatalf("empty snapshot = %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("X-Bdrive-Snapshot") != "1" {
		t.Fatalf("missing X-Bdrive-Snapshot: 1 header: %v", rec.Header())
	}
	if rec.Header().Get("X-Bdrive-Sync") != "2" {
		t.Fatalf("missing X-Bdrive-Sync: 2 header: %v", rec.Header())
	}
	var emptyOut map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &emptyOut); err != nil {
		t.Fatal(err)
	}
	if v, ok := emptyOut["own_max_seq"]; !ok || v != float64(0) {
		t.Fatalf("empty snapshot own_max_seq = %v (present=%v), want 0", v, ok)
	}

	// Without X-Bdrive-Device, own_max_seq is omitted.
	noDevRec := getSnapshotAs(t, h, p.ID, "", "", 10, c["alice"])
	if noDevRec.Code != http.StatusOK {
		t.Fatalf("snapshot without device = %d %s", noDevRec.Code, noDevRec.Body)
	}
	var noDevOut map[string]any
	_ = json.Unmarshal(noDevRec.Body.Bytes(), &noDevOut)
	if _, ok := noDevOut["own_max_seq"]; ok {
		t.Fatalf("expected own_max_seq omitted without X-Bdrive-Device, got %v", noDevOut["own_max_seq"])
	}

	// Push live UTF-8 files, a deleted file, a symlink, a non-UTF-8 raw path, and a literal \x01b64: path.
	now := time.Now().UTC().Truncate(time.Second)
	sha1 := secfx4Sha("one")
	sha2 := secfx4Sha("two")
	rawNonUTF8 := "raw-\xff-file.bin"
	rawNonUTF8Two := "raw-\xfe-file.bin"

	aliceOps := []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "a.md", Blob: sha1, Size: 3, Mode: 0o644},
		{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "b.md", Blob: sha2, Size: 3},
		{Seq: 3, Lamport: 3, Time: now.Add(2 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "gone.md", Blob: sha1, Size: 3},
		{Seq: 4, Lamport: 4, Time: now.Add(3 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindDelete, Path: "gone.md"},
		{Seq: 5, Lamport: 5, Time: now.Add(4 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "link.md", Link: "a.md"},
		{Seq: 6, Lamport: 10, Time: now.Add(5 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: rawNonUTF8, Blob: sha1, Size: 3},
		{Seq: 7, Lamport: 11, Time: now.Add(6 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: rawNonUTF8Two, Blob: sha2, Size: 3},
		{Seq: 8, Lamport: 12, Time: now.Add(7 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "c.md", Blob: sha1, Size: 3},
	}
	body, _ := json.Marshal(syncPushRequest{Ops: aliceOps})
	if pushRec := pushSyncRaw(t, h, p.ID, aliceDev, body, c["alice"]); pushRec.Code != http.StatusOK {
		t.Fatalf("push: %d %s", pushRec.Code, pushRec.Body)
	}

	// Paginate with limit=2 across all 7 snapshot entries (2 raw + 4 live utf8 + 1 deleted tombstone gone.md).
	seen := map[string]journal.Op{}
	cursor := ""
	pages := 0
	for {
		pages++
		if pages > 10 {
			t.Fatal("pagination did not terminate")
		}
		pRec := getSnapshotAs(t, h, p.ID, aliceDev, cursor, 2, c["alice"])
		if pRec.Code != http.StatusOK {
			t.Fatalf("page %d: %d %s", pages, pRec.Code, pRec.Body)
		}
		if pRec.Header().Get("X-Bdrive-Snapshot") != "1" {
			t.Fatalf("page %d missing X-Bdrive-Snapshot: 1", pages)
		}
		var out struct {
			Ops        []journal.Op `json:"ops"`
			NextPath   string       `json:"next_path"`
			HasMore    bool         `json:"has_more"`
			Seq        int64        `json:"seq"`
			MaxLamport int64        `json:"max_lamport"`
			ScopeTag   string       `json:"scope_tag"`
			OwnMaxSeq  *int64       `json:"own_max_seq"`
		}
		if err := json.Unmarshal(pRec.Body.Bytes(), &out); err != nil {
			t.Fatalf("page %d decode: %v", pages, err)
		}
		if out.Seq != 8 || out.MaxLamport != 12 {
			t.Fatalf("page %d seq=%d max_lamport=%d, want 8 / 12", pages, out.Seq, out.MaxLamport)
		}
		if out.OwnMaxSeq == nil || *out.OwnMaxSeq != 8 {
			t.Fatalf("page %d own_max_seq=%v, want 8", pages, out.OwnMaxSeq)
		}
		if (out.HasMore && len(out.Ops) != 2) || (!out.HasMore && (len(out.Ops) < 1 || len(out.Ops) > 2)) {
			t.Fatalf("page %d len(ops)=%d has_more=%v, unexpected (%+v)", pages, len(out.Ops), out.HasMore, out.Ops)
		}
		for _, op := range out.Ops {
			if _, dup := seen[op.Path]; dup {
				t.Fatalf("duplicate path %q across pages", op.Path)
			}
			seen[op.Path] = op
		}
		if !out.HasMore {
			if out.NextPath != "" {
				t.Fatalf("final page has non-empty next_path %q", out.NextPath)
			}
			break
		}
		if out.NextPath == "" {
			t.Fatalf("page %d has_more=true with empty next_path", pages)
		}
		cursor = out.NextPath
	}

	if len(seen) != 7 {
		t.Fatalf("collected %d snapshot entries, want 7: %v", len(seen), seen)
	}
	if goneOp, ok := seen["gone.md"]; !ok || goneOp.Kind != journal.KindDelete || goneOp.Lamport != 4 || goneOp.Seq != 4 || goneOp.Blob != "" || goneOp.Size != 0 {
		t.Fatalf("deleted tombstone gone.md = %+v (present=%v), want KindDelete Lamport=4 Seq=4", goneOp, ok)
	}
	if op, ok := seen[rawNonUTF8]; !ok || op.Blob != sha1 {
		t.Fatalf("missing or wrong non-UTF-8 path: %+v", op)
	}
	if op, ok := seen[rawNonUTF8Two]; !ok || op.Blob != sha2 {
		t.Fatalf("missing or wrong second non-UTF-8 path: %+v", op)
	}
	if op, ok := seen["link.md"]; !ok || op.Link != "a.md" || op.Blob != "" {
		t.Fatalf("missing or wrong symlink: %+v", op)
	}
	if op := seen["a.md"]; op.Mode != 0o644 || op.Device != aliceDev || op.Seq != 1 || op.Lamport != 1 {
		t.Fatalf("unexpected a.md metadata: %+v", op)
	}

	// Bob probing Alice's device ID must NOT receive Alice's own_max_seq.
	bobProbe := getSnapshotAs(t, h, p.ID, aliceDev, "", 10, c["bob"])
	if bobProbe.Code != http.StatusOK {
		t.Fatalf("bob probe: %d %s", bobProbe.Code, bobProbe.Body)
	}
	var bobProbeOut map[string]any
	_ = json.Unmarshal(bobProbe.Body.Bytes(), &bobProbeOut)
	if _, ok := bobProbeOut["own_max_seq"]; ok {
		t.Fatalf("bob probing alice device received own_max_seq=%v", bobProbeOut["own_max_seq"])
	}

	// Unknown project returns 404 WITH X-Bdrive-Snapshot: 1 so v0.21 clients don't treat it as ErrSnapshotUnsupported.
	missingRec := getSnapshotAs(t, h, "p-doesnotexist", "", "", 10, c["alice"])
	if missingRec.Code != http.StatusNotFound {
		t.Fatalf("missing project = %d, want 404", missingRec.Code)
	}
	if missingRec.Header().Get("X-Bdrive-Snapshot") != "1" {
		t.Fatalf("404 missing project lacked X-Bdrive-Snapshot: 1: %v", missingRec.Header())
	}

	// Invalid limit returns 400 WITH X-Bdrive-Snapshot: 1.
	badLim := getSnapshotAs(t, h, p.ID, "", "", 10001, c["alice"])
	if badLim.Code != http.StatusBadRequest || badLim.Header().Get("X-Bdrive-Snapshot") != "1" {
		t.Fatalf("bad limit = %d hdr=%v, want 400 with X-Bdrive-Snapshot: 1", badLim.Code, badLim.Header())
	}
}

func TestSyncSnapshot_VisibilityAndOpaqueCursorSecurity(t *testing.T) {
	h, _, c, p := permHub(t)
	aliceDev := "alice-vis-snap"
	bobDev := "bob-vis-snap"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")
	secRegisterDevice(t, h, p.ID, c["bob"], bobDev, "Bob Box", "linux")

	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/folders", map[string]any{"prefix": "secret", "default": "none"}, c["alice"]); rec.Code != 200 {
		t.Fatalf("set secret rule: %d %s", rec.Code, rec.Body)
	}
	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/folders", map[string]any{"prefix": "readonly", "default": PermRead}, c["alice"]); rec.Code != 200 {
		t.Fatalf("set readonly rule: %d %s", rec.Code, rec.Body)
	}

	// Create a second project to test cross-project cursor rejection.
	p2Rec := doAs(t, h, http.MethodPost, "/api/projects", map[string]string{"name": "other"}, c["alice"])
	if p2Rec.Code != 200 && p2Rec.Code != 201 {
		t.Fatalf("create p2: %d %s", p2Rec.Code, p2Rec.Body)
	}
	var p2Resp struct {
		Project Project `json:"project"`
	}
	if err := json.Unmarshal(p2Rec.Body.Bytes(), &p2Resp); err != nil || p2Resp.Project.ID == "" {
		t.Fatalf("decode p2: %v (%s)", err, p2Rec.Body)
	}
	p2 := p2Resp.Project

	now := time.Now().UTC().Truncate(time.Second)
	sha := secfx4Sha("payload")
	ops := []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "a.md", Blob: sha, Size: 7},
		{Seq: 2, Lamport: 2, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "readonly/r.md", Blob: sha, Size: 7},
		{Seq: 3, Lamport: 3, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret/01.md", Blob: sha, Size: 7},
		{Seq: 4, Lamport: 4, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret/02.md", Blob: sha, Size: 7},
		{Seq: 5, Lamport: 5, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret/03.md", Blob: sha, Size: 7},
		{Seq: 6, Lamport: 6, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret/raw\xff.bin", Blob: sha, Size: 7},
		{Seq: 7, Lamport: 7, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "z.md", Blob: sha, Size: 7},
	}
	body, _ := json.Marshal(syncPushRequest{Ops: ops})
	if pushRec := pushSyncRaw(t, h, p.ID, aliceDev, body, c["alice"]); pushRec.Code != http.StatusOK {
		t.Fatalf("push: %d %s", pushRec.Code, pushRec.Body)
	}

	// Paginate as Bob with limit=1: must see a.md, readonly/r.md, z.md and zero secret/* paths.
	var gotPaths []string
	var page1Cursor string
	cursor := ""
	for i := 0; i < 10; i++ {
		rec := getSnapshotAs(t, h, p.ID, bobDev, cursor, 1, c["bob"])
		if rec.Code != http.StatusOK {
			t.Fatalf("bob page %d: %d %s", i, rec.Code, rec.Body)
		}
		var out struct {
			Ops      []journal.Op `json:"ops"`
			NextPath string       `json:"next_path"`
			HasMore  bool         `json:"has_more"`
			ScopeTag string       `json:"scope_tag"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.ScopeTag == "" {
			t.Fatalf("bob page %d missing scope_tag", i)
		}
		for _, op := range out.Ops {
			if strings.HasPrefix(op.Path, "secret/") {
				t.Fatalf("bob page %d leaked hidden path %q", i, op.Path)
			}
			gotPaths = append(gotPaths, op.Path)
		}
		if i == 0 {
			page1Cursor = out.NextPath
		}
		if strings.Contains(out.NextPath, "secret") || strings.Contains(out.NextPath, "a.md") {
			t.Fatalf("next_path leaked plaintext cursor details: %q", out.NextPath)
		}
		if rawTok, decErr := base64.RawURLEncoding.DecodeString(out.NextPath); decErr == nil {
			if strings.Contains(string(rawTok), "secret") || strings.Contains(string(rawTok), "a.md") {
				t.Fatalf("decoded next_path leaked plaintext path: %q", rawTok)
			}
		}
		if !out.HasMore {
			if out.NextPath != "" {
				t.Fatalf("final bob page has next_path=%q", out.NextPath)
			}
			break
		}
		cursor = out.NextPath
	}

	if strings.Join(gotPaths, ",") != "a.md,readonly/r.md,z.md" {
		t.Fatalf("bob visible paths = %v, want [a.md readonly/r.md z.md]", gotPaths)
	}

	// Tampered / plaintext / cross-project / cross-user cursors all return 400 with X-Bdrive-Snapshot: 1.
	for name, tc := range map[string]struct {
		project string
		cookie  *http.Cookie
		cur     string
	}{
		"plaintext_path": {p.ID, c["bob"], "secret/01.md"},
		"tampered_token": {p.ID, c["bob"], page1Cursor + "tampered"},
		"cross_user":     {p.ID, c["alice"], page1Cursor},
		"cross_project":  {p2.ID, c["bob"], page1Cursor},
	} {
		rec := getSnapshotAs(t, h, tc.project, "", tc.cur, 2, tc.cookie)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d %s, want 400", name, rec.Code, rec.Body)
		}
		if rec.Header().Get("X-Bdrive-Snapshot") != "1" {
			t.Errorf("%s: missing X-Bdrive-Snapshot: 1", name)
		}
	}

	// Changing Bob's folder scope invalidates Bob's old cursor.
	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/folders", map[string]any{"prefix": "extra", "default": "none"}, c["alice"]); rec.Code != 200 {
		t.Fatalf("update folders: %d %s", rec.Code, rec.Body)
	}
	staleRec := getSnapshotAs(t, h, p.ID, bobDev, page1Cursor, 1, c["bob"])
	if staleRec.Code != http.StatusBadRequest {
		t.Fatalf("stale scope cursor = %d %s, want 400", staleRec.Code, staleRec.Body)
	}
}

func TestSyncSnapshot_FailsClosedWhenJournalHeadErrorsAndDesktop404(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	h, srv, c, p := permHub(t)
	srv.Ops = ops
	aliceDev := "alice-snap-err"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")

	// Initial snapshot succeeds (200 OK).
	rec0 := getSnapshotAs(t, h, p.ID, aliceDev, "", 10, c["alice"])
	if rec0.Code != http.StatusOK {
		t.Fatalf("initial snapshot = %d %s, want 200", rec0.Code, rec0.Body)
	}

	// Drop journal_dev_heads so JournalHead fails -> must fail closed with 502 and X-Bdrive-Snapshot: 1.
	if _, err := ops.w.Exec(`DROP TABLE journal_dev_heads`); err != nil {
		t.Fatalf("drop journal_dev_heads: %v", err)
	}
	rec := getSnapshotAs(t, h, p.ID, aliceDev, "", 10, c["alice"])
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("snapshot with broken journal_dev_heads = %d %s, want 502", rec.Code, rec.Body)
	}
	if rec.Header().Get("X-Bdrive-Snapshot") != "1" {
		t.Fatalf("502 missing X-Bdrive-Snapshot: 1")
	}

	// Desktop mode does not register /sync/snapshot and does not emit X-Bdrive-Snapshot.
	_, dSrv, dCookies, dProj := permHub(t)
	dSrv.Desktop = true
	dh := dSrv.Handler()
	dRec := getSnapshotAs(t, dh, dProj.ID, "", "", 10, dCookies["alice"])
	if dRec.Code != http.StatusNotFound {
		t.Fatalf("desktop /sync/snapshot = %d, want 404", dRec.Code)
	}
	if dRec.Header().Get("X-Bdrive-Snapshot") != "" {
		t.Fatalf("desktop /sync/snapshot unexpectedly set X-Bdrive-Snapshot: %q", dRec.Header().Get("X-Bdrive-Snapshot"))
	}
}

func TestOpStore_SnapshotFiles_BoundariesAndHiddenSkipLoop(t *testing.T) {
	ctx := context.Background()
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()

	proj := "p-snap-boundary"
	dev := "dev-1"
	now := time.Now().UTC().Truncate(time.Second)
	sha := secfx4Sha("content")

	// Seed 2 raw files + 3 utf8 files (2 hidden via non-slash rule "hid" so SQL uses LIKE, testing Go vis.canRead skip loop).
	commitOps := []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: dev, Kind: journal.KindPut, Path: "r1\xff.bin", Blob: sha, Size: 7},
		{Seq: 2, Lamport: 2, Time: now, Device: dev, Kind: journal.KindPut, Path: "r2\xfe.bin", Blob: sha, Size: 7},
		{Seq: 3, Lamport: 3, Time: now, Device: dev, Kind: journal.KindPut, Path: "a.md", Blob: sha, Size: 7},
		{Seq: 4, Lamport: 4, Time: now, Device: dev, Kind: journal.KindPut, Path: "hid/1.md", Blob: sha, Size: 7},
		{Seq: 5, Lamport: 5, Time: now, Device: dev, Kind: journal.KindPut, Path: "hid/2.md", Blob: sha, Size: 7},
		{Seq: 6, Lamport: 6, Time: now, Device: dev, Kind: journal.KindPut, Path: "z.md", Blob: sha, Size: 7},
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: proj, JournalDev: dev, Ops: commitOps}); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}

	// 1. Exact boundary where len(raws) == limit (2) and UTF-8 files follow: must transition cleanly without skipping a.md!
	p1, err := ops.SnapshotFiles(ctx, proj, dev, "", 2, pathFilter{})
	if err != nil {
		t.Fatalf("SnapshotFiles page 1: %v", err)
	}
	if !p1.HasMore || p1.NextPath == "" || len(p1.Ops) != 2 {
		t.Fatalf("page 1 = %+v, want 2 ops and HasMore=true", p1)
	}
	if p1.Seq != 6 || p1.MaxLamport != 6 || !p1.HasOwnMaxSeq || p1.OwnMaxSeq != 6 {
		t.Fatalf("page 1 seq/lamport/own = %+v", p1)
	}

	p2, err := ops.SnapshotFiles(ctx, proj, dev, p1.NextPath, 2, pathFilter{})
	if err != nil {
		t.Fatalf("SnapshotFiles page 2: %v", err)
	}
	if !p2.HasMore || len(p2.Ops) != 2 || p2.Ops[0].Path != "a.md" || p2.Ops[1].Path != "hid/1.md" {
		t.Fatalf("page 2 = %+v, want [a.md, hid/1.md]", p2)
	}

	p3, err := ops.SnapshotFiles(ctx, proj, dev, p2.NextPath, 2, pathFilter{})
	if err != nil {
		t.Fatalf("SnapshotFiles page 3: %v", err)
	}
	if p3.HasMore || p3.NextPath != "" || len(p3.Ops) != 2 || p3.Ops[0].Path != "hid/2.md" || p3.Ops[1].Path != "z.md" {
		t.Fatalf("page 3 = %+v, want [hid/2.md, z.md] with HasMore=false", p3)
	}

	// 2. Visibility filtering skipping hidden files at tail so last page never emits HasMore=true with empty next page.
	vis := pathFilter{
		project: Project{
			ID:      proj,
			Default: PermWrite,
			Folders: []FolderRule{{Prefix: "hid/", Default: "none"}},
		},
		email: "bob@x.io",
		base:  PermWrite,
		on:    true,
	}
	vp1, err := ops.SnapshotFiles(ctx, proj, "", "", 3, vis)
	if err != nil {
		t.Fatalf("vis page 1: %v", err)
	}
	if !vp1.HasMore || len(vp1.Ops) != 3 || vp1.Ops[2].Path != "a.md" {
		t.Fatalf("vis page 1 = %+v, want 3 ops ending at a.md with HasMore=true", vp1)
	}
	vp2, err := ops.SnapshotFiles(ctx, proj, "", vp1.NextPath, 3, vis)
	if err != nil {
		t.Fatalf("vis page 2: %v", err)
	}
	if vp2.HasMore || vp2.NextPath != "" || len(vp2.Ops) != 1 || vp2.Ops[0].Path != "z.md" {
		t.Fatalf("vis page 2 = %+v, want [z.md] with HasMore=false", vp2)
	}
}

func TestOpStore_QueryHistory_IncludesLamport(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops-lamport.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()

	ctx := context.Background()
	const proj = "p-hist-lamport"
	t0 := time.Date(2026, 12, 10, 12, 0, 0, 987654321, time.UTC)
	m0 := time.Date(2026, 12, 10, 11, 59, 59, 123456789, time.UTC)
	rawPath := "notes/caf\xe9\xff.md"
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    proj,
		JournalDev: "dev-a",
		Ops: []journal.Op{
			{
				Seq: 1, Lamport: 99, Time: t0, Mtime: m0, Device: "dev-a", Kind: journal.KindPut,
				Path: "notes/a.md", Blob: strings.Repeat("a", 64), Size: 5, Mode: 0o644,
			},
			{
				Seq: 2, Lamport: 100, Time: t0.Add(time.Second), Mtime: m0, Device: "dev-a", Kind: journal.KindPut,
				Path: rawPath, Blob: strings.Repeat("b", 64), Size: 5, Mode: 0o644,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	hq, err := ops.QueryHistory(ctx, proj, "notes/a.md", "", 10, histFilter{}, journal.Op{}, false, pathFilter{}, nil, nil)
	if err != nil {
		t.Fatalf("QueryHistory: %v", err)
	}
	if len(hq.Entries) != 1 || hq.Entries[0].Lamport != 99 || hq.Entries[0].OpTime != t0.Format(time.RFC3339Nano) || hq.Entries[0].Mtime != m0.Format(time.RFC3339Nano) {
		t.Fatalf("Entries = %+v, want Lamport=99, OpTime=%s, Mtime=%s", hq.Entries, t0.Format(time.RFC3339Nano), m0.Format(time.RFC3339Nano))
	}

	hqRaw, err := ops.QueryHistory(ctx, proj, rawPath, "", 10, histFilter{}, journal.Op{}, false, pathFilter{}, nil, nil)
	if err != nil {
		t.Fatalf("QueryHistory(rawPath): %v", err)
	}
	if len(hqRaw.Entries) != 1 || hqRaw.Entries[0].PathRaw != journal.EncodePathRaw(rawPath) ||
		journal.ResolvePathRaw(hqRaw.Entries[0].Path, hqRaw.Entries[0].PathRaw) != rawPath {
		t.Fatalf("rawPath Entries = %+v, want path_raw=%q resolving to %q",
			hqRaw.Entries, journal.EncodePathRaw(rawPath), rawPath)
	}
}

func TestOpStore_SnapshotFiles_PreservesMtime(t *testing.T) {
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, driver string) {
		ctx := context.Background()
		proj := fmt.Sprintf("proj-snap-mtime-%s-%d", driver, time.Now().UnixNano())
		commitT := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		utf8Mtime := commitT.Add(-10 * 24 * time.Hour)
		rawMtime := commitT.Add(-5 * 24 * time.Hour)
		rawPath := "notes/legacy-\xff-mtime.md"

		batch := []journal.Op{
			{
				Seq: 1, Lamport: 1, Time: commitT, Mtime: utf8Mtime,
				Device: "dev-a", Kind: journal.KindPut, Path: "src/ref.md",
				Blob: strings.Repeat("a", 64), Size: 5, Mode: 0o644,
			},
			{
				Seq: 2, Lamport: 2, Time: commitT.Add(time.Second), Mtime: rawMtime,
				Device: "dev-a", Kind: journal.KindPut, Path: rawPath,
				Blob: strings.Repeat("b", 64), Size: 6, Mode: 0o644,
			},
			{
				Seq: 3, Lamport: 3, Time: commitT.Add(2 * time.Second),
				Device: "dev-a", Kind: journal.KindPut, Path: "no-mtime.md",
				Blob: strings.Repeat("c", 64), Size: 7, Mode: 0o644,
			},
			{
				Seq: 4, Lamport: 4, Time: commitT.Add(3 * time.Second), Mtime: commitT.Add(-time.Hour),
				Device: "dev-a", Kind: journal.KindPut, Path: "gone.md",
				Blob: strings.Repeat("d", 64), Size: 4, Mode: 0o644,
			},
			{
				Seq: 5, Lamport: 5, Time: commitT.Add(4 * time.Second),
				Device: "dev-a", Kind: journal.KindDelete, Path: "gone.md",
			},
		}
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    proj,
			JournalDev: "dev-a",
			MarkBackfil: true,
			Ops:        batch,
		}); err != nil {
			t.Fatalf("CommitOps: %v", err)
		}

		res, err := ops.SnapshotFiles(ctx, proj, "", "", 100, pathFilter{})
		if err != nil {
			t.Fatalf("SnapshotFiles: %v", err)
		}
		byPath := make(map[string]journal.Op, len(res.Ops))
		for _, op := range res.Ops {
			byPath[op.Path] = op
		}
		if got := byPath["src/ref.md"]; !got.Mtime.Equal(utf8Mtime) {
			t.Fatalf("src/ref.md Mtime = %v, want %v", got.Mtime, utf8Mtime)
		}
		if got := byPath[rawPath]; !got.Mtime.Equal(rawMtime) {
			t.Fatalf("rawPath Mtime = %v, want %v", got.Mtime, rawMtime)
		}
		if got := byPath["no-mtime.md"]; !got.Mtime.IsZero() {
			t.Fatalf("no-mtime.md Mtime = %v, want zero", got.Mtime)
		}
		if got := byPath["gone.md"]; got.Kind != journal.KindDelete || !got.Mtime.IsZero() {
			t.Fatalf("gone.md = %+v, want delete tombstone with zero Mtime", got)
		}
	})
}
