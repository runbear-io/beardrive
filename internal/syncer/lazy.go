package syncer

// The read side of lazy mode: what `bdrive cat/ls/grep` and the local
// `bdrive mcp` use to see a project whose large files are not on disk.
//
// Metadata is always local (the journals are), and content is addressed by
// sha256 — so "is my cached copy current" is answered by the fold, with no
// request to the hub: if the fold says a path is blob X and the store holds
// X, the copy is valid. Only content this device never held costs a fetch,
// and it lands in the same blob store the sync engine uses, where `bdrive gc`
// and the daemon's prune cap it (daemon.PruneVolumeBlobs).
//
// Nothing here takes the volume lock or writes a journal or the state cache:
// a read must never wait on a long sync cycle, and only Cycle decides what
// the working folder holds. Blob writes are atomic temp+rename, so a fetch
// racing a cycle is safe.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

// Index is a read-only view of a mount: every path the project holds, as
// this device's journals fold it, after this mount's ignore rules.
type Index struct {
	Files  map[string]journal.FileState
	Lazy   config.Lazy
	cache  map[string]store.CachedFile
	filter *Filter
	store  *store.Store // for the real size of a held blob (TooLarge)
}

// LoadIndex folds the local journals into the project's current file list.
// It never contacts the hub.
func (s *Session) LoadIndex() (*Index, error) {
	proj, _, err := config.LoadProject(s.Folder)
	if err != nil {
		return nil, err
	}
	filter, err := loadFilter(s.Folder, proj.Include)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", IgnoreFile, err)
	}
	fold, err := s.Store.ReplayFoldReadOnly()
	if err != nil {
		return nil, err
	}
	if st, err := s.Store.LoadSync(); err == nil {
		filter.AcceptRules(st.IgnoreAccepted)
	}
	cache, err := s.Store.LoadCacheReadOnly(s.mountID())
	if err != nil {
		cache = nil
	}
	files := make(map[string]journal.FileState, len(fold.Target))
	for rel, fs := range fold.Target {
		if fs.Link != "" || unsafeRel(rel) || neverSync(rel) || filter.Skip(rel) {
			continue
		}
		files[rel] = fs
	}
	return &Index{Files: files, Lazy: proj.Lazy, cache: cache, filter: filter, store: s.Store}, nil
}

// Materialized reports whether this mount wrote rel to disk (its state cache
// tracks it). A lazy file that was never downloaded is not.
func (ix *Index) Materialized(rel string) bool {
	_, ok := ix.cache[rel]
	return ok
}

// HasFolder reports whether the project holds a file below rel.
func (ix *Index) HasFolder(rel string) bool {
	for p := range ix.Files {
		if strings.HasPrefix(p, rel+"/") {
			return true
		}
	}
	return false
}

// DanglingPins are the pins that match no file of the project and nothing on
// disk under root: the path was deleted, or renamed in a way a pin cannot
// follow (followPinnedRenames). A new local file not journaled yet is not.
func (ix *Index) DanglingPins(root string) []string {
	var out []string
	for _, p := range ix.Lazy.Pinned {
		q := strings.Trim(p, "/")
		if q == "" || q == "." {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(q))); err == nil {
			continue
		}
		if _, ok := ix.Files[q]; !ok && !ix.HasFolder(q) {
			out = append(out, p)
		}
	}
	return out
}

// LazyCount is how many files of the project this mount keeps on the hub
// only, and their total size.
func (ix *Index) LazyCount() (n int, bytes int64) {
	for rel, fs := range ix.Files {
		if !ix.Materialized(rel) && ix.Lazy.Applies(rel, fs.Size) {
			n++
			bytes += fs.Size
		}
	}
	return n, bytes
}

// EnsureContent makes sure the store holds the content of rel's version
// want, fetching it from the remote when this device never held it, and
// marks it recently read for the cache's LRU. A cache hit makes no request.
func (s *Session) EnsureContent(ctx context.Context, rel string, want journal.FileState) error {
	if want.Blob == "" {
		return fmt.Errorf("%s has no content", rel)
	}
	if !s.Store.HasBlob(want.Blob) {
		// Never refused on want.Size: that is a peer's number (see
		// maxPullBytes). The fetch enforces the ceiling on the bytes it
		// actually reads and says TooLargeError when they run past it.
		if s.Backend == nil {
			return fmt.Errorf("%s is not downloaded on this device and the hub is unreachable", rel)
		}
		ok, cerr, abort := s.fetchOneBlobOverlay(ctx, journal.Op{Kind: journal.KindPut, Path: rel, Blob: want.Blob, Size: want.Size, Mode: want.Mode}, nil)
		if abort != nil {
			return abort
		}
		if tl := (*TooLargeError)(nil); errors.As(cerr, &tl) {
			tl.Path = rel
			return tl
		}
		if cerr != nil {
			return cerr
		}
		if !ok || !s.Store.HasBlob(want.Blob) {
			return fmt.Errorf("could not download %s from the hub", rel)
		}
	}
	// The blob's mtime is the LRU clock (store.EvictLazyBlobs). Touching only
	// ever makes a blob look younger, which no prune rule reads as "remove".
	now := time.Now()
	_ = os.Chtimes(s.Store.BlobPath(want.Blob), now, now)
	return nil
}

// TooLargeError is a file over the download ceiling (MaxDownloadBytes) that
// this device does not hold. Sync skips such a file; reading it takes the
// explicit override.
type TooLargeError struct {
	Path string
	Size int64
}

// Error names no command: the CLI and the Mac app each say how to override.
func (e *TooLargeError) Error() string {
	return fmt.Sprintf("%q is larger than this device downloads (%d MiB)", e.Path, maxPullBytes>>20)
}

// TooLarge lists the files over the download ceiling whose current version
// this mount has not written to disk (sorted), and their total size: what
// sync skips on this device until `bdrive open --allow-large`. A held blob
// is judged by its real bytes (it is never too large: it needs no download);
// otherwise the journaled size is all there is to go on, so this is a
// report, never a refusal — and on an eager device sync fetches an
// over-declared honest file, which then drops off the list.
func (ix *Index) TooLarge() (paths []string, bytes int64) {
	for rel, fs := range ix.Files {
		if fs.Size <= maxPullBytes {
			continue // the cheap test first: a stat only for oversized files
		}
		if c, ok := ix.cache[rel]; ok && c.Blob == fs.Blob {
			continue // on disk at this version
		}
		if ix.store != nil && ix.store.HasBlob(fs.Blob) {
			// Held: the real bytes are here (a read, or a fetch that
			// landed — so whatever another device journaled as the size,
			// they fit), and open needs no download.
			continue
		}
		paths = append(paths, rel)
		bytes += fs.Size
	}
	slices.Sort(paths)
	return paths, bytes
}

// Source says where Open found a file's bytes.
type Source string

const (
	FromDisk  Source = "disk"  // the working file (may hold unsynced edits)
	FromCache Source = "cache" // the local blob store, no request
	FromHub   Source = "hub"   // fetched now, and cached
)

// Open returns rel's current content: the working file when it is on disk,
// else the blob of the version the journals fold to — from the local store,
// or fetched from the hub and kept there.
func (s *Session) Open(ctx context.Context, ix *Index, rel string) (io.ReadCloser, Source, error) {
	if !journal.SafePath(rel) || neverSync(rel) {
		return nil, "", fmt.Errorf("%s: not a path in this project", rel)
	}
	// Only what this project syncs is readable here: never a file the
	// ignore rules or scope exclude (a local .env), never one inside a nested
	// project (its own project's business). A project file not journaled yet
	// is still readable — it is on its way up.
	want, indexed := ix.Files[rel]
	diskOK := true
	if ix.filter != nil {
		if ix.filter.Skip(rel) || ix.filter.underMountOnDisk(rel) {
			return nil, "", fmt.Errorf("%s: not a file this project syncs", rel)
		}
		// The disk copy is served only if this device would upload it. A
		// path its accepted rules exclude is local-only (a .env a teammate's
		// widened rules also name): serve the journaled version, never the
		// local bytes.
		diskOK = !ix.filter.SkipUp(rel)
	}
	if !diskOK && !indexed {
		return nil, "", fmt.Errorf("%s: not a file this project syncs", rel)
	}
	abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
	if diskOK {
		if f, _, err := store.OpenRegularUnderRoot(s.Folder, abs); err == nil {
			return f, FromDisk, nil
		}
	}
	ok := indexed
	if !ok {
		return nil, "", fmt.Errorf("%s: no such file", rel)
	}
	src := FromCache
	if !s.Store.HasBlob(want.Blob) {
		src = FromHub
	}
	if err := s.EnsureContent(ctx, rel, want); err != nil {
		return nil, "", err
	}
	f, err := s.Store.OpenBlob(want.Blob)
	if err != nil {
		return nil, "", err
	}
	return f, src, nil
}

// Writable reports why a write at rel would never sync from this device, or
// nil: excluded by the ignore rules or scope, under a folder the hub made
// read-only (the next cycle reverts it), or under a folder this account
// cannot read. The local MCP refuses such a write up front instead of
// reporting a success that silently never reaches anyone.
func (s *Session) Writable(rel string) error {
	if neverSync(rel) {
		return fmt.Errorf("%s: BearDrive never syncs this path", rel)
	}
	proj, _, err := config.LoadProject(s.Folder)
	if err != nil {
		return err
	}
	filter, err := loadFilter(s.Folder, proj.Include)
	if err != nil {
		return fmt.Errorf("load %s: %w", IgnoreFile, err)
	}
	st, err := s.Store.LoadSync()
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	filter.AcceptRules(st.IgnoreAccepted)
	switch {
	case filter.underMountOnDisk(rel):
		return fmt.Errorf("%s is inside another project synced here; change it from that project", rel)
	case filter.SkipUp(rel):
		return fmt.Errorf("%s is excluded from syncing here (see %s and this project's scope)", rel, IgnoreFile)
	case underAny(rel, sanePrefixes(st.Denied)):
		return fmt.Errorf("%s is in a folder you cannot access", rel)
	case underAny(rel, sanePrefixes(st.ReadOnly)):
		return fmt.Errorf("%s is in a read-only folder; your change would be reverted", rel)
	}
	return nil
}

// Quarantine adds sha to the refused contents of rel (store.Quarantine), or
// with release removes exactly that sha — never another writer's entry for
// the same path. The caller holds the volume flock, which orders this
// against every scan.
func (s *Session) Quarantine(rel, sha string, release bool) error {
	q, err := s.Store.LoadQuarantine(s.mountID())
	if err != nil {
		return err
	}
	set := q[rel]
	if release {
		i := slices.Index(set, sha)
		if i < 0 {
			return nil
		}
		set = slices.Delete(set, i, i+1)
	} else if !slices.Contains(set, sha) {
		set = append(set, sha)
	}
	if len(set) == 0 {
		delete(q, rel)
	} else {
		q[rel] = set
	}
	return s.Store.SaveQuarantine(s.mountID(), q)
}

// MountKey is the key this session's per-mount state is stored under.
func (s *Session) MountKey() string { return s.mountID() }
