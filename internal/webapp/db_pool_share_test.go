package webapp

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

func TestPoolShare_NoNestedRowsDeadlock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Share one single-connection SQLite *sql.DB as both writer and reader
	// (MaxOpenConns=1). Any nested s.r/s.w query executed while *sql.Rows
	// remains unclosed will deterministically deadlock until ctx expires.
	dsn := SQLiteDSN(filepath.Join(t.TempDir(), "shared.db"))
	shared, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer shared.Close()
	shared.SetMaxOpenConns(1)
	shared.SetMaxIdleConns(1)

	bfCtx, bfCancel := context.WithCancel(context.Background())
	defer bfCancel()
	ops := &OpStore{w: shared, r: shared, d: dialectSQLite, ownsDB: false, bfBaseCtx: bfCtx, bfCancel: bfCancel}
	if err := ops.migrate(); err != nil {
		t.Fatalf("migrate opstore: %v", err)
	}

	const proj = "proj-single-conn"
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:     proj,
		StampDevice: Identity{ID: "dev1", Name: "Dev", Author: "a@x.io"},
		Ops: []journal.Op{{
			Kind: journal.KindPut,
			Path: "docs/note.md",
			Blob: testSHA("hello"),
			Size: 5,
			Mode: 0o644,
		}},
	}); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}

	be, err := remote.Open(ctx, "file://"+t.TempDir())
	if err != nil {
		t.Fatalf("remote.Open: %v", err)
	}
	n, err := ops.ArchiveBatch(ctx, proj, be, 100)
	if err != nil || n != 1 {
		t.Fatalf("ArchiveBatch(MaxOpenConns=1) = (%d, %v), want (1, nil)", n, err)
	}

	paths, err := ops.ListLivePathsPrefix(ctx, proj, "docs/", pathFilter{})
	if err != nil || len(paths) != 1 || paths[0] != "docs/note.md" {
		t.Fatalf("ListLivePathsPrefix(MaxOpenConns=1) = (%v, %v)", paths, err)
	}

	times, err := ops.ListLivePathTimesPrefix(ctx, proj, "docs/", pathFilter{})
	if err != nil || len(times) != 1 || times[0].Path != "docs/note.md" {
		t.Fatalf("ListLivePathTimesPrefix(MaxOpenConns=1) = (%+v, %v)", times, err)
	}

	// Also exercise concurrent invocations against a tight 2-connection pool.
	shared.SetMaxOpenConns(2)
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 4; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, err := ops.ListLivePathsPrefix(ctx, proj, "", pathFilter{})
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := ops.ListLivePathTimesPrefix(ctx, proj, "", pathFilter{})
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := ops.ArchiveBatch(ctx, proj, be, 100)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent MaxOpenConns=2 call failed: %v", err)
		}
	}
}

func TestPoolShare_DataIndexQuerySemAndLifecycle(t *testing.T) {
	ctx := context.Background()
	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatalf("OpenDataIndex: %v", err)
	}
	defer x.Close()

	if cap(x.querySem) != dataQueryConns {
		t.Fatalf("querySem cap = %d, want %d", cap(x.querySem), dataQueryConns)
	}
	if !x.ownsDB {
		t.Fatal("OpenDataIndex must own its pools")
	}

	// Hold all dataQueryConns slots and verify the next caller blocks on querySem.
	held := make([]func(), 0, dataQueryConns)
	for i := 0; i < dataQueryConns; i++ {
		tx, release, err := x.beginReadTx(ctx)
		if err != nil {
			t.Fatalf("beginReadTx[%d]: %v", i, err)
		}
		_ = tx.Rollback()
		// Deliberately keep semaphore slot held until end of loop.
		held = append(held, release)
	}

	tightCtx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	defer cancel()
	if _, _, err := x.beginReadTx(tightCtx); err == nil {
		t.Fatal("expected 5th concurrent beginReadTx to block on querySem")
	}

	// Release twice to verify sync.Once idempotency does not over-release.
	held[0]()
	held[0]()
	for i := 1; i < len(held); i++ {
		defer held[i]()
	}

	tx5, rel5, err := x.beginReadTx(ctx)
	if err != nil {
		t.Fatalf("beginReadTx after release: %v", err)
	}
	_ = tx5.Rollback()
	rel5()
}

func TestPoolShare_WithDBOwnershipGuards(t *testing.T) {
	// SQLite must be rejected by WithDB constructors because SQLite needs separate
	// WAL writer(1) and query_only reader pools.
	db, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "db.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer db.Close()

	if _, err := OpenOpStoreWithDB(nil, "pgx"); err == nil {
		t.Fatal("OpenOpStoreWithDB(nil) succeeded")
	}
	if _, err := OpenDataIndexWithDB(nil, "pgx"); err == nil {
		t.Fatal("OpenDataIndexWithDB(nil) succeeded")
	}
	if _, err := OpenOpStoreWithDB(db, "sqlite"); err == nil {
		t.Fatal("OpenOpStoreWithDB(sqlite) succeeded")
	}
	if _, err := OpenDataIndexWithDB(db, "sqlite"); err == nil {
		t.Fatal("OpenDataIndexWithDB(sqlite) succeeded")
	}

	// A shared (ownsDB=false) store must leave the caller's pool open and untouched
	// across SetMaxConns and Close — and SQLite OpStore/DataIndex keep default caps.
	db.SetMaxOpenConns(7)
	ops := &OpStore{w: db, r: db, d: dialectPostgres, ownsDB: false}
	ops.SetMaxConns(2, 2)
	if err := ops.Close(); err != nil {
		t.Fatalf("non-owning OpStore.Close: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("non-owning OpStore.Close closed caller DB: %v", err)
	}

	dx := &DataIndex{w: db, r: db, d: dialectPostgres, ownsDB: false, querySem: make(chan struct{}, dataQueryConns)}
	dx.SetMaxConns(1, 1)
	if err := dx.Close(); err != nil {
		t.Fatalf("non-owning DataIndex.Close: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("non-owning DataIndex.Close closed caller DB: %v", err)
	}

	// Failing migrate on a non-owning DB must NOT close the shared DB either.
	closedDB, err := sql.Open("sqlite", SQLiteDSN(filepath.Join(t.TempDir(), "closed.sqlite")))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	_ = closedDB.Close()
	if _, err := OpenOpStoreWithDB(closedDB, "pgx"); err == nil {
		t.Fatal("expected error from OpenOpStoreWithDB on closed db")
	}
	if _, err := OpenDataIndexWithDB(closedDB, "pgx"); err == nil {
		t.Fatal("expected error from OpenDataIndexWithDB on closed db")
	}

	// Verify MetaStore constant matches budget isolation invariant.
	if pgMaxOpenConns != 4 {
		t.Fatalf("pgMaxOpenConns = %d, want 4", pgMaxOpenConns)
	}
}

func TestPoolShare_SharedPostgresDataDB(t *testing.T) {
	if _, err := OpenSharedPostgresDataDB(""); err == nil {
		t.Fatal("expected error on empty DSN")
	}
	dsn := strings.TrimSpace(os.Getenv("BDRIVE_TEST_POSTGRES"))
	if dsn == "" {
		t.Skip("BDRIVE_TEST_POSTGRES not set")
	}

	sharedDB, err := OpenSharedPostgresDataDB(dsn)
	if err != nil {
		t.Fatalf("OpenSharedPostgresDataDB: %v", err)
	}
	defer sharedDB.Close()
	if got := sharedDB.Stats().MaxOpenConnections; got != 8 {
		t.Fatalf("shared Postgres MaxOpenConnections = %d, want 8", got)
	}

	dx, err := OpenDataIndexWithDB(sharedDB, "pgx")
	if err != nil {
		t.Fatalf("OpenDataIndexWithDB(pgx): %v", err)
	}
	dx.SetMaxConns(1, 1)
	if got := sharedDB.Stats().MaxOpenConnections; got != 8 {
		t.Fatalf("dx.SetMaxConns mutated shared pool to %d, want 8", got)
	}

	ops, err := OpenOpStoreWithDB(sharedDB, "pgx")
	if err != nil {
		t.Fatalf("OpenOpStoreWithDB(pgx): %v", err)
	}
	ops.SetMaxConns(1, 1)
	if got := sharedDB.Stats().MaxOpenConnections; got != 8 {
		t.Fatalf("ops.SetMaxConns mutated shared pool to %d, want 8", got)
	}

	if err := dx.Close(); err != nil {
		t.Fatalf("dx.Close: %v", err)
	}
	if err := ops.Close(); err != nil {
		t.Fatalf("ops.Close: %v", err)
	}
	if err := sharedDB.Ping(); err != nil {
		t.Fatalf("closing non-owning stores closed shared PG DB: %v", err)
	}
}
