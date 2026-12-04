package webapp

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

var testHubByRoot sync.Map

// newHub builds a hub server over a fresh storage root with one project.
func newHub(t testing.TB, upload bool, wrap func(remote.Backend) remote.Backend) (*Server, Project, string) {
	t.Helper()
	root := t.TempDir()
	be, err := remote.Open(context.Background(), "file://"+root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { be.Close() })
	if wrap != nil {
		be = wrap(be)
	}
	db, err := OpenProjectDB(filepath.Join(t.TempDir(), "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := db.GetOrCreate("proj", "")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Root: be, Projects: db, Device: webDevice,
		Refresh: 0, Upload: UploadConfig{Enabled: upload},
	}
	// Wait for collab rooms and background workers (archiver, etc.) before
	// Test.TempDir cleanup removes storage paths.
	testHubByRoot.Store(root, srv)
	t.Cleanup(func() {
		testHubByRoot.Delete(root)
		if srv.roomReg != nil {
			srv.rooms().settle()
		}
		_ = srv.Close(context.Background())
		_ = srv.CloseOps()
	})
	return srv, p, root
}

func TestProjectAPI(t *testing.T) {
	srv, seeded, _ := newHub(t, true, nil)
	h := srv.Handler()

	// create-or-join by name: new name creates, same name joins
	rec := do(t, h, "POST", "/api/projects", map[string]string{"name": "my-app"})
	if rec.Code != 200 {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Project Project `json:"project"`
		Created bool    `json:"created"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	// New ids are UUIDs (and must satisfy the route validator, which also
	// still accepts the legacy p-xxxxxxxx ids old hubs minted).
	if !out.Created || out.Project.Name != "my-app" ||
		uuid.Validate(out.Project.ID) != nil || !projectIDRe.MatchString(out.Project.ID) {
		t.Fatalf("create = %+v", out)
	}
	id := out.Project.ID

	rec = do(t, h, "POST", "/api/projects", map[string]string{"name": "my-app"})
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Created || out.Project.ID != id {
		t.Fatalf("re-create = %+v, want join of %s", out, id)
	}

	// list has both projects; get by id resolves
	rec = do(t, h, "GET", "/api/projects", nil)
	var list struct {
		Projects []Project `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Projects) != 2 {
		t.Fatalf("projects = %+v, want 2", list.Projects)
	}
	if rec := do(t, h, "GET", "/api/projects/"+seeded.ID, nil); rec.Code != 200 {
		t.Fatalf("get project: %d", rec.Code)
	}
	if rec := do(t, h, "GET", "/api/projects/p-00000000", nil); rec.Code != 404 {
		t.Fatalf("get missing project: %d, want 404", rec.Code)
	}

	// hub config declares hub mode and never names storage
	rec = do(t, h, "GET", "/api/config", nil)
	if !strings.Contains(rec.Body.String(), `"hub"`) || strings.Contains(rec.Body.String(), "file://") {
		t.Fatalf("config = %s", rec.Body)
	}

	// empty name is rejected
	if rec := do(t, h, "POST", "/api/projects", map[string]string{"name": "  "}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty name: %d, want 400", rec.Code)
	}
}

func TestProjectCreateGatedByUpload(t *testing.T) {
	srv, _, _ := newHub(t, false, nil) // read-only hub
	h := srv.Handler()
	if rec := do(t, h, "POST", "/api/projects", map[string]string{"name": "x"}); rec.Code != http.StatusForbidden {
		t.Fatalf("create on read-only hub: %d, want 403", rec.Code)
	}
	// reads still work
	if rec := do(t, h, "GET", "/api/projects", nil); rec.Code != 200 {
		t.Fatalf("list on read-only hub: %d", rec.Code)
	}
}

func TestProjectDBPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "projects.json")
	db, err := OpenProjectDB(path)
	if err != nil {
		t.Fatal(err)
	}
	p1, created, err := db.GetOrCreate("alpha", "")
	if err != nil || !created {
		t.Fatalf("create: %+v %v %v", p1, created, err)
	}
	// a fresh open (server restart) sees the same project
	db2, err := OpenProjectDB(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := db2.Get(p1.ID)
	if !ok || got.Name != "alpha" {
		t.Fatalf("reload = %+v %v", got, ok)
	}
	p2, created, err := db2.GetOrCreate("alpha", "")
	if err != nil || created || p2.ID != p1.ID {
		t.Fatalf("get-or-create after reload = %+v %v %v", p2, created, err)
	}
}

func TestStoreAPIReads(t *testing.T) {
	srv, p, root := newHub(t, false, nil) // reads work even on read-only hubs
	f := newFakeRemoteAt(t, filepath.Join(root, p.ID))
	f.put("deva", "readme.md", "hello")
	h := srv.Handler()
	base := "/api/p/" + p.ID + "/store/"

	rec := do(t, h, "GET", base+"list?prefix=journal/", nil)
	if rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("legacy journal list = %d %s, want 426", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", base+"list", nil)
	if rec.Code != 200 {
		t.Fatalf("unfiltered list: %d %s", rec.Code, rec.Body)
	}
	var list struct {
		Objects []remote.Object `json:"objects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	wantBlob := "blobs/" + shaOf("hello")
	hasBlob := false
	for _, o := range list.Objects {
		if strings.HasPrefix(o.Key, "journal/") || strings.HasPrefix(o.Key, "archive/") {
			t.Fatalf("legacy/archive prefix must be hidden from /store/list, got %+v", o.Key)
		}
		if o.Key == wantBlob {
			hasBlob = true
		}
	}
	if !hasBlob {
		t.Fatalf("unfiltered /store/list missing %s: %+v", wantBlob, list.Objects)
	}

	rec = do(t, h, "GET", base+"object?key=journal/deva.jsonl", nil)
	if rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("legacy journal get = %d %s, want 426", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", base+"exists?key=journal/deva.jsonl", nil)
	if rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("legacy journal exists = %d %s, want 426", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"readme.md"`) {
		t.Fatalf("sync/pull seeded op: %d %s", rec.Code, rec.Body)
	}
	blobKey := "blobs/" + shaOf("hello")
	rec = do(t, h, "GET", base+"exists?key="+blobKey, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "true") {
		t.Fatalf("exists: %d %s", rec.Code, rec.Body)
	}
	rec = do(t, h, "GET", base+"object?key="+blobKey, nil)
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("get blob: %d %q", rec.Code, rec.Body)
	}

	// the viewer works per project too
	rec = do(t, h, "GET", "/api/p/"+p.ID+"/file?path=readme.md", nil)
	if rec.Code != 200 || rec.Body.String() != "hello" {
		t.Fatalf("viewer file: %d %q", rec.Code, rec.Body)
	}
	// unknown project 404s
	if rec := do(t, h, "GET", "/api/p/p-00000000/store/list?prefix=journal/", nil); rec.Code != 404 {
		t.Fatalf("unknown project: %d, want 404", rec.Code)
	}
}

func TestStoreAPIKeyValidation(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	h := srv.Handler()
	base := "/api/p/" + p.ID + "/store/"
	bad := []string{
		"", "x", "blobs/short", "blobs/../../etc/passwd",
		"journal/../device.json", "journal/a/b.jsonl", "journal/dev.txt",
		"blobs/" + strings.Repeat("G", 64), // non-hex
	}
	for _, key := range bad {
		if rec := do(t, h, "GET", base+"object?key="+key, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("get %q: %d, want 400", key, rec.Code)
		}
		if rec := do(t, h, "PUT", base+"object?key="+key, []byte("x")); rec.Code != http.StatusBadRequest {
			t.Errorf("put %q: %d, want 400", key, rec.Code)
		}
	}
	if rec := do(t, h, "GET", base+"list?prefix=../", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("list bad prefix: %d, want 400", rec.Code)
	}
}

func TestStoreAPIWriteGating(t *testing.T) {
	srv, p, _ := newHub(t, false, nil)
	h := srv.Handler()
	base := "/api/p/" + p.ID + "/store/"
	key := "blobs/" + shaOf("x")
	if rec := do(t, h, "PUT", base+"object?key="+key, []byte("x")); rec.Code != http.StatusForbidden {
		t.Fatalf("put with uploads off: %d, want 403", rec.Code)
	}
	if rec := do(t, h, "POST", base+"sign", map[string]any{"key": key, "size": 1}); rec.Code != http.StatusForbidden {
		t.Fatalf("sign with uploads off: %d, want 403", rec.Code)
	}
}

func TestSingleVolumeServerHostsNoProjects(t *testing.T) {
	srv := &Server{Source: &DirSource{Root: t.TempDir()}, Volume: "local",
		Upload: UploadConfig{Enabled: true}}
	h := srv.Handler()
	if rec := do(t, h, "GET", "/api/projects", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("projects on single server: %d, want 404", rec.Code)
	}
	if rec := do(t, h, "GET", "/api/p/p-00000000/tree", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("project tree on single server: %d, want 404", rec.Code)
	}
}

// Journals must never be presigned — they are mutable state, only blobs are
// immutable — so sign answers "server" for them even on a signing backend.
// Presigning must survive the project-prefix wrapper.
func TestStoreSignJournalAlwaysViaServer(t *testing.T) {
	var sb *signingBackend
	srv, p, _ := newHub(t, true, func(be remote.Backend) remote.Backend {
		sb = &signingBackend{Backend: be}
		return sb
	})
	h := srv.Handler()
	base := "/api/p/" + p.ID + "/store/"

	rec := do(t, h, "POST", base+"sign", map[string]any{"key": "journal/dev1.jsonl", "size": 10})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"server"`) {
		t.Fatalf("sign journal: %d %s, want server mode", rec.Code, rec.Body)
	}
	blobKey := "blobs/" + shaOf("z")
	rec = do(t, h, "POST", base+"sign", map[string]any{"key": blobKey, "size": 1})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"direct"`) {
		t.Fatalf("sign blob: %d %s, want direct mode", rec.Code, rec.Body)
	}
	// the presigned key is namespaced under the project prefix
	if len(sb.signed) != 1 || sb.signed[0] != p.ID+"/"+blobKey {
		t.Fatalf("signed keys = %v, want [%s/%s]", sb.signed, p.ID, blobKey)
	}
}

// The full client path: an https:// remote backend (remote.Open on the
// server's /p/<id> URL) doing List/Get/Exists/Put against a live hub, and
// projects staying isolated from each other.
func TestHTTPBackendThroughServer(t *testing.T) {
	srv, p, root := newHub(t, true, nil)
	f := newFakeRemoteAt(t, filepath.Join(root, p.ID))
	f.put("deva", "seed.md", "seeded")
	other, _, err := srv.Projects.GetOrCreate("other", "")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	be, err := remote.Open(context.Background(), ts.URL+"/p/"+p.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	jObjs, err := be.List(context.Background(), "journal/")
	if err != nil || len(jObjs) != 1 || jObjs[0].Key != "journal/deva.jsonl" {
		t.Fatalf("compat journal list under Boundary B = (%+v, %v), want [journal/deva.jsonl]", jObjs, err)
	}
	page, err := be.(remote.OpSyncer).PullOps(context.Background(), 0, 100)
	if err != nil || len(page.Ops) == 0 || page.Ops[0].Path != "seed.md" {
		t.Fatalf("sync/pull seeded op = %+v, %v; want seed.md", page, err)
	}
	ok, err := be.Exists(context.Background(), "blobs/"+shaOf("seeded"))
	if err != nil || !ok {
		t.Fatalf("exists = %v, %v", ok, err)
	}

	// push a blob + read it back like a syncing device would
	content := "pushed through server"
	blobKey := "blobs/" + shaOf(content)
	if err := be.Put(context.Background(), blobKey, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
	rc, err := be.Get(context.Background(), blobKey)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	rc.Close()
	if string(got) != content {
		t.Fatalf("roundtrip = %q", got)
	}

	// project isolation: the other project sees none of it
	beOther, err := remote.Open(context.Background(), ts.URL+"/p/"+other.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer beOther.Close()
	objs, err := beOther.List(context.Background(), "blobs/")
	if err != nil || len(objs) != 0 {
		t.Fatalf("other project blobs = %v, %v; want none", objs, err)
	}
	ok, err = beOther.Exists(context.Background(), blobKey)
	if err != nil || ok {
		t.Fatalf("other project sees foreign blob: %v %v", ok, err)
	}
}

type failAfterFirstWriteRecorder struct {
	*httptest.ResponseRecorder
	writes int
}

func (f *failAfterFirstWriteRecorder) Write(p []byte) (int, error) {
	f.writes++
	if f.writes > 1 {
		return 0, io.ErrClosedPipe
	}
	return f.ResponseRecorder.Write(p)
}

func TestStoreGetJournal_AbortsOnMidStreamErrorInsteadOfCleanEOF(t *testing.T) {
	srv, p, root := newHub(t, true, nil)
	f := newFakeRemoteAt(t, filepath.Join(root, p.ID))
	f.put("deva", "a.md", "hello")
	f.put("deva", "b.md", "world")
	h := srv.Handler()

	// Wrap ResponseRecorder so write #1 succeeds (started=true) and write #2 fails;
	// handleStoreGetJournal must panic http.ErrAbortHandler rather than returning cleanly.
	rec := &failAfterFirstWriteRecorder{ResponseRecorder: httptest.NewRecorder()}
	req := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal%2Fdeva.jsonl", nil)
	req.Header.Set("X-Bdrive-Perms", "1")
	req.Header.Set("Accept-Encoding", "identity")

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		h.ServeHTTP(rec, req)
	}()
	if recovered != http.ErrAbortHandler {
		t.Fatalf("mid-stream journal write failure recovered %v, want http.ErrAbortHandler", recovered)
	}
}

type hubCacheSpyBackend struct {
	remote.Backend
	puts    atomic.Int64
	gets    atomic.Int64
	mu      sync.Mutex
	putKeys []string
	getKeys []string
}

func (b *hubCacheSpyBackend) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if strings.HasPrefix(key, "hub-cache/") || strings.Contains(key, "/hub-cache/") {
		b.puts.Add(1)
		b.mu.Lock()
		b.putKeys = append(b.putKeys, key)
		b.mu.Unlock()
	}
	return b.Backend.Put(ctx, key, r, size)
}

func (b *hubCacheSpyBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if strings.HasPrefix(key, "hub-cache/") || strings.Contains(key, "/hub-cache/") {
		b.gets.Add(1)
		b.mu.Lock()
		b.getKeys = append(b.getKeys, key)
		b.mu.Unlock()
	}
	return b.Backend.Get(ctx, key)
}

func TestStoreGetJournal_LegacyImmutableCacheHitMissAndInvalidKey(t *testing.T) {
	if validStoreKey("hub-cache/journal/deva.1.abc.jsonl.gz") {
		t.Fatal("validStoreKey accepted reserved hub-cache/ prefix")
	}

	origMin := legacyJournalCacheMinBytes
	legacyJournalCacheMinBytes = 10
	t.Cleanup(func() { legacyJournalCacheMinBytes = origMin })

	var spy *hubCacheSpyBackend
	srv, p, root := newHub(t, true, func(be remote.Backend) remote.Backend {
		spy = &hubCacheSpyBackend{Backend: be}
		return spy
	})
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ops.Close() })
	srv.Ops = ops

	f := newFakeRemoteAt(t, filepath.Join(root, p.ID))
	f.put("deva", "a.md", "hello-alpha")
	f.put("deva", "b.md", "hello-beta")
	h := srv.Handler()

	// Client must never read or overwrite hub-cache/ directly.
	badReq := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/store/object?key=hub-cache%2Fjournal%2Fdeva.1.abc.jsonl.gz", strings.NewReader("bad"))
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("direct client hub-cache PUT = %d, want 400", badRec.Code)
	}

	// Aborted miss must never poison the cache (identity encoding writes line-by-line so write #2 fails mid-stream).
	abortRec := &failAfterFirstWriteRecorder{ResponseRecorder: httptest.NewRecorder()}
	abortReq := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal%2Fdeva.jsonl", nil)
	abortReq.Header.Set("X-Bdrive-Perms", "1")
	abortReq.Header.Set("Accept-Encoding", "identity")
	var abortPanicked any
	func() {
		defer func() { abortPanicked = recover() }()
		h.ServeHTTP(abortRec, abortReq)
	}()
	if abortPanicked != http.ErrAbortHandler {
		t.Fatalf("abort panic = %v, want ErrAbortHandler", abortPanicked)
	}
	if spy.puts.Load() != 0 {
		t.Fatalf("aborted stream populated hub-cache (%d puts)", spy.puts.Load())
	}

	// 1) Cache miss (gzip): populates hub-cache once.
	getGzip := func() []byte {
		req := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal%2Fdeva.jsonl", nil)
		req.Header.Set("X-Bdrive-Perms", "1")
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("gzip GET = %d enc=%q body=%s", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.String())
		}
		gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(gr)
		gr.Close()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	wantRaw := getGzip()
	if spy.puts.Load() != 1 {
		t.Fatalf("after miss puts = %d, want 1", spy.puts.Load())
	}
	spy.mu.Lock()
	putKeys := append([]string(nil), spy.putKeys...)
	spy.mu.Unlock()
	if len(putKeys) != 1 || !strings.HasPrefix(putKeys[0], "hub-cache/"+p.ID+"/journal/deva.") || !strings.HasSuffix(putKeys[0], ".jsonl.gz") || strings.HasPrefix(putKeys[0], p.ID+"/") {
		t.Fatalf("hub-cache put keys = %v, want single bucket-root hub-cache/%s/journal/deva.*.jsonl.gz", putKeys, p.ID)
	}
	// Verify committed cache object is valid and stored under immutable key.
	if err := os.ErrExist; err != nil {
		var lines []journal.Op
		for _, line := range strings.Split(strings.TrimSpace(string(wantRaw)), "\n") {
			var op journal.Op
			if err := json.Unmarshal([]byte(line), &op); err != nil {
				t.Fatalf("bad line %q: %v", line, err)
			}
			lines = append(lines, op)
		}
		if len(lines) != 2 {
			t.Fatalf("lines = %d, want 2", len(lines))
		}
	}

	// 2) Cache hit (gzip): serves via Backend.Get with zero extra Put.
	getsBefore := spy.gets.Load()
	gotHitGzip := getGzip()
	if !bytes.Equal(gotHitGzip, wantRaw) {
		t.Fatalf("cache hit gzip body mismatch")
	}
	if spy.gets.Load() != getsBefore+1 || spy.puts.Load() != 1 {
		t.Fatalf("gzip hit gets=%d (want %d) puts=%d (want 1)", spy.gets.Load(), getsBefore+1, spy.puts.Load())
	}
	spy.mu.Lock()
	lastGetKey := spy.getKeys[len(spy.getKeys)-1]
	spy.mu.Unlock()
	if lastGetKey != putKeys[0] {
		t.Fatalf("cache hit read key %q, want %q", lastGetKey, putKeys[0])
	}

	// 3) Cache hit (plain identity): transparently decompresses cached .jsonl.gz.
	plainReq := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal%2Fdeva.jsonl", nil)
	plainReq.Header.Set("X-Bdrive-Perms", "1")
	plainReq.Header.Set("Accept-Encoding", "identity")
	plainRec := httptest.NewRecorder()
	h.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusOK || plainRec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("plain hit = %d enc=%q", plainRec.Code, plainRec.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(plainRec.Body.Bytes(), wantRaw) {
		t.Fatalf("plain hit body mismatch:\ngot =%q\nwant=%q", plainRec.Body.String(), string(wantRaw))
	}

	// 4) Bounded streaming stops at maxDevSeq even when newer ops commit.
	ctx := context.Background()
	extra := journal.Op{Seq: 3, Lamport: 3, Time: time.Now().UTC().Add(2 * time.Second), Device: "deva", Kind: journal.KindPut, Path: "notes/extra.md", Blob: testSHA("extra"), Size: 5, Mode: 0o644}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{Project: p.ID, JournalDev: "deva", Ops: []journal.Op{extra}}); err != nil {
		t.Fatal(err)
	}
	var bounded bytes.Buffer
	if err := ops.StreamJournalOpsBounded(ctx, p.ID, "deva", 0, 2, pathFilter{}, false, func(line []byte) error {
		_, werr := bounded.Write(line)
		return werr
	}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(bounded.Bytes(), wantRaw) {
		t.Fatalf("StreamJournalOpsBounded(maxDevSeq=2) leaked seq 3:\ngot =%q\nwant=%q", bounded.String(), string(wantRaw))
	}
}
