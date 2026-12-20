package webapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/runbear-io/beardrive/internal/journal"
)

// handleMove serves POST /api/p/<id>/move {from, to}: a rename, journaled as
// the two ops a local `mv` produces — put(to) with the source's own blob, then
// delete(from) — in ONE append under the hub's device. No bytes are read or
// copied (the blob is already stored), so there is no size cap, and the read
// side (moves.go) pairs the two ops as a move, the way it pairs a scan's.
//
// Permission is write at both ends, through the same doors as every other
// write: a move out of a read-only folder is a delete there, a move into one
// is a put there. A source the caller cannot read is a 404, never a 403.
func (s *Server) handleMove(v *volume, w http.ResponseWriter, r *http.Request) {
	r, sink := withReceiptSink(r)
	if s.gateUpload(v, w) == nil { // a read-only hub stays read-only
		return
	}
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	from, err := cleanUploadPath(req.From)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	to, err := cleanUploadPath(req.To)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if from == to {
		http.Error(w, "from and to are the same path", http.StatusBadRequest)
		return
	}
	if !s.visibility(r).canRead(from) {
		http.Error(w, "no such file", http.StatusNotFound)
		return
	}
	if !s.writablePaths(w, r, []string{from, to}) {
		return
	}
	project := r.PathValue("project")
	var src FileInfo
	var hasSrc, hasDst bool
	if rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if src, hasSrc, err = rs.ops.LiveFile(r.Context(), project, from); err == nil {
			_, hasDst, err = rs.ops.LiveFile(r.Context(), project, to)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	} else {
		snap, err := v.snapshotHaving(r.Context(), from)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		src, hasSrc = snap.files[from]
		_, hasDst = snap.files[to]
	}
	if !hasSrc {
		http.Error(w, "no such file", http.StatusNotFound)
		return
	}
	// A file and a folder cannot share a name on any device's disk, so a move
	// that would make one is refused here, where every caller comes through —
	// not only in the MCP wrapper. Checked against the whole fold, unfiltered:
	// the collision is physical whoever can see the other path.
	if msg, err := moveCollision(r.Context(), v, rs, project, to, s.visibility(r)); err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	} else if msg != "" {
		http.Error(w, msg, http.StatusConflict)
		return
	}
	if hasDst {
		// No sha, and the same words as a hidden collision (moveTaken): the
		// destination may be a file this caller cannot read.
		http.Error(w, fmt.Sprintf(moveTaken, to), http.StatusConflict)
		return
	}
	// The blob is already stored, so a move adds no bytes — but an org whose
	// plan is blocked must still be blocked from writing.
	org := s.orgOf(project)
	if err := s.quota().CheckWrite(org, 0); err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	// Blobs before the journal: the put points at content a peer must be able
	// to fetch. A symlink has no blob.
	if src.Link == "" {
		if _, ok, err := rs.blobStat(r.Context(), src.Blob); err != nil {
			http.Error(w, fmt.Sprintf("move: %v", err), http.StatusBadGateway)
			return
		} else if !ok {
			http.Error(w, "content for "+from+" is no longer in the store", http.StatusConflict)
			return
		}
	}
	who := s.requestUser(r)
	note := "move " + from + " → " + to
	mode := src.Mode
	if mode == 0 {
		mode = 0o644
	}
	ops := []journal.Op{
		{Kind: journal.KindPut, Path: to, Blob: src.Blob, Size: src.Size, Mode: mode, Link: src.Link,
			User: who.Email, UserName: who.Name, Note: note},
		{Kind: journal.KindDelete, Path: from, User: who.Email, UserName: who.Name, Note: note},
	}
	// Held at both ends, inside the append's compare-and-swap: the source is
	// still the version read, and nothing landed at the destination since.
	base := &commitBase{path: from, sha: src.Blob, link: src.Link, mustExist: true,
		extra: []commitBase{{path: to, mustBeAbsent: true, blob: src.Blob, writeLink: src.Link}}}
	if err := rs.appendOpsIf(r.Context(), ops, base); err != nil {
		var stale *staleWriteError
		code := http.StatusBadGateway
		if errors.As(err, &stale) {
			code = http.StatusConflict
		}
		http.Error(w, fmt.Sprintf("move: %v", err), code)
		return
	}
	s.quota().RecordUsage(org, 0)
	v.invalidate()
	s.dataWrotePaths(r.Context(), projectID(r), to, from)
	s.scheduleArchive(projectID(r), rs.Backend)
	s.captureChange(r, "browser", 1, 1)
	s.publishChange(r, "browser", []string{to, from}, 1, 1)
	resp := map[string]any{"ok": true, "from": from, "to": to, "blob": src.Blob, "size": src.Size}
	stampReceipt(w, resp, sink.String())
	writeJSON(w, resp)
}

// moveTaken is the refusal for a destination that is already taken, shared
// by an existing file there and by any collision with a path the caller
// cannot read — so the words never tell a hidden path from a visible one.
const moveTaken = "%s already exists"

// moveCollision names why `to` cannot become a file: it is a folder already,
// or one of its parent folders is a file. "" means no collision. The check
// is physical, so it reads the whole fold — but the reason is spelled out
// only when the caller can read the path in the way: naming a hidden one
// would confirm it exists.
func moveCollision(ctx context.Context, v *volume, rs *RemoteSource, project, to string, vis pathFilter) (string, error) {
	isFolder := to + " is a folder; name a file inside it instead"
	var ancestors []string
	for p := to; strings.Contains(p, "/"); {
		p = p[:strings.LastIndexByte(p, '/')]
		ancestors = append(ancestors, p)
	}
	parentIsFile := func(a string) string {
		if !vis.canRead(a) {
			return fmt.Sprintf(moveTaken, to)
		}
		return "cannot move to " + to + ": " + a + " is a file, so it cannot also be a folder"
	}
	if rs.ops != nil {
		if dir, err := rs.ops.HasLivePrefix(ctx, project, to+"/", pathFilter{}); err != nil {
			return "", err
		} else if dir {
			seen, err := rs.ops.HasLivePrefix(ctx, project, to+"/", vis)
			if err != nil {
				return "", err
			}
			if !seen {
				return fmt.Sprintf(moveTaken, to), nil
			}
			return isFolder, nil
		}
		for _, a := range ancestors {
			if _, isFile, err := rs.ops.LiveFile(ctx, project, a); err != nil {
				return "", err
			} else if isFile {
				return parentIsFile(a), nil
			}
		}
		return "", nil
	}
	snap, err := v.snapshot(ctx)
	if err != nil {
		return "", err
	}
	// ponytail: O(files) scan of the fold; the snapshot path is the small,
	// non-OpStore hub. Add a prefix index if a big one ever lands here.
	msg := ""
	for f := range snap.files {
		if strings.HasPrefix(f, to+"/") {
			if vis.canRead(f) {
				return isFolder, nil
			}
			msg = fmt.Sprintf(moveTaken, to)
		}
	}
	if msg != "" {
		return msg, nil
	}
	for _, a := range ancestors {
		if _, isFile := snap.files[a]; isFile {
			return parentIsFile(a), nil
		}
	}
	return "", nil
}
