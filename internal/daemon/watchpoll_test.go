package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/syncer"
)

func setLocalWatcherCreatedHook(t *testing.T, hook func(rawWatcher)) {
	t.Helper()
	setLocalWatchCreatedHook(hook)
	t.Cleanup(func() { setLocalWatchCreatedHook(nil) })
}

func setLocalWatchBackendForTest(t *testing.T, backend string) {
	t.Helper()
	localWatchHooksMu.Lock()
	old := localWatchBackendPin
	localWatchBackendPin = backend
	localWatchHooksMu.Unlock()
	t.Cleanup(func() {
		localWatchHooksMu.Lock()
		localWatchBackendPin = old
		localWatchHooksMu.Unlock()
	})
}

/* The poll that ran beside a healthy push channel.

   A hub-connected daemon holds an SSE change stream (remote.httpBackend.Watch)
   that announces every peer write. It ALSO re-listed every peer journal and
   re-asked its scope on a fixed timer, because doRemote gated on elapsed time
   alone and never consulted the stream. The daemon's own comment said so:
   "an accelerator only: every guarantee still rests on the tick."

   In production that cost 17,280 requests a day for one idle device on one
   project — 9.4% of the entire hub's daily traffic, to learn nothing, while a
   working stream sat open next to it saying the same nothing for free.

   These tests pin both halves of the contract: the poll stands down while the
   stream is healthy, and it comes straight back when the stream dies. The
   second half is the one that matters for safety — the stream is an
   optimisation, and every guarantee still has to survive losing it. */

// Hook cleanup runs after deferred watcher joins, including on t.Fatal.
func setLocalWatcherTestHooks(t *testing.T, add func(string) error, errors func() <-chan error, walk func(string)) {
	t.Helper()
	setLocalWatchHooks(add, errors, walk)
	t.Cleanup(func() { setLocalWatchHooks(nil, nil, nil) })
}

func closeLocalWatcher(t *testing.T, lw *localFolderWatcher) {
	t.Helper()
	lw.close()
	select {
	case <-lw.done:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher did not stop before hook cleanup")
	}
}

func TestLocalFolderWatcherRejectsMissingRoot(t *testing.T) {
	_, err := startLocalFolderWatcher(context.Background(), []string{filepath.Join(t.TempDir(), "missing")})
	if err == nil {
		t.Fatal("watcher setup succeeded for a missing root")
	}
}

func TestLocalFolderWatcherWakesAndAddsDirectories(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)
	if err := os.WriteFile(filepath.Join(root, "first.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not report a file change")
	}
	sub := filepath.Join(root, "nested")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not report a new directory")
	}
	if err := os.WriteFile(filepath.Join(sub, "second.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not add the new directory")
	}
	lw.close()
	lw.close()
}

func TestLocalFolderWatcherAddsOnlyCreatedDirectorySubtree(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")
	root := t.TempDir()
	unrelated := filepath.Join(root, "unrelated")
	if err := os.Mkdir(unrelated, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	var mu sync.Mutex
	var walked []string
	setLocalWatcherTestHooks(t, nil, nil, func(path string) {
		mu.Lock()
		walked = append(walked, path)
		mu.Unlock()
	})

	created := filepath.Join(root, "created")
	if err := os.Mkdir(created, 0o755); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not report a new directory")
	}
	mu.Lock()
	got := append([]string(nil), walked...)
	mu.Unlock()
	if len(got) != 1 || got[0] != created {
		t.Fatalf("incremental watcher walks = %v, want only %s", got, created)
	}
	if err := os.WriteFile(filepath.Join(created, "file.txt"), []byte("contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not add the created directory")
	}
}

func TestLocalFolderWatcherReaddsRecreatedDirectoryTree(t *testing.T) {
	root := t.TempDir()
	recreated := filepath.Join(root, "nested")
	deep := filepath.Join(recreated, "deep")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	waitWake := func(label string) {
		t.Helper()
		select {
		case <-lw.wake:
		case <-time.After(time.Second):
			t.Fatalf("watcher did not report %s", label)
		}
	}

	if err := os.RemoveAll(recreated); err != nil {
		t.Fatal(err)
	}
	waitWake("directory removal")

	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	waitWake("recreated directory tree")
	select {
	case <-lw.wake:
	default:
	}

	if err := os.WriteFile(filepath.Join(deep, "file.txt"), []byte("contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitWake("write in recreated descendant")
}

func TestLocalFolderWatcherBatchesPerMount(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")
	rootA, rootB := t.TempDir(), t.TempDir()
	pathA := filepath.Join(rootA, "a.txt")
	pathB := filepath.Join(rootB, "b.txt")
	// Pre-create pathA so kqueue watches the file vnode synchronously inside
	// startLocalFolderWatcher rather than racing Create vs the second write.
	if err := os.WriteFile(pathA, []byte("seed"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{rootA, rootB})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	if err := os.WriteFile(pathA, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathA, []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pathB, []byte("three"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var a, b localWatchBatch
	for len(a.events) == 0 || len(b.events) == 0 {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for both mounts: a=%+v b=%+v", a.events, b.events)
		}
		timer := time.NewTimer(remaining)
		select {
		case _, ok := <-lw.wake:
			timer.Stop()
			if !ok {
				t.Fatal("watcher stopped before both mounts woke")
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for both mounts: a=%+v b=%+v", a.events, b.events)
		}
		// Let back-to-back OS writes finish coalescing in pending before
		// calling lw.take(rootA) so a second kqueue event does not land later.
		settleDeadline := time.Now().Add(200 * time.Millisecond)
		for time.Now().Before(settleDeadline) {
			quiet := time.NewTimer(25 * time.Millisecond)
			select {
			case _, ok := <-lw.wake:
				quiet.Stop()
				if !ok {
					t.Fatal("watcher stopped while settling")
				}
			case <-quiet.C:
				settleDeadline = time.Time{}
			}
		}
		if len(a.events) == 0 {
			if got := lw.take(rootA); len(got.events) > 0 {
				a = got
			}
		}
		if len(b.events) == 0 {
			if got := lw.take(rootB); len(got.events) > 0 {
				b = got
			}
		}
	}
	if len(a.events) != 1 || a.events[0].path != pathA {
		t.Fatalf("mount A batch = %+v, want one coalesced event for %s", a.events, pathA)
	}
	if len(b.events) != 1 || b.events[0].path != pathB {
		t.Fatalf("mount B batch = %+v, want one event for %s", b.events, pathB)
	}
	if len(lw.take(rootA).events) != 0 {
		t.Fatal("mount A batch was consumed by a second take")
	}
}

func TestLocalWatchNotExist(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil"},
		{name: "not exist", err: fs.ErrNotExist, want: true},
		{name: "syscall", err: syscall.ENOENT, want: true},
		{name: "wrapped path", err: fmt.Errorf("watch: %w", &os.PathError{Op: "lstat", Path: "child", Err: syscall.ENOENT}), want: true},
		{name: "permission", err: fs.ErrPermission},
		{name: "text only", err: errors.New("lstat child: no such file or directory")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := localWatchNotExist(tc.err); got != tc.want {
				t.Fatalf("localWatchNotExist(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestWatcherRebuildsOnChildENOENT(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")

	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}

	failOnce := true
	setLocalWatcherTestHooks(t, func(path string) error {
		if failOnce && filepath.Base(path) == "race" {
			failOnce = false
			return fmt.Errorf("add: %w", &os.PathError{Op: "lstat", Path: path, Err: syscall.ENOENT})
		}
		return nil
	}, nil, nil)
	defer closeLocalWatcher(t, lw)
	raceDir := filepath.Join(root, "race")
	if err := os.Mkdir(raceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	select {
	case watchErr := <-lw.err:
		t.Fatalf("child ENOENT made watcher unhealthy: %v", watchErr)
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not recover from synchronous child ENOENT")
	}
	if batch := lw.take(root); !batch.full {
		t.Fatal("child ENOENT rebuild did not force a full fallback batch")
	}
	if err := os.WriteFile(filepath.Join(raceDir, "after.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case watchErr := <-lw.err:
		t.Fatalf("rebuilt watcher failed: %v", watchErr)
	case <-time.After(time.Second):
		t.Fatal("rebuilt watcher did not report later child write")
	}
}

func TestWatcherRecoversFromAsyncChildENOENT(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	asyncErrors := make(chan error, 1)
	setLocalWatcherTestHooks(t, nil, func() <-chan error { return asyncErrors }, nil)

	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	failRebuild := true
	setLocalWatcherTestHooks(t, func(path string) error {
		if failRebuild && filepath.Clean(path) == root {
			failRebuild = false
			return fmt.Errorf("rebuild: %w", syscall.ENOENT)
		}
		return nil
	}, func() <-chan error { return asyncErrors }, nil)

	asyncErrors <- fmt.Errorf("watch: %w", &os.PathError{
		Op:   "lstat",
		Path: filepath.Join(root, ".bdrive-tmp-0"),
		Err:  syscall.ENOENT,
	})
	select {
	case watchErr := <-lw.err:
		t.Fatalf("child ENOENT made watcher unhealthy: %v", watchErr)
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not recover from asynchronous child ENOENT")
	}
	if batch := lw.take(root); !batch.full {
		t.Fatal("asynchronous child ENOENT did not force a full fallback batch")
	}

	later := filepath.Join(root, "later.txt")
	if err := os.WriteFile(later, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case watchErr := <-lw.err:
		t.Fatalf("watcher failed after asynchronous child ENOENT: %v", watchErr)
	case <-time.After(time.Second):
		t.Fatal("watcher did not report a later root write")
	}
}

func TestWatcherRejectsRootLostDuringChildENOENTRecovery(t *testing.T) {
	root, sibling := t.TempDir(), t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	asyncErrors := make(chan error, 1)
	setLocalWatcherTestHooks(t, nil, func() <-chan error { return asyncErrors }, nil)

	lw, err := startLocalFolderWatcher(ctx, []string{root, sibling})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)
	setLocalWatcherTestHooks(t, func(path string) error {
		if filepath.Clean(path) == root {
			if err := os.Remove(sibling); err != nil {
				return err
			}
			return fmt.Errorf("rebuild: %w", syscall.ENOENT)
		}
		return nil
	}, func() <-chan error { return asyncErrors }, nil)

	asyncErrors <- fmt.Errorf("watch: %w", syscall.ENOENT)
	select {
	case watchErr, ok := <-lw.err:
		if !ok || watchErr == nil || !strings.Contains(watchErr.Error(), "local watcher root vanished: "+sibling) {
			t.Fatalf("missing sibling root error = %v, channel open = %v", watchErr, ok)
		}
	case <-lw.wake:
		t.Fatal("missing sibling root was treated as a transient child error")
	case <-time.After(time.Second):
		t.Fatal("watcher did not reject the missing sibling root")
	}
}

func TestWatcherRebuildsAfterENOSPCByClosingPriorWatcher(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	asyncErrors := make(chan error, 1)
	setLocalWatcherTestHooks(t, nil, func() <-chan error { return asyncErrors }, nil)
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	var failed atomic.Bool
	setLocalWatcherTestHooks(t, func(path string) error {
		if filepath.Clean(path) == root && failed.CompareAndSwap(false, true) {
			return fmt.Errorf("rebuild: %w", syscall.ENOSPC)
		}
		return nil
	}, func() <-chan error { return asyncErrors }, nil)
	asyncErrors <- fmt.Errorf("watch: %w", syscall.ENOENT)
	select {
	case watchErr := <-lw.err:
		t.Fatalf("ENOSPC during rebuild made watcher unhealthy: %v", watchErr)
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("watcher did not recover after closing the prior watcher")
	}
	if batch := lw.take(root); !batch.full {
		t.Fatal("ENOSPC rebuild did not force a full fallback batch")
	}
	later := filepath.Join(root, "later.txt")
	if err := os.WriteFile(later, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case watchErr := <-lw.err:
		t.Fatalf("rebuilt watcher failed after ENOSPC recovery: %v", watchErr)
	case <-time.After(time.Second):
		t.Fatal("rebuilt watcher did not report a later write")
	}
}

func TestLocalWatchENOSPCRetryBackoff(t *testing.T) {
	for i, want := range []time.Duration{
		localWatchRetry,
		2 * localWatchRetry,
		5 * localWatchRetry,
		10 * localWatchRetry,
		10 * localWatchRetry,
	} {
		if got := localWatchENOSPCRetry(i + 1); got != want {
			t.Fatalf("failure %d retry delay = %s, want %s", i+1, got, want)
		}
	}
}

func TestLocalWatchFallbackInterval(t *testing.T) {
	for _, tc := range []struct {
		name string
		scan time.Duration
		last time.Duration
		want time.Duration
	}{
		{name: "unknown", scan: 2 * time.Second, want: 2 * time.Second},
		{name: "minimum", scan: 2 * time.Second, last: 100 * time.Millisecond, want: 2 * time.Second},
		{name: "adaptive", scan: 2 * time.Second, last: 1 * time.Second, want: 15 * time.Second},
		{name: "cap", scan: 2 * time.Second, last: 10 * time.Minute, want: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := localWatchFallbackInterval(tc.scan, tc.last); got != tc.want {
				t.Fatalf("fallback interval = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestWatcherKeepsPriorWatcherAfterRepeatedChildENOENT(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")

	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	failures := 2
	setLocalWatcherTestHooks(t, func(path string) error {
		if failures > 0 && filepath.Base(path) == "race" {
			failures--
			return os.ErrNotExist
		}
		return nil
	}, nil, nil)

	raceDir := filepath.Join(root, "race")
	if err := os.Mkdir(raceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case watchErr := <-lw.err:
		t.Fatalf("repeated child ENOENT made watcher unhealthy: %v", watchErr)
	case <-time.After(time.Second):
		t.Fatal("watcher did not recover from repeated child ENOENT")
	}
	if batch := lw.take(root); !batch.full {
		t.Fatal("repeated child ENOENT did not force a full fallback batch")
	}

	later := filepath.Join(root, "later.txt")
	if err := os.WriteFile(later, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case watchErr := <-lw.err:
		t.Fatalf("prior watcher failed after repeated child ENOENT: %v", watchErr)
	case <-time.After(time.Second):
		t.Fatal("prior watcher did not report a later root write")
	}
}

func TestWatcherClosesReplacementDuringShutdown(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	asyncErrors := make(chan error, 1)
	setLocalWatcherTestHooks(t, nil, func() <-chan error { return asyncErrors }, nil)
	created := make(chan rawWatcher, 2)
	setLocalWatcherCreatedHook(t, func(w rawWatcher) { created <- w })

	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	_ = <-created // the initial watcher

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	releaseBuild := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseBuild()
	setLocalWatcherTestHooks(t, func(path string) error {
		if filepath.Clean(path) == root {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
		return nil
	}, func() <-chan error { return asyncErrors }, nil)

	asyncErrors <- fmt.Errorf("watch: %w", syscall.ENOENT)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("watcher did not enter replacement build")
	}
	var replacement rawWatcher
	select {
	case replacement = <-created:
	case <-time.After(time.Second):
		t.Fatal("replacement watcher was not created")
	}

	closed := make(chan struct{})
	go func() {
		lw.close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("watcher close blocked during replacement build")
	}
	releaseBuild()

	select {
	case <-lw.done:
	case <-time.After(time.Second):
		t.Fatal("watcher did not stop after replacement build shutdown")
	}
	select {
	case _, ok := <-replacement.Events():
		if ok {
			t.Fatal("replacement watcher remained open after shutdown")
		}
	case <-time.After(time.Second):
		t.Fatal("replacement watcher was not closed after shutdown")
	}
}

func TestWatcherRoutesNestedRootToMostSpecificBatch(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")
	parent := t.TempDir()
	nested := filepath.Join(parent, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{parent, nested})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	path := filepath.Join(nested, "file.txt")
	if err := os.WriteFile(path, []byte("contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case watchErr := <-lw.err:
		t.Fatalf("nested root write made watcher unhealthy: %v", watchErr)
	case <-time.After(time.Second):
		t.Fatal("watcher did not report nested root write")
	}
	if batch := lw.take(parent); len(batch.events) != 0 || batch.full {
		t.Fatalf("parent batch = %+v, want no nested-root event", batch)
	}
	batch := lw.take(nested)
	if len(batch.events) != 1 || batch.events[0].path != path {
		t.Fatalf("nested batch = %+v, want one event for %s", batch, path)
	}
}

func TestEventsDuringScanAreFenced(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")
	root := t.TempDir()
	// Pre-create echo.txt before starting the watcher so fsnotify's kqueue
	// backend registers the file vnode synchronously inside w.Add(root) before
	// we overwrite it below (sendCreateIfNew delivers Create before watching
	// newly created files, racing subsequent writes on macOS).
	echo := filepath.Join(root, "echo.txt")
	if err := os.WriteFile(echo, []byte("seed"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	if err := os.WriteFile(echo, []byte("materialized"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	waitWake := func(label string) {
		t.Helper()
		remaining := time.Until(deadline)
		if remaining <= 0 {
			t.Fatalf("timed out waiting for %s", label)
		}
		timer := time.NewTimer(remaining)
		defer timer.Stop()
		select {
		case _, ok := <-lw.wake:
			if !ok {
				t.Fatalf("watcher stopped before %s", label)
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", label)
		}
	}
	var initial localWatchBatch
	for len(initial.events) == 0 {
		waitWake("initial echo batch")
		initial = lw.take(root)
	}
	if initial.full || len(initial.events) != 1 || initial.events[0].path != echo {
		t.Fatalf("initial batch = %+v, want echo event", initial)
	}
	if initial.events[0].seq > initial.fence {
		t.Fatal("take returned an event newer than its fence")
	}

	if err := os.WriteFile(echo, []byte("materialized again"), 0o644); err != nil {
		t.Fatal(err)
	}
	var fence uint64
	suppressedEcho := false
	for !suppressedEcho {
		// Suppress before calling lw.take so stale wake signals from the
		// initial write never cause lw.take to consume and discard the
		// incoming second echo event before it is matched.
		fence = lw.fence()
		lw.suppress(root, fence, func(ev localWatchEvent) bool {
			if ev.path == echo {
				suppressedEcho = true
				return false
			}
			return true
		})
		if suppressedEcho {
			break
		}
		waitWake("pre-fence echo suppression")
	}
	batch := lw.take(root)
	if batch.full {
		t.Fatal("echo unexpectedly forced a full batch")
	}
	for _, ev := range batch.events {
		if ev.path == echo && ev.seq <= fence {
			t.Fatal("pre-fence echo remained queued")
		}
		// Backend delivery after the fence is valid, even for echo.
	}

	late := filepath.Join(root, "late.txt")
	if err := os.WriteFile(late, []byte("concurrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	foundLate := false
	for !foundLate {
		waitWake("post-fence event retention")
		// Even rejecting every pre-fence event must retain later deliveries.
		lw.suppress(root, fence, func(localWatchEvent) bool { return false })
		batch := lw.take(root)
		if batch.full {
			t.Fatal("later write unexpectedly forced a full batch")
		}
		for _, ev := range batch.events {
			if ev.seq <= fence {
				t.Fatalf("pre-fence event remained queued: %+v", ev)
			}
			if ev.path == late {
				foundLate = true
			}
		}
	}
}

func TestMaterializationEchoSuppressionKeepsChangedEvents(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")
	root := t.TempDir()
	// Pre-create both files before starting the watcher so kqueue registers
	// their vnode watches synchronously during startLocalFolderWatcher.
	echo := filepath.Join(root, "echo.txt")
	changed := filepath.Join(root, "changed.txt")
	if err := os.WriteFile(echo, []byte("materialized"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(changed, []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	st, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := func(path string) store.CachedFile {
		t.Helper()
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return store.CachedFile{Size: info.Size(), MTimeNS: info.ModTime().UnixNano()}
	}
	cache := map[string]store.CachedFile{
		"echo.txt":    fingerprint(echo),
		"changed.txt": fingerprint(changed),
	}

	if err := os.WriteFile(echo, []byte("materialized"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(5 * time.Second):
		t.Fatal("materialization echo did not wake watcher")
	}
	cache["echo.txt"] = fingerprint(echo)
	if err := os.WriteFile(changed, []byte("concurrent"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCache("mount", cache); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case <-lw.wake:
		case <-time.After(time.Until(deadline)):
			t.Fatal("concurrent change did not wake watcher")
		}
		suppressMaterializationEchoes(lw, root, root, "mount", st, lw.fence())
		batch := lw.take(root)
		if len(batch.events) == 0 {
			continue
		}
		if len(batch.events) != 1 || batch.events[0].path != changed {
			t.Fatalf("suppressed batch = %+v, want only concurrent change %s", batch.events, changed)
		}
		break
	}
}

func TestMaterializationEchoDirectoryChanges(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dir := filepath.Join(root, "a%_")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "child")
	if err := os.WriteFile(file, []byte("one"), 0644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCache("m", map[string]store.CachedFile{
		"a%_/child":  {Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano()},
		"a%_0/other": {}, "abc/other": {},
	}); err != nil {
		t.Fatal(err)
	}
	check := func(path string, op fsnotify.Op, directory, wantKeep bool) {
		t.Helper()
		w := &localFolderWatcher{suppress: func(_ string, _ uint64, keep func(localWatchEvent) bool) {
			got := keep(localWatchEvent{path: path, op: op, directory: directory})
			if got != wantKeep {
				t.Errorf("%v %s: keep=%v, want %v", op, path, got, wantKeep)
			}
		}}
		suppressMaterializationEchoes(w, root, root, "m", st, 1)
	}
	check(dir, fsnotify.Create, true, false)
	check(filepath.Join(root, "a"), fsnotify.Rename, false, false)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	check(dir, fsnotify.Create, true, true)
	check(file, fsnotify.Remove, false, true)
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	// A directory's type may no longer be available by the time it vanishes.
	check(dir, fsnotify.Rename, false, true)
	if err := st.ApplyCacheDelta("m", nil, []string{"a%_/child"}); err != nil {
		t.Fatal(err)
	}
	check(dir, fsnotify.Remove, false, false)
}

func TestSuppressMaterializationEchoesSkipsCacheLoadWhenNoPendingEvents(t *testing.T) {
	setLocalWatchBackendForTest(t, "fsnotify")
	root := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)
	st, err := store.Open(filepath.Join(t.TempDir(), "volume"))
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(root, "queued.txt")
	if err := os.WriteFile(path, []byte("queued"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("write did not wake watcher")
	}
	// On Linux inotify, os.WriteFile emits IN_CREATE followed by IN_MODIFY;
	// let both events from the initial write coalesce before taking the fence.
	time.Sleep(20 * time.Millisecond)
	upto := lw.fence()
	keepStarted := make(chan struct{})
	keepRelease := make(chan struct{})
	suppressDone := make(chan struct{})
	go func() {
		lw.suppress(root, upto, func(localWatchEvent) bool {
			close(keepStarted)
			<-keepRelease
			return false
		})
		close(suppressDone)
	}()
	select {
	case <-keepStarted:
	case <-time.After(time.Second):
		t.Fatal("suppress did not evaluate the pending event")
	}
	if err := os.WriteFile(path, []byte("merged"), 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for lw.fence() <= upto && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if lw.fence() <= upto {
		t.Fatal("new event was not merged while keep was running")
	}
	close(keepRelease)
	select {
	case <-suppressDone:
	case <-time.After(time.Second):
		t.Fatal("suppress did not finish")
	}
	if batch := lw.take(root); len(batch.events) != 1 || batch.events[0].path != path {
		t.Fatalf("newly merged event was dropped with older sequence: %+v", batch.events)
	}

	if err := os.WriteFile(filepath.Join(st.Dir(), "state-mount.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	suppressMaterializationEchoes(lw, root, root, "mount", st, upto)
}

func TestLocalFolderWatcherPrunesIgnoredAndReservedDirs(t *testing.T) {
	root := t.TempDir()
	if _, err := config.SaveProject(root, config.Project{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, syncer.IgnoreFile), []byte("node_modules/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{".git", ".bdrive", "node_modules", "visible"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var added []string
	setLocalWatcherTestHooks(t, func(path string) error {
		mu.Lock()
		added = append(added, filepath.Clean(path))
		mu.Unlock()
		return nil
	}, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lw, err := startLocalFolderWatcher(ctx, []string{root})
	if err != nil {
		t.Fatalf("filesystem watcher unavailable: %v", err)
	}
	defer closeLocalWatcher(t, lw)

	hasAdded := func(path string) bool {
		mu.Lock()
		defer mu.Unlock()
		for _, got := range added {
			if got == path {
				return true
			}
		}
		return false
	}
	for _, dir := range []string{".git", ".bdrive", "node_modules"} {
		if hasAdded(filepath.Join(root, dir)) {
			t.Fatalf("pruned directory %s was added to watcher; additions=%v", dir, added)
		}
	}
	if !hasAdded(filepath.Join(root, "visible")) {
		t.Fatalf("visible directory was not added to watcher; additions=%v", added)
	}
	runtimePkg := filepath.Join(root, "node_modules", "runtime-pkg")
	if err := os.MkdirAll(runtimePkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if hasAdded(filepath.Join(root, "node_modules")) || hasAdded(runtimePkg) {
		t.Fatalf("runtime ignored directory reached watcher; additions=%v", added)
	}

	if err := os.WriteFile(filepath.Join(root, syncer.IgnoreFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for !hasAdded(filepath.Join(root, "node_modules")) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !hasAdded(filepath.Join(root, "node_modules")) {
		t.Fatalf("un-pruned directory was not added after ignore update; additions=%v", added)
	}
	if err := os.WriteFile(filepath.Join(root, "node_modules", "later.txt"), []byte("later"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case <-lw.wake:
	case <-time.After(time.Second):
		t.Fatal("write in newly admitted directory did not wake watcher")
	}
}

func TestWorkerSuppressesLateMaterializationEchoes(t *testing.T) {
	for _, concurrentEdit := range []bool{false, true} {
		t.Run(fmt.Sprintf("concurrent_edit=%v", concurrentEdit), func(t *testing.T) {
			hub := newFakeHub(t)
			hub.killStreams()
			m := watchMount(t, hub)
			proj, ok, err := config.LoadProject(m.folder)
			if err != nil || !ok {
				t.Fatalf("load project: ok=%v err=%v", ok, err)
			}
			st, err := store.Open(m.volDir)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			dev, err := config.LoadDevice()
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			entered, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			peerDir := filepath.Join(m.folder, "peer")
			// Hold recursive watch installation, not materialization: the peer
			// directory's Create must arrive in pending AFTER the cycle's
			// original post-materialization fence. This happens naturally when
			// Darwin is still adding watches for a newly populated directory.
			var enteredOnce sync.Once
			setLocalWatcherTestHooks(t, nil, nil, func(path string) {
				if path == peerDir {
					enteredOnce.Do(func() { close(entered) })
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
			})
			var cycles atomic.Int64
			workerCycleHook = func(volDir string) {
				if volDir == m.volDir {
					cycles.Add(1)
				}
			}
			wake := make(chan struct{}, 1)
			done := make(chan error, 1)
			const scanInterval = 100 * time.Millisecond
			go func() {
				done <- runVolumeWorker(ctx, m.volDir, proj.Remote, scanInterval, time.Hour, wake)
			}()
			t.Cleanup(func() {
				unblock()
				cancel()
				select {
				case err := <-done:
					if err != nil {
						t.Errorf("worker shutdown: %v", err)
					}
					workerCycleHook = nil
				case <-time.After(5 * time.Second):
					t.Error("worker did not stop; leaving hooks installed to avoid racing it")
				}
			})
			waitFor := func(label string, ready func() bool) {
				t.Helper()
				deadline := time.Now().Add(10 * time.Second)
				for !ready() {
					select {
					case err := <-done:
						// Keep the result available to the cleanup join.
						done <- err
						t.Fatalf("worker exited before %s: %v", label, err)
					case <-time.After(10 * time.Millisecond):
					}
					if time.Now().After(deadline) {
						t.Fatalf("timed out waiting for %s; cycles=%d", label, cycles.Load())
					}
				}
			}
			logContains := func(text string) bool {
				data, err := os.ReadFile(LogPath(m.volDir))
				return err == nil && strings.Contains(string(data), text)
			}
			waitFor("initial push", func() bool { return logContains("local+1 pulled+0") })
			time.Sleep(3 * scanInterval)
			before := cycles.Load()

			const peerFiles = 20
			hub.mu.Lock()
			var lines []byte
			for i := range peerFiles {
				content := []byte(fmt.Sprintf("peer %d\n", i))
				sum := sha256.Sum256(content)
				blob := hex.EncodeToString(sum[:])
				line, err := json.Marshal(journal.Op{
					Device: "peer", Seq: int64(i + 1), Lamport: int64(i + 100),
					Time: time.Now().UTC(), Kind: journal.KindPut,
					Path: fmt.Sprintf("peer/nested/%03d.md", i), Blob: blob,
					Size: int64(len(content)), Mode: 0o644,
				})
				if err != nil {
					hub.mu.Unlock()
					t.Fatal(err)
				}
				hub.objects["blobs/"+blob] = content
				lines = append(append(lines, line...), '\n')
			}
			hub.objects["journal/peer.jsonl"] = lines
			hub.mu.Unlock()
			wake <- struct{}{}
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("peer directory never reached recursive watch installation")
			}
			// The activity log is written after Cycle, cache persistence, and
			// the old suppression call, so releasing cannot race that fence.
			waitFor("completed peer materialization", func() bool { return logContains("pulled+20") })
			if got := cycles.Load(); got != before+1 {
				t.Fatalf("peer pull ran %d cycles before delayed events, want 1", got-before)
			}
			for i := range peerFiles {
				data, err := os.ReadFile(filepath.Join(peerDir, "nested", fmt.Sprintf("%03d.md", i)))
				if err != nil || string(data) != fmt.Sprintf("peer %d\n", i) {
					t.Fatalf("materialized peer file %d: bytes=%q err=%v", i, data, err)
				}
			}

			wantCycles := before + 1
			if concurrentEdit {
				for _, path := range []string{"notes.md", "peer/user.md"} {
					if err := os.WriteFile(filepath.Join(m.folder, filepath.FromSlash(path)), []byte("concurrent user edit\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				// One local discovery and its immediate remote push are needed;
				// the peer directory echo must not add another discovery.
				wantCycles += 2
			}
			unblock()
			if concurrentEdit {
				roots := map[string]string{m.mountID: m.folder}
				waitFor("concurrent edits journaled and pushed", func() bool {
					ops, err := st.DeviceOps(dev.ID)
					if err != nil {
						return false
					}
					syncState, err := st.LoadSync()
					if err != nil {
						return false
					}
					unpushed, err := st.OwnUnpushedCount(dev.ID, syncState.PushedSeq)
					if err != nil || unpushed != 0 || syncState.PushedSeq == 0 {
						return false
					}
					found := make(map[string]bool)
					for _, op := range ops {
						if op.Path == "notes.md" || op.Path == "peer/user.md" {
							if op.Kind != journal.KindPut || syncState.PushedSeq < op.Seq {
								found[op.Path] = false
								continue
							}
							f, err := st.OpenVersionContent(roots, op.Blob)
							if err != nil {
								found[op.Path] = false
								continue
							}
							data, rerr := io.ReadAll(f)
							_ = f.Close()
							found[op.Path] = rerr == nil && string(data) == "concurrent user edit\n"
						}
					}
					return found["notes.md"] && found["peer/user.md"]
				})
			}
			time.Sleep(5 * scanInterval)
			if got := cycles.Load(); got != wantCycles {
				t.Fatalf("cycles after peer materialization = %d, want %d (no echo-only discovery)", got-before, wantCycles-before)
			}
			data, err := os.ReadFile(LogPath(m.volDir))
			if err != nil {
				t.Fatal(err)
			}
			for _, failure := range []string{"watcher stopped", "watcher unavailable", "cycle error:", "cycle panic", "offline, will retry:"} {
				if strings.Contains(string(data), failure) {
					t.Fatalf("worker lost healthy-watcher precondition: %s", data)
				}
			}
		})
	}
}

func TestWatchSuppressesThePoll(t *testing.T) {
	hub := newFakeHub(t)
	m := watchMount(t, hub)

	done := watchRun(t, m)
	defer watchStop(t, m, done)

	// Long enough to be unambiguous: at remoteInterval=300ms an ungated poll
	// makes ~10 listings in here, and the watched cadence (30x) is 9s, so a
	// daemon that stood down makes the one it opens the stream with.
	time.Sleep(3 * time.Second)

	hub.mu.Lock()
	lists, scopes, events := hub.lists, hub.scopes, hub.events
	hub.mu.Unlock()

	if events == 0 {
		t.Fatalf("the daemon never opened the change stream, so this test proves nothing "+
			"about suppressing a poll beside one (lists=%d scopes=%d)", lists, scopes)
	}
	// Three, not one: the first cycle runs before a backend exists to open the
	// stream on, and a push of the seeded file costs another.
	if lists > 3 {
		t.Errorf("store/list ran %d times in 3s with a live change stream open; "+
			"the poll is not standing down (scope=%d, events=%d)", lists, scopes, events)
	}
	if scopes > 3 {
		t.Errorf("scope ran %d times in 3s with a live change stream open (lists=%d)", scopes, lists)
	}
}

func TestPollResumesWhenTheStreamDies(t *testing.T) {
	hub := newFakeHub(t)
	m := watchMount(t, hub)

	done := watchRun(t, m)
	defer watchStop(t, m, done)

	// Let it settle into the watched cadence first, or this measures the
	// startup burst rather than the recovery.
	time.Sleep(1500 * time.Millisecond)
	hub.mu.Lock()
	before := hub.lists
	hub.mu.Unlock()

	hub.killStreams()

	// remoteInterval is 300ms, so an unwatched daemon makes several listings
	// in here. If the daemon stayed on the 9s watched cadence after losing
	// its stream, it would make none — which is the dangerous direction.
	time.Sleep(2 * time.Second)

	hub.mu.Lock()
	after := hub.lists
	hub.mu.Unlock()

	if after-before < 2 {
		t.Errorf("store/list ran %d times in the 2s after the change stream was killed; "+
			"the daemon did not fall back to polling and is now blind to peer writes",
			after-before)
	}
}

// --- fake hub ---------------------------------------------------------------

// fakeHub answers the handful of routes a syncing daemon calls, counts them,
// and can sever every open change stream on demand.
type fakeHub struct {
	*httptest.Server

	mu                    sync.Mutex
	lists, scopes, events int
	puts                  int
	streams               []chan struct{}
	dead                  bool
	conflictPushes        bool
	status426             bool
	status429             bool
	failList              bool
	retryAfter            string

	// objects are peer journals and blobs the hub serves; failBlobs refuses
	// that many blob GETs before serving any.
	objects   map[string][]byte
	failBlobs int
}

func newFakeHub(t *testing.T) *fakeHub {
	t.Helper()
	h := &fakeHub{objects: map[string][]byte{}}
	mux := http.NewServeMux()

	mux.HandleFunc("/api/p/{project}/scope", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.scopes++
		h.mu.Unlock()
		writeJSON(w, map[string]any{"readonly": []string{}, "deny": []string{}, "scope": "t1"})
	})

	mux.HandleFunc("/api/p/{project}/store/list", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		h.lists++
		s426 := h.status426
		s429 := h.status429
		failList := h.failList
		ra := h.retryAfter
		prefix := r.URL.Query().Get("prefix")
		objs := []map[string]any{}
		for k, v := range h.objects {
			if strings.HasPrefix(k, prefix) {
				objs = append(objs, map[string]any{"Key": k, "Size": len(v)})
			}
		}
		h.mu.Unlock()
		if s426 {
			http.Error(w, "upgrade required", http.StatusUpgradeRequired)
			return
		}
		if s429 {
			if ra != "" {
				w.Header().Set("Retry-After", ra)
			}
			http.Error(w, "rate limited", http.StatusTooManyRequests)
			return
		}
		if failList {
			http.Error(w, "backend down", http.StatusBadGateway)
			return
		}
		writeJSON(w, map[string]any{"objects": objs})
	})

	// Pushes: accept and forget. What this test measures is the polling, and a
	// push only happens when there is something to push.
	mux.HandleFunc("/api/p/{project}/store/object", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			key := r.URL.Query().Get("key")
			h.mu.Lock()
			body, ok := h.objects[key]
			refuse := ok && strings.HasPrefix(key, "blobs/") && h.failBlobs > 0
			if refuse {
				h.failBlobs--
			}
			h.mu.Unlock()
			switch {
			case refuse:
				http.Error(w, "shedding load", http.StatusServiceUnavailable)
			case ok:
				w.Write(body)
			default:
				http.NotFound(w, r)
			}
			return
		}
		if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Query().Get("key"), "journal/") {
			h.mu.Lock()
			conflict := h.conflictPushes
			if conflict {
				h.puts++
			}
			h.mu.Unlock()
			if conflict {
				w.Header().Set("Retry-After", "60")
				http.Error(w, "a journal is append-only; dropped ops", http.StatusConflict)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/api/p/{project}/store/sign", func(w http.ResponseWriter, r *http.Request) {
		// An empty plan means "no presigned URL, relay the bytes through me",
		// which keeps this fixture to one upload path. A non-200 here would
		// fail the push, and a failed push takes the cycle Offline — which
		// closes the change stream and would quietly turn this into a test of
		// the reconnect path instead of the poll.
		writeJSON(w, map[string]any{})
	})
	mux.HandleFunc("/api/p/{project}/store/exists", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"exists": false})
	})
	mux.HandleFunc("/api/p/{project}/reads", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	// The change stream. Held open, silent apart from keepalive comments —
	// exactly the shape of a hub with nothing to report, which is the case the
	// poll beside it was wasting requests on.
	mux.HandleFunc("/api/p/{project}/events", func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		if h.dead {
			h.mu.Unlock()
			http.Error(w, "no stream", http.StatusServiceUnavailable)
			return
		}
		h.events++
		kill := make(chan struct{})
		h.streams = append(h.streams, kill)
		h.mu.Unlock()

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		fmt.Fprint(w, ": keepalive\n\n")
		rc.Flush()
		for {
			select {
			case <-kill:
				return
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				if rc.Flush() != nil {
					return
				}
			}
		}
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })

	h.Server = httptest.NewServer(mux)
	t.Cleanup(func() {
		h.killStreams()
		h.Close()
	})
	return h
}

// killStreams severs every open change stream and refuses new ones, which is
// what a hub going away looks like from the daemon's side.
func (h *fakeHub) killStreams() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dead = true
	for _, c := range h.streams {
		close(c)
	}
	h.streams = nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// --- fixture ----------------------------------------------------------------

type watchFixture struct {
	folder  string
	volDir  string
	mountID string
}

func watchMount(t *testing.T, hub *fakeHub) watchFixture {
	t.Helper()
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "test-token")
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "notes.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	remote := strings.TrimSuffix(hub.URL, "/") + "/p/p-test"
	p, err := config.SaveProject(folder, config.Project{Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := config.EnrollMount(folder); err != nil {
		t.Fatal(err)
	}
	vdir, err := config.VolumeDir(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	return watchFixture{folder: folder, volDir: vdir, mountID: p.ID}
}

func watchRun(t *testing.T, m watchFixture) chan error {
	t.Helper()
	done := make(chan error, 1)
	// remoteInterval 300ms keeps an ungated poll loud (~10 listings in 3s)
	// while the watched cadence derived from it stays well outside the window.
	go func() { done <- Run(m.folder, 100*time.Millisecond, 300*time.Millisecond) }()
	return done
}

func watchStop(t *testing.T, m watchFixture, done chan error) {
	t.Helper()
	// The documented shutdown: the config vanishing makes the daemon exit
	// cleanly without propagating deletes.
	os.RemoveAll(filepath.Join(m.folder, ".bdrive"))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Log("daemon did not exit within 5s")
	}
}

func TestDaemon_PushConflictBacksOffWithoutKillingSSE(t *testing.T) {
	hub := newFakeHub(t)
	hub.mu.Lock()
	hub.conflictPushes = true
	hub.mu.Unlock()
	m := watchMount(t, hub)
	done := watchRun(t, m)
	defer watchStop(t, m, done)

	// Wait for the initial journal push 409 and open SSE stream.
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		puts, evs := hub.puts, hub.events
		hub.mu.Unlock()
		if puts >= 1 && evs >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	hub.mu.Lock()
	puts1, evs1 := hub.puts, hub.events
	hub.mu.Unlock()
	if puts1 != 1 || evs1 != 1 {
		t.Fatalf("after 409: puts=%d events=%d, want 1 and 1", puts1, evs1)
	}

	// Across multiple 300ms ticks, backoff must suppress repeat 409 pushes AND
	// never tear down and re-dial the SSE stream.
	time.Sleep(900 * time.Millisecond)
	hub.mu.Lock()
	puts2, evs2 := hub.puts, hub.events
	hub.mu.Unlock()
	if puts2 != 1 {
		t.Fatalf("daemon retried 409 push during Retry-After backoff: puts=%d, want 1", puts2)
	}
	if evs2 != 1 {
		t.Fatalf("daemon closed/re-dialed SSE stream on 409: events=%d, want 1", evs2)
	}
}

func TestDaemon_PushConflictFailClosedUnparksOnLocalEditAndPullsPeers(t *testing.T) {
	hub := newFakeHub(t)
	hub.mu.Lock()
	hub.conflictPushes = true
	hub.mu.Unlock()
	m := watchMount(t, hub)
	done := watchRun(t, m)
	defer watchStop(t, m, done)

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		hub.mu.Lock()
		puts, evs := hub.puts, hub.events
		hub.mu.Unlock()
		if puts >= 1 && evs >= 1 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	// Publish a peer journal + blob while parked; daemon must keep pulling cleanly
	// without retrying the parked 409 push.
	peerBody := []byte("from peer while parked\n")
	peerSum := sha256.Sum256(peerBody)
	peerBlob := hex.EncodeToString(peerSum[:])
	peerLine, err := json.Marshal(journal.Op{
		Device: "peer-park", Seq: 1, Lamport: 10, Time: time.Now().UTC(),
		Kind: journal.KindPut, Path: "peer-parked.md", Blob: peerBlob,
		Size: int64(len(peerBody)), Mode: 0o644,
	})
	if err != nil {
		t.Fatal(err)
	}
	hub.mu.Lock()
	hub.objects["blobs/"+peerBlob] = peerBody
	hub.objects["journal/peer-park.jsonl"] = append(peerLine, '\n')
	hub.mu.Unlock()

	// Wait past a couple of remote ticks; peer file should materialize and puts stays 1.
	deadline = time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if got, err := os.ReadFile(filepath.Join(m.folder, "peer-parked.md")); err == nil && string(got) == string(peerBody) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got, err := os.ReadFile(filepath.Join(m.folder, "peer-parked.md")); err != nil || string(got) != string(peerBody) {
		t.Fatalf("peer file not pulled while push parked: %q err=%v", got, err)
	}
	hub.mu.Lock()
	putsBeforeEdit, evsBeforeEdit := hub.puts, hub.events
	hub.mu.Unlock()
	if putsBeforeEdit != 1 || evsBeforeEdit != 1 {
		t.Fatalf("before local edit: puts=%d events=%d, want 1 and 1", putsBeforeEdit, evsBeforeEdit)
	}

	// A new local edit changes local unpushed ops, so the daemon unparks and retries push.
	hub.mu.Lock()
	hub.conflictPushes = false
	hub.mu.Unlock()
	if err := os.WriteFile(filepath.Join(m.folder, "new-local.md"), []byte("unpark\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(m.volDir)
	if err != nil {
		t.Fatal(err)
	}
	dev, err := config.LoadDevice()
	if err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ops, oErr := st.DeviceOps(dev.ID)
		syncSt, sErr := st.LoadSync()
		if oErr == nil && sErr == nil && syncSt.Access == store.AccessOK && syncSt.PushedOps == int64(len(ops)) && len(ops) >= 2 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	syncSt, _ := st.LoadSync()
	t.Fatalf("daemon did not unpark and push after new local edit: syncState=%+v", syncSt)
}

func TestDaemon_426And429AndOfflineDoNotStormSSE(t *testing.T) {
	t.Run("426-upgrade-required", func(t *testing.T) {
		hub := newFakeHub(t)
		hub.mu.Lock()
		hub.status426 = true
		hub.mu.Unlock()
		m := watchMount(t, hub)
		done := watchRun(t, m)
		defer watchStop(t, m, done)

		time.Sleep(1200 * time.Millisecond)
		hub.mu.Lock()
		lists, events := hub.lists, hub.events
		hub.mu.Unlock()
		if events != 1 {
			t.Fatalf("426 tore down and re-dialed SSE stream: events=%d, want 1", events)
		}
		if lists > 2 {
			t.Fatalf("426 hammered store/list without backoff: lists=%d, want <=2", lists)
		}
	})

	t.Run("429-rate-limited", func(t *testing.T) {
		hub := newFakeHub(t)
		hub.mu.Lock()
		hub.status429 = true
		hub.retryAfter = "5"
		hub.mu.Unlock()
		m := watchMount(t, hub)
		done := watchRun(t, m)
		defer watchStop(t, m, done)

		time.Sleep(1200 * time.Millisecond)
		hub.mu.Lock()
		lists, events := hub.lists, hub.events
		hub.mu.Unlock()
		if events != 1 {
			t.Fatalf("429 tore down and re-dialed SSE stream: events=%d, want 1", events)
		}
		if lists > 2 {
			t.Fatalf("429 hammered store/list during Retry-After: lists=%d, want <=2", lists)
		}
	})

	t.Run("offline-sets-watch-backoff", func(t *testing.T) {
		hub := newFakeHub(t)
		hub.mu.Lock()
		hub.failList = true
		hub.mu.Unlock()
		m := watchMount(t, hub)
		done := watchRun(t, m)
		defer watchStop(t, m, done)

		time.Sleep(1200 * time.Millisecond)
		hub.mu.Lock()
		events := hub.events
		hub.mu.Unlock()
		if events > 1 {
			t.Fatalf("offline churned /events without watchRetry backoff: events=%d, want <=1", events)
		}
	})
}
