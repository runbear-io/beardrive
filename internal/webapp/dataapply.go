package webapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// ---- the applier ----
//
// The index follows the fold, never the op stream: an offline device's late
// op with an older lamport, a joining device's adopted copies, a put whose
// blob is not a sha — the fold already decided all of those, and the applier
// takes its answer. It runs after a device push has been folded in, inside the
// request of any write through the hub (so the writer reads its own write),
// and once after boot. Each pass diffs the whole fold against the index, so a
// pass that was missed is made up by the next one.

// dataProject is one project's applier state. mu admits one pass at a time;
// queued says a background pass is already waiting for it.
type dataProject struct {
	mu             sync.Mutex
	known          map[string]dataKnown // what the index holds; nil until loaded
	knownEpoch     int64                // build epoch under which known was loaded
	qmu            sync.Mutex
	queued         bool
	behind         bool
	retryScheduled bool
}

var (
	dataBootSem         = make(chan struct{}, 1)
	dataLeaseRetryDelay = time.Second
)

// dataBehind tells the index a change has landed that it must catch up with,
// before any pass is asked to: it moves the shared generation, so no pass
// whose fold predates the change (on this process or another) can report the
// index complete. Best effort, like every applier write.
func (s *Server) dataBehind(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Data.lower(ctx, id); err != nil {
		log.Printf("beardrive: data index for %s: %v", id, err)
	}
}

func (s *Server) dataProjectState(id string) *dataProject {
	v, _ := s.dataState.LoadOrStore(id, &dataProject{})
	return v.(*dataProject)
}

// dataApplyAsync runs a pass in the background. Triggers that arrive while one
// is waiting are already covered by it: it reads the fold when it starts.
// dataBehind is deferred to the background worker so HTTP sync pushes never
// block on concurrent DataIndex write transactions holding data_projects FOR SHARE.
func (s *Server) dataApplyAsync(id string) {
	if s.Data == nil {
		return
	}
	st := s.dataProjectState(id)
	st.qmu.Lock()
	st.behind = true
	st.qmu.Unlock()
	s.enqueueDataPass(id)
}

func (s *Server) enqueueDataPass(id string) {
	st := s.dataProjectState(id)
	st.qmu.Lock()
	if st.queued {
		st.qmu.Unlock()
		return
	}
	st.queued = true
	st.qmu.Unlock()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		st.qmu.Lock()
		needBehind := st.behind
		st.behind = false
		st.qmu.Unlock()
		if needBehind {
			s.dataBehind(id)
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		st.qmu.Lock()
		st.queued = false
		needBehind = st.behind
		st.behind = false
		st.qmu.Unlock()
		if needBehind {
			s.dataBehind(id)
		}
		ctx, cancel := context.WithTimeout(s.collabContext(), 10*time.Minute)
		defer cancel()
		if err := s.dataApplyLocked(ctx, id, st); err != nil {
			log.Printf("beardrive: data index for %s: %v (retried on the next change)", id, err)
		}
	}()
}

// scheduleDataRetry coalesces at most one delayed enqueueDataPass per project
// without bumping data_projects.gen so another busy lease holder can finish
// while guaranteeing recovery once a stale lease releases or expires.
func (s *Server) scheduleDataRetry(id string, delay time.Duration) {
	if s.Data == nil || id == "" {
		return
	}
	bg := s.collabContext()
	if bg.Err() != nil {
		return
	}
	st := s.dataProjectState(id)
	st.qmu.Lock()
	if st.retryScheduled {
		st.qmu.Unlock()
		return
	}
	st.retryScheduled = true
	st.qmu.Unlock()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		t := time.NewTimer(delay)
		defer t.Stop()
		select {
		case <-bg.Done():
			st.qmu.Lock()
			st.retryScheduled = false
			st.qmu.Unlock()
			return
		case <-t.C:
		}
		st.qmu.Lock()
		st.retryScheduled = false
		st.qmu.Unlock()
		if s.dataOn(id) {
			s.enqueueDataPass(id)
		}
	}()
}

// dataWrote brings the index up to a write the hub has just made, before the
// request that made it returns. A failure is logged, never returned: the write
// itself succeeded, and the next pass catches the index up.
func (s *Server) dataWrote(ctx context.Context, id string) {
	if s.Data == nil || id == "" {
		return
	}
	s.dataBehind(id)
	st := s.dataProjectState(id)
	// A running pass holds the lock for as long as it fetches, which on a
	// first build is minutes; the write must not wait on it. The pass this
	// queues reads the fold after the write, so the index still catches up,
	// only not before this request returns; until then it reads behind, and
	// the running pass cannot say otherwise (dataBehind).
	if !st.mu.TryLock() {
		s.dataApplyAsync(id)
		return
	}
	defer st.mu.Unlock()
	if err := s.dataApplyLocked(ctx, id, st); err != nil {
		log.Printf("beardrive: data index for %s: %v (retried on the next change)", id, err)
	}
}

// dataWrotePaths synchronously indexes only the explicitly written JSON/Markdown
// paths on OpStore hubs so a single-file save achieves RYOW without blocking on
// draining unrelated data_dirty backlog. Remaining dirty backlog (if any) is
// drained asynchronously via dataApplyAsync.
func (s *Server) dataWrotePaths(ctx context.Context, id string, paths ...string) {
	s.dataWrotePathsWithContent(ctx, id, nil, paths...)
}

// dataWrotePathWithBody indexes path using an already-spooled reader when the
// live row in project_files still resolves to sha, avoiding a redundant blob
// read from object storage on the synchronous path. The caller retains ownership
// of body; it is never passed to dataApplyAsync.
func (s *Server) dataWrotePathWithBody(ctx context.Context, id, path, sha string, body io.ReadSeeker) {
	var local map[string]io.ReadSeeker
	if sha != "" && body != nil {
		local = map[string]io.ReadSeeker{sha: body}
	}
	s.dataWrotePathsWithContent(ctx, id, local, path)
}

func (s *Server) dataWrotePathsWithContent(ctx context.Context, id string, localBlobs map[string]io.ReadSeeker, paths ...string) {
	if s.Data == nil || id == "" || !s.dataOn(id) {
		return
	}
	ops := s.opStore()
	if ops == nil {
		s.dataWrote(ctx, id)
		return
	}
	var targetPaths []string
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if !dataExt(p) {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		targetPaths = append(targetPaths, p)
	}
	if len(targetPaths) == 0 {
		return
	}

	wasComplete := false
	if rtx, err := s.Data.readTx(ctx); err == nil {
		wasComplete, _, _ = s.Data.state(ctx, rtx, id)
		_ = rtx.Rollback()
	}

	s.dataBehind(id)
	if !s.dataOn(id) {
		return
	}
	st := s.dataProjectState(id)
	if !st.mu.TryLock() {
		s.dataApplyAsync(id)
		return
	}
	defer st.mu.Unlock()
	if !s.dataOn(id) {
		return
	}

	gen, epoch, exists, err := s.Data.passFence(ctx, id)
	if err != nil {
		log.Printf("beardrive: data index for %s: %v (retried on the next change)", id, err)
		s.dataApplyAsync(id)
		return
	}
	if !exists {
		return
	}

	rs := s.projectRemote(id)
	if rs == nil {
		return
	}
	if err := ops.EnsureBackfilled(ctx, id, rs.Backend); err != nil {
		log.Printf("beardrive: data index for %s: %v (retried on the next change)", id, err)
		s.dataApplyAsync(id)
		return
	}
	_, revBefore, err := ops.ProjectState(ctx, id)
	if err != nil {
		log.Printf("beardrive: data index for %s: %v (retried on the next change)", id, err)
		s.dataApplyAsync(id)
		return
	}

	rows := make([]dataRow, 0, len(targetPaths))
	done := make([]string, 0, len(targetPaths))
	maxGen := make(map[string]int64, len(targetPaths))
	allBuilt := true
	for _, p := range targetPaths {
		if !s.dataOn(id) {
			return
		}
		row, hasRow, ok := s.buildOpStoreDataRowWithLocal(ctx, id, rs, ops, p, localBlobs)
		if !ok {
			allBuilt = false
			continue
		}
		if hasRow {
			rows = append(rows, row)
		}
		done = append(done, p)
		maxGen[p] = revBefore
	}
	if !s.dataOn(id) {
		return
	}
	if len(rows) > 0 {
		if _, werr := s.Data.writeForEpoch(ctx, id, epoch, rows); werr != nil {
			if errors.Is(werr, errEpochStale) {
				if s.dataOn(id) {
					s.dataApplyAsync(id)
				}
				return
			}
			log.Printf("beardrive: data index for %s: %v (retried on the next change)", id, werr)
			s.dataApplyAsync(id)
			return
		}
	}
	if len(done) > 0 {
		slices.Sort(done)
		if cerr := ops.ClearDirtyDataPaths(ctx, id, done, maxGen, epoch); cerr != nil {
			allBuilt = false
		}
	}
	if wasComplete && allBuilt {
		if dirty, derr := ops.HasDirtyData(ctx, id); derr == nil && !dirty {
			if _, ferr := s.Data.finish(ctx, id, gen, epoch, time.Now()); ferr != nil {
				s.dataApplyAsync(id)
			}
			return
		}
	}
	s.dataApplyAsync(id)
}

func (s *Server) buildOpStoreDataRow(ctx context.Context, id string, rs *RemoteSource, ops *OpStore, p string) (row dataRow, hasRow, ok bool) {
	return s.buildOpStoreDataRowWithLocal(ctx, id, rs, ops, p, nil)
}

func (s *Server) buildOpStoreDataRowWithLocal(ctx context.Context, id string, rs *RemoteSource, ops *OpStore, p string, localBlobs map[string]io.ReadSeeker) (row dataRow, hasRow, ok bool) {
	fi, deleted, exists, win, err := ops.FileRecord(ctx, id, p)
	if err != nil {
		return dataRow{}, false, false
	}
	if !exists {
		return dataRow{}, false, true
	}
	if deleted || !isDataFile(p, fi) {
		return dataRow{
			path: p, win: win, changedAt: fi.Time,
			changedBy: firstNonEmpty(fi.User, fi.Author), deleted: true,
		}, true, true
	}
	row = dataRow{
		path: p, win: win, sha: fi.Blob, changedAt: fi.Time,
		changedBy: firstNonEmpty(fi.User, fi.Author),
	}
	if fi.Size > dataMaxFile {
		row.err = fmt.Sprintf("larger than the %d MiB a file may index", dataMaxFile>>20)
		return row, true, true
	}
	var b []byte
	if src := localBlobs[fi.Blob]; src != nil {
		if _, serr := src.Seek(0, io.SeekStart); serr == nil {
			if lb, rerr := io.ReadAll(io.LimitReader(src, dataMaxFile+1)); rerr == nil {
				b = lb
			}
		}
	}
	if b == nil {
		rc, oerr := rs.OpenBlob(ctx, fi.Blob)
		if oerr != nil {
			return dataRow{}, false, false
		}
		var rerr error
		b, rerr = io.ReadAll(io.LimitReader(rc, dataMaxFile+1))
		rc.Close()
		if rerr != nil {
			return dataRow{}, false, false
		}
	}
	row.doc, row.err = decodeData(p, b)
	return row, true, true
}

// dataBoot queues a pass for every project with data on, once per process:
// a write this process never saw happened while it was down.
func (s *Server) dataBoot() {
	if s.Data == nil || s.Projects == nil {
		return
	}
	projects := s.Projects.List()
	baseCtx := s.collabContext()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		dataBootSem <- struct{}{}
		defer func() { <-dataBootSem }()
		for _, p := range projects {
			if baseCtx.Err() != nil {
				return
			}
			if !p.Data {
				continue
			}
			// dataApplyLocked -> dataPassOpStore reconciles project_files against data_items
			// under the shared dirty:<project> lease, so cold pods must not blindly queue all
			// 50k paths unleased in data_dirty here.
			st := s.dataProjectState(p.ID)
			st.mu.Lock()
			ctx, cancel := context.WithTimeout(baseCtx, 10*time.Minute)
			err := s.dataApplyLocked(ctx, p.ID, st)
			cancel()
			st.mu.Unlock()
			if err != nil {
				log.Printf("beardrive: data index for %s: %v (retried on the next change)", p.ID, err)
			}
		}
	}()
}

// isDataFile says whether a path is indexed: JSON, or Markdown (for its
// frontmatter), and not a link.
func isDataFile(path string, fi FileInfo) bool {
	if fi.Link != "" || !isBlobSHA(fi.Blob) {
		return false
	}
	ext := strings.ToLower(path[strings.LastIndexByte(path, '.')+1:])
	return ext == "json" || ext == "md"
}

// dataApplyLocked runs one pass. A pass that fails leaves the project marked
// behind, best effort and on its own clock: the request's context may be what
// ended it.
func (s *Server) dataApplyLocked(ctx context.Context, id string, st *dataProject) error {
	err := s.dataPass(ctx, id, st)
	if err != nil && s.dataOn(id) {
		lctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if lerr := s.Data.lower(lctx, id); lerr != nil {
			err = errors.Join(err, lerr)
		}
	}
	return err
}

// dataOn says whether a project still has Data on, as the registry stands: a
// pass checks it before each write, so turning Data off (here or on another
// process) ends a pass at its next slice rather than letting it write rows
// back after the index was dropped.
func (s *Server) dataOn(id string) bool {
	p, ok := s.Projects.Get(id)
	return ok && p.Data
}

func (s *Server) dataPass(ctx context.Context, id string, st *dataProject) error {
	if !s.dataOn(id) {
		return nil
	}
	// Read before the fold: a change that moves it after this is one the
	// fold may not hold, and then this pass is not the one that catches the
	// index up (DataIndex.finish).
	gen, epoch, exists, err := s.Data.passFence(ctx, id)
	if err != nil {
		return err
	}
	missing := !exists
	if !exists {
		// A legacy enabled project may have no state row. Insert a unique positive
		// epoch with ON CONFLICT DO NOTHING so any existing negative drop tombstone
		// preserves disabled state across processes.
		now := max(time.Now().UnixNano(), int64(1))
		if _, err := s.Data.w.ExecContext(ctx, s.Data.q(`INSERT INTO data_projects (project, complete, applied_at, gen, epoch) VALUES (?, 0, '', ?, ?) ON CONFLICT (project) DO NOTHING`), id, now, now); err != nil {
			return err
		}
		gen, epoch, exists, err = s.Data.passFence(ctx, id)
		if err != nil || !exists {
			return err
		}
	}
	_, v, err := s.projectVolume(id)
	if err != nil {
		return err
	}
	rs, ok := v.source.(*RemoteSource)
	if !ok {
		return nil
	}
	if ops := s.opStore(); ops != nil {
		return s.dataPassOpStore(ctx, id, rs, ops, st, missing, gen, epoch)
	}
	return nil
}

func (s *Server) projectRemote(id string) *RemoteSource {
	_, v, err := s.projectVolume(id)
	if err != nil {
		return nil
	}
	rs, _ := v.source.(*RemoteSource)
	return rs
}

func (s *Server) dataPassOpStore(ctx context.Context, id string, rs *RemoteSource, ops *OpStore, st *dataProject, missing bool, gen, epoch int64) error {
	if err := ops.EnsureBackfilled(ctx, id, rs.Backend); err != nil {
		return err
	}
	if missing || st.knownEpoch == 0 || st.knownEpoch != epoch {
		err := ops.ReconcileDataDirtyLeased(ctx, id, func() (map[string]dataKnown, error) {
			return s.Data.known(ctx, id)
		}, epoch)
		if err != nil {
			if errors.Is(err, errDirtyLeaseBusy) {
				s.scheduleDataRetry(id, dataLeaseRetryDelay)
				return nil
			}
			return err
		}
		st.knownEpoch = epoch
	}
	complete := true
	const maxLeaseRetries = 3
	leaseRetries := 0
	for {
		if !s.dataOn(id) {
			return nil
		}
		var processed int
		var passComplete = true
		n, err := ops.RunDirtyDataPass(ctx, id, dataApplyChunkFiles, func(txPaths []string) ([]string, error) {
			rows := make([]dataRow, 0, len(txPaths))
			done := make([]string, 0, len(txPaths))
			for _, p := range txPaths {
				if !s.dataOn(id) {
					return nil, nil
				}
				row, hasRow, ok := s.buildOpStoreDataRow(ctx, id, rs, ops, p)
				if !ok {
					passComplete = false
					continue
				}
				if hasRow {
					rows = append(rows, row)
				}
				done = append(done, p)
			}
			if !s.dataOn(id) {
				return nil, nil
			}
			if len(rows) > 0 {
				if _, werr := s.Data.writeForEpoch(ctx, id, epoch, rows); werr != nil {
					return nil, werr
				}
			}
			return done, nil
		})
		if err != nil {
			if errors.Is(err, errDirtyLeaseBusy) {
				if leaseRetries < maxLeaseRetries {
					leaseRetries++
					select {
					case <-ctx.Done():
						return nil
					case <-time.After(100 * time.Millisecond):
						continue
					}
				}
				// Another worker owns the dirty queue; schedule one background retry
				// after the lease releases/expires without promoting complete or moving gen.
				s.scheduleDataRetry(id, dataLeaseRetryDelay)
				return nil
			}
			return err
		}
		leaseRetries = 0
		processed = n
		if !passComplete {
			complete = false
		}
		if processed == 0 || !passComplete {
			break
		}
	}
	if !complete {
		return s.Data.lower(ctx, id)
	}
	_, err := s.Data.finish(ctx, id, gen, epoch, time.Now())
	return err
}

// dataWriteKnown writes rows and records what the index then holds. A row the
// index refused already held a newer one, from another process or a newer
// fold; recording ours as known would make later passes skip a path whose row
// they never wrote, so a refusal reloads what is really there instead.
func (s *Server) dataWriteKnown(ctx context.Context, id string, st *dataProject, rows []dataRow) error {
	refused, err := s.Data.write(ctx, id, rows)
	if err != nil || refused > 0 {
		var lerr error
		if st.known, lerr = s.Data.known(ctx, id); lerr != nil {
			st.known = nil
			return errors.Join(err, lerr)
		}
		return err
	}
	for _, r := range rows {
		st.known[r.path] = dataKnown{win: string(r.win), deleted: r.deleted}
	}
	return nil
}

// A pass fetches and writes at most this much at a time.
var (
	dataApplyChunkFiles       = 256
	dataApplyChunkBytes int64 = 16 << 20
)

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// decodeData turns a file's bytes into the document a query reads, or the
// reason it cannot. JSON is stored as written, so a number keeps every digit.
// Markdown is its frontmatter, typed by YAML; a note with none is an empty
// document, not an error — most notes are not data.
func decodeData(path string, b []byte) ([]byte, string) {
	doc, msg := decodeDoc(path, b)
	if doc != nil && !dataHoldable(doc) {
		return nil, "holds a character the index cannot store (a NUL, an unpaired surrogate, or bytes that are not UTF-8)"
	}
	return doc, msg
}

// dataHoldable says whether both index dialects can store a document.
// json.Valid accepts bytes that are not UTF-8 and the escapes for a NUL and
// an unpaired surrogate; Postgres refuses all three in JSONB, and one such
// row used to fail its whole slice on every pass, so nothing after it was
// ever indexed. The escapes are read as written: a decoder would turn an
// unpaired surrogate into U+FFFD, the same character a document may spell on
// purpose, and that one every dialect stores.
func dataHoldable(doc []byte) bool {
	if !utf8.Valid(doc) {
		return false
	}
	// The document is valid JSON, so every backslash opens an escape inside
	// a string, and the only escape with digits is \uXXXX.
	for i := 0; i < len(doc); i++ {
		if doc[i] != '\\' {
			continue
		}
		if doc[i+1] != 'u' {
			i++
			continue
		}
		r := jsonEscape(doc[i+2 : i+6])
		i += 5
		switch {
		case r == 0:
			return false
		case r >= 0xdc00 && r <= 0xdfff:
			return false // a low surrogate with no high one before it
		case r >= 0xd800 && r <= 0xdbff:
			if i+6 >= len(doc) || doc[i+1] != '\\' || doc[i+2] != 'u' {
				return false
			}
			if lo := jsonEscape(doc[i+3 : i+7]); lo < 0xdc00 || lo > 0xdfff {
				return false
			}
			i += 6
		}
	}
	return true
}

// jsonEscape is the code unit four hex digits name.
func jsonEscape(hex []byte) rune {
	var r rune
	for _, c := range hex {
		switch {
		case c >= '0' && c <= '9':
			r = r<<4 | rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r<<4 | rune(c-'a'+10)
		default:
			r = r<<4 | rune(c-'A'+10)
		}
	}
	return r
}

func decodeDoc(path string, b []byte) ([]byte, string) {
	if len(b) > dataMaxFile {
		return nil, fmt.Sprintf("larger than the %d MiB a file may index", dataMaxFile>>20)
	}
	if strings.HasSuffix(strings.ToLower(path), ".json") {
		if !json.Valid(b) {
			return nil, "not valid JSON"
		}
		return b, ""
	}
	fm, ok := frontmatterYAML(b)
	if !ok {
		return []byte("{}"), ""
	}
	var v map[string]any
	if err := yaml.Unmarshal(fm, &v); err != nil {
		return nil, "frontmatter is not valid YAML"
	}
	if v == nil {
		return []byte("{}"), ""
	}
	out, err := json.Marshal(v)
	if err != nil {
		return nil, "frontmatter has a value JSON cannot hold"
	}
	return out, ""
}

// frontmatterYAML is the YAML between a leading --- fence and its closing
// fence, the same block the viewer renders as a table.
func frontmatterYAML(src []byte) ([]byte, bool) {
	rest, ok := bytes.CutPrefix(src, []byte("---\n"))
	if !ok {
		if rest, ok = bytes.CutPrefix(src, []byte("---\r\n")); !ok {
			return nil, false
		}
	}
	loc := fmCloseRe.FindIndex(rest)
	if loc == nil {
		return nil, false
	}
	return rest[:loc[0]], true
}

// ---- the Data setting ----

// handleProjectData turns a project's data index on or off. Any member who can
// write the project may: the index holds nothing more than the files, and a
// query is filtered for each reader like every other route.
func (s *Server) handleProjectData(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("project")
	if _, ok := s.project(w, r, id, PermWrite); !ok {
		return
	}
	if s.Data == nil {
		http.Error(w, "this hub has no data index", http.StatusNotImplemented)
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<10)).Decode(&req); err != nil || req.Enabled == nil {
		http.Error(w, `send {"enabled": true} or {"enabled": false}`, http.StatusBadRequest)
		return
	}
	if err := s.Projects.SetData(id, *req.Enabled); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	st := s.dataProjectState(id)
	if *req.Enabled {
		if err := s.Data.start(r.Context(), id); err != nil {
			storageErr(w, http.StatusBadGateway, "could not start the data index", err)
			return
		}
		if ops := s.opStore(); ops != nil {
			if rs := s.projectRemote(id); rs != nil {
				_ = ops.EnsureBackfilled(r.Context(), id, rs.Backend)
			}
			_, epoch, _, err := s.Data.passFence(r.Context(), id)
			if err != nil {
				storageErr(w, http.StatusBadGateway, "could not inspect the data index", err)
				return
			}
			if err := ops.MarkAllDataFilesDirty(r.Context(), id, epoch); err != nil {
				storageErr(w, http.StatusBadGateway, "could not queue project files for indexing", err)
				return
			}
		}
		s.dataApplyAsync(id)
	} else {
		st.mu.Lock()
		err := s.Data.dropProject(r.Context(), id)
		st.known = nil
		st.knownEpoch = 0
		st.mu.Unlock()
		if err != nil {
			storageErr(w, http.StatusBadGateway, "could not drop the data index", err)
			return
		}
	}
	writeJSON(w, map[string]any{"ok": true, "data": *req.Enabled})
}

// ---- queries ----

// dataReady answers for a project whose data is off, or a hub with no index.
func (s *Server) dataReady(w http.ResponseWriter, r *http.Request) bool {
	p, ok := projectFromCtx(r)
	if s.Data == nil || !ok || !p.Data {
		http.Error(w, "data queries are not enabled for this project", http.StatusNotFound)
		return false
	}
	actor := s.requestUser(r).Email
	if actor == "" {
		actor = s.clientIP(r)
	}
	if !s.dataLimiter().allow(actor) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "too many data queries; slow down", http.StatusTooManyRequests)
		return false
	}
	return true
}

// dataLimiter is a token bucket per principal, so one caller's loop cannot
// take the query pool every screen shares.
func (s *Server) dataLimiter() *rateLimiter {
	s.dataLimitOnce.Do(func() { s.dataLimit = newRateLimiter(dataQueriesPerMinute) })
	return s.dataLimit
}

const dataQueriesPerMinute = 600

// dataCursor binds a page to the version of the results it came from.
type dataCursor struct {
	Offset int    `json:"o"`
	ETag   string `json:"e"`
}

func (s *Server) handleDataQuery(v *volume, w http.ResponseWriter, r *http.Request) {
	if !s.dataReady(w, r) {
		return
	}
	var q dataQuery
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&q); err != nil {
		http.Error(w, "bad query: "+err.Error(), http.StatusBadRequest)
		return
	}
	var cur dataCursor
	if q.Cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err != nil || json.Unmarshal(raw, &cur) != nil || cur.Offset < 0 {
			http.Error(w, "invalid cursor", http.StatusBadRequest)
			return
		}
	}
	project := projectID(r)
	plan, err := compileDataQuery(s.Data.d, project, s.visibility(r), q, cur.Offset)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), dataStatementTimeout+time.Second)
	defer cancel()
	tx, err := s.Data.readTx(ctx)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "data is temporarily unavailable", err)
		return
	}
	defer tx.Rollback()

	digest, errs, err := s.Data.rowsDigest(ctx, tx, plan.fileWhere, plan.fileArgs)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "data is temporarily unavailable", err)
		return
	}
	pageless := q
	pageless.Cursor = ""
	etag := dataETag(pageless, digest)
	if q.Cursor != "" && cur.ETag != etag {
		http.Error(w, "the results changed since this cursor; start again from the first page", http.StatusConflict)
		return
	}
	pageTag := etag
	if cur.Offset > 0 {
		pageTag = dataETag(q, digest)
	}
	w.Header().Set("ETag", pageTag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), pageTag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	complete, asOf, err := s.Data.state(ctx, tx, project)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "data is temporarily unavailable", err)
		return
	}
	out := map[string]any{"errors": errs, "as_of": asOf, "complete": complete}

	rows, err := tx.QueryContext(ctx, plan.sql, plan.args...)
	if err != nil {
		dataQueryErr(w, err)
		return
	}
	defer rows.Close()
	scanned := 0
	switch {
	case plan.countOnly:
		var n int
		if rows.Next() {
			rows.Scan(&n)
		}
		out["count"] = n
	case plan.group:
		var groups []map[string]any
		for rows.Next() {
			vals := make([]any, len(plan.cols)+1)
			ptrs := make([]any, len(vals))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				dataQueryErr(w, err)
				return
			}
			if scanned += scannedBytes(vals); scanned > dataMaxResponse {
				tooLarge(w)
				return
			}
			g := map[string]any{}
			for i, e := range plan.cols {
				g[e.label] = dataValue(e, vals[i])
			}
			g["count"] = vals[len(vals)-1]
			groups = append(groups, g)
		}
		if len(groups) > dataMaxGroups {
			http.Error(w, fmt.Sprintf("more than %d groups; narrow the query", dataMaxGroups), http.StatusBadRequest)
			return
		}
		out["groups"] = nonNil(groups)
	default:
		base := dataURLBase(r) + "/" + url.PathEscape(project) + "/"
		var list []map[string]any
		docRead := map[string]bool{}
		for rows.Next() {
			vals := make([]any, len(plan.cols)+1)
			ptrs := make([]any, len(vals))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				dataQueryErr(w, err)
				return
			}
			if scanned += scannedBytes(vals); scanned > dataMaxResponse {
				tooLarge(w)
				return
			}
			path := sqlString(vals[0])
			row := map[string]any{}
			for i, e := range plan.cols {
				if e.label == "$url" {
					row[e.label] = base + encodeSegments(path)
					continue
				}
				if e.label == "$doc" {
					docRead[path] = true
				}
				row[e.label] = dataValue(e, vals[i+1])
			}
			list = append(list, row)
		}
		if len(list) > plan.limit {
			list = list[:plan.limit]
			next, _ := json.Marshal(dataCursor{Offset: plan.offset + plan.limit, ETag: etag})
			out["next"] = base64.RawURLEncoding.EncodeToString(next)
		}
		out["rows"] = nonNil(list)
		s.recordDataReads(r, docRead)
	}
	if err := rows.Err(); err != nil {
		dataQueryErr(w, err)
		return
	}
	body, err := json.Marshal(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(body) > dataMaxResponse {
		tooLarge(w)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

// scannedBytes is what one scanned row holds, counted as it arrives: an
// answer past dataMaxResponse is refused before the rest of it is read into
// memory, not after the whole page is built.
func scannedBytes(vals []any) int {
	n := 0
	for _, v := range vals {
		switch x := v.(type) {
		case []byte:
			n += len(x)
		case string:
			n += len(x)
		default:
			n += 8
		}
	}
	return n
}

func tooLarge(w http.ResponseWriter) {
	http.Error(w, "the answer is larger than 4 MiB; select fewer fields or lower the limit", http.StatusRequestEntityTooLarge)
}

// dataETag is a query's version: its meaning (the engine), the question, and
// the rows it reads as this caller sees them.
func dataETag(q dataQuery, digest string) string {
	h := sha256.New()
	h.Write([]byte(dataEngine + "\n"))
	h.Write(q.canonical())
	h.Write([]byte("\n" + digest))
	return `"` + hex.EncodeToString(h.Sum(nil)[:16]) + `"`
}

// dataQueryErr reports a statement the database refused or gave up on. The
// timeout is the caller's to act on; anything else is the hub's.
func dataQueryErr(w http.ResponseWriter, err error) {
	if strings.Contains(err.Error(), "statement timeout") || strings.Contains(err.Error(), "deadline exceeded") ||
		strings.Contains(err.Error(), "canceling statement") || strings.Contains(err.Error(), "interrupted") {
		http.Error(w, "the query took longer than 2s; narrow the pattern or the filter", http.StatusRequestTimeout)
		return
	}
	storageErr(w, http.StatusBadGateway, "the query failed", err)
}

func nonNil(v []map[string]any) []map[string]any {
	if v == nil {
		return []map[string]any{}
	}
	return v
}

func sqlString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	return ""
}

// dataValue is one scanned column as JSON: a document value as the JSON it
// is, anything else as text or null.
func dataValue(e dataExpr, v any) any {
	if v == nil {
		return nil
	}
	s := sqlString(v)
	if e.kind == exprJSON {
		return json.RawMessage(s)
	}
	if n, ok := v.(int64); ok {
		return n
	}
	return s
}

// dataURLBase is the origin links point at: the MCP door's when the query
// came through it, else the request's own.
func dataURLBase(r *http.Request) string {
	if base, ok := r.Context().Value(mcpBaseKey{}).(string); ok && base != "" {
		return base
	}
	return requestBaseURL(r)
}

// recordDataReads counts a whole document returned by a query as a read of
// its file, as reading the file would: an agent's through MCP, a person's
// otherwise. A projection of a few fields is not a read, and neither is
// anything an app reads: a server mirroring data is not attention.
func (s *Server) recordDataReads(r *http.Request, paths map[string]bool) {
	if isAppPrincipal(s.requestUser(r).Email) {
		return
	}
	for path := range paths {
		if _, mcp := grantFrom(r.Context()); mcp {
			s.recordAgentRead(r, path)
		} else {
			s.recordRead(r, path)
		}
	}
}

// ---- describe ----

// dataDescribeQuery is the body of /data/describe and the MCP describe tool.
type dataDescribeQuery struct {
	Pattern string `json:"pattern" jsonschema:"Project path pattern, as in query."`
	Each    string `json:"each,omitempty" jsonschema:"JSON pointer to an array, as in query."`
	Field   string `json:"field,omitempty" jsonschema:"Describe the fields under this one (e.g. next_action). Default: the top level."`
}

// dataDescribeSample bounds how many documents describe reads.
const dataDescribeSample = 500

type fieldStat struct {
	Path    string         `json:"path"`
	Present int            `json:"present"`
	Types   map[string]int `json:"types"`
	Top     []valueCount   `json:"top,omitempty"`
	values  map[string]int
}

type valueCount struct {
	Value any `json:"value"`
	Count int `json:"count"`
}

// handleDataDescribe tells a caller what the documents under a pattern hold:
// each field one level down, how often it is there, its types, and its most
// common values — so an agent can write a query without reading files first.
func (s *Server) handleDataDescribe(v *volume, w http.ResponseWriter, r *http.Request) {
	if !s.dataReady(w, r) {
		return
	}
	var q dataDescribeQuery
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<14)).Decode(&q); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	project := projectID(r)
	plan, err := compileDataQuery(s.Data.d, project, s.visibility(r), dataQuery{
		Pattern: q.Pattern, Each: q.Each, Select: []string{"$doc"}, Limit: dataDescribeSample,
	}, 0)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var under []string
	if q.Field != "" {
		if !fieldKeyRe.MatchString(q.Field) {
			http.Error(w, "bad field", http.StatusBadRequest)
			return
		}
		under = strings.Split(q.Field, ".")
	}
	ctx, cancel := context.WithTimeout(r.Context(), dataStatementTimeout+time.Second)
	defer cancel()
	tx, err := s.Data.readTx(ctx)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "data is temporarily unavailable", err)
		return
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, plan.sql, plan.args...)
	if err != nil {
		dataQueryErr(w, err)
		return
	}
	defer rows.Close()
	stats := map[string]*fieldStat{}
	docs := 0
	for rows.Next() && docs < dataDescribeSample {
		var path, doc any
		if err := rows.Scan(&path, &doc); err != nil {
			dataQueryErr(w, err)
			return
		}
		var v any
		if json.Unmarshal([]byte(sqlString(doc)), &v) != nil {
			continue
		}
		docs++
		for _, k := range under {
			m, _ := v.(map[string]any)
			v = m[k]
		}
		m, ok := v.(map[string]any)
		if !ok {
			continue
		}
		for k, val := range m {
			name := k
			if q.Field != "" {
				name = q.Field + "." + k
			}
			st := stats[name]
			if st == nil {
				st = &fieldStat{Path: name, Types: map[string]int{}, values: map[string]int{}}
				stats[name] = st
			}
			st.Present++
			st.Types[jsonTypeName(val)]++
			// Only short values are tallied: a top value is a label, and
			// keeping every long string would hold the whole sample twice.
			switch val.(type) {
			case string, float64, bool:
				if b, _ := json.Marshal(val); len(b) <= dataMaxTopValue {
					st.values[string(b)]++
				}
			}
		}
	}
	out := make([]*fieldStat, 0, len(stats))
	for _, st := range stats {
		for v, n := range st.values {
			st.Top = append(st.Top, valueCount{Value: json.RawMessage(v), Count: n})
		}
		sort.Slice(st.Top, func(i, j int) bool {
			if st.Top[i].Count != st.Top[j].Count {
				return st.Top[i].Count > st.Top[j].Count
			}
			return string(st.Top[i].Value.(json.RawMessage)) < string(st.Top[j].Value.(json.RawMessage))
		})
		if len(st.Top) > 5 {
			st.Top = st.Top[:5]
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Present != out[j].Present {
			return out[i].Present > out[j].Present
		}
		return out[i].Path < out[j].Path
	})
	writeJSON(w, map[string]any{"documents": docs, "fields": out})
}

func jsonTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case float64:
		return "number"
	case bool:
		return "boolean"
	case []any:
		return "array"
	}
	return "object"
}
