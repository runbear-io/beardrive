package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
)

// The Mac app's Keep on this Mac and Free up space (v2 e4): the file pin of
// `bdrive pin` (setPins) and d2's Session.Free, the same code paths the CLI
// takes. What a file is — on hub, on this Mac, kept — comes from /absent
// (desktop_open.go), which also reports the pins and whether lazy mode is on.

// keepTarget decodes {"path": ...} and opens the view, refusing a path that
// is not a file of the project or whose folder resolves outside the mount.
func keepTarget(w http.ResponseWriter, r *http.Request, body any, path *string, withRemote bool) (*projectView, bool) {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(body); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return nil, false
	}
	rel := *path
	if !journal.SafePath(rel) || config.ReservedPath(rel) {
		http.Error(w, "name a file in the project", http.StatusBadRequest)
		return nil, false
	}
	v, ok := desktopView(w, r, withRemote)
	if !ok {
		return nil, false
	}
	if _, known := v.ix.Files[rel]; !known {
		v.close()
		http.Error(w, "no such file in the project", http.StatusNotFound)
		return nil, false
	}
	// Nothing is downloaded into, or moved within, a folder that resolves
	// outside the mount (a symlinked parent).
	if !resolvesInside(v.root, filepath.Dir(filepath.Join(v.root, filepath.FromSlash(rel)))) {
		v.close()
		http.Error(w, rel+" is not inside the project folder on this Mac", http.StatusConflict)
		return nil, false
	}
	return v, true
}

// POST /api/desktop/p/{project}/keep {"path":"docs/a.pdf","keep":true} pins
// the file (keep:false unpins it) and, when keeping, puts it on disk now
// rather than at the daemon's next cycle.
func handleDesktopKeep(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
		Keep bool   `json:"keep"`
	}
	v, ok := keepTarget(w, r, &body, &body.Path, true)
	if !ok {
		return
	}
	defer v.close()
	rel := body.Path
	if !body.Keep && !v.proj.Lazy.IsPinned(rel) {
		writeDesktopJSON(w, map[string]any{"ok": true}) // already not kept
		return
	}
	if !body.Keep && !slices.Contains(v.proj.Lazy.Pinned, rel) {
		http.Error(w, rel+" is kept because its folder is; stop keeping the folder instead", http.StatusConflict)
		return
	}
	if _, err := setPins(v.root, v.proj, []string{rel}, body.Keep); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := map[string]any{"ok": true}
	if body.Keep {
		if _, err := os.Lstat(filepath.Join(v.root, filepath.FromSlash(rel))); errors.Is(err, os.ErrNotExist) {
			// Kept either way; the daemon retries the download. Said, not
			// failed: the pin is what the user asked for.
			if _, err := v.sess.Hydrate(r.Context(), []string{rel}); err != nil {
				out["warning"] = "Kept, but not downloaded yet: " + err.Error()
			}
		}
	}
	writeDesktopJSON(w, out)
}

// POST /api/desktop/p/{project}/free {"path":"docs/a.pdf"} takes the file off
// this Mac; it stays on the hub. A file Free will not take (kept, changed,
// not synced yet, a conflict copy) is a 409 with the reason in words.
func handleDesktopFree(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path string `json:"path"`
	}
	v, ok := keepTarget(w, r, &body, &body.Path, false)
	if !ok {
		return
	}
	defer v.close()
	res, err := v.sess.Free([]string{body.Path})
	if err != nil {
		http.Error(w, plainFreeReason(err.Error()), http.StatusConflict)
		return
	}
	for _, x := range res {
		if x.Path == body.Path && x.Freed {
			writeDesktopJSON(w, map[string]any{"ok": true, "size": x.Size})
			return
		}
		if x.Path == body.Path {
			http.Error(w, "Not freed: "+plainFreeReason(x.Reason), http.StatusConflict)
			return
		}
	}
	http.Error(w, body.Path+" is not on this Mac", http.StatusConflict)
}

// plainFreeReason drops the CLI commands from Session.Free's reasons: the app
// has no terminal, so it says what to do in the app's words instead.
// ponytail: matched on the syncer's wording; a FreeResult code if it drifts.
var plainFreeReason = strings.NewReplacer(
	"pinned (bdrive unpin it first)", "it is kept on this Mac (turn off Keep on this Mac first)",
	"; run bdrive sync", "; wait for it to sync",
	"; sync it first", "; wait for it to sync",
	"; turn it on first (bdrive lazy on)", "",
	" (delete it once you have merged it)", "",
	" (bdrive restore brings a version back)", "",
).Replace
