package syncer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

// Free is the reverse of Hydrate: it takes a clean, synced file off disk so
// lazy mode keeps it on the hub again, and it never journals anything. Once
// the file leaves the state cache, lazyUnmaterialized holds for it, so its
// absence is never a delete and a peer's later edit stays on the hub.
//
// Editors and agents do not take the volume flock, so the size+mtime check
// alone could race a save. Under the flock, per file:
//  1. record the free (freeing-<mount>.json), then rename the file to
//     .bdrive-tmp-free-<rel-hash> beside it — the scanner skips the prefix,
//     and a save after this lands at the real path;
//  2. re-hash the aside copy — or, when it is the very file Free hashed
//     before taking the flock (same inode, size and mtime), take that hash,
//     so freeing a multi-GB file never stalls the daemon for a read of it;
//     if the real path came back, or the aside's
//     bytes are not the cached blob, or it changed after the hash (a writer
//     with an open fd), put the bytes back (a recreated real path wins; the
//     aside becomes a conflict copy unless it is the pushed blob) and refuse;
//  3. drop the cache entry, then unlink the aside, then clear the record.
//
// A crash leaves the record, and recoverFrees (run by every Cycle before its
// scan) finishes or undoes it: before the cache drop the bytes go back to
// the real path, so the scan never mints a delete; after it they are a
// pushed blob and the aside is removed.

const freeAsidePrefix = ".bdrive-tmp-free-"

// Steps Free reports to freeHook (tests inject writes and crashes there).
const (
	freeStepPrehash = "prehash" // hashed before the flock (abs only)
	freeStepChecked = "checked" // fingerprint checked, nothing moved yet
	freeStepAside   = "aside"   // renamed aside
	freeStepHashed  = "hashed"  // aside re-hashed
	freeStepDropped = "dropped" // cache entry dropped, aside not unlinked
)

var freeHook func(step, abs, aside string) error

// FreeResult is one file's outcome.
type FreeResult struct {
	Path   string
	Size   int64
	Freed  bool
	Reason string // why it stays on disk, when not freed
	Small  bool   // kept only because small files always stay local
}

// Free takes files, or every file under a folder ("" is the project root),
// off disk. A refused file is a result with a Reason, not an error; an error
// is a path the project does not hold, lazy mode being off, or I/O.
func (s *Session) Free(paths []string) ([]FreeResult, error) {
	pre := s.prehashFrees(paths)
	unlock, err := s.Store.Lock()
	if err != nil {
		return nil, fmt.Errorf("lock volume: %w", err)
	}
	defer unlock()
	proj, _, err := config.LoadProject(s.Folder)
	if err != nil {
		return nil, err
	}
	if !proj.Lazy.Enabled {
		// The next cycle would download a freed file straight back.
		return nil, errors.New("lazy mode is off here, so every file downloads again; turn it on first (bdrive lazy on)")
	}
	s.recoverFrees()
	st, err := s.Store.LoadSync()
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	pushedSeq := s.effectivePushedSeq(st)
	mount := s.mountID()

	var out []FreeResult
	for _, rel := range paths {
		rel = strings.Trim(rel, "/")
		if rel != "" && (!journal.SafePath(rel) || neverSync(rel)) {
			return out, fmt.Errorf("%s: not a file this project syncs", rel)
		}
		if _, ok, err := s.Store.CacheAt(mount, rel); err != nil {
			return out, err
		} else if ok {
			r, err := s.freeOne(rel, proj.Lazy, pushedSeq, pre)
			if err != nil {
				return out, err
			}
			out = append(out, r)
			continue
		}
		var sub map[string]store.CachedFile
		if rel == "" {
			sub, err = s.Store.LoadCacheReadOnly(mount)
		} else {
			sub, err = s.Store.Subtree(mount, rel)
		}
		if err != nil {
			return out, err
		}
		if len(sub) == 0 {
			if win, ok, err := s.Store.LookupWinner(rel); err != nil {
				return out, err
			} else if ok && win.Kind == journal.KindPut {
				out = append(out, FreeResult{Path: rel, Size: win.Size, Reason: "not on this device (it is already on the hub)"})
				continue
			}
			if ix, err := s.LoadIndex(); err == nil && (rel == "" || ix.HasFolder(rel)) {
				continue // a folder with nothing on disk: nothing to free
			}
			return out, fmt.Errorf("%s: no such file in the project", rel)
		}
		files := make([]string, 0, len(sub))
		for p, c := range sub {
			if c.Link == "" && !strings.Contains(filepath.Base(p), conflictMarker) {
				files = append(files, p)
			}
		}
		slices.Sort(files)
		for _, p := range files {
			r, err := s.freeOne(p, proj.Lazy, pushedSeq, pre)
			if err != nil {
				return out, err
			}
			out = append(out, r)
		}
	}
	return out, nil
}

// prehashed is a file Free hashed before taking the flock, and its stat
// after that hash.
type prehashed struct {
	sum string
	fi  os.FileInfo
}

// prehashFrees hashes, without the volume flock, every file Free is about
// to consider, so the read of a big file never holds up the daemon's cycles.
// It is only a hint: anything it cannot read, or that moved while it read,
// is left out and freeOne hashes it under the flock as before.
func (s *Session) prehashFrees(paths []string) map[string]prehashed {
	proj, _, err := config.LoadProject(s.Folder)
	if err != nil || !proj.Lazy.Enabled {
		return nil
	}
	mount := s.mountID()
	out := map[string]prehashed{}
	for _, rel := range paths {
		rel = strings.Trim(rel, "/")
		if rel != "" && (!journal.SafePath(rel) || neverSync(rel)) {
			continue
		}
		var sub map[string]store.CachedFile
		if c, ok, err := s.Store.CacheAt(mount, rel); err == nil && ok {
			sub = map[string]store.CachedFile{rel: c}
		} else if rel == "" {
			sub, _ = s.Store.LoadCacheReadOnly(mount)
		} else {
			sub, _ = s.Store.Subtree(mount, rel)
		}
		for p, c := range sub {
			if c.Link != "" || strings.Contains(filepath.Base(p), conflictMarker) || !proj.Lazy.Applies(p, c.Size) {
				continue
			}
			abs := filepath.Join(s.Folder, filepath.FromSlash(p))
			fi1, err := os.Lstat(abs)
			if err != nil || !cachedPathMatches(abs, fi1, c) {
				continue
			}
			sum, err := hashFileUnderRoot(s.Folder, abs)
			if err != nil || sum != c.Blob {
				continue
			}
			fi2, err := os.Lstat(abs)
			if err != nil || !sameStat(fi1, fi2) {
				continue
			}
			out[p] = prehashed{sum: sum, fi: fi2}
			_ = freeAt(freeStepPrehash, abs, "")
		}
	}
	return out
}

// sameStat: one file (inode), unchanged size and mtime.
func sameStat(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

// freeOne runs the steps for one tracked file. The caller holds the flock.
func (s *Session) freeOne(rel string, lazy config.Lazy, pushedSeq int64, pre map[string]prehashed) (FreeResult, error) {
	mount := s.mountID()
	c, _, err := s.Store.CacheAt(mount, rel)
	if err != nil {
		return FreeResult{}, err
	}
	r := FreeResult{Path: rel, Size: c.Size}
	refuse := func(why string) (FreeResult, error) { r.Reason = why; return r, nil }
	abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
	switch {
	case c.Link != "":
		return refuse("links always stay on disk")
	case strings.Contains(filepath.Base(abs), conflictMarker):
		return refuse("conflict copies always stay on disk (delete it once you have merged it)")
	case lazy.IsPinned(rel):
		return refuse("pinned (bdrive unpin it first)")
	case !lazy.Applies(rel, c.Size):
		r.Small = true
		return refuse(fmt.Sprintf("small files (up to %d KiB) always stay on disk", lazy.MaxBytes()>>10))
	}
	fi, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		return refuse("deleted on this device; the next sync records it")
	}
	if err != nil || !cachedPathMatches(abs, fi, c) {
		return refuse("changed since the last sync; sync it first")
	}
	win, found, err := s.Store.LookupWinner(rel)
	if err != nil {
		return FreeResult{}, err
	}
	if !found || win.Kind != journal.KindPut || win.Link != "" || win.Blob != c.Blob {
		return refuse("not the project's current version yet; run bdrive sync")
	}
	if win.Device == s.Device.ID && win.Seq > pushedSeq {
		return refuse("not on the hub yet; run bdrive sync")
	}
	aside := freeAside(abs, rel)
	if err := freeAt(freeStepChecked, abs, aside); err != nil {
		return r, err
	}

	// 1. Record, then rename aside.
	if err := s.setFreeing(rel, c.Blob); err != nil {
		return FreeResult{}, err
	}
	if err := os.Rename(abs, aside); err != nil {
		s.clearFreeing(rel)
		return refuse("changed while freeing; try again")
	}
	if err := freeAt(freeStepAside, abs, aside); err != nil {
		return r, err
	}

	// 2. Re-hash, and check nothing moved.
	before, _ := os.Lstat(aside)
	var sum string
	var herr error
	if p, ok := pre[rel]; ok && before != nil && sameStat(p.fi, before) {
		// The aside is the file prehashFrees read, untouched since: a rename
		// keeps the inode, and any write moves the mtime.
		// ponytail: trusts size+mtime+inode like the scanner does; a writer
		// that restores the mtime after an equal-size write slips past.
		sum = p.sum
	} else {
		sum, herr = hashFileUnderRoot(s.Folder, aside)
	}
	if err := freeAt(freeStepHashed, abs, aside); err != nil {
		return r, err
	}
	after, aerr := os.Lstat(aside)
	changed := herr != nil || aerr != nil || before == nil || sum != c.Blob ||
		after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime())
	if _, err := os.Lstat(abs); err == nil {
		// A save landed at the real path. It wins; the scan journals it.
		if changed {
			err = s.putBackOrAside(aside, rel, true)
		} else {
			err = os.Remove(aside) // its bytes are the pushed blob
		}
		if err != nil {
			return FreeResult{}, err
		}
		s.clearFreeing(rel)
		return refuse("changed while freeing; kept the new version")
	}
	if changed {
		if err := s.putBackOrAside(aside, rel, false); err != nil {
			return FreeResult{}, err
		}
		s.clearFreeing(rel)
		return refuse("changed while freeing; kept the new version")
	}

	// 3. Drop the cache entry, then unlink.
	if err := s.Store.ApplyCacheDelta(mount, nil, []string{rel}); err != nil {
		if perr := s.putBackOrAside(aside, rel, false); perr != nil {
			log.Printf("beardrive: free %s: %v", rel, perr)
		}
		s.clearFreeing(rel)
		return FreeResult{}, err
	}
	if err := freeAt(freeStepDropped, abs, aside); err != nil {
		return r, err
	}
	// A writer holding an open fd may have written into the aside since the
	// last stat (the cache write sat in between): put it back instead. The
	// path is untracked now, so the next scan journals it as an edit.
	if last, err := os.Lstat(aside); err == nil && (last.Size() != after.Size() || !last.ModTime().Equal(after.ModTime())) {
		if err := s.putBackOrAside(aside, rel, false); err != nil {
			return FreeResult{}, err
		}
		s.clearFreeing(rel)
		return refuse("changed while freeing; kept the new version")
	}
	if err := os.Remove(aside); err != nil && !os.IsNotExist(err) {
		return FreeResult{}, err // the record stays; the next cycle removes it
	}
	s.clearFreeing(rel)
	r.Freed = true
	return r, nil
}

func freeAt(step, abs, aside string) error {
	if freeHook == nil {
		return nil
	}
	return freeHook(step, abs, aside)
}

func freeAside(abs, rel string) string {
	h := sha256.Sum256([]byte(rel))
	return filepath.Join(filepath.Dir(abs), freeAsidePrefix+hex.EncodeToString(h[:8]))
}

// putBackOrAside moves aside back to rel — never over a file that is there
// now (link, not rename) — or, when rel is taken (or toConflict), to a
// conflict copy beside it, which is visible and syncs.
func (s *Session) putBackOrAside(aside, rel string, toConflict bool) error {
	abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
	if !toConflict {
		err := putBack(aside, abs)
		if err == nil || !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	cp := conflictName(rel, s.Device.Name, time.Now())
	return putBack(aside, filepath.Join(s.Folder, filepath.FromSlash(cp)))
}

// putBack renames src to dst only if dst does not exist.
func putBack(src, dst string) error {
	err := os.Link(src, dst)
	if err == nil {
		return os.Remove(src)
	}
	if errors.Is(err, fs.ErrExist) {
		return err
	}
	// No hard links here (some filesystems): check, then rename.
	if _, serr := os.Lstat(dst); !os.IsNotExist(serr) {
		return fs.ErrExist
	}
	return os.Rename(src, dst)
}

// The free record: rel → the cached blob, for every free in progress.

func (s *Session) freeRecordPath() string {
	return filepath.Join(s.Store.Dir(), "freeing-"+s.mountID()+".json")
}

func (s *Session) loadFreeing() map[string]string {
	m := map[string]string{}
	if b, err := os.ReadFile(s.freeRecordPath()); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

func (s *Session) saveFreeing(m map[string]string) error {
	if len(m) == 0 {
		if err := os.Remove(s.freeRecordPath()); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return store.WriteFileAtomic(s.freeRecordPath(), b, 0o600)
}

func (s *Session) setFreeing(rel, blob string) error {
	m := s.loadFreeing()
	m[rel] = blob
	return s.saveFreeing(m)
}

func (s *Session) clearFreeing(rel string) {
	m := s.loadFreeing()
	delete(m, rel)
	if err := s.saveFreeing(m); err != nil {
		log.Printf("beardrive: free record: %v", err)
	}
}

// recoverFrees finishes or undoes a Free a crash interrupted. The caller
// holds the volume flock; Cycle runs it before the scan, so a cached file
// sitting aside is back at its path before the scan could read its absence
// as a delete. It never loses bytes: an aside is removed only when it is the
// recorded blob, which Free checked is on the hub; anything else goes back
// to its path, or to a conflict copy when that path is taken.
func (s *Session) recoverFrees() {
	m := s.loadFreeing()
	if len(m) == 0 {
		return
	}
	for rel, blob := range m {
		if !journal.SafePath(rel) {
			delete(m, rel)
			continue
		}
		abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
		aside := freeAside(abs, rel)
		if _, err := os.Lstat(aside); os.IsNotExist(err) {
			delete(m, rel) // never renamed, or already done
			continue
		}
		sum, err := hashFileUnderRoot(s.Folder, aside)
		if err != nil {
			log.Printf("beardrive: recover free of %s: %v", rel, err)
			continue
		}
		_, tracked, err := s.Store.CacheAt(s.mountID(), rel)
		if err != nil {
			continue
		}
		_, absErr := os.Lstat(abs)
		switch {
		case sum == blob && (!tracked || absErr == nil):
			// Freed (cache dropped), or a newer save took the path: the
			// aside is the pushed blob.
			err = os.Remove(aside)
		default:
			err = s.putBackOrAside(aside, rel, false)
		}
		if err != nil {
			log.Printf("beardrive: recover free of %s: %v", rel, err)
			continue
		}
		delete(m, rel)
	}
	if err := s.saveFreeing(m); err != nil {
		log.Printf("beardrive: free record: %v", err)
	}
}
