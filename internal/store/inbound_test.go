package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestInboundSpool(t *testing.T) {
	s := openTestStore(t)
	defer s.Close()

	// Nothing queued: no batch, no error.
	if evs, err := s.DrainInbound(); err != nil || len(evs) != 0 {
		t.Fatalf("empty spool = %v, %v", evs, err)
	}

	if err := s.LogInbound("wiki/a.md", false); err != nil {
		t.Fatal(err)
	}
	if err := s.LogInbound("b.md", false); err != nil {
		t.Fatal(err)
	}
	// A path written and then removed reports as deleted: latest wins.
	if err := s.LogInbound("b.md", true); err != nil {
		t.Fatal(err)
	}
	evs, err := s.DrainInbound()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Path != "wiki/a.md" || evs[1].Path != "b.md" {
		t.Fatalf("batch = %+v, want wiki/a.md + b.md", evs)
	}
	if evs[0].Deleted || !evs[1].Deleted {
		t.Fatalf("batch = %+v, want b.md marked deleted", evs)
	}
	if evs[0].Time.IsZero() {
		t.Fatal("events must carry their time")
	}

	// The drain clears: a second run with no activity in between reports
	// nothing.
	if again, err := s.DrainInbound(); err != nil || len(again) != 0 {
		t.Fatalf("second drain = %+v, %v, want empty", again, err)
	}
}

func TestInboundSpoolSurvivesCorruptLines(t *testing.T) {
	// Legacy inbound.jsonl with torn lines must migrate valid rows cleanly.
	volDir := filepath.Join(t.TempDir(), "volume")
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := "{\"path\":\"good.md\",\"time\":\"2026-12-01T00:00:00Z\"}\n" +
		"{\"path\": \"torn\n" +
		"{\"path\":\"also-good.md\",\"time\":\"2026-12-01T00:00:01Z\"}\n"
	if err := os.WriteFile(filepath.Join(volDir, "inbound.jsonl"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	evs, err := s.DrainInbound()
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Path != "good.md" || evs[1].Path != "also-good.md" {
		t.Fatalf("batch = %+v, want good.md and also-good.md", evs)
	}
}

func TestInboundSpoolCap(t *testing.T) {
	s := openTestStore(t)
	defer s.Close()
	if err := s.EnsureMigrated(); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO inbound_spool(mount_id, path, deleted, ts_ns, draining) VALUES ('', ?, 0, ?, 0)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < inboundDrainMax-10; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("seed/%05d.md", i), int64(i+1)); err != nil {
			t.Fatal(err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 50; i++ {
		if err := s.LogInbound(fmt.Sprintf("d/%05d.md", i), false); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := s.db.r.QueryRow("SELECT COUNT(*) FROM inbound_spool WHERE draining = 0").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count > inboundDrainMax {
		t.Fatalf("spool grew past its cap: %d rows > %d", count, inboundDrainMax)
	}
	if count != inboundDrainMax {
		t.Fatalf("spool row count = %d, want %d", count, inboundDrainMax)
	}
}

// The database directory is 0700 and volume.db* sidecars are 0600 — never
// readable by other local accounts.
func TestInboundSpoolPermissions(t *testing.T) {
	s := openTestStore(t)
	defer s.Close()
	if err := s.LogInbound("a.md", false); err != nil {
		t.Fatal(err)
	}
	dbDir := filepath.Join(s.Dir(), "db")
	dirInfo, err := os.Stat(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("db dir mode = %04o, want 0700", dirInfo.Mode().Perm())
	}
	entries, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "volume.db") {
			continue
		}
		fi, err := os.Stat(filepath.Join(dbDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", e.Name(), fi.Mode().Perm())
		}
	}
}

// Interrupted draining=1 rows recover cleanly on the next drain.
func TestInboundSpoolUnreadableRecovers(t *testing.T) {
	s := openTestStore(t)
	defer s.Close()
	if err := s.EnsureMigrated(); err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.w.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO inbound_spool(mount_id, path, deleted, ts_ns, draining) VALUES ('', 'stuck.md', 0, 1000, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.LogInbound("a.md", false); err != nil {
		t.Fatal(err)
	}
	evs, err := s.DrainInbound()
	if err != nil || len(evs) != 2 || evs[0].Path != "stuck.md" || evs[1].Path != "a.md" {
		t.Fatalf("drain after prior draining=1 = %+v, %v, want stuck.md + a.md", evs, err)
	}
}

// A daemon appends while a hook drains, outside the volume lock. Every event
// must reach exactly one drain.
func TestInboundDrainLosesNoConcurrentAppend(t *testing.T) {
	s := openTestStore(t)
	defer s.Close()
	const writers, each = 4, 1000
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range each {
				if err := s.LogInboundForMount("m", fmt.Sprintf("w%d/%d.md", w, i), false); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	seen := map[string]bool{}
	drain := func() {
		evs, err := s.DrainInboundForMount("m")
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			seen[e.Path] = true
		}
	}
	for running := true; running; {
		select {
		case <-done:
			running = false
		default:
			drain()
		}
	}
	for len(seen) < writers*each {
		evs, err := s.DrainInboundForMount("m")
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) == 0 {
			break
		}
		for _, e := range evs {
			seen[e.Path] = true
		}
	}
	if len(seen) != writers*each {
		t.Fatalf("drains saw %d of %d appended events", len(seen), writers*each)
	}
}
