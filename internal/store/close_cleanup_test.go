package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// Regression test for #426: an unclosed Store whose directory has already been
// removed must not recreate SQLite files when Go's GC runs its cleanup.
func TestStoreCleanupDoesNotRecreateDeletedDB(t *testing.T) {
	volDir := t.TempDir()
	dbDir := filepath.Join(volDir, "db")

	// Seed volume.db and close it cleanly so the next Open takes the reader-only
	// fast path (writer pool has 0 open connections).
	seed, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	func() {
		if _, err := Open(volDir); err != nil {
			t.Fatal(err)
		}
		// Intentionally leaked to exercise runtime.AddCleanup.
	}()

	entries, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(dbDir, e.Name())); err != nil {
			t.Fatal(err)
		}
	}

	// Trigger GC cleanups; none may dial SQLite or recreate volume.db*.
	runtime.GC()
	runtime.GC()
	time.Sleep(50 * time.Millisecond)

	left, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(left) != 0 {
		names := make([]string, 0, len(left))
		for _, e := range left {
			names = append(names, e.Name())
		}
		t.Fatalf("GC cleanup recreated files in deleted db dir: %v", names)
	}
}
