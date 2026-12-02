package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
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
	pushErr error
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
	if m.pushErr != nil {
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

	// (d) Target hub Device.ID collision must surface clear diagnostic error.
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
