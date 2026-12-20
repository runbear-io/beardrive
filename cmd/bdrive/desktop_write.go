package main

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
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
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	base := r.URL.Query().Get("base")
	if base == "" {
		base = strings.Trim(r.Header.Get("If-Match"), `"`)
	}
	switch {
	case r.Header.Get("If-None-Match") == "*":
		if now != "" {
			http.Error(w, rel+" already exists; nothing was written", http.StatusConflict)
			return
		}
	case base == "":
		base = now // unconditional
	case base != now:
		msg := rel + " changed since you opened it; nothing was written — reload it and redo the change"
		if now == "" {
			msg = rel + " was deleted since you opened it; nothing was written"
		}
		http.Error(w, msg, http.StatusConflict)
		return
	}
	if _, err := m.put(rel, body, base); err != nil {
		// Past the checks above, put refuses only for a writer that got in
		// between (kept, never overwritten) or a lock it could not take.
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	sum := sha256.Sum256(body)
	writeDesktopJSON(w, map[string]any{"sha": hex.EncodeToString(sum[:]), "path": rel})
}
