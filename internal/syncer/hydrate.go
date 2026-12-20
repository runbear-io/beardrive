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
// It takes the volume flock, so it never interleaves with a Cycle's scan, and
// it writes only a path that is absent from disk: materialize's gates leave a
// file that appeared meanwhile alone (or adopt it when identical), and the
// next scan journals a differing one as a local edit.
func (s *Session) Hydrate(ctx context.Context, paths []string) (out []HydrateResult, err error) {
	unlock, err := s.Store.Lock()
	if err != nil {
		return nil, fmt.Errorf("lock volume: %w", err)
	}
	defer unlock()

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
		if !journal.SafePath(rel) || neverSync(rel) || filter.Skip(rel) || s.deniedPath(rel) {
			return out, fmt.Errorf("%s: not a file this project syncs", rel)
		}
		win, found, err := s.Store.LookupWinner(rel)
		if err != nil {
			return out, err
		}
		if !found || win.Kind != journal.KindPut || win.Link != "" || win.Blob == "" {
			return out, fmt.Errorf("%s: no such file in the project", rel)
		}
		if c, tracked, err := s.Store.CacheAt(mount, rel); err != nil {
			return out, err
		} else if tracked {
			// Tracked means this mount wrote or scanned it: on disk, or
			// deleted locally — which the next scan journals; never undo it.
			ov.base[rel] = c
			out = append(out, HydrateResult{rel, AlreadyLocal})
			continue
		}
		want := journal.FileState{Blob: win.Blob, Size: win.Size, Mode: win.Mode}
		if err := s.EnsureContent(ctx, rel, want); err != nil {
			return out, err
		}
		if _, err := s.materializeFileOverlay(ctx, rel, want, ov, nil); err != nil {
			return out, err
		}
		if _, ok := ov.get(rel); ok {
			out = append(out, HydrateResult{rel, Hydrated})
			continue
		}
		if _, err := os.Lstat(filepath.Join(s.Folder, filepath.FromSlash(rel))); err == nil {
			out = append(out, HydrateResult{rel, LocalDiffers})
			continue
		}
		return out, fmt.Errorf("%s: could not write it (try again)", rel)
	}
	return out, nil
}
