//go:build unix

package webapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// A pass that began before a change may not end by reporting the index
// complete: its fold may not hold that change. The pass is held mid-fetch on
// a blob that is a FIFO while a change lands elsewhere (another hub process
// lowering the shared state row), then let go.
func TestDataQuerySQLAPassOlderThanAWriteDoesNotReportComplete(t *testing.T) {
	h, srv, cookies, p, root := permHubAt(t)
	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	srv.Data = x
	d := &dataHub{t: t, h: h, srv: srv, cookies: cookies, p: p}
	d.enable()

	body := []byte(`{"slow":true}`)
	sum := sha256.Sum256(body)
	blob := hex.EncodeToString(sum[:])
	dev := newFakeRemoteAt(t, filepath.Join(root, p.ID))
	fifo := filepath.Join(root, p.ID, "blobs", blob)
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("no FIFOs here: %v", err)
	}
	dev.append("laptop", journal.Op{Kind: journal.KindPut, Path: "slow/a.json", Blob: blob, Size: int64(len(body))})

	st := srv.dataProjectState(p.ID)
	st.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- srv.dataPass(context.Background(), p.ID, st) }()
	// Opening the FIFO to write returns once the pass has opened it to read,
	// so the pass is past its start; another process's change lands while it
	// waits.
	w, err := os.OpenFile(fifo, os.O_WRONLY, 0)
	if err != nil {
		st.mu.Unlock()
		t.Fatal(err)
	}
	if err := x.lower(context.Background(), p.ID); err != nil {
		st.mu.Unlock()
		t.Fatal(err)
	}
	w.Write(body)
	w.Close()
	err = <-done
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if d.query("alice", map[string]any{"pattern": "slow/*.json", "count": true}).Complete {
		t.Fatal("a pass that began before a change reported the index complete")
	}
}

func TestDataApplyAsyncLowersSynchronouslyBeforeReturn(t *testing.T) {
	h, srv, cookies, p, _ := permHubAt(t)
	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	srv.Data = x
	d := &dataHub{t: t, h: h, srv: srv, cookies: cookies, p: p}
	d.enable()

	// Seed a clean complete index via direct upload.
	if rec := d.send("PUT", "/api/p/"+p.ID+"/upload/content?path=items/a.json", `{"v":1}`, "alice", nil, 0); rec.Code != 200 {
		t.Fatalf("seed put: %d %s", rec.Code, rec.Body)
	}
	if !d.query("alice", map[string]any{"pattern": "items/*.json", "count": true}).Complete {
		t.Fatal("seeded index should start complete=true")
	}
	genBefore, epochBefore, exists, err := x.passFence(context.Background(), p.ID)
	if err != nil || !exists {
		t.Fatalf("passFence before: exists=%v err=%v", exists, err)
	}

	// Block the background worker on st.mu so enqueueDataPass cannot do work yet.
	st := srv.dataProjectState(p.ID)
	st.mu.Lock()
	srv.dataApplyAsync(p.ID)

	// Immediately after dataApplyAsync returns, complete must already be 0 and gen bumped,
	// so sibling pods / queries do not see stale complete=true and old-gen finish fails.
	if ans := d.query("alice", map[string]any{"pattern": "items/*.json", "count": true}); ans.Complete {
		st.mu.Unlock()
		t.Fatal("dataApplyAsync left complete=true until background pass ran")
	}
	ok, err := x.finish(context.Background(), p.ID, genBefore, epochBefore, time.Now().UTC())
	if err != nil {
		st.mu.Unlock()
		t.Fatalf("stale finish error: %v", err)
	}
	if ok {
		st.mu.Unlock()
		t.Fatal("stale-generation finish succeeded after dataApplyAsync returned")
	}
	st.mu.Unlock()
	srv.bgWG.Wait()
}
