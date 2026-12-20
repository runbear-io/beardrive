package syncer

import (
	"log"
	"slices"
	"strings"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

// followPinnedRenames moves a lazy pin to where a teammate renamed its file
// or folder. A rename reaches this device as a pulled delete of the old path
// and a put of the new one carrying the same blob (a device's scan, or the
// hub's MCP move), so a pin is rewritten when every file it held, as this
// mount last wrote it, is gone from the fold and the same bytes now sit at
// one new place. Anything less certain — a partial move, a copy that kept the
// original, bytes landing at two places — leaves the pin alone.
//
// It runs after the fold and before backfill, so the same cycle fetches and
// writes the file at its new path. It never journals anything: pins are this
// device's setting and do not sync.
func (s *Session) followPinnedRenames(pulled []journal.Op, ov *cacheOverlay, target map[string]journal.FileState) {
	if !s.lazy.Enabled || len(s.lazy.Pinned) == 0 || len(pulled) == 0 {
		return
	}
	// The new paths this pull put, by blob.
	putAt := map[string][]string{}
	for _, op := range pulled {
		if op.Kind != journal.KindPut || op.Blob == "" || op.Link != "" {
			continue
		}
		if w, ok := target[op.Path]; ok && w.Blob == op.Blob && !slices.Contains(putAt[op.Blob], op.Path) {
			putAt[op.Blob] = append(putAt[op.Blob], op.Path)
		}
	}
	if len(putAt) == 0 {
		return
	}
	// A folder pin is judged over every file under it, so a narrow cycle
	// (whose overlay and fold hold only the paths it touched) widens to the
	// whole mount first — only when a pulled delete lands under a pin.
	if s.partial != nil {
		for _, op := range pulled {
			if op.Kind == journal.KindDelete && s.lazy.IsPinned(op.Path) {
				full, err := s.Store.ReplayFoldReadOnly()
				if err != nil || s.expandOverlay(ov) != nil {
					return
				}
				target = full.Target
				break
			}
		}
	}
	moved := map[string]string{}
	for _, pin := range s.lazy.Pinned {
		if p := strings.Trim(pin, "/"); p != "" && p != "." {
			if to := pinRenamedTo(p, ov, target, putAt); to != "" {
				moved[pin] = to
			}
		}
	}
	if len(moved) == 0 {
		return
	}
	proj, ok, err := config.LoadProject(s.Folder)
	if err != nil || !ok {
		return
	}
	for i, p := range proj.Lazy.Pinned {
		if to, ok := moved[p]; ok {
			proj.Lazy.Pinned[i] = to
		}
	}
	slices.Sort(proj.Lazy.Pinned)
	proj.Lazy.Pinned = slices.Compact(proj.Lazy.Pinned)
	if _, err := config.SaveProject(s.Folder, proj); err != nil {
		log.Printf("beardrive: could not move a pin after a rename: %v", err)
		return
	}
	s.lazy = proj.Lazy
}

// pinRenamedTo is where pin p (a file, or a folder of files) went, or "".
func pinRenamedTo(p string, ov *cacheOverlay, target map[string]journal.FileState, putAt map[string][]string) string {
	// A file pin: one tracked file, gone, its bytes put at exactly one path.
	if c, ok := ov.get(p); ok {
		if _, still := target[p]; still || c.Blob == "" || len(putAt[c.Blob]) != 1 {
			return ""
		}
		return putAt[c.Blob][0]
	}
	// A folder pin: every tracked file under it is gone and reappears under
	// one new folder with the same name below it.
	to, n := "", 0
	broken := false
	ov.forEach(func(rel string, c store.CachedFile) {
		if broken || !strings.HasPrefix(rel, p+"/") {
			return
		}
		n++
		sub := rel[len(p):] // "/x"
		if _, still := target[rel]; still || c.Blob == "" {
			broken = true
			return
		}
		var hit string
		for _, np := range putAt[c.Blob] {
			if strings.HasSuffix(np, sub) && len(np) > len(sub) && (to == "" || np == to+sub) {
				if hit != "" {
					broken = true // two candidates: ambiguous
					return
				}
				hit = np
			}
		}
		if hit == "" {
			broken = true
			return
		}
		to = hit[:len(hit)-len(sub)]
	})
	if broken || n == 0 || to == p {
		return ""
	}
	return to
}
