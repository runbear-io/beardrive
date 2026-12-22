package main

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/syncer"
)

// The Mac app's file actions (v2 e1): which listed files are kept on the hub
// rather than on this disk, and Open / Reveal in Finder, which put such a file
// on disk first through d1's Session.Hydrate — the same path `bdrive open`
// takes. The listing itself stays the shared webapp one; these are additive.

// revealFile shows a file in the OS file manager. A var so tests never launch
// one.
var revealFile = func(path string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", "-R", path).Start()
	case "windows":
		return exec.Command("explorer", "/select,", path).Start()
	default:
		return exec.Command("xdg-open", filepath.Dir(path)).Start()
	}
}

// desktopView opens the project view of the {project} mount.
func desktopView(w http.ResponseWriter, r *http.Request, withRemote bool) (*projectView, bool) {
	m, ok := mountOf(w, r)
	if !ok {
		return nil, false
	}
	v, err := openView(r.Context(), m.path, withRemote)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return nil, false
	}
	return v, true
}

// GET /api/desktop/p/{project}/absent?prefix=docs/ lists the files directly
// in that folder that the project has and this disk does not ("on hub").
func handleDesktopAbsent(w http.ResponseWriter, r *http.Request) {
	v, ok := desktopView(w, r, false)
	if !ok {
		return
	}
	defer v.close()
	prefix := normalizeDesktopPrefix(r.URL.Query().Get("prefix"))
	absent := []string{}
	for rel := range v.ix.Files {
		rest, ok := strings.CutPrefix(rel, prefix)
		// A file this mount tracks and the disk lacks is a local delete the
		// next scan journals, not a file kept on the hub (as LazyCount).
		if !ok || strings.Contains(rest, "/") || v.ix.Materialized(rel) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(v.root, filepath.FromSlash(rel))); errors.Is(err, os.ErrNotExist) {
			absent = append(absent, rel)
		}
	}
	sort.Strings(absent)
	// Keep on this Mac (desktop_keep.go): the pins say which files are kept,
	// and lazy off means every file downloads anyway, so the app offers
	// neither Keep nor Free.
	pins := v.ix.Lazy.Pinned
	if pins == nil {
		pins = []string{}
	}
	// threshold: files at or under it always stay on disk (syncer/free.go
	// refuses them), so the app disables Free there instead of erroring.
	writeDesktopJSON(w, map[string]any{"absent": absent, "lazy": v.ix.Lazy.Enabled, "pinned": pins, "threshold": v.ix.Lazy.MaxBytes()})
}

// resolvesInside reports whether p, or its nearest existing ancestor, resolves
// (symlinks followed) to a path inside root.
func resolvesInside(root, p string) bool {
	rr, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	for q := p; ; q = filepath.Dir(q) {
		r, err := filepath.EvalSymlinks(q)
		if err == nil {
			rel, err := filepath.Rel(rr, r)
			return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		}
		if !errors.Is(err, os.ErrNotExist) || q == root || filepath.Dir(q) == q {
			return false
		}
	}
}

func normalizeDesktopPrefix(p string) string {
	p = strings.Trim(p, "/")
	if p == "" {
		return ""
	}
	return p + "/"
}

// POST /api/desktop/p/{project}/open {"path":"docs/a.pdf","reveal":false}
// puts the file on disk if the hub keeps it, then opens it in its default app
// (or reveals it in Finder). Loopback callers only: it launches apps.
func handleDesktopOpen(w http.ResponseWriter, r *http.Request) {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err != nil || !net.ParseIP(host).IsLoopback() {
		http.Error(w, "loopback only", http.StatusForbidden)
		return
	}
	var body struct {
		Path   string `json:"path"`
		Reveal bool   `json:"reveal"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, "bad request body", http.StatusBadRequest)
		return
	}
	rel := body.Path
	if !journal.SafePath(rel) {
		http.Error(w, "path is outside the project", http.StatusBadRequest)
		return
	}
	v, ok := desktopView(w, r, true)
	if !ok {
		return
	}
	defer v.close()
	abs := filepath.Join(v.root, filepath.FromSlash(rel))
	if _, known := v.ix.Files[rel]; !known {
		http.Error(w, "no such file in the project", http.StatusNotFound)
		return
	}
	// Nothing is downloaded through, or launched from, a folder that
	// resolves outside the mount (a symlinked parent).
	if !resolvesInside(v.root, filepath.Dir(abs)) {
		http.Error(w, rel+" is not inside the project folder on this Mac", http.StatusConflict)
		return
	}
	downloaded := false
	fi, err := os.Lstat(abs)
	if errors.Is(err, os.ErrNotExist) {
		res, herr := v.sess.Hydrate(r.Context(), []string{rel})
		if tl := (*syncer.TooLargeError)(nil); errors.As(herr, &tl) {
			// A state the app can show, not a hub failure: no command in the
			// text (the app has no terminal); the header names the state.
			w.Header().Set("X-Bdrive-Error", "too-large")
			http.Error(w, herr.Error(), http.StatusConflict)
			return
		}
		if herr != nil {
			http.Error(w, herr.Error(), http.StatusBadGateway)
			return
		}
		for _, x := range res {
			switch x.State {
			case syncer.DeletedLocally:
				http.Error(w, rel+" was deleted on this Mac; the next sync records the delete", http.StatusConflict)
				return
			case syncer.Hydrated:
				downloaded = true
			}
		}
		fi, err = os.Lstat(abs)
	}
	// Only a regular file is launched: never a symlink (open follows it out
	// of the mount) or a directory.
	if err != nil || !fi.Mode().IsRegular() || !resolvesInside(v.root, abs) {
		http.Error(w, rel+" is not a regular file in the project folder on this Mac", http.StatusConflict)
		return
	}
	// ponytail: check-then-launch — a process already running as this user
	// could swap the file for a symlink between the checks above and the
	// launch. Closing it means launching by file descriptor (no `open` CLI
	// takes one); not worth it against code that already runs as the user.
	launch := openFile
	if body.Reveal {
		launch = revealFile
	}
	if err := launch(abs); err != nil {
		http.Error(w, "could not open "+rel+": "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeDesktopJSON(w, map[string]any{"ok": true, "downloaded": downloaded})
}
