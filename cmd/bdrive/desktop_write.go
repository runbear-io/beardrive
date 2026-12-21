package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/webapp"
)

// The Mac app's editor saves through here (v2 e2): PUT
// /api/p/<id>/file?path=<p>&base=<sha> writes the body into the working
// folder, and the daemon journals and pushes it like any other local edit.
// It is the local MCP's write (localMCP.put): the staged swap that keeps a
// concurrent writer's save instead of overwriting it, the quarantine that
// keeps refused bytes from syncing, and Session.Writable, which refuses
// read-only and denied folders.
//
// base may also come as If-Match (what the editor's putText sends). A base
// that is not what the file holds now is a 409, which the editor answers by
// rebasing three ways and sending again. If-None-Match: * creates only.
// With neither, the write is unconditional, like the hub's upload/content.

var desktopWriteMu sync.Mutex // one write at a time; put takes the volume lock too

func handleDesktopWrite(w http.ResponseWriter, r *http.Request) {
	// Strict: a path is taken as written, never re-rooted ("../x" is not "x").
	rel := r.URL.Query().Get("path")
	if !journal.SafePath(rel) || config.ReservedPath(rel) {
		http.Error(w, "name a file in the project", http.StatusBadRequest)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, localReadMax))
	if err != nil {
		http.Error(w, rel+" is too large to save from the app", http.StatusRequestEntityTooLarge)
		return
	}
	v, ok := desktopView(w, r, false)
	if !ok {
		return
	}
	defer v.close()
	if err := v.sess.Writable(rel); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	desktopWriteMu.Lock()
	defer desktopWriteMu.Unlock()
	m := &localMCP{v: v}
	now, err := m.nowSHA(rel)
	if err != nil {
		http.Error(w, err.Error(), putStatus(err))
		return
	}
	base := r.URL.Query().Get("base")
	if base == "" {
		base = strings.Trim(r.Header.Get("If-Match"), `"`)
	}
	parkAsked := r.Header.Get("X-Bdrive-Park-On-Conflict") != "" && len(body) > 0
	switch {
	case r.Header.Get("If-None-Match") == "*":
		if now != "" {
			// A closing editor flushing a conflict copy it already named:
			// move on a second at a time, as the hub does.
			if _, isCopy := webapp.ShiftConflictName(rel, 0); parkAsked && isCopy {
				desktopPark(w, m, rel, now, body, func(i int) string { n, _ := webapp.ShiftConflictName(rel, i+1); return n })
				return
			}
			http.Error(w, rel+" already exists; nothing was written", http.StatusConflict)
			return
		}
	case base == "":
		base = now // unconditional
	case base != now:
		if parkAsked {
			desktopPark(w, m, rel, now, body, conflictNamer(rel))
			return
		}
		msg := rel + " changed since you opened it; nothing was written — reload it and redo the change"
		if now == "" {
			msg = rel + " was deleted since you opened it; nothing was written"
		}
		http.Error(w, msg, http.StatusConflict)
		return
	default:
		// The hub's backstop for an editor that attached before its
		// document had content: a based save that empties or sharply
		// shrinks the file needs X-Bdrive-Confirm-Shrink. Same 422 body as
		// upload/content, which the editor turns into its "are you sure".
		if was := currentSize(v, rel); webapp.SharpShrink(was, int64(len(body))) && r.Header.Get("X-Bdrive-Confirm-Shrink") == "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			json.NewEncoder(w).Encode(map[string]any{
				"error": "this save would empty or sharply shrink the file", "shrink": true,
				"sha": now, "size": was, "path": rel,
			})
			return
		}
	}
	if _, err := m.put(rel, body, base); err != nil {
		if parkAsked && errors.Is(err, errConflict) {
			now, _ = m.nowSHA(rel)
			desktopPark(w, m, rel, now, body, conflictNamer(rel))
			return
		}
		http.Error(w, err.Error(), putStatus(err))
		return
	}
	sum := sha256.Sum256(body)
	writeDesktopJSON(w, map[string]any{"sha": hex.EncodeToString(sum[:]), "path": rel})
}

// putStatus: only another writer is a conflict (409), which the editor
// answers by rebasing. Anything else must not look like one, or the editor
// rebases forever against an error that never clears.
func putStatus(err error) int {
	switch {
	case errors.Is(err, errConflict):
		return http.StatusConflict
	case errors.Is(err, errBusy):
		return http.StatusServiceUnavailable
	case errors.Is(err, errBadPath):
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// currentSize is rel's size now: the working file, else the journaled one.
func currentSize(v *projectView, rel string) int64 {
	if fi, err := os.Lstat(filepath.Join(v.root, filepath.FromSlash(rel))); err == nil {
		return fi.Size()
	}
	return v.ix.Files[rel].Size
}

func conflictNamer(rel string) func(int) string {
	s, _ := config.LoadSettings()
	who := webapp.User{Email: s.Email, Name: s.Name}
	t0 := time.Now()
	return func(i int) string { return webapp.ConflictPath(rel, who, t0.Add(time.Duration(i)*time.Second)) }
}

// desktopPark keeps a save that lost its base beside the file as a conflict
// copy (create-only), in this request: a closing window's last save cannot
// answer a 409 by parking its text itself (X-Bdrive-Park-On-Conflict).
func desktopPark(w http.ResponseWriter, m *localMCP, rel, head string, body []byte, name func(int) string) {
	sum := sha256.Sum256(body)
	ours := hex.EncodeToString(sum[:])
	for i := range 8 {
		n := name(i)
		if err := m.v.sess.Writable(n); err != nil {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		switch have, err := m.nowSHA(n); {
		case err != nil:
			http.Error(w, err.Error(), putStatus(err))
			return
		case have == ours: // a retry whose first answer was lost
		case have != "":
			continue // that second's copy is somebody else's
		default:
			if _, err := m.put(n, body, ""); errors.Is(err, errConflict) {
				continue
			} else if err != nil {
				http.Error(w, err.Error(), putStatus(err))
				return
			}
		}
		writeDesktopJSON(w, map[string]any{"ok": true, "path": rel, "sha": head, "parked": n})
		return
	}
	http.Error(w, "no free name for a conflict copy of "+rel, http.StatusConflict)
}
