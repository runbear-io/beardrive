package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestReadSpool(t *testing.T) {
	s := openTestStore(t)

	// Nothing queued: no batch, no error.
	if evs, err := s.PendingReads(); err != nil || len(evs) != 0 {
		t.Fatalf("empty spool = %v, %v", evs, err)
	}

	// Repeat reads of one path dedupe to its latest event.
	for i := 0; i < 3; i++ {
		if err := s.LogRead("wiki/a.md", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.LogRead("b.md", ""); err != nil {
		t.Fatal(err)
	}
	evs, err := s.PendingReads()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Path != "wiki/a.md" || evs[1].Path != "b.md" {
		t.Fatalf("batch = %+v, want deduped a.md + b.md", evs)
	}
	if evs[0].Time.IsZero() {
		t.Fatal("events must carry their read time")
	}

	// The batch survives until cleared — a failed report just retries — and
	// reads logged meanwhile land in draining=0 behind it.
	if err := s.LogRead("c.md", ""); err != nil {
		t.Fatal(err)
	}
	again, err := s.PendingReads()
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 2 || again[0].Path != "wiki/a.md" {
		t.Fatalf("retry batch = %+v, want the same uncleared batch", again)
	}
	if err := s.ClearPendingReads(); err != nil {
		t.Fatal(err)
	}
	next, err := s.PendingReads()
	if err != nil {
		t.Fatal(err)
	}
	if len(next) != 1 || next[0].Path != "c.md" {
		t.Fatalf("post-clear batch = %+v, want just c.md", next)
	}
	s.ClearPendingReads()
	if evs, _ := s.PendingReads(); len(evs) != 0 {
		t.Fatalf("drained spool still returned %+v", evs)
	}
}

func TestReadSpoolSurvivesCorruptLines(t *testing.T) {
	volDir := filepath.Join(t.TempDir(), "volume")
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := "{\"path\":\"good.md\",\"time\":\"2026-12-01T00:00:00Z\"}\n" +
		"{\"path\": \"torn\n" +
		"{\"path\":\"also-good.md\",\"time\":\"2026-12-01T00:00:01Z\"}\n"
	if err := os.WriteFile(filepath.Join(volDir, "reads.jsonl"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	evs, err := s.PendingReads()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Path != "good.md" || evs[1].Path != "also-good.md" {
		t.Fatalf("batch = %+v, want good.md and also-good.md", evs)
	}
}

func TestReadSpoolCap(t *testing.T) {
	s := openTestStore(t)
	if err := s.EnsureMigrated(); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO read_spool(path, session, ts_ns, draining) VALUES (?, '', ?, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < readReportMax-10; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("seed/%05d.md", i), int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 50; i++ {
		if err := s.LogRead(fmt.Sprintf("d/%05d.md", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := s.db.r.QueryRow("SELECT COUNT(*) FROM read_spool WHERE draining = 0").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count > readReportMax {
		t.Fatalf("spool grew past its cap: %d rows > %d", count, readReportMax)
	}
	if count != readReportMax {
		t.Fatalf("spool row count = %d, want %d", count, readReportMax)
	}
}

// Two agent sessions on one device between syncs, both reading one path, are
// two reads by two sessions — the spool must not collapse them into one
// event carrying whichever session flushed last, which would credit one
// session's reads to another on the History run card.
func TestReadSpoolDedupesPerSession(t *testing.T) {
	s := openTestStore(t)
	for _, e := range []struct{ path, session string }{
		{"wiki/a.md", "sess-1"},
		{"wiki/a.md", "sess-2"},
		{"wiki/a.md", "sess-1"}, // a repeat within one session still collapses
		{"wiki/b.md", "sess-1"},
		{"wiki/c.md", ""}, // no session (an older client / a platform that reports none)
	} {
		if err := s.LogRead(e.path, e.session); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := s.PendingReads()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range evs {
		got[e.Path+"|"+e.Session] = true
	}
	want := []string{"wiki/a.md|sess-1", "wiki/a.md|sess-2", "wiki/b.md|sess-1", "wiki/c.md|"}
	if len(evs) != len(want) {
		t.Fatalf("batch = %+v, want %d entries", evs, len(want))
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("batch is missing %q: %+v", w, evs)
		}
	}
}
