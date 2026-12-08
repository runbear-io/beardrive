package webapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	stdpath "path"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

func normalizeBrowsePrefix(raw string) string {
	clean := strings.Trim(strings.TrimSpace(raw), "/")
	if clean == "" {
		return ""
	}
	return clean + "/"
}

func parseDirParams(r *http.Request) (opts ListDirOpts, errMsg string) {
	q := r.URL.Query()
	prefix := normalizeBrowsePrefix(q.Get("prefix"))
	limit := 100
	if raw := q.Get("limit"); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return ListDirOpts{}, "invalid limit"
		}
		if v > 500 {
			v = 500
		}
		limit = v
	}
	sortOrder := q.Get("sort")
	if sortOrder == "" {
		sortOrder = "name"
	} else if sortOrder != "name" && sortOrder != "recent" {
		return ListDirOpts{}, "invalid sort (use name or recent)"
	}
	cursor := q.Get("cursor")
	if cursor != "" {
		if _, err := decodeDirCursor(cursor); err != nil {
			return ListDirOpts{}, "invalid cursor"
		}
	}
	sysMode := dirSystemExclude
	if rawSys := q.Get("system"); rawSys != "" {
		switch rawSys {
		case dirSystemExclude, dirSystemInclude, dirSystemOnly:
			sysMode = rawSys
		default:
			return ListDirOpts{}, "invalid system (use exclude, include, or only)"
		}
	} else if q.Get("include_system") == "1" {
		sysMode = dirSystemInclude
	}
	foldConflicts := true
	if rawFold := q.Get("fold_conflicts"); rawFold != "" {
		switch rawFold {
		case "1":
			foldConflicts = true
		case "0":
			foldConflicts = false
		default:
			return ListDirOpts{}, "invalid fold_conflicts (use 0 or 1)"
		}
	}
	return ListDirOpts{
		Prefix:        prefix,
		Limit:         limit,
		Cursor:        cursor,
		Sort:          sortOrder,
		System:        sysMode,
		FoldConflicts: foldConflicts,
	}, ""
}

func dirStateETag(seq, rev int64, scopeTag string, opts ListDirOpts) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("s2-dir:%d:%d:%s:%s:%d:%s:%s:%s:%t",
		seq, rev, scopeTag, opts.Prefix, opts.Limit, opts.Cursor, opts.Sort, opts.System, opts.FoldConflicts)))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func writePrivateJSONCached(w http.ResponseWriter, r *http.Request, etag string, v any) {
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "private, no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, v)
}

func (s *Server) handleDir(v *volume, w http.ResponseWriter, r *http.Request) {
	addVary(w.Header(), receiptHeader)
	opts, errMsg := parseDirParams(r)
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}
	vis := s.visibility(r)
	opts.Vis = vis

	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		rcs := parseReceipts(r)
		if r.Header.Get("If-None-Match") != "" {
			if seq, rev, covered, err := rs.ops.ProjectStateAndCoversReceipts(r.Context(), rs.project, rcs); err == nil && covered {
				etag := dirStateETag(seq, rev, vis.tag, opts)
				if etagMatches(r.Header.Get("If-None-Match"), etag) {
					h := w.Header()
					h.Set("ETag", etag)
					h.Set("Cache-Control", "private, no-cache")
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
		seqBefore, revBefore, _ := rs.ops.ProjectState(r.Context(), rs.project)
		page, err := rs.ops.ListDirPageOpts(r.Context(), rs.project, opts)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		seqAfter, revAfter, _ := rs.ops.ProjectState(r.Context(), rs.project)
		if seqAfter != seqBefore || revAfter != revBefore {
			if page2, err2 := rs.ops.ListDirPageOpts(r.Context(), rs.project, opts); err2 == nil {
				page = page2
				seqBefore, revBefore = seqAfter, revAfter
			}
		}
		etag := dirStateETag(seqBefore, revBefore, vis.tag, opts)
		writePrivateJSONCached(w, r, etag, page)
		return
	}

	snap, err := v.snapshotForRequest(r)
	if err != nil {
		snapshotErr(w, err)
		return
	}
	var cur dirCursor
	hasCur := false
	if opts.Cursor != "" {
		cur, _ = decodeDirCursor(opts.Cursor)
		hasCur = true
	}
	page := buildDirPageFromFilesOpts(opts.Prefix, visibleFiles(snap.files, vis), opts.Limit, cur, hasCur, opts.Sort, opts.System, opts.FoldConflicts)
	etag := dirStateETag(int64(snap.gen), 0, vis.tag, opts)
	writePrivateJSONCached(w, r, etag, page)
}

func (s *Server) handleResolveStat(v *volume, w http.ResponseWriter, r *http.Request) {
	addVary(w.Header(), receiptHeader)
	q := r.URL.Query()
	p := q.Get("path")
	if p == "" {
		http.Error(w, "missing ?path=", http.StatusBadRequest)
		return
	}
	wantAncestors := q.Get("ancestors") == "1"
	sortOrder := q.Get("sort")
	if sortOrder == "" {
		sortOrder = "name"
	} else if sortOrder != "name" && sortOrder != "recent" {
		http.Error(w, "invalid sort (use name or recent)", http.StatusBadRequest)
		return
	}
	nestedLimit := 0
	if raw := q.Get("nested_limit"); raw != "" {
		lim, err := strconv.Atoi(raw)
		if err != nil || lim <= 0 {
			http.Error(w, "invalid nested_limit", http.StatusBadRequest)
			return
		}
		if lim > 500 {
			lim = 500
		}
		nestedLimit = lim
	}
	vis := s.visibility(r)

	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		res, err := rs.ops.ResolveStatOpts(r.Context(), rs.project, p, wantAncestors, sortOrder, nestedLimit, vis)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		writeJSON(w, res)
		return
	}

	snap, err := v.snapshotWithReceipts(r.Context(), r.Header)
	if err != nil {
		snapshotErr(w, err)
		return
	}
	var moves moveIndex
	if _, isDirSrc := v.source.(*DirSource); !isDirSrc {
		moves, err = snap.moveIndex(r.Context())
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
	}
	res := resolveStatFromSnapshotOpts(p, snap.files, moves, wantAncestors, sortOrder, nestedLimit, vis)
	writeJSON(w, res)
}

func ancestorsFromFiles(files map[string]FileInfo, targetPath string, isDir bool, sortOrder string) []DirPage {
	ancs, _ := ancestorsFromFilesOpts(files, targetPath, isDir, sortOrder, 0)
	return ancs
}

func ancestorsFromFilesOpts(files map[string]FileInfo, targetPath string, isDir bool, sortOrder string, nestedLimit int) ([]DirPage, []DirListDir) {
	var prefixes []string
	prefixes = append(prefixes, "")
	for _, anc := range dirAncestorsLogical(targetPath) {
		prefixes = append(prefixes, anc)
	}
	if isDir {
		clean := strings.TrimSuffix(targetPath, "/")
		if clean != "" {
			dirPfx := clean + "/"
			if prefixes[len(prefixes)-1] != dirPfx {
				prefixes = append(prefixes, dirPfx)
			}
		}
	}
	subDirs := make(map[string]map[string]bool)
	directFiles := make(map[string]int64)
	latestTime := make(map[string]time.Time)
	dirExists := make(map[string]bool)
	for p, fi := range files {
		for _, anc := range dirAncestorsLogical(p) {
			dirExists[anc] = true
			if fi.Time.After(latestTime[anc]) {
				latestTime[anc] = fi.Time
			}
		}
		parent := ""
		if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
			parent = p[:idx+1]
			directFiles[parent]++
			ancs := dirAncestorsLogical(p)
			for i := 0; i < len(ancs)-1; i++ {
				m := subDirs[ancs[i]]
				if m == nil {
					m = map[string]bool{}
					subDirs[ancs[i]] = m
				}
				m[ancs[i+1]] = true
			}
		}
	}
	out := make([]DirPage, 0, len(prefixes))
	var entries []DirListDir
	for _, pfx := range prefixes {
		if pfx != "" {
			if !dirExists[pfx] {
				continue
			}
			noSlash := strings.TrimSuffix(pfx, "/")
			entries = append(entries, DirListDir{
				Name:      stdpath.Base(noSlash),
				Path:      noSlash,
				ItemCount: directFiles[pfx] + int64(len(subDirs[pfx])),
				Time:      latestTime[pfx],
			})
		}
		pgLimit := 100
		pgSort := sortOrder
		if nestedLimit > 0 {
			if pfx == "" {
				pgLimit = 500
			} else {
				pgLimit = nestedLimit
				pgSort = "recent"
			}
		}
		out = append(out, buildDirPageFromFilesOpts(pfx, files, pgLimit, dirCursor{}, false, pgSort, dirSystemExclude, true))
	}
	return out, entries
}

func resolveStatFromSnapshot(p string, allFiles map[string]FileInfo, moves moveIndex, wantAncestors bool, sortOrder string, vis pathFilter) ResolveStatResult {
	return resolveStatFromSnapshotOpts(p, allFiles, moves, wantAncestors, sortOrder, 0, vis)
}

func resolveStatFromSnapshotOpts(p string, allFiles map[string]FileInfo, moves moveIndex, wantAncestors bool, sortOrder string, nestedLimit int, vis pathFilter) ResolveStatResult {
	visFiles := visibleFiles(allFiles, vis)
	clean := strings.TrimSuffix(p, "/")
	fileReadable := vis.canRead(p)
	dirReadable := clean != "" && vis.canRead(clean+"/")

	var nfcIndex map[string]string
	ensureNFCIndex := func() map[string]string {
		if nfcIndex != nil {
			return nfcIndex
		}
		nfcIndex = make(map[string]string)
		for fp := range visFiles {
			if hasNonASCIIBytes(fp) {
				nfc := norm.NFC.String(fp)
				if _, ok := nfcIndex[nfc]; !ok {
					nfcIndex[nfc] = fp
				}
			}
		}
		return nfcIndex
	}

	// 1. Exact live file.
	if fi, ok := visFiles[p]; ok && fileReadable {
		pn := norm.NFC.String(p)
		nonASCII := hasNonASCIIBytes(p)
		var copies []string
		for fp := range visFiles {
			if orig, _, _, isC := parseConflictPath(fp); isC {
				if orig == p || (nonASCII && norm.NFC.String(orig) == pn) {
					copies = append(copies, fp)
				}
			}
		}
		sort.Strings(copies)
		entry := DirListFile{
			Name:          stdpath.Base(p),
			Path:          p,
			Size:          fi.Size,
			Time:          fi.Time,
			User:          fi.User,
			UserName:      fi.UserName,
			Author:        fi.Author,
			Device:        fi.Device,
			Link:          fi.Link,
			ConflictCount: len(copies),
		}
		res := ResolveStatResult{
			Kind:  "file",
			Entry: entry,
		}
		if len(copies) > 0 {
			res.ConflictCopies = copies
		}
		if orig, _, _, isConflict := parseConflictPath(p); isConflict {
			_, origLive := visFiles[orig]
			if !origLive && hasNonASCIIBytes(orig) {
				if canon := ensureNFCIndex()[norm.NFC.String(orig)]; canon != "" {
					origLive = true
				}
			}
			res.OriginalExists = &origLive
		}
		if fi.Link != "" {
			res.Kind = "symlink"
			inProj := false
			if target, ok := resolveSymlinkInProject(p, fi.Link); ok {
				_, inProj = visFiles[target]
			}
			res.LinkInProject = &inProj
		}
		if wantAncestors {
			ancs, ancEntries := ancestorsFromFilesOpts(visFiles, p, false, sortOrder, nestedLimit)
			res.Ancestors = ancs
			if len(ancEntries) > 0 {
				res.AncestorEntries = ancEntries
			}
		}
		return res
	}

	// 2. Exact live directory.
	if clean != "" {
		dirKey := clean + "/"
		subDirs := make(map[string]bool)
		directFiles := int64(0)
		var latest time.Time
		isDir := false
		for fp, fi := range visFiles {
			if !strings.HasPrefix(fp, dirKey) {
				continue
			}
			isDir = true
			if fi.Time.After(latest) {
				latest = fi.Time
			}
			tail := strings.TrimPrefix(fp, dirKey)
			if slash := strings.IndexByte(tail, '/'); slash < 0 {
				directFiles++
			} else {
				subDirs[tail[:slash+1]] = true
			}
		}
		if isDir {
			res := ResolveStatResult{
				Kind:          "dir",
				CanonicalPath: clean,
				Entry: DirListDir{
					Name:      stdpath.Base(clean),
					Path:      clean,
					ItemCount: directFiles + int64(len(subDirs)),
					Time:      latest,
				},
			}
			if wantAncestors {
				ancs, ancEntries := ancestorsFromFilesOpts(visFiles, clean, true, sortOrder, nestedLimit)
				res.Ancestors = ancs
				if len(ancEntries) > 0 {
					res.AncestorEntries = ancEntries
				}
			}
			return res
		}
	}

	// 3. NFC & case twins (dirs first, deduplicated across dirs/files, sorted via asciiLowerCmp).
	pn := norm.NFC.String(p)
	cleanN := norm.NFC.String(clean)
	seenNFC := map[string]bool{}
	seenCase := map[string]bool{}
	var nfcTwins, caseTwins []ResolveTwin

	dirSet := map[string]bool{}
	for fp := range visFiles {
		for _, anc := range dirAncestorsLogical(fp) {
			dirSet[strings.TrimSuffix(anc, "/")] = true
		}
	}
	dirList := make([]string, 0, len(dirSet))
	for d := range dirSet {
		dirList = append(dirList, d)
	}
	sort.Slice(dirList, func(i, j int) bool { return asciiLowerCmp(dirList[i], dirList[j]) < 0 })
	for _, d := range dirList {
		if d == clean || clean == "" {
			continue
		}
		dn := norm.NFC.String(d)
		if dn == cleanN {
			if !seenNFC[d] {
				seenNFC[d] = true
				nfcTwins = append(nfcTwins, ResolveTwin{Path: d, Kind: "dir"})
			}
		} else if strings.EqualFold(dn, cleanN) {
			if !seenCase[d] {
				seenCase[d] = true
				caseTwins = append(caseTwins, ResolveTwin{Path: d, Kind: "dir"})
			}
		}
	}
	filePaths := make([]string, 0, len(visFiles))
	for fp := range visFiles {
		filePaths = append(filePaths, fp)
	}
	sort.Slice(filePaths, func(i, j int) bool { return asciiLowerCmp(filePaths[i], filePaths[j]) < 0 })
	for _, fp := range filePaths {
		if fp == p {
			continue
		}
		fn := norm.NFC.String(fp)
		if fn == pn {
			if !seenNFC[fp] {
				seenNFC[fp] = true
				nfcTwins = append(nfcTwins, ResolveTwin{Path: fp, Kind: "file"})
			}
		} else if strings.EqualFold(fn, pn) {
			if !seenCase[fp] {
				seenCase[fp] = true
				caseTwins = append(caseTwins, ResolveTwin{Path: fp, Kind: "file"})
			}
		}
	}

	if len(nfcTwins) == 1 {
		tw := nfcTwins[0]
		res := ResolveStatResult{
			Kind:          "nfc_redirect",
			CanonicalPath: tw.Path,
			TargetKind:    tw.Kind,
			CaseTwins:     caseTwins,
		}
		if wantAncestors {
			ancs, ancEntries := ancestorsFromFilesOpts(visFiles, tw.Path, tw.Kind == "dir", sortOrder, nestedLimit)
			res.Ancestors = ancs
			if len(ancEntries) > 0 {
				res.AncestorEntries = ancEntries
			}
		}
		return res
	}
	if len(nfcTwins) > 1 {
		return ResolveStatResult{
			Kind:      "nfc_ambiguous",
			NFCTwins:  nfcTwins,
			CaseTwins: caseTwins,
		}
	}

	// 4. Moved check.
	if len(moves) > 0 {
		if fileReadable {
			if to, ok := resolveForward(moves, allFiles, p); ok && vis.canRead(to) {
				res := ResolveStatResult{
					Kind:      "moved",
					MovedTo:   to,
					MovedKind: "file",
					CaseTwins: caseTwins,
				}
				if wantAncestors {
					ancs, ancEntries := ancestorsFromFilesOpts(visFiles, to, false, sortOrder, nestedLimit)
					res.Ancestors = ancs
					if len(ancEntries) > 0 {
						res.AncestorEntries = ancEntries
					}
				}
				return res
			}
		}
		if dirReadable {
			if to, ok := resolveFolder(moves, allFiles, p); ok && vis.canRead(strings.TrimSuffix(to, "/")+"/") {
				res := ResolveStatResult{
					Kind:      "moved",
					MovedTo:   to,
					MovedKind: "folder",
					CaseTwins: caseTwins,
				}
				if wantAncestors {
					ancs, ancEntries := ancestorsFromFilesOpts(visFiles, to, true, sortOrder, nestedLimit)
					res.Ancestors = ancs
					if len(ancEntries) > 0 {
						res.AncestorEntries = ancEntries
					}
				}
				return res
			}
		}
	}

	// 5. Missing.
	res := ResolveStatResult{
		Kind:      "missing",
		CaseTwins: caseTwins,
	}
	if wantAncestors && clean != "" {
		ancs, ancEntries := ancestorsFromFilesOpts(visFiles, clean, false, sortOrder, nestedLimit)
		if len(ancs) > 0 {
			res.Ancestors = ancs
		}
		if len(ancEntries) > 0 {
			res.AncestorEntries = ancEntries
		}
	}
	return res
}

func (s *Server) handleSearch(v *volume, w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", receiptHeader)
	q := r.URL.Query()
	query := q.Get("q")
	if len(query) > 256 {
		http.Error(w, "query too long (max 256 bytes)", http.StatusBadRequest)
		return
	}
	prefix := normalizeBrowsePrefix(q.Get("prefix"))
	kind := q.Get("kind")
	if kind == "" {
		kind = "all"
	} else if kind != "all" && kind != "file" && kind != "dir" {
		http.Error(w, "invalid kind (use all, file, or dir)", http.StatusBadRequest)
		return
	}
	parseLim := func(key string, def int) (int, bool) {
		raw := q.Get(key)
		if raw == "" {
			return def, true
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return 0, false
		}
		if v > 100 {
			v = 100
		}
		return v, true
	}
	limit, ok := parseLim("limit", 40)
	if !ok {
		http.Error(w, "invalid limit", http.StatusBadRequest)
		return
	}
	limitDirs, ok := parseLim("limit_dirs", limit)
	if !ok {
		http.Error(w, "invalid limit_dirs", http.StatusBadRequest)
		return
	}
	limitFiles, ok := parseLim("limit_files", limit)
	if !ok {
		http.Error(w, "invalid limit_files", http.StatusBadRequest)
		return
	}
	nameOnly := q.Get("name_only") == "1"
	excludeConflicts := q.Get("exclude_conflicts") == "1"
	unifiedPool := q.Get("pool") == "unified"
	vis := s.visibility(r)
	opts := SearchOpts{
		Query:            query,
		Prefix:           prefix,
		Kind:             kind,
		LimitDirs:        limitDirs,
		LimitFiles:       limitFiles,
		NameOnly:         nameOnly,
		ExcludeConflicts: excludeConflicts,
		UnifiedPool:      unifiedPool,
		Vis:              vis,
	}

	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		res, err := rs.ops.SearchPathsOpts(r.Context(), rs.project, opts)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		writeJSON(w, res)
		return
	}

	snap, err := v.snapshotForRequest(r)
	if err != nil {
		snapshotErr(w, err)
		return
	}
	res := searchFromFilesOpts(opts, visibleFiles(snap.files, vis))
	writeJSON(w, res)
}

func (s *Server) handleSummary(v *volume, w http.ResponseWriter, r *http.Request) {
	addVary(w.Header(), receiptHeader)
	q := r.URL.Query()
	var paths []string
	seen := map[string]bool{}
	addPath := func(p string) bool {
		if p == "" || seen[p] {
			return true
		}
		seen[p] = true
		paths = append(paths, p)
		if len(paths) > 50 {
			http.Error(w, "too many paths (max 50)", http.StatusBadRequest)
			return false
		}
		return true
	}
	for _, raw := range q["path"] {
		if !addPath(raw) {
			return
		}
	}
	for _, raw := range q["paths"] {
		for _, part := range strings.Split(raw, ",") {
			if !addPath(strings.TrimSpace(part)) {
				return
			}
		}
	}
	var since time.Time
	hasSince := false
	if raw := q.Get("since"); raw != "" {
		ts, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			http.Error(w, "invalid since (use RFC3339)", http.StatusBadRequest)
			return
		}
		since = ts.UTC()
		hasSince = true
	}
	pathsOnly := q.Get("paths_only") == "1"
	vis := s.visibility(r)

	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		res, err := rs.ops.SummaryOpts(r.Context(), rs.project, paths, since, hasSince, pathsOnly, vis)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		writeJSON(w, res)
		return
	}

	snap, err := v.snapshotForRequest(r)
	if err != nil {
		snapshotErr(w, err)
		return
	}
	res := summaryFromFilesOpts(visibleFiles(snap.files, vis), paths, since, hasSince, pathsOnly)
	writeJSON(w, res)
}

func summaryFromFiles(files map[string]FileInfo, paths []string, since time.Time, hasSince bool) SummaryResult {
	return summaryFromFilesOpts(files, paths, since, hasSince, false)
}

func summaryFromFilesOpts(files map[string]FileInfo, paths []string, since time.Time, hasSince, pathsOnly bool) SummaryResult {
	out := SummaryResult{
		Conflicts: []SummaryConflict{},
		Files:     make(map[string]SummaryFile, len(paths)),
	}
	var latest time.Time
	dirSet := make(map[string]time.Time)
	var freshPaths []string
	var nfcIndex map[string]string

	if !pathsOnly {
		out.FileCount = int64(len(files))
	}
	for p, fi := range files {
		if !pathsOnly && fi.Time.After(latest) {
			latest = fi.Time
		}
		for _, anc := range dirAncestorsLogical(p) {
			if prev, ok := dirSet[anc]; !ok || fi.Time.After(prev) {
				dirSet[anc] = fi.Time
			}
		}
		if !pathsOnly {
			if hasNonASCIIBytes(p) {
				if nfcIndex == nil {
					nfcIndex = make(map[string]string)
				}
				nfc := norm.NFC.String(p)
				if _, ok := nfcIndex[nfc]; !ok {
					nfcIndex[nfc] = p
				}
			}
			if orig, dev, _, ok := parseConflictPath(p); ok {
				out.Conflicts = append(out.Conflicts, SummaryConflict{
					Path: p, Original: orig, Device: dev, Time: fi.Time, Size: fi.Size,
				})
			}
			if hasSince && fi.Time.After(since) {
				freshPaths = append(freshPaths, p)
			}
		}
	}
	if !pathsOnly {
		if !latest.IsZero() {
			u := latest.UTC()
			out.LatestTime = &u
		}
		for i := range out.Conflicts {
			orig := out.Conflicts[i].Original
			if _, live := files[orig]; live {
				out.Conflicts[i].OriginalLive = true
			} else if nfcIndex != nil && hasNonASCIIBytes(orig) {
				if canon := nfcIndex[norm.NFC.String(orig)]; canon != "" {
					out.Conflicts[i].Original = canon
					out.Conflicts[i].OriginalLive = true
				}
			}
		}
		sort.Slice(out.Conflicts, func(i, j int) bool { return out.Conflicts[i].Path < out.Conflicts[j].Path })
	}

	for _, p := range paths {
		if fi, ok := files[p]; ok {
			out.Files[p] = SummaryFile{
				Live: true, User: fi.User, UserName: fi.UserName, Author: fi.Author,
				Time: fi.Time, Size: fi.Size,
			}
			continue
		}
		clean := strings.TrimSuffix(p, "/")
		if clean != "" {
			if dt, ok := dirSet[clean+"/"]; ok {
				out.Files[p] = SummaryFile{Live: true, Dir: true, Time: dt}
				continue
			}
		}
		out.Files[p] = SummaryFile{Live: false}
	}

	if hasSince && !pathsOnly {
		const freshCap = 5000
		sort.Slice(freshPaths, func(i, j int) bool {
			ti, tj := files[freshPaths[i]].Time, files[freshPaths[j]].Time
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
			return freshPaths[i] < freshPaths[j]
		})
		if len(freshPaths) > freshCap {
			freshPaths = freshPaths[:freshCap]
			out.FreshTruncated = true
		}
		freshDirs := make(map[string]int)
		for _, p := range freshPaths {
			for _, anc := range dirAncestorsLogical(p) {
				freshDirs[anc]++
			}
		}
		out.FreshDirs = &freshDirs
	}
	return out
}

func (s *Server) handleInsights(v *volume, w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	scope := strings.Trim(q.Get("scope"), "/")
	days := 30
	if raw := q.Get("days"); raw != "" {
		d, err := strconv.Atoi(raw)
		if err != nil || d < 0 {
			http.Error(w, "invalid days", http.StatusBadRequest)
			return
		}
		days = d
	}
	mode := q.Get("mode")
	if mode == "" {
		mode = "full"
	} else if mode != "home" && mode != "full" {
		http.Error(w, "invalid mode (use home or full)", http.StatusBadRequest)
		return
	}
	drill := q.Get("drill")
	hasDrill := q.Has("drill")
	var since time.Time
	if days > 0 {
		since = time.Now().UTC().AddDate(0, 0, -days)
	}
	vis := s.visibility(r)
	project := projectID(r)
	var heat map[string]HeatEntry
	if s.Reads != nil {
		heat = s.Reads.Heat(project, "", since)
	}
	var visHeat map[string]HeatEntry
	if len(heat) > 0 {
		visHeat = make(map[string]HeatEntry, len(heat))
		for p, e := range heat {
			if vis.canRead(p) {
				visHeat[p] = e
			}
		}
	}
	now := time.Now().UTC()

	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		res, err := rs.ops.Insights(r.Context(), rs.project, scope, days, drill, hasDrill, mode, visHeat, vis, now)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
			return
		}
		writeJSON(w, res)
		return
	}

	snap, err := v.snapshotForRequest(r)
	if err != nil {
		snapshotErr(w, err)
		return
	}
	res := insightsFromFiles(visibleFiles(snap.files, vis), scope, days, drill, hasDrill, mode, visHeat, now)
	writeJSON(w, res)
}

func insightsFromFiles(files map[string]FileInfo, scope string, days int, drill string, hasDrill bool, mode string, heat map[string]HeatEntry, now time.Time) InsightsResponse {
	out := InsightsResponse{
		Scope:         scope,
		Days:          days,
		StaleHot:      []InsightsStaleItem{},
		ReadsByFolder: []InsightsFolderReads{},
	}

	filePaths := make([]string, 0, len(files))
	for p := range files {
		filePaths = append(filePaths, p)
	}
	sort.Strings(filePaths)

	var staleAll []InsightsStaleItem
	topReads := make(map[string]int64)
	topLatest := make(map[string]time.Time)
	topLive := make(map[string]bool)

	for _, p := range filePaths {
		fi := files[p]
		if slash := strings.IndexByte(p, '/'); slash > 0 {
			top := p[:slash]
			topLive[top] = true
			if fi.Time.After(topLatest[top]) {
				topLatest[top] = fi.Time
			}
		}
		e := heat[p]
		tot := e.Human + e.Agent + e.Share
		if tot <= 0 {
			continue
		}
		if d, ok := insightsDaysSince(fi.Time, now); ok && tot >= insightsHotReads && d >= insightsStaleDays {
			staleAll = append(staleAll, InsightsStaleItem{
				Path: p, Reads: tot, Human: e.Human, Agent: e.Agent, Share: e.Share,
				Days: d, Time: fi.Time, User: fi.User, UserName: fi.UserName, Author: fi.Author,
			})
		}
	}
	for p, e := range heat {
		tot := e.Human + e.Agent + e.Share
		if tot <= 0 {
			continue
		}
		if slash := strings.IndexByte(p, '/'); slash > 0 {
			top := p[:slash]
			if topLive[top] {
				topReads[top] += tot
			}
		}
	}
	sort.Slice(staleAll, func(i, j int) bool {
		if staleAll[i].Reads != staleAll[j].Reads {
			return staleAll[i].Reads > staleAll[j].Reads
		}
		return staleAll[i].Path < staleAll[j].Path
	})
	if len(staleAll) > 3 {
		staleAll = staleAll[:3]
	}
	out.StaleHot = staleAll

	folderReads := make([]InsightsFolderReads, 0, len(topReads))
	for name, rds := range topReads {
		if rds <= 0 {
			continue
		}
		var dPtr *float64
		if t := topLatest[name]; !t.IsZero() {
			d, _ := insightsDaysSince(t, now)
			dPtr = &d
		}
		folderReads = append(folderReads, InsightsFolderReads{
			Name: name, Reads: rds, Fresh: insightsFreshness(dPtr),
		})
	}
	sort.Slice(folderReads, func(i, j int) bool {
		if folderReads[i].Reads != folderReads[j].Reads {
			return folderReads[i].Reads > folderReads[j].Reads
		}
		return folderReads[i].Name < folderReads[j].Name
	})
	out.ReadsByFolder = folderReads

	if mode == "home" {
		return out
	}

	cleanScope := strings.TrimSuffix(scope, "/")
	scopeIsDir := cleanScope == ""
	if cleanScope != "" {
		pfx := cleanScope + "/"
		for _, p := range filePaths {
			if strings.HasPrefix(p, pfx) {
				scopeIsDir = true
				break
			}
		}
	}
	out.ScopeIsDir = &scopeIsDir
	scopeBase := ""
	if scopeIsDir {
		scopeBase = cleanScope
	}
	inScope := func(p string) bool {
		if cleanScope == "" {
			return true
		}
		return p == cleanScope || strings.HasPrefix(p, cleanScope+"/")
	}

	readPts := []InsightsFilePoint{}
	orphans := []InsightsOrphanPoint{}
	for p, e := range heat {
		if !inScope(p) {
			continue
		}
		tot := e.Human + e.Agent + e.Share
		if tot <= 0 {
			continue
		}
		if fi, ok := files[p]; ok {
			d, _ := insightsDaysSince(fi.Time, now)
			readPts = append(readPts, InsightsFilePoint{
				Path: p, Human: e.Human, Agent: e.Agent, Share: e.Share, Total: tot,
				Days: d, Time: fi.Time, Size: fi.Size, User: fi.User, UserName: fi.UserName,
				Author: fi.Author, Editor: insightsEditor(fi),
			})
		} else {
			orphans = append(orphans, InsightsOrphanPoint{
				Path: p, Human: e.Human, Agent: e.Agent, Share: e.Share, Total: tot,
			})
		}
	}
	sort.Slice(readPts, func(i, j int) bool { return readPts[i].Path < readPts[j].Path })
	sort.Slice(orphans, func(i, j int) bool { return orphans[i].Path < orphans[j].Path })
	out.ReadFiles = &readPts
	out.Orphans = &orphans

	type tmGroup struct {
		fileCount   int
		human       int64
		agent       int64
		share       int64
		reads       int64
		readDays    []float64
		allDays     []float64
		allDaysSeen int
		allDaysRNG  uint64
		staleCount  int
	}
	tmGroups := map[string]*tmGroup{}
	totalFiles := 0
	var minDays, maxDays float64
	hasRange := false
	var drillFiles []InsightsFilePoint
	drillClean := strings.TrimSuffix(drill, "/")

	for _, p := range filePaths {
		if !inScope(p) {
			continue
		}
		fi := files[p]
		totalFiles++
		d, _ := insightsDaysSince(fi.Time, now)
		if !hasRange {
			minDays, maxDays = d, d
			hasRange = true
		} else {
			if d < minDays {
				minDays = d
			}
			if d > maxDays {
				maxDays = d
			}
		}
		k := insightsGroupKey(p, scopeBase)
		g := tmGroups[k]
		if g == nil {
			g = &tmGroup{}
			tmGroups[k] = g
		}
		g.fileCount++
		insightsReservoirAdd(&g.allDays, &g.allDaysSeen, &g.allDaysRNG, d)
		e := heat[p]
		tot := e.Human + e.Agent + e.Share
		if tot > 0 {
			g.human += e.Human
			g.agent += e.Agent
			g.share += e.Share
			g.reads += tot
			g.readDays = append(g.readDays, d)
			if tot >= insightsHotReads && d >= insightsStaleDays {
				g.staleCount++
			}
		}
		if hasDrill && k == drillClean {
			drillFiles = append(drillFiles, InsightsFilePoint{
				Path: p, Name: stdpath.Base(p), Human: e.Human, Agent: e.Agent, Share: e.Share,
				Total: tot, Days: d, Time: fi.Time, Size: fi.Size, User: fi.User,
				UserName: fi.UserName, Author: fi.Author, Editor: insightsEditor(fi),
			})
		}
	}
	out.TotalFiles = &totalFiles
	if hasRange {
		out.AgeRange = &InsightsAgeRange{Min: minDays, Max: maxDays}
	}

	tmFolders := make([]InsightsTreemapFolder, 0, len(tmGroups))
	for k, g := range tmGroups {
		label := "(root)"
		if k != "" {
			if k == scopeBase {
				label = "(files here)"
			} else if scopeBase != "" {
				label = strings.TrimPrefix(k, scopeBase+"/")
			} else {
				label = k
			}
		}
		allMed := insightsMedianFloat(g.allDays)
		medDays := allMed
		if len(g.readDays) > 0 {
			medDays = insightsMedianFloat(g.readDays)
		}
		tmFolders = append(tmFolders, InsightsTreemapFolder{
			Key: k, Label: label, FileCount: g.fileCount, Reads: g.reads,
			Human: g.human, Agent: g.agent, Share: g.share, Value: g.reads + int64(g.fileCount),
			Days: medDays, AllDays: allMed, Danger: g.staleCount > 0, StaleCount: g.staleCount,
		})
	}
	sort.Slice(tmFolders, func(i, j int) bool {
		if tmFolders[i].Value != tmFolders[j].Value {
			return tmFolders[i].Value > tmFolders[j].Value
		}
		return tmFolders[i].Key < tmFolders[j].Key
	})
	out.TreemapFolders = &tmFolders

	if hasDrill {
		if drillFiles == nil {
			drillFiles = []InsightsFilePoint{}
		}
		sort.Slice(drillFiles, func(i, j int) bool {
			if drillFiles[i].Total != drillFiles[j].Total {
				return drillFiles[i].Total > drillFiles[j].Total
			}
			return drillFiles[i].Path < drillFiles[j].Path
		})
		if len(drillFiles) > insightsDrillCap {
			drillFiles = drillFiles[:insightsDrillCap]
			out.DrillTruncated = true
		}
		out.DrillFiles = &drillFiles
	}
	return out
}

// resolveWikilinksForVolume resolves wikilink targets and returns the matching
// state token (seq, rev) observed from the exact same snapshot.
func (s *Server) resolveWikilinksForVolume(ctx context.Context, v *volume, targets []string, vis pathFilter) (map[string]string, int64, int64, error) {
	if len(targets) == 0 || v == nil {
		return nil, 0, 0, nil
	}
	if s.testWikiHook != nil {
		if err := s.testWikiHook("before"); err != nil {
			return nil, 0, 0, err
		}
	}
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(ctx, rs.project, rs.Backend); err != nil {
			return nil, 0, 0, err
		}
		links, seq, rev, err := rs.ops.ResolveWikilinksWithState(ctx, rs.project, targets, vis)
		if err != nil {
			return nil, 0, 0, err
		}
		if s.testWikiHook != nil {
			if err := s.testWikiHook("after"); err != nil {
				return nil, 0, 0, err
			}
		}
		return links, seq, rev, nil
	}
	snap, err := v.snapshot(ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	visFiles := visibleFiles(snap.files, vis)
	paths := make([]string, 0, len(visFiles))
	for p := range visFiles {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	links := resolveWikiTargetsFromPaths(targets, paths)
	if s.testWikiHook != nil {
		if err := s.testWikiHook("after"); err != nil {
			return nil, 0, 0, err
		}
	}
	return links, int64(snap.gen), 0, nil
}

func (s *Server) renderStateToken(ctx context.Context, v *volume, hasWiki bool) (seq, rev int64, ok bool) {
	if !hasWiki {
		return 0, 0, true
	}
	if v == nil {
		return 0, 0, false
	}
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		seq, rev, err := rs.ops.ProjectState(ctx, rs.project)
		if err != nil {
			return 0, 0, false
		}
		return seq, rev, true
	}
	if snap, err := v.snapshot(ctx); err == nil && snap != nil {
		return int64(snap.gen), 0, true
	}
	return 0, 0, false
}

func (s *Server) recordWikiLinksCache(blob string, hasWiki bool) {
	if blob == "" {
		return
	}
	if s.wikiLinkCacheCount.Load() > 50000 {
		s.wikiLinkCache.Clear()
		s.wikiLinkCacheCount.Store(0)
	}
	if _, loaded := s.wikiLinkCache.LoadOrStore(blob, hasWiki); !loaded {
		s.wikiLinkCacheCount.Add(1)
	} else {
		s.wikiLinkCache.Store(blob, hasWiki)
	}
}

func (s *Server) attachWikilinks(ctx context.Context, v *volume, vis pathFilter, blob string, doc map[string]any) (hasWiki bool, seq, rev int64, resolvedOK bool) {
	htmlStr, _ := doc["html"].(string)
	targets := extractWikiTargets(htmlStr)
	hasWiki = len(targets) > 0
	s.recordWikiLinksCache(blob, hasWiki)
	if !hasWiki {
		return false, 0, 0, true
	}
	wikilinks, seq, rev, err := s.resolveWikilinksForVolume(ctx, v, targets, vis)
	if err != nil {
		return true, 0, 0, false
	}
	if len(wikilinks) > 0 {
		doc["wikilinks"] = wikilinks
	}
	return true, seq, rev, true
}

// Unused import guard for errors if needed in future edits.
var _ = errors.Is
