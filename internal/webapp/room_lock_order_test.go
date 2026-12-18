package webapp

import (
	"context"
	"os"
	"testing"
	"time"
)

// Pause publication on the row a concurrent room claim holds. The claimant
// must still be able to advance the room head before releasing the file.
func TestRoomStateSQLPublicationLockOrder(t *testing.T) {
	dsn := os.Getenv("BDRIVE_TEST_POSTGRES")
	if dsn == "" {
		t.Skip("PostgreSQL row locks")
	}
	ops, err := OpenOpStore("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	project, path := uniqueProject("order"), "a.md"
	publish := func(id string) error {
		sha := testSHA(id)
		return roomStatePut(ctx, ops, project, path, sha, &roomPublication{project: project, path: path, sha: sha, digest: id})
	}
	stagePending(t, ops, project, "first", liveStage)
	stagePending(t, ops, project, "second", liveStage)
	if err := publish("first"); err != nil {
		t.Fatal(err)
	}
	tx, err := ops.w.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var pid int
	if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid() FROM project_files WHERE project=$1 AND path=$2 FOR UPDATE`, project, path).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- publish("second") }()
	for {
		var waiting bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE NOT granted AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("writer finished while file locked: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM ydoc_heads WHERE project=$1 AND path=$2 FOR UPDATE NOWAIT`, project, path); err != nil {
		t.Fatalf("writer locked the head before the file: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_, digest, err := ops.roomHeadDigest(ctx, project, path)
	if err != nil || digest != "second" {
		t.Fatalf("head = %q, %v", digest, err)
	}
}
