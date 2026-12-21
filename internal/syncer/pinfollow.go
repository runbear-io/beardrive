package syncer

import (
	"log"
	"slices"
	"strings"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
)

// pinnedBlobs is the blob of every tracked file under a lazy pin as this
// mount held it when the cycle began: the overlay's base, which the scan and
// pull never edit (they write puts and deletes on top), so a rename made on
// this device is still visible here after the scan. It walks the cache only
// when ops delete a pinned path — the one way a pin can be left behind — so
// a cycle that touched no pin costs one pass over its own ops.
func (s *Session) pinnedBlobs(ov *cacheOverlay, ops []journal.Op) map[string]string {
	if !s.lazy.Enabled || s.partial != nil || ov == nil {
		return nil
	}
	var pins config.Lazy // the pins a rename can move: never the root
	for _, p := range s.lazy.Pinned {
		if q := strings.Trim(p, "/"); q != "" && q != "." {
			pins.Pinned = append(pins.Pinned, q)
		}
	}
	touched := false
	for _, op := range ops {
		if op.Kind == journal.KindDelete && pins.IsPinned(op.Path) {
			touched = true
			break
		}
	}
	// ponytail: a pin is re-checked only in the cycle whose ops delete
	// under it. One left behind with no such delete now (the delete was
	// committed by an earlier targeted cycle, where pins never act) is never
	// followed; DanglingPins reports it in `bdrive pin` and status. Re-check
	// pins against the fold on full cycles if that case ever shows up.
	if !touched {
		return nil
	}
	out := map[string]string{}
	for rel, c := range ov.base {
		if c.Blob != "" && pins.IsPinned(rel) {
			out[rel] = c.Blob
		}
	}
	return out
}

// followPinnedRenames moves a lazy pin to where its file or folder was
// renamed — by a teammate (pulled ops) or on this device (this cycle's scan).
// A rename is a delete of the old path and a put of the new one carrying the
// old bytes, so a pin is rewritten when every file it held (before, from
// pinnedBlobs) is gone from the fold and each one's old bytes were put at one
// new place in ops. The new path may since hold an edit (rename, then edit
// before this device pulled): the put of the old bytes is what identifies it.
// Anything less certain — a copy that kept the original, a partial move,
// bytes landing at two places, a rename and edit inside one scan — leaves the
// pin alone and logs it; `bdrive pin` and `bdrive status` then show the pin
// as matching no file.
//
// It runs after the fold and before backfill, so the same cycle fetches and
// writes the file at its new path. It never journals anything: pins are this
// device's setting and do not sync. It never runs in a targeted cycle (whose
// fold and overlay hold only the paths it touched): judging a folder there
// would need the whole mount, and widening the overlay without the fold
// would let materialize unlink every clean file outside the narrow set.
func (s *Session) followPinnedRenames(before map[string]string, ops []journal.Op, target map[string]journal.FileState) {
	if s.partial != nil || len(before) == 0 || len(ops) == 0 {
		return
	}
	putAt := map[string][]string{} // old bytes → new paths still in the fold
	for _, op := range ops {
		if op.Kind != journal.KindPut || op.Blob == "" || op.Link != "" {
			continue
		}
		if _, live := target[op.Path]; live && before[op.Path] == "" && !slices.Contains(putAt[op.Blob], op.Path) {
			putAt[op.Blob] = append(putAt[op.Blob], op.Path)
		}
	}
	moved := map[string]string{}
	for _, pin := range s.lazy.Pinned {
		p := strings.Trim(pin, "/")
		if p == "" || p == "." {
			continue
		}
		to, gone := pinRenamedTo(p, before, target, putAt)
		if to != "" {
			moved[pin] = to
		} else if gone {
			log.Printf("beardrive: pinned %q left the project and could not be followed (renamed and edited at once, or deleted); `bdrive pin` lists it", p)
		}
	}
	if len(moved) == 0 {
		return
	}
	// ponytail: read-modify-write with no lock; a `bdrive pin` landing in the
	// same instant can be lost. Lock config.json if that ever shows up.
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
// gone reports that everything p held left the fold, followed or not.
func pinRenamedTo(p string, before map[string]string, target map[string]journal.FileState, putAt map[string][]string) (to string, gone bool) {
	if b, ok := before[p]; ok { // a file pin
		if _, still := target[p]; still {
			return "", false
		}
		if len(putAt[b]) != 1 {
			return "", true
		}
		return putAt[b][0], true
	}
	// A folder pin: every file under it left and reappears under one new
	// folder with the same name below it.
	n := 0
	for rel, b := range before {
		if !strings.HasPrefix(rel, p+"/") {
			continue
		}
		n++
		if _, still := target[rel]; still {
			return "", false
		}
		sub := rel[len(p):] // "/x"
		hit := ""
		for _, np := range putAt[b] {
			if strings.HasSuffix(np, sub) && len(np) > len(sub) && (to == "" || np == to+sub) {
				if hit != "" {
					return "", true // two candidates: ambiguous
				}
				hit = np
			}
		}
		if hit == "" {
			return "", true
		}
		to = hit[:len(hit)-len(sub)]
	}
	if n == 0 || to == p {
		return "", n > 0
	}
	return to, true
}
