package webapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/runbear-io/beardrive/internal/journal"
)

// Restore puts an old version of a file back — as a NEW op, never by editing
// history. The blob is already in the store (they are retained forever), so
// this is the upload commit minus the upload: find the historical op, journal
// a put pointing at the same blob, done. Every device then converges on it
// like any other change, and the restore is itself restorable.
//
// What it deliberately is not: removing the offending ops. That would break
// one-writer-per-journal, strand peers that already replayed them, and
// corrupt the push cursor.

// handleRestore serves POST /api/p/<id>/restore {path, sha}.
func (s *Server) handleRestore(v *volume, w http.ResponseWriter, r *http.Request) {
	r, sink := withReceiptSink(r)
	up := s.gateUpload(v, w) // a read-only hub stays read-only
	if up == nil {
		return
	}
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	var req struct {
		Path string `json:"path"`
		SHA  string `json:"sha"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	p, err := cleanUploadPath(req.Path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !s.writablePath(w, r, p) {
		return
	}
	if !blobRe.MatchString(req.SHA) {
		http.Error(w, "sha must be 64 lowercase hex chars", http.StatusBadRequest)
		return
	}
	var found *journal.Op
	var cur FileInfo
	var hasCur bool
	if rs.ops != nil {
		project := r.PathValue("project")
		if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		op, ok, err := rs.ops.FindVersionInChain(r.Context(), project, p, req.SHA)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if ok {
			found = &op
		}
		cur, hasCur, err = rs.ops.LiveFile(r.Context(), project, p)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	} else {
		keep, err := rs.listJournals(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		files, moves, _, err := rs.filesMovesCoverageFor(r.Context(), keep)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		parsed, err := rs.parsedJournals(r.Context(), keep)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		chain := chainSegments(moves, p)
		for j := range parsed {
			s := parsed[j]
			for i := range s {
				op := &s[i]
				if op.Kind == journal.KindPut && op.Blob == req.SHA && inSegments(chain, op.Path, op.Time) {
					if found == nil || journal.Less(*op, *found) {
						found = op
					}
				}
			}
		}
		cur, hasCur = files[p]
	}
	if found == nil {
		http.Error(w, "no such version of that file", http.StatusNotFound)
		return
	}
	if !s.visibility(r).canRead(found.Path) {
		http.Error(w, "no such version of that file", http.StatusNotFound)
		return
	}
	if hasCur && cur.Blob == req.SHA && cur.Link == "" {
		http.Error(w, "that version is already the current content of "+p, http.StatusConflict)
		return
	}
	var cb *commitBase
	if hasCur {
		cb = &commitBase{path: p, sha: cur.Blob, link: cur.Link, mustExist: true, blob: req.SHA}
	} else {
		cb = &commitBase{path: p, mustBeAbsent: true, blob: req.SHA}
	}
	// The blob is already stored, so a restore adds no bytes — but an org
	// whose plan is blocked must still be blocked from writing.
	org := s.orgOf(r.PathValue("project"))
	if err := s.quota().CheckWrite(org, 0); err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	note := fmt.Sprintf("restore %s@%s", p, req.SHA[:8])
	// Size comes from the historical op, never from the request body.
	if err := rs.commitIfBase(r.Context(), p, req.SHA, found.Size, s.requestUser(r), note, cb); err != nil {
		code := http.StatusBadGateway
		var stale *staleWriteError
		if errors.As(err, &stale) {
			code = http.StatusConflict
		} else if err == errBlobMissing {
			code = http.StatusConflict
		}
		http.Error(w, fmt.Sprintf("restore: %v", err), code)
		return
	}
	s.quota().RecordUsage(org, 0)
	v.invalidate()
	s.dataWrotePaths(r.Context(), projectID(r), p)
	s.scheduleArchive(projectID(r), rs.Backend)
	// Before the change frame goes out, so an editor in the room has the
	// restored text by the time it hears the file changed.
	folded := s.foldIntoRoom(r.Context(), projectID(r), p, req.SHA)
	// A restore writes a put op like any other edit, so it belongs in the same
	// count. The frontend's `file_restored` says which BUTTON was pressed; this
	// says a file changed.
	s.captureChange(r, "browser", 1, 0)
	s.publishChange(r, "browser", []string{p}, 1, 0)
	// "folded" tells the editor that asked that the room already holds the
	// restored text, so it must not splice it in a second time.
	resp := map[string]any{"ok": true, "blob": req.SHA, "size": found.Size, "folded": folded}
	const maxInlineRestoreBytes = 1 << 20
	if r.URL.Query().Get("text") == "1" && found.Size >= 0 && found.Size <= maxInlineRestoreBytes {
		if headFI, hasHeadNow := s.headFile(r.Context(), v, p); hasHeadNow {
			resp["head_blob"] = headFI.Blob
			if headFI.Blob == req.SHA {
				if rc, oerr := rs.OpenBlob(r.Context(), req.SHA); oerr == nil {
					body, rerr := io.ReadAll(io.LimitReader(rc, maxInlineRestoreBytes+1))
					_ = rc.Close()
					if rerr == nil && len(body) <= maxInlineRestoreBytes {
						head := body
						if len(head) > 8192 {
							head = head[:8192]
						}
						if !bytes.Contains(head, []byte{0}) && utf8.Valid(body) {
							resp["text"] = string(body)
						}
					}
				}
			}
		}
	}
	// The restore's own op: a reader on another hub process that echoes it
	// gets the restored version, never the one it replaced.
	stampReceipt(w, resp, sink.String())
	writeJSON(w, resp)
}
