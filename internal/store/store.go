// Package store manages a volume's local on-disk state: a content-addressed
// blob store, a per-volume SQLite WAL database (<volDir>/db/volume.db), and
// lightweight flock/marker files. Everything a volume needs works offline; the
// remote is only used to exchange blobs and ops.
//
// Layout under <beardrive home>/volumes/<volume>/:
//
//	db/volume.db          SQLite WAL DB (ops, fold_winners, mount_files, spools, etc.)
//	blobs/<aa>/<sha256>   content-addressed file contents (immutable, outbox + unmaterialized only)
//	tmp/                  staging temp files
//	lock                  flock guarding cycles
package store

import (
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

type Store struct {
	dir                string
	db                 *dbHolder
	cleanup            runtime.Cleanup
	migrated           atomic.Bool
	flockHeld          atomic.Int32
	mu                 sync.Mutex
	stateCaches        map[string]cachedMountEntry
	reconciled         map[string]reconcileStamp
	ignoreFingerprints map[string][32]byte
	cachedFold         FoldResult
	cachedFoldGen      int64
	cachedFoldOK       bool
	journalStatCache   map[string]journalStatCacheEntry
}

func Open(dir string) (*Store, error) {
	for _, d := range []string{dir, filepath.Join(dir, "blobs"), filepath.Join(dir, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	dbDir := filepath.Join(dir, "db")
	dbPath := filepath.Join(dbDir, "volume.db")
	holder, err := openDBPools(dbDir, dbPath)
	if err != nil {
		return nil, err
	}
	s := &Store{
		dir:                dir,
		db:                 holder,
		stateCaches:        make(map[string]cachedMountEntry),
		ignoreFingerprints: make(map[string][32]byte),
		journalStatCache:   make(map[string]journalStatCacheEntry),
	}
	s.cleanup = runtime.AddCleanup(s, func(h *dbHolder) {
		_ = h.closeQuiet()
	}, holder)
	return s, nil
}

// Close checkpoints the WAL (TRUNCATE) when the writer pool has an open
// connection, ensures 0600 sidecar permissions, and closes both SQLite pools.
// Unclosed Stores reclaimed by GC only close their pools without touching disk.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	s.cleanup.Stop()
	return s.db.close()
}

func (s *Store) Dir() string    { return s.dir }
func (s *Store) tmpDir() string { return filepath.Join(s.dir, "tmp") }

// JournalPath returns the legacy per-device JSONL journal path.
func (s *Store) JournalPath(device string) string {
	return filepath.Join(s.dir, "journal", device+".jsonl")
}

// ---- materialized-state cache ----

// CachedFile records what beardrive last wrote to / observed in the working folder
// for a path. Size+MTimeNS make change detection cheap; Blob ties it back to
// content. The cache is per mount (one volume can be materialized into
// several folders, each with its own stat fingerprints).
type CachedFile struct {
	Blob    string `json:"blob"`
	Size    int64  `json:"size"`
	Mode    uint32 `json:"mode"`
	MTimeNS int64  `json:"mtime_ns"`
	Dev     uint64 `json:"dev,omitempty"`
	Ino     uint64 `json:"ino,omitempty"`
	// Link is the target of a symbolic link. When set, Blob is empty: the
	// cached entry describes a link, not content, and change detection also
	// compares this so retargeting a link to a same-length path is still seen.
	Link string `json:"link,omitempty"`
}

// cleanRel reports whether rel is a clean, relative, in-volume path.
func cleanRel(rel string) bool {
	if rel == "" || rel == "." || rel == ".." || path.IsAbs(rel) || filepath.IsAbs(rel) {
		return false
	}
	return path.Clean(rel) == rel && !strings.HasPrefix(rel, "../")
}

// ---- sync state ----

const (
	AccessOK       = ""          // normal read+write sync
	AccessReadOnly = "read-only" // pushes refused: pull-only
	AccessConflict = "conflict"  // pushes conflicted (409): pull-only with push backoff
	AccessNone     = "no-access" // pulls refused too: sync paused
)

type SyncState struct {
	Device          string   `json:"device,omitempty"`
	Remote          string   `json:"remote,omitempty"`
	Lamport         int64    `json:"lamport"`
	PushedOps       int64    `json:"pushed_ops"`                  // how many of our own ops the remote has
	PushedSeq       int64    `json:"pushed_seq,omitempty"`        // highest pushed seq for own device
	AfterSeq        int64    `json:"after_seq,omitempty"`         // server_seq cursor for /sync/pull
	OwnMaxSeq       int64    `json:"own_max_seq,omitempty"`       // highest dev_seq hub reports for this device
	ConflictOpCount int64    `json:"conflict_op_count,omitempty"` // local op count when push hit 409 conflict
	Access          string   `json:"access,omitempty"`            // "", "read-only", "conflict", or "no-access"
	AccessReason    string   `json:"access_reason,omitempty"`
	IgnoreAccepted  string   `json:"ignore_accepted,omitempty"`
	IgnorePulled    string   `json:"ignore_pulled,omitempty"`
	ReadOnly        []string `json:"read_only,omitempty"`
	Denied          []string `json:"denied,omitempty"`
	ScopeTag        string   `json:"scope_tag,omitempty"`
	SnapshotSeeded  bool     `json:"snapshot_seeded,omitempty"`
	// HeldDeletes is, per mount id, how many deletes the last scan withheld
	// because they exceeded the mount's large-delete limit. Persisted so
	// `bdrive status` — which runs no cycle — can ask for --confirm-deletes.
	HeldDeletes map[string]int `json:"held_deletes,omitempty"`
	// RecentDeletes is, per mount id, the deletes recent scans committed, so
	// the large-delete hold also counts an `rm` spread over several scans.
	RecentDeletes map[string][]DeleteBatch `json:"recent_deletes,omitempty"`
}

// DeleteBatch is n deletes one scan committed at At (unix seconds).
type DeleteBatch struct {
	At int64 `json:"at"`
	N  int   `json:"n"`
}

// RecentDeleteCount drops mountID's batches older than since and returns
// how many deletes are left in the window.
func (st *SyncState) RecentDeleteCount(mountID string, since int64) int {
	var kept []DeleteBatch // a new slice: st may share its backing array with a cached copy
	n := 0
	for _, b := range st.RecentDeletes[mountID] {
		if b.At >= since {
			kept, n = append(kept, b), n+b.N
		}
	}
	st.setRecentDeletes(mountID, kept)
	return n
}

// AddRecentDeletes records n deletes committed at at; ClearRecentDeletes
// forgets them (a person confirmed).
func (st *SyncState) AddRecentDeletes(mountID string, at int64, n int) {
	st.setRecentDeletes(mountID, append(slices.Clip(st.RecentDeletes[mountID]), DeleteBatch{At: at, N: n}))
}

func (st *SyncState) ClearRecentDeletes(mountID string) { st.setRecentDeletes(mountID, nil) }

func (st *SyncState) setRecentDeletes(mountID string, b []DeleteBatch) {
	if len(b) == 0 {
		delete(st.RecentDeletes, mountID)
		return
	}
	if st.RecentDeletes == nil {
		st.RecentDeletes = map[string][]DeleteBatch{}
	}
	st.RecentDeletes[mountID] = b
}

// SetHeldDeletes records n held deletes for mountID (0 clears the entry).
func (st *SyncState) SetHeldDeletes(mountID string, n int) {
	if n == 0 {
		delete(st.HeldDeletes, mountID)
		return
	}
	if st.HeldDeletes == nil {
		st.HeldDeletes = map[string]int{}
	}
	st.HeldDeletes[mountID] = n
}

type FoldResult struct {
	Target          map[string]journal.FileState
	TotalOps        int
	MaxLamport      int64
	LatestIgnorePut journal.Op
	HasIgnorePut    bool
	IgnoreWinner    journal.Op
	HasIgnoreWinner bool
}

// ---- locking ----

func (s *Store) lockRaw() (func() error, error) {
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return s.wrapLockRelease(f), nil
}

func (s *Store) tryLockRaw() (func() error, error) {
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, nil
		}
		return nil, err
	}
	return s.wrapLockRelease(f), nil
}

func (s *Store) lockWithinRaw(limit time.Duration) (func(), bool) {
	f, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, false
	}
	deadline := time.Now().Add(limit)
	for syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		if time.Now().After(deadline) {
			f.Close()
			return nil, false
		}
		time.Sleep(20 * time.Millisecond)
	}
	rel := s.wrapLockRelease(f)
	return func() { _ = rel() }, true
}

func (s *Store) wrapLockRelease(f *os.File) func() error {
	s.flockHeld.Add(1)
	var once sync.Once
	return func() error {
		var uerr error
		once.Do(func() {
			s.flockHeld.Add(-1)
			uerr = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			if cerr := f.Close(); uerr == nil {
				uerr = cerr
			}
		})
		return uerr
	}
}

// Lock takes an exclusive flock for the volume, serializing sync cycles
// between the daemon and one-shot commands. Blocks until acquired.
func (s *Store) Lock() (func() error, error) {
	unlock, err := s.lockRaw()
	if err != nil {
		return nil, err
	}
	if err := s.ensureMigrated(true); err != nil {
		_ = unlock()
		return nil, err
	}
	return unlock, nil
}

// TryLock attempts a non-blocking exclusive flock for the volume.
// If another process holds the lock, it returns (nil, nil).
func (s *Store) TryLock() (func() error, error) {
	unlock, err := s.tryLockRaw()
	if err != nil || unlock == nil {
		return unlock, err
	}
	if err := s.ensureMigrated(true); err != nil {
		_ = unlock()
		return nil, err
	}
	return unlock, nil
}

// LockWithin takes the volume lock like Lock, giving up after limit. It
// reports false, holding nothing, when a cycle kept the lock that long.
func (s *Store) LockWithin(limit time.Duration) (func(), bool) {
	unlock, ok := s.lockWithinRaw(limit)
	if !ok {
		return nil, false
	}
	if err := s.ensureMigrated(true); err != nil {
		unlock()
		return nil, false
	}
	return unlock, true
}

// ---- small JSON helpers ----

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return json.Unmarshal(data, v)
}

// WriteJSONAtomic writes v as JSON via temp-file + rename. 0600 so private
// metadata cannot be read by other local accounts.
func WriteJSONAtomic(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(path, data, 0o600)
}

// WriteFileAtomic writes data via a temp file in the same directory + rename.
func WriteFileAtomic(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bdrive-tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
