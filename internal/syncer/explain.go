package syncer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

// Entry is one line of the not-synced list. Path ends in "/" when a whole
// directory collapsed to a single line; Files is how many files it holds.
type Entry struct {
	Path   string
	Files  int
	Nested bool // syncs through its own project — not excluded
}

// IsDir reports whether the entry stands for a whole directory rather than a
// single file.
func (e Entry) IsDir() bool { return strings.HasSuffix(e.Path, "/") }

// Explain reports what the sync cycle would and would not send for a folder.
// It is a pure read: no Session, no volume lock, no network, no writes — the
// answer comes from the same walk the cycle itself uses, so it cannot drift.
//
// accepted is the ignore text this device has accepted (store.SyncState's
// IgnoreAccepted; "" when there is none). It is a parameter rather than
// something loadFilter finds for itself because the answer lives in the volume
// store and this function deliberately does not open one — but it has to be
// passed, because the scan applies it (Filter.SkipUp) and an explanation that
// omits it would report a peer's `!` rule as syncing a file the cycle will not
// send. That drift is the one thing this function exists not to have.
func Explain(folder string, include []string, accepted string) (synced []string, notSynced []Entry, err error) {
	// A fresh filter: addNestedMount mutates it during the walk, so this must
	// never be shared with a live cycle.
	filter, err := loadFilter(folder, include)
	if err != nil {
		return nil, nil, err
	}
	filter.AcceptRules(accepted)

	var skipped []string
	dirs := map[string]*Entry{}
	var dirOrder []string     // walk order: parents before children
	keep := map[string]bool{} // dir holds something that must stay visible
	count := map[string]int{} // files under a dir that do not sync

	err = walkFolder(folder, filter, func(abs, rel string, d fs.DirEntry, v verdict) error {
		switch v {
		case vSync, vSymlink:
			synced = append(synced, rel)
			for _, a := range ancestors(rel) {
				keep[a] = true
			}
		case vSkipFile:
			skipped = append(skipped, rel)
			for _, a := range ancestors(rel) {
				count[a]++
			}
		case vDescend:
			dirs[rel] = &Entry{Path: rel + "/"}
			dirOrder = append(dirOrder, rel)
		case vPruneDir:
			n := countFiles(abs)
			dirs[rel] = &Entry{Path: rel + "/", Files: n}
			dirOrder = append(dirOrder, rel)
			for _, a := range ancestors(rel) {
				count[a] += n
			}
		case vNested:
			// Not excluded — it syncs through its own project, so its files
			// are not counted as "do not sync" and its parents stay visible
			// rather than collapsing the annotation away.
			dirs[rel] = &Entry{Path: rel + "/", Nested: true}
			dirOrder = append(dirOrder, rel)
			for _, a := range ancestors(rel) {
				keep[a] = true
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}

	// Collapse: a directory with nothing to show individually prints as one
	// counted line, and everything under it is dropped. Parents come first in
	// walk order, so the topmost such directory wins.
	collapsed := map[string]bool{}
	for _, rel := range dirOrder {
		if keep[rel] || underCollapsed(rel, collapsed) {
			continue
		}
		collapsed[rel] = true
		e := dirs[rel]
		if !e.Nested && e.Files == 0 {
			e.Files = count[rel]
		}
		notSynced = append(notSynced, *e)
	}
	for _, rel := range skipped {
		if !underCollapsed(rel, collapsed) {
			notSynced = append(notSynced, Entry{Path: rel})
		}
	}

	sort.Strings(synced)
	sort.Slice(notSynced, func(i, j int) bool { return notSynced[i].Path < notSynced[j].Path })
	return synced, notSynced, nil
}

// NotSyncedFiles is how many files the not-synced list stands for: collapsed
// directories count their whole subtree, nested mounts count zero because
// they do sync — through their own project.
func NotSyncedFiles(notSynced []Entry) int {
	n := 0
	for _, e := range notSynced {
		if e.IsDir() {
			n += e.Files
		} else {
			n++
		}
	}
	return n
}

func ancestors(rel string) []string {
	var out []string
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		out = append(out, d)
	}
	return out
}

func underCollapsed(rel string, collapsed map[string]bool) bool {
	for _, a := range ancestors(rel) {
		if collapsed[a] {
			return true
		}
	}
	return false
}

var errHistoryPaginationIncomplete = errors.New("remote history exceeded pagination limit")

func matchesPathFilter(opPath, pathFilter string, asPrefix bool) bool {
	if pathFilter == "" {
		return true
	}
	if asPrefix {
		cleanPrefix := strings.TrimSuffix(pathFilter, "/")
		return opPath == cleanPrefix || strings.HasPrefix(opPath, cleanPrefix+"/")
	}
	return opPath == pathFilter
}

func fetchHistoryPages(ctx context.Context, hc remote.HistoryClient, pathFilter string, queryPrefix, matchPrefix bool, limit int) ([]journal.Op, bool, bool, error) {
	var remoteOps []journal.Op
	hasNonEmpty := false
	causal := true
	display := true
	cursor := ""
	validCount := 0
	var boundaryTime time.Time
	const maxHistoryPages = 500
	seenCursors := make(map[string]struct{})
	for pageNum := 0; pageNum < maxHistoryPages; pageNum++ {
		// Always fetch full pages even when limit > 0 so same-commit-second ties
		// ordered by Mtime in SortForDisplay are not cut off by hub-side commit-time slicing.
		req := remote.HistoryRequest{
			Limit:  500,
			Cursor: cursor,
		}
		if pathFilter != "" {
			if queryPrefix {
				req.Prefix = strings.TrimSuffix(pathFilter, "/")
			} else {
				req.Path = pathFilter
				req.ExactPath = true
			}
		}
		page, err := hc.GetHistory(ctx, req)
		if err != nil {
			return nil, false, false, err
		}
		if len(page.Ops) > 0 {
			hasNonEmpty = true
			if !page.HasCausalOrder {
				causal = false
			}
			if !page.HasDisplayOrder {
				display = false
			}
			for _, op := range page.Ops {
				// /history?path= follows rename chains and returns prior paths; filter to
				// the requested path (and children when matching prefix) before counting toward limit.
				if !matchesPathFilter(op.Path, pathFilter, matchPrefix) {
					continue
				}
				remoteOps = append(remoteOps, op)
				if ct := CommitTime(op); !ct.IsZero() {
					validCount++
					if limit > 0 && validCount == limit {
						boundaryTime = ct
					}
				}
			}
		}
		if page.NextCursor == "" {
			return remoteOps, hasNonEmpty && causal, hasNonEmpty && display, nil
		}
		if limit > 0 && validCount >= limit && len(page.Ops) > 0 {
			last := page.Ops[len(page.Ops)-1]
			if !last.Time.IsZero() && !boundaryTime.IsZero() && last.Time.Truncate(time.Second).Before(boundaryTime.Truncate(time.Second)) {
				return remoteOps, hasNonEmpty && causal, hasNonEmpty && display, nil
			}
		}
		if _, dup := seenCursors[page.NextCursor]; dup {
			return nil, false, false, fmt.Errorf("%w: repeated cursor %q", errHistoryPaginationIncomplete, page.NextCursor)
		}
		seenCursors[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
	return nil, false, false, fmt.Errorf("%w (%d pages)", errHistoryPaginationIncomplete, maxHistoryPages)
}

// SessionLogEntries returns volume history newest first: reverse causal
// order (`journal.Less`) when limit == 0 (restore / MCP callers), or display
// order (`SortForDisplay`) truncated to limit when limit > 0.
func SessionLogEntries(ctx context.Context, s *Session, pathFilter string, isPrefix bool, limit int) ([]journal.Op, error) {
	ops, _, err := sessionLogEntries(ctx, s, pathFilter, isPrefix, limit, limit > 0)
	return ops, err
}

// SessionLogEntriesWithSource behaves like SessionLogEntries and also reports
// whether the returned history came from the online hub (true) or the local
// journal fallback (false).
func SessionLogEntriesWithSource(ctx context.Context, s *Session, pathFilter string, isPrefix bool, limit int) ([]journal.Op, bool, error) {
	return sessionLogEntries(ctx, s, pathFilter, isPrefix, limit, limit > 0)
}

// SessionDisplayLogEntries returns volume history for `bdrive log` (both bounded
// `-n N` and unbounded `-n 0`), merging exact path and directory-prefix history
// matching LogEntries' path contract and ordering with SortForDisplay.
func SessionDisplayLogEntries(ctx context.Context, s *Session, pathFilter string, limit int) ([]journal.Op, error) {
	isPrefix := strings.HasSuffix(pathFilter, "/")
	ops, _, err := sessionLogEntries(ctx, s, pathFilter, isPrefix, limit, true)
	return ops, err
}

func sessionLogEntries(ctx context.Context, s *Session, pathFilter string, isPrefix bool, limit int, displayMode bool) ([]journal.Op, bool, error) {
	if s == nil || s.Store == nil {
		return nil, false, fmt.Errorf("session store is required")
	}
	fallback := func() ([]journal.Op, bool, error) {
		all, err := LogEntries(s.Store, pathFilter, 0)
		if err != nil {
			return nil, false, err
		}
		if displayMode {
			SortForDisplay(all)
			if limit > 0 && len(all) > limit {
				all = all[:limit]
			}
		}
		return all, false, nil
	}

	hc, ok := s.Backend.(remote.HistoryClient)
	if !ok || s.Backend == nil {
		return fallback()
	}

	effectivePrefix := isPrefix
	var remoteOps []journal.Op
	var causal, display bool
	if displayMode && pathFilter != "" && !strings.HasSuffix(pathFilter, "/") {
		// Display logs follow LogEntries' path contract (exact path + directory children,
		// without rename ancestors) for both bounded (-n N) and unbounded (-n 0) runs.
		exactOps, exactCausal, exactDisplay, err := fetchHistoryPages(ctx, hc, pathFilter, false, true, limit)
		if err != nil {
			if errors.Is(err, errHistoryPaginationIncomplete) {
				return nil, false, err
			}
			return fallback()
		}
		prefixOps, prefixCausal, prefixDisplay, perr := fetchHistoryPages(ctx, hc, pathFilter, true, true, limit)
		if perr != nil {
			if errors.Is(perr, errHistoryPaginationIncomplete) {
				return nil, false, perr
			}
			return fallback()
		}
		effectivePrefix = true
		switch {
		case len(exactOps) > 0 && len(prefixOps) > 0:
			remoteOps = append(exactOps, prefixOps...)
			causal = exactCausal && prefixCausal
			display = exactDisplay && prefixDisplay
		case len(exactOps) > 0:
			remoteOps, causal, display = exactOps, exactCausal, exactDisplay
		case len(prefixOps) > 0:
			remoteOps, causal, display = prefixOps, prefixCausal, prefixDisplay
		}
	} else {
		var err error
		remoteOps, causal, display, err = fetchHistoryPages(ctx, hc, pathFilter, effectivePrefix, effectivePrefix, limit)
		if err != nil {
			if errors.Is(err, errHistoryPaginationIncomplete) {
				return nil, false, err
			}
			return fallback()
		}
		if len(remoteOps) == 0 && !isPrefix && pathFilter != "" && !strings.HasSuffix(pathFilter, "/") {
			prefixOps, prefixCausal, prefixDisplay, perr := fetchHistoryPages(ctx, hc, pathFilter, true, true, limit)
			if perr != nil {
				if errors.Is(perr, errHistoryPaginationIncomplete) {
					return nil, false, perr
				}
				return fallback()
			}
			if len(prefixOps) > 0 {
				remoteOps = prefixOps
				causal = prefixCausal
				display = prefixDisplay
			}
			effectivePrefix = true
		}
	}
	// Require causal metadata for causal queries and display/mtime metadata for display logs.
	if len(remoteOps) > 0 && ((!displayMode && !causal) || (displayMode && !display)) {
		return fallback()
	}

	var unpushed []journal.Op
	if s.Device.ID != "" {
		st, _ := s.Store.LoadSync()
		pushedSeq := s.effectivePushedSeq(st)
		if localOps, err := s.Store.OwnUnpushedOps(s.Device.ID, pushedSeq); err == nil {
			for _, op := range localOps {
				if !matchesPathFilter(op.Path, pathFilter, effectivePrefix) {
					continue
				}
				unpushed = append(unpushed, op)
			}
		}
	}

	merged := make([]journal.Op, 0, len(unpushed)+len(remoteOps))
	seen := make(map[string]bool, len(unpushed)+len(remoteOps))
	addOp := func(op journal.Op) {
		if op.Device != "" || op.Seq != 0 {
			slot := opSlot(op)
			if seen[slot] {
				return
			}
			seen[slot] = true
		}
		merged = append(merged, op)
	}
	// Put newest unpushed local ops first (descending seq), then hub ops.
	for i := len(unpushed) - 1; i >= 0; i-- {
		addOp(unpushed[i])
	}
	for _, op := range remoteOps {
		addOp(op)
	}
	if displayMode {
		SortForDisplay(merged)
		if limit > 0 && len(merged) > limit {
			merged = merged[:limit]
		}
		return merged, true, nil
	}
	sort.SliceStable(merged, func(i, j int) bool {
		return journal.Less(merged[j], merged[i])
	})
	return merged, true, nil
}

// countFiles counts the files under an already-excluded directory. Readdir
// only — never Stat — because this runs over trees like .git and
// node_modules; a partial count on an unreadable subtree is fine.
func countFiles(abs string) int {
	n := 0
	filepath.WalkDir(abs, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}
