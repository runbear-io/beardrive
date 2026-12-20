package syncer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

// HydrateState says what Hydrate did with one path.
type HydrateState string

const (
	// Hydrated: the project's version was written to disk and is now tracked.
	Hydrated HydrateState = "downloaded"
	// AlreadyLocal: the file was already on disk and tracked; nothing written.
	AlreadyLocal HydrateState = "on disk"
	// LocalDiffers: a file this mount does not track sits at the path with
	// other content. It is left alone; the next scan journals it as an edit.
	LocalDiffers HydrateState = "local file kept"
	// DeletedLocally: this mount tracks the file but it is gone from disk —
	// a local delete the next scan journals. Never written back.
	DeletedLocally HydrateState = "deleted locally"
)

// HydrateResult is one path's outcome.
type HydrateResult struct {
	Path  string
	State HydrateState
}

// Hydrate puts files lazy mode keeps on the hub onto disk: it fetches each
// path's current version, writes it with materialize's own writer and records
// the cache entry, so from then on the file syncs like any other (peer
// updates land, local edits journal). It never journals anything.
//
// The download runs with the volume flock RELEASED — a multi-GB open must
// not stall the daemon's cycles or the prompt hook's pull. Blobs are
// content-addressed, so fetching outside the lock is safe. Only the write
// takes the flock, and it re-reads the winner there: if a pull moved it to
// content not downloaded yet, that path goes round again.
//
// Under the lock it writes only a path this mount does not track and that is
// absent from disk: materialize's gates leave a file that appeared meanwhile
// alone (or adopt it when identical), and the next scan journals a differing
// one as a local edit. A tracked path is never touched.
func (s *Session) Hydrate(ctx context.Context, paths []string) ([]HydrateResult, error) {
	proj, _, err := config.LoadProject(s.Folder)
	if err != nil {
		return nil, err
	}
	filter, err := loadFilter(s.Folder, proj.Include)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", IgnoreFile, err)
	}
	st, err := s.Store.LoadSync()
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	filter.AcceptRules(st.IgnoreAccepted)
	denied := sanePrefixes(st.Denied)
	for _, rel := range paths {
		if !journal.SafePath(rel) || neverSync(rel) || filter.Skip(rel) || underAny(rel, denied) {
			return nil, fmt.Errorf("%s: not a file this project syncs", rel)
		}
	}
	done := map[string]HydrateState{}
	pending := paths
	for round := 0; len(pending) > 0; round++ {
		if round == 3 {
			return results(paths, done), fmt.Errorf("%s keeps changing on the hub while downloading; try again", pending[0])
		}
		// 1. Download, unlocked.
		for _, rel := range pending {
			if _, tracked, err := s.Store.CacheAt(s.mountID(), rel); err != nil {
				return results(paths, done), err
			} else if tracked {
				continue // decided under the lock; nothing to fetch
			}
			want, err := s.hydrateWinner(rel)
			if err != nil {
				return results(paths, done), err
			}
			if err := s.EnsureContent(ctx, rel, want); err != nil {
				return results(paths, done), err
			}
		}
		// 2. Write, locked.
		if pending, err = s.hydrateWrite(ctx, pending, done); err != nil {
			return results(paths, done), err
		}
	}
	return results(paths, done), nil
}

func results(paths []string, done map[string]HydrateState) []HydrateResult {
	out := make([]HydrateResult, 0, len(paths))
	for _, rel := range paths {
		if st, ok := done[rel]; ok {
			out = append(out, HydrateResult{rel, st})
		}
	}
	return out
}

// hydrateWinner is rel's current version as the local fold has it.
func (s *Session) hydrateWinner(rel string) (journal.FileState, error) {
	win, found, err := s.Store.LookupWinner(rel)
	if err != nil {
		return journal.FileState{}, err
	}
	if !found || win.Kind != journal.KindPut || win.Link != "" || win.Blob == "" {
		return journal.FileState{}, fmt.Errorf("%s: no such file in the project", rel)
	}
	return journal.FileState{Blob: win.Blob, Size: win.Size, Mode: win.Mode}, nil
}

// hydrateWrite is Hydrate's locked step. It returns the paths whose winner
// moved to content the store does not hold, for another download round.
func (s *Session) hydrateWrite(ctx context.Context, paths []string, done map[string]HydrateState) (again []string, err error) {
	unlock, err := s.Store.Lock()
	if err != nil {
		return nil, fmt.Errorf("lock volume: %w", err)
	}
	defer unlock()
	// Re-read the scope under the lock: it is what materialize's gates use.
	st, err := s.Store.LoadSync()
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	s.readOnly, s.denied = sanePrefixes(st.ReadOnly), sanePrefixes(st.Denied)
	s.noInbound = true // an open is not a teammate's change
	defer func() { s.noInbound = false }()

	mount := s.mountID()
	ov := newCacheOverlay(map[string]store.CachedFile{})
	// Record what was written even when a later path fails. (Were this lost,
	// the next scan would still re-cache each file with no op: §2.4.)
	defer func() {
		if ov.dirty() {
			if serr := s.Store.ApplyCacheDelta(mount, ov.puts, nil); serr != nil && err == nil {
				err = serr
			}
		}
	}()
	for _, rel := range paths {
		if s.deniedPath(rel) {
			return again, fmt.Errorf("%s: not a file this project syncs", rel)
		}
		abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
		if c, tracked, err := s.Store.CacheAt(mount, rel); err != nil {
			return again, err
		} else if tracked {
			// Tracked means this mount wrote or scanned it: on disk, or
			// deleted locally — which the next scan journals; never undo it.
			ov.base[rel] = c
			done[rel] = AlreadyLocal
			if _, err := os.Lstat(abs); os.IsNotExist(err) {
				done[rel] = DeletedLocally
			}
			continue
		}
		want, err := s.hydrateWinner(rel)
		if err != nil {
			return again, err
		}
		if !s.Store.HasBlob(want.Blob) {
			again = append(again, rel) // a pull moved it, or the cache evicted it
			continue
		}
		if _, err := s.materializeFileOverlay(ctx, rel, want, ov, nil); err != nil {
			return again, err
		}
		if _, ok := ov.get(rel); ok {
			done[rel] = Hydrated
			continue
		}
		if _, err := os.Lstat(abs); err == nil {
			done[rel] = LocalDiffers
			continue
		}
		return again, fmt.Errorf("%s: could not write it (try again)", rel)
	}
	return again, nil
}
