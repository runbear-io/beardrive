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
		if !ok || strings.Contains(rest, "/") {
			continue
		}
		if _, err := os.Lstat(filepath.Join(v.root, filepath.FromSlash(rel))); errors.Is(err, os.ErrNotExist) {
			absent = append(absent, rel)
		}
	}
	sort.Strings(absent)
	writeDesktopJSON(w, map[string]any{"absent": absent})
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
	downloaded := false
	if fi, err := os.Lstat(abs); err != nil || !fi.Mode().IsRegular() {
		res, err := v.sess.Hydrate(r.Context(), []string{rel})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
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
	}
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
