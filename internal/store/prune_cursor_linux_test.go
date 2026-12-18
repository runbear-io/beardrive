package store

import (
	"fmt"
	"os"
	"testing"
)

// A migration writer retained across the first reader scan can make SQLite
// reread several pages per winner. Measure logical bytes, including cache hits,
// against the size of this test's own database rather than wall-clock time.
func TestPruneCursorFirstPassAfterUpgrade(t *testing.T) {
	readBytes := func() int64 {
		t.Helper()
		data, err := os.ReadFile("/proc/self/io")
		if err != nil {
			t.Skipf("process I/O counters unavailable: %v", err)
		}
		var n int64
		if _, err := fmt.Sscanf(string(data), "rchar: %d", &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	readBytes()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnsureMigrated(); err != nil {
		t.Fatal(err)
	}
	// Populate a deep winner tree directly. Smaller fixtures fit too many
	// upper levels in the pager and pass even when the writer is reused.
	_, err = s.db.w.Exec(`BEGIN;
		WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < 180000)
		INSERT INTO ops(device, seq, lamport, kind, path, blob, is_remote)
			SELECT 'peer', i, i, 'put', printf('team/%055d.md', i), printf('%064x', i), 1 FROM seq;
		INSERT INTO fold_winners(path, kind, blob, lamport, device, seq)
			SELECT path, kind, blob, lamport, device, seq FROM ops;
		INSERT INTO mount_files(mount_id, path, blob) SELECT 'm', path, blob FROM fold_winners;
		INSERT INTO mount_meta(mount_id, has_cache, cache_gen) VALUES ('m', 1, 1);
		INSERT INTO device_heads(device, max_seq, op_count) SELECT 'peer', max(seq), count(*) FROM ops;
		UPDATE fold_meta SET fold_gen = 1, total_ops = (SELECT count(*) FROM ops);
		COMMIT`)
	if err != nil {
		t.Fatal(err)
	}
	downgradeCursorSchema(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.LoadCacheReadOnly("m"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplayFoldReadOnly(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.dbPath())
	if err != nil {
		t.Fatal(err)
	}
	before := readBytes()
	if n, err := s.PruneOldOps("self", 0, 10000, 5000); err != nil || n != 0 {
		t.Fatalf("pruned %d, want no obsolete rows: %v", n, err)
	}
	if got := readBytes() - before; got > 2*info.Size() {
		t.Fatalf("first prune read %d bytes for a %d-byte database", got, info.Size())
	}
}
