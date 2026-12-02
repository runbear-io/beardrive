package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/webapp"
)

func openFileBackend(t *testing.T) remote.Backend {
	t.Helper()
	be, err := remote.Open(context.Background(), "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { be.Close() })
	return be
}

func put(t *testing.T, be remote.Backend, key, content string) {
	t.Helper()
	if err := be.Put(context.Background(), key, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("put %s: %v", key, err)
	}
}

func blobKey(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "blobs/" + hex.EncodeToString(sum[:])
}

func TestExportImportRoundTrip(t *testing.T) {
	ctx := context.Background()
	src := openFileBackend(t)

	// A project as two devices left it: two journals, two blobs.
	blobA, blobB := "hello from device one", "and from device two"
	put(t, src, blobKey(blobA), blobA)
	put(t, src, blobKey(blobB), blobB)
	put(t, src, "journal/dev-1.jsonl", `{"path":"a.md"}`+"\n")
	put(t, src, "journal/dev-2.jsonl", `{"path":"b.md"}`+"\n")

	var buf bytes.Buffer
	man := exportManifest{Project: "wiki", Remote: "https://old.example/p/p-00000000", ExportedAt: time.Now().UTC()}
	blobs, journals, _, err := exportStore(ctx, src, &buf, man)
	if err != nil {
		t.Fatal(err)
	}
	if blobs != 2 || journals != 2 {
		t.Fatalf("export counted %d blobs, %d journals; want 2, 2", blobs, journals)
	}

	// The manifest comes first and names the project.
	gz, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	gotMan, first, err := readManifest(tr)
	if err != nil {
		t.Fatal(err)
	}
	if first != nil || gotMan.Project != "wiki" {
		t.Fatalf("manifest = %+v (first=%v), want project wiki consumed first", gotMan, first)
	}

	dst := openFileBackend(t)
	blobs, journals, _, err = importStore(ctx, dst, tr, first, false)
	if err != nil {
		t.Fatal(err)
	}
	if blobs != 2 || journals != 2 {
		t.Fatalf("import counted %d blobs, %d journals; want 2, 2", blobs, journals)
	}

	// Every key round-trips byte-identical.
	for _, prefix := range []string{"journal/", "blobs/"} {
		objs, err := src.List(ctx, prefix)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			want := read(t, src, o.Key)
			got := read(t, dst, o.Key)
			if want != got {
				t.Errorf("%s: imported %q, want %q", o.Key, got, want)
			}
		}
	}
}

func TestImportRejectsCorruptBlob(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	// Content that does not hash to its key.
	writeTarFile(tw, blobKey("original"), []byte("tampered"))
	writeTarFile(tw, "journal/dev-1.jsonl", []byte("{}\n"))
	tw.Close()
	gz.Close()

	dst := openFileBackend(t)
	if _, _, _, err := importStore(context.Background(), dst, openTar(t, buf.Bytes()), nil, false); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("err = %v, want corrupt-archive error", err)
	}
}

func TestImportRejectsForeignEntries(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	writeTarFile(tw, "../../etc/passwd", []byte("nope"))
	tw.Close()
	gz.Close()

	dst := openFileBackend(t)
	if _, _, _, err := importStore(context.Background(), dst, openTar(t, buf.Bytes()), nil, false); err == nil || !strings.Contains(err.Error(), "unexpected entry") {
		t.Fatalf("err = %v, want unexpected-entry error", err)
	}
}

func TestImportRequiresJournals(t *testing.T) {
	content := "just a blob"
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	writeTarFile(tw, blobKey(content), []byte(content))
	tw.Close()
	gz.Close()

	dst := openFileBackend(t)
	if _, _, _, err := importStore(context.Background(), dst, openTar(t, buf.Bytes()), nil, false); err == nil || !strings.Contains(err.Error(), "no journals") {
		t.Fatalf("err = %v, want no-journals error", err)
	}
}

func openTar(t *testing.T, b []byte) *tar.Reader {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return tar.NewReader(gz)
}

func read(t *testing.T, be remote.Backend, key string) string {
	t.Helper()
	rc, err := be.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

type mockMigrateOpSyncer struct {
	remote.Backend
	pullOps []journal.Op
	pushed  map[string][]journal.Op
	pushErr   error
	rejectDev string
}

func (m *mockMigrateOpSyncer) PullOps(ctx context.Context, afterSeq int64, limit int) (remote.PullOpsPage, error) {
	if int(afterSeq) >= len(m.pullOps) {
		return remote.PullOpsPage{NextSeq: afterSeq}, nil
	}
	end := int(afterSeq) + 1 // paginate 1 op per page to exercise PullOps pagination in exportStore
	if end > len(m.pullOps) {
		end = len(m.pullOps)
	}
	return remote.PullOpsPage{
		Ops:     m.pullOps[afterSeq:end],
		NextSeq: int64(end),
		HasMore: end < len(m.pullOps),
	}, nil
}

func (m *mockMigrateOpSyncer) PushOps(ctx context.Context, device string, ops []journal.Op) (remote.PushOpsResult, error) {
	if m.pushErr != nil && (m.rejectDev == "" || device == m.rejectDev) {
		return remote.PushOpsResult{}, m.pushErr
	}
	if m.pushed == nil {
		m.pushed = map[string][]journal.Op{}
	}
	m.pushed[device] = append(m.pushed[device], ops...)
	return remote.PushOpsResult{Committed: len(ops), Seq: int64(len(m.pushed[device]))}, nil
}

func TestExportImportOpSyncerAndValidationErrors(t *testing.T) {
	ctx := context.Background()
	rawA, rawB := "alpha content", "beta content"
	sumA, sumB := sha256.Sum256([]byte(rawA)), sha256.Sum256([]byte(rawB))
	shaA, shaB := hex.EncodeToString(sumA[:]), hex.EncodeToString(sumB[:])
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	srcFile := openFileBackend(t)
	put(t, srcFile, "blobs/"+shaA, rawA)
	put(t, srcFile, "blobs/"+shaB, rawB)
	src := &mockMigrateOpSyncer{
		Backend: srcFile,
		pullOps: []journal.Op{
			{Seq: 1, Lamport: 1, Time: t0, Device: "dev-1", Kind: journal.KindPut, Path: "a.md", Blob: shaA, Size: int64(len(rawA))},
			{Seq: 1, Lamport: 2, Time: t0.Add(time.Second), Device: "dev-2", Kind: journal.KindPut, Path: "b.md", Blob: shaB, Size: int64(len(rawB))},
		},
	}

	var buf bytes.Buffer
	blobs, journals, _, err := exportStore(ctx, src, &buf, exportManifest{Project: "wiki", ExportedAt: t0})
	if err != nil {
		t.Fatalf("exportStore OpSyncer: %v", err)
	}
	if blobs != 2 || journals != 2 {
		t.Fatalf("exportStore counted blobs=%d journals=%d, want 2, 2", blobs, journals)
	}

	tr := openTar(t, buf.Bytes())
	_, first, err := readManifest(tr)
	if err != nil {
		t.Fatal(err)
	}
	dst := &mockMigrateOpSyncer{Backend: openFileBackend(t)}
	impBlobs, impJournals, _, err := importStore(ctx, dst, tr, first, false)
	if err != nil {
		t.Fatalf("importStore OpSyncer: %v", err)
	}
	if impBlobs != 2 || impJournals != 2 {
		t.Fatalf("importStore counted blobs=%d journals=%d, want 2, 2", impBlobs, impJournals)
	}
	if len(dst.pushed["dev-1"]) != 1 || len(dst.pushed["dev-2"]) != 1 {
		t.Fatalf("unexpected pushed journals: %+v", dst.pushed)
	}

	// (b) Unsupported device id must fail loudly instead of silently dropping ops.
	badDevSrc := &mockMigrateOpSyncer{
		Backend: openFileBackend(t),
		pullOps: []journal.Op{{Seq: 1, Lamport: 1, Time: t0, Device: "../bad", Kind: journal.KindPut, Path: "a.md"}},
	}
	var badBuf bytes.Buffer
	if _, _, _, err := exportStore(ctx, badDevSrc, &badBuf, exportManifest{Project: "wiki", ExportedAt: t0}); err == nil || !strings.Contains(err.Error(), "unsupported device id") {
		t.Fatalf("expected unsupported device id error, got %v", err)
	}

	// (c) Seq <= 0 must be rejected explicitly by importStore on OpSyncer backends.
	var seqZeroBuf bytes.Buffer
	gz0 := gzip.NewWriter(&seqZeroBuf)
	tw0 := tar.NewWriter(gz0)
	writeTarFile(tw0, "journal/dev-1.jsonl", []byte(`{"seq":0,"lamport":1,"kind":"put","path":"a.md"}`+"\n"))
	_ = tw0.Close()
	_ = gz0.Close()
	if _, _, _, err := importStore(ctx, &mockMigrateOpSyncer{Backend: openFileBackend(t)}, openTar(t, seqZeroBuf.Bytes()), nil, true); err == nil || !strings.Contains(err.Error(), "invalid seq 0") {
		t.Fatalf("expected invalid seq 0 error, got %v", err)
	}

	// (d) Single hub Device.ID collision remaps consistently to a collision-free id.
	remapDst := &mockMigrateOpSyncer{
		Backend:   openFileBackend(t),
		rejectDev: "dev-1",
		pushErr:   fmt.Errorf("%w: server: 403 Forbidden: the hub's own journal is written only by the hub", remote.ErrForbidden),
	}
	trRemap := openTar(t, buf.Bytes())
	_, firstRemap, _ := readManifest(trRemap)
	if _, jcnt, _, err := importStore(ctx, remapDst, trRemap, firstRemap, false); err != nil {
		t.Fatalf("importStore remap failed: %v", err)
	} else if jcnt != 2 {
		t.Fatalf("importStore remap counted %d journals, want 2", jcnt)
	}
	if len(remapDst.pushed["dev-1"]) != 0 {
		t.Fatalf("colliding device dev-1 should have been remapped, got %+v", remapDst.pushed["dev-1"])
	}
	var remappedKey string
	for dev, ops := range remapDst.pushed {
		if dev != "dev-2" {
			remappedKey = dev
			if !strings.HasPrefix(dev, "import-dev-1-") || len(ops) != 1 || ops[0].Device != dev {
				t.Fatalf("unexpected remapped journal %q: %+v", dev, ops)
			}
		}
	}
	if remappedKey == "" {
		t.Fatalf("expected remapped device entry in %+v", remapDst.pushed)
	}

	// (e) Persistent hub Device.ID collision still surfaces clear diagnostic error.
	collDst := &mockMigrateOpSyncer{
		Backend: openFileBackend(t),
		pushErr: fmt.Errorf("%w: server: 403 Forbidden: the hub's own journal is written only by the hub", remote.ErrForbidden),
	}
	trColl := openTar(t, buf.Bytes())
	_, firstColl, _ := readManifest(trColl)
	if _, _, _, err := importStore(ctx, collDst, trColl, firstColl, false); err == nil || !strings.Contains(err.Error(), "collides with the target hub's own Device.ID") || !errors.Is(err, remote.ErrForbidden) {
		t.Fatalf("expected hub Device.ID collision error, got %v", err)
	}
}

type mockScopeMigrateOpSyncer struct {
	remote.Backend
	pullFn func(ctx context.Context, afterSeq int64, limit int) (remote.PullOpsPage, error)
}

func (m *mockScopeMigrateOpSyncer) PullOps(ctx context.Context, afterSeq int64, limit int) (remote.PullOpsPage, error) {
	return m.pullFn(ctx, afterSeq, limit)
}

func (m *mockScopeMigrateOpSyncer) PushOps(ctx context.Context, device string, ops []journal.Op) (remote.PushOpsResult, error) {
	return remote.PushOpsResult{}, nil
}

func TestExportStoreScopeChangeRestartAndBudget(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	t.Run("restarts-from-zero-on-scope-change-mid-export", func(t *testing.T) {
		raw := "clean export blob"
		sum := sha256.Sum256([]byte(raw))
		sha := hex.EncodeToString(sum[:])

		base := openFileBackend(t)
		put(t, base, "blobs/"+sha, raw)

		opOld := journal.Op{Seq: 1, Lamport: 1, Time: t0, Device: "dev-old-scope", Kind: journal.KindPut, Path: "old.md", Blob: sha, Size: int64(len(raw))}
		opNew1 := journal.Op{Seq: 1, Lamport: 1, Time: t0, Device: "dev-new", Kind: journal.KindPut, Path: "a.md", Blob: sha, Size: int64(len(raw))}
		opNew2 := journal.Op{Seq: 2, Lamport: 2, Time: t0.Add(time.Second), Device: "dev-new", Kind: journal.KindPut, Path: "b.md", Blob: sha, Size: int64(len(raw))}

		calls := 0
		src := &mockScopeMigrateOpSyncer{
			Backend: base,
			pullFn: func(ctx context.Context, afterSeq int64, limit int) (remote.PullOpsPage, error) {
				calls++
				switch calls {
				case 1:
					if afterSeq != 0 {
						t.Fatalf("call 1 afterSeq = %d, want 0", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{opOld}, NextSeq: 1, HasMore: true, ScopeTag: "s1"}, nil
				case 2:
					if afterSeq != 1 {
						t.Fatalf("call 2 afterSeq = %d, want 1", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{opNew2}, NextSeq: 2, HasMore: false, ScopeTag: "s2"}, nil
				case 3:
					if afterSeq != 0 {
						t.Fatalf("call 3 afterSeq = %d, want 0 after restart", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{opNew1}, NextSeq: 1, HasMore: true, ScopeTag: "s2"}, nil
				case 4:
					if afterSeq != 1 {
						t.Fatalf("call 4 afterSeq = %d, want 1", afterSeq)
					}
					return remote.PullOpsPage{Ops: []journal.Op{opNew2}, NextSeq: 2, HasMore: false, ScopeTag: "s2"}, nil
				default:
					t.Fatalf("unexpected call #%d", calls)
					return remote.PullOpsPage{}, nil
				}
			},
		}

		var buf bytes.Buffer
		blobs, journals, _, err := exportStore(ctx, src, &buf, exportManifest{Project: "wiki", ExportedAt: t0})
		if err != nil {
			t.Fatalf("exportStore failed: %v", err)
		}
		if blobs != 1 || journals != 1 {
			t.Fatalf("exportStore counted blobs=%d journals=%d, want 1, 1", blobs, journals)
		}

		tr := openTar(t, buf.Bytes())
		entries := map[string]string{}
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			data, _ := io.ReadAll(tr)
			entries[h.Name] = string(data)
		}
		if _, leaked := entries["journal/dev-old-scope.jsonl"]; leaked {
			t.Fatalf("stale journal/dev-old-scope.jsonl leaked into export archive")
		}
		got := entries["journal/dev-new.jsonl"]
		if !strings.Contains(got, `"path":"a.md"`) || !strings.Contains(got, `"path":"b.md"`) {
			t.Fatalf("journal/dev-new.jsonl missing restarted ops: %q", got)
		}
	})

	t.Run("aborts-when-scope-changes-repeatedly", func(t *testing.T) {
		n := 0
		src := &mockScopeMigrateOpSyncer{
			Backend: openFileBackend(t),
			pullFn: func(ctx context.Context, afterSeq int64, limit int) (remote.PullOpsPage, error) {
				n++
				return remote.PullOpsPage{NextSeq: afterSeq + 1, HasMore: true, ScopeTag: fmt.Sprintf("tag-%d", n)}, nil
			},
		}
		var buf bytes.Buffer
		if _, _, _, err := exportStore(ctx, src, &buf, exportManifest{Project: "wiki", ExportedAt: t0}); err == nil || !strings.Contains(err.Error(), "permission scope changed") {
			t.Fatalf("expected repeated scope change export error, got %v", err)
		}
	})
}

func TestExportImportLegacyHubFallbackHTTP(t *testing.T) {
	ctx := context.Background()
	t.Setenv("BDRIVE_HOME", t.TempDir())

	stores := map[string]remote.Backend{
		"p-11111111": openFileBackend(t),
		"p-22222222": openFileBackend(t),
	}
	rawA, rawB := "legacy alpha", "legacy beta"
	put(t, stores["p-11111111"], blobKey(rawA), rawA)
	put(t, stores["p-11111111"], blobKey(rawB), rawB)
	put(t, stores["p-11111111"], "journal/dev-1.jsonl", `{"seq":1,"lamport":1,"kind":"put","path":"a.md","blob":"`+strings.TrimPrefix(blobKey(rawA), "blobs/")+`"}`+"\n")
	put(t, stores["p-11111111"], "journal/dev-2.jsonl", `{"seq":1,"lamport":2,"kind":"put","path":"b.md","blob":"`+strings.TrimPrefix(blobKey(rawB), "blobs/")+`"}`+"\n")

	mux := http.NewServeMux()
	mux.HandleFunc("/api/p/{project}/store/list", func(w http.ResponseWriter, r *http.Request) {
		be := stores[r.PathValue("project")]
		objs, err := be.List(r.Context(), r.URL.Query().Get("prefix"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"objects": objs})
	})
	mux.HandleFunc("/api/p/{project}/store/sign", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"mode": "server"})
	})
	mux.HandleFunc("/api/p/{project}/store/object", func(w http.ResponseWriter, r *http.Request) {
		be := stores[r.PathValue("project")]
		key := r.URL.Query().Get("key")
		switch r.Method {
		case http.MethodGet:
			rc, err := be.Get(r.Context(), key)
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			defer rc.Close()
			_, _ = io.Copy(w, rc)
		case http.MethodPut:
			b, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := be.Put(r.Context(), key, bytes.NewReader(b), int64(len(b))); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.Error(w, "method", http.StatusMethodNotAllowed)
		}
	})
	// Old hub returns 404 (without X-Bdrive-Sync) on /sync/pull and /sync/push.
	ts := httptest.NewServer(mux)
	defer ts.Close()

	srcBe, err := remote.Open(ctx, ts.URL+"/p/p-11111111")
	if err != nil {
		t.Fatal(err)
	}
	defer srcBe.Close()
	dstBe, err := remote.Open(ctx, ts.URL+"/p/p-22222222")
	if err != nil {
		t.Fatal(err)
	}
	defer dstBe.Close()

	if err := ensureEmptyTargetProject(ctx, srcBe, "p-11111111", "p-11111111", ts.URL); err == nil || !strings.Contains(err.Error(), "already has content") {
		t.Fatalf("expected non-empty fallback error on legacy hub, got %v", err)
	}
	if err := ensureEmptyTargetProject(ctx, dstBe, "p-22222222", "p-22222222", ts.URL); err != nil {
		t.Fatalf("expected empty fallback nil on legacy hub, got %v", err)
	}

	var buf bytes.Buffer
	blobs, journals, _, err := exportStore(ctx, srcBe, &buf, exportManifest{Project: "legacy", ExportedAt: time.Now().UTC()})
	if err != nil {
		t.Fatalf("exportStore legacy fallback: %v", err)
	}
	if blobs != 2 || journals != 2 {
		t.Fatalf("exportStore legacy counted blobs=%d journals=%d, want 2, 2", blobs, journals)
	}

	tr := openTar(t, buf.Bytes())
	_, first, err := readManifest(tr)
	if err != nil {
		t.Fatal(err)
	}
	impBlobs, impJournals, _, err := importStore(ctx, dstBe, tr, first, false)
	if err != nil {
		t.Fatalf("importStore legacy fallback: %v", err)
	}
	if impBlobs != 2 || impJournals != 2 {
		t.Fatalf("importStore legacy counted blobs=%d journals=%d, want 2, 2", impBlobs, impJournals)
	}
	for _, k := range []string{blobKey(rawA), blobKey(rawB), "journal/dev-1.jsonl", "journal/dev-2.jsonl"} {
		if want, got := read(t, stores["p-11111111"], k), read(t, stores["p-22222222"], k); want != got {
			t.Fatalf("%s mismatch on legacy hub round-trip:\ngot:  %q\nwant: %q", k, got, want)
		}
	}
}

func TestExportImportSameHubRoundTripWithWebOps(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir()
	be, err := remote.Open(ctx, "file://"+filepath.Join(state, "storage"))
	if err != nil {
		t.Fatal(err)
	}
	projects, err := webapp.OpenProjectDB(filepath.Join(state, "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := webapp.OpenBuiltinAuth(filepath.Join(state, "auth.json"), true, nil)
	if err != nil {
		t.Fatal(err)
	}
	orgs, err := webapp.OpenOrgDB(filepath.Join(state, "orgs.json"))
	if err != nil {
		t.Fatal(err)
	}
	devices, err := webapp.OpenDeviceRegistry(filepath.Join(state, "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &webapp.Server{
		Root: be, Projects: projects, Auth: auth, Devices: devices,
		Dir:    webapp.LocalDirectory{OrgDB: orgs},
		Device: webapp.Identity{ID: "hubdev", Name: "hub", Author: "hub@test"},
		Upload: webapp.UploadConfig{Enabled: true},
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close(context.Background())
		_ = srv.CloseOps()
	})

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, Timeout: 10 * time.Second}
	resp, err := browser.PostForm(ts.URL+"/auth/signup", url.Values{
		"email": {sec8Email}, "name": {"Owner"}, "password": {sec8Pass},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := orgs.Create("default", sec8Email); err != nil {
		t.Fatal(err)
	}
	var start struct{ Code string }
	sec8JSON(t, browser, "POST", ts.URL+"/api/auth/device/start",
		map[string]string{"device": "sec8-device", "os": "test"}, &start, "")
	if r2, err := browser.PostForm(ts.URL+"/auth/device/"+start.Code, nil); err != nil {
		t.Fatal(err)
	} else {
		r2.Body.Close()
	}
	var poll struct{ Token string }
	sec8JSON(t, browser, "POST", ts.URL+"/api/auth/device/poll",
		map[string]string{"code": start.Code, "device": "sec8-device"}, &poll, "")
	t.Setenv("BDRIVE_HOME", t.TempDir())
	s, err := config.LoadSettings()
	if err != nil {
		t.Fatal(err)
	}
	s.Server, s.Token, s.Email, s.Name = ts.URL, poll.Token, sec8Email, "Owner"
	if err := config.SaveSettings(s); err != nil {
		t.Fatal(err)
	}

	// 1. Create source project and write one file via web UI (stamped with hub Device.ID)
	//    and one file via registered CLI device.
	var r1 struct {
		Project struct{ ID, Name string } `json:"project"`
	}
	sec8JSON(t, browser, "POST", ts.URL+"/api/projects", map[string]string{"name": "src-proj"}, &r1, "")
	p1 := r1.Project

	reqPut, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/p/"+p1.ID+"/upload/content?path=web.md", strings.NewReader("edited on web"))
	respPut, err := browser.Do(reqPut)
	if err != nil {
		t.Fatal(err)
	}
	respPut.Body.Close()
	if respPut.StatusCode != http.StatusOK {
		t.Fatalf("web edit PUT status = %d, want 200", respPut.StatusCode)
	}

	srcBe, err := remote.Open(ctx, ts.URL+"/p/"+p1.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer srcBe.Close()
	cliBody := "written by cli"
	cliSum := sha256.Sum256([]byte(cliBody))
	cliSha := hex.EncodeToString(cliSum[:])
	if err := srcBe.Put(ctx, "blobs/"+cliSha, strings.NewReader(cliBody), int64(len(cliBody))); err != nil {
		t.Fatal(err)
	}
	cliOp := journal.Op{
		Seq: 1, Lamport: 10, Time: time.Now().UTC(), Device: "sec8-device",
		User: sec8Email, UserName: "Owner", Kind: journal.KindPut,
		Path: "cli.md", Blob: cliSha, Size: int64(len(cliBody)),
	}
	if _, err := srcBe.(remote.OpSyncer).PushOps(ctx, "sec8-device", []journal.Op{cliOp}); err != nil {
		t.Fatalf("push cli op: %v", err)
	}

	// 2. Export source project from real server.
	var archive bytes.Buffer
	blobs, journals, _, err := exportStore(ctx, srcBe, &archive, exportManifest{Project: p1.Name, ExportedAt: time.Now().UTC()})
	if err != nil {
		t.Fatalf("exportStore from real hub: %v", err)
	}
	if blobs != 2 || journals != 2 {
		t.Fatalf("exportStore counted blobs=%d journals=%d, want 2, 2", blobs, journals)
	}

	// 3. Create destination project on the SAME hub and import archive.
	var r2 struct {
		Project struct{ ID, Name string } `json:"project"`
	}
	sec8JSON(t, browser, "POST", ts.URL+"/api/projects", map[string]string{"name": "dst-proj"}, &r2, "")
	p2 := r2.Project
	dstBe, err := remote.Open(ctx, ts.URL+"/p/"+p2.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer dstBe.Close()
	if err := ensureEmptyTargetProject(ctx, dstBe, p2.Name, p2.ID, ts.URL); err != nil {
		t.Fatalf("ensureEmptyTargetProject dst: %v", err)
	}
	tr := openTar(t, archive.Bytes())
	_, first, err := readManifest(tr)
	if err != nil {
		t.Fatal(err)
	}
	impBlobs, impJournals, _, err := importStore(ctx, dstBe, tr, first, false)
	if err != nil {
		t.Fatalf("importStore onto same hub: %v", err)
	}
	if impBlobs != 2 || impJournals != 2 {
		t.Fatalf("importStore counted blobs=%d journals=%d, want 2, 2", impBlobs, impJournals)
	}

	// 4. Verify both files, history attribution + hub device name, and post-import web edit on p2.
	for path, want := range map[string]string{"web.md": "edited on web", "cli.md": cliBody} {
		resp, err := browser.Get(ts.URL + "/api/p/" + p2.ID + "/file?path=" + path)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(got) != want {
			t.Fatalf("imported %s = (%d, %q), want (200, %q)", path, resp.StatusCode, string(got), want)
		}
	}
	var hist struct {
		Entries []struct {
			User   string `json:"user"`
			Device struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"device"`
		} `json:"entries"`
	}
	sec8JSON(t, browser, "GET", ts.URL+"/api/p/"+p2.ID+"/history?path=web.md", nil, &hist, "")
	if len(hist.Entries) != 1 || hist.Entries[0].User != sec8Email ||
		!strings.HasPrefix(hist.Entries[0].Device.ID, "import-hubdev-") || hist.Entries[0].Device.Name == "" {
		t.Fatalf("unexpected imported web history: %+v", hist.Entries)
	}

	reqAfter, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/p/"+p2.ID+"/upload/content?path=after.md", strings.NewReader("new hub edit"))
	respAfter, err := browser.Do(reqAfter)
	if err != nil {
		t.Fatal(err)
	}
	respAfter.Body.Close()
	if respAfter.StatusCode != http.StatusOK {
		t.Fatalf("post-import web edit status = %d, want 200", respAfter.StatusCode)
	}
	_ = os.ErrNotExist
}
