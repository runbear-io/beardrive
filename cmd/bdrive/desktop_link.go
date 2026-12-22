package main

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"strings"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/webapp"
)

// Deep links: beardrive://<project-id>/<path> is the hub URL
// https://<hub>/<project-id>/<path> with the scheme and host swapped, so the
// app shows exactly the view the hub would (the SPA routes both the same way:
// files, folders, and the view segments in router.ts VIEW_ROUTES).
//
// The shell (desktop/src-tauri) hands every link it receives to GET
// /desktop/link, behind the same token gate as any other request. A link is
// anyone's to craft — a web page, a chat message — so it only ever OPENS A
// VIEW: no query (nothing a link can switch on), no fragment, and a path that
// stays inside the project. It never connects, syncs, shares or writes. One
// view is an editor: beardrive://<id>/edit/<path> opens the file with the
// editor up, exactly as the hub's /<id>/edit/<path> does (router.ts). That
// is still only a page — nothing is written until the user types.

var errBadLink = errors.New("not a BearDrive link")

// parseDeepLink returns the project id and the decoded, project-relative path
// ("" for the project root, a trailing "/" kept for a folder).
func parseDeepLink(raw string) (project, path string, err error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "beardrive" || u.Opaque != "" || u.User != nil || u.Port() != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawFragment != "" ||
		!webapp.ValidProjectID(u.Host) {
		return "", "", errBadLink
	}
	rest := strings.TrimPrefix(u.EscapedPath(), "/")
	if rest == "" {
		return u.Host, "", nil
	}
	segs := strings.Split(rest, "/")
	for i, s := range segs {
		dec, err := url.PathUnescape(s)
		last := i == len(segs)-1
		if err != nil || (dec == "" && !last) || dec == "." || dec == ".." ||
			strings.ContainsAny(dec, "/\\\x00") {
			return "", "", errBadLink
		}
		segs[i] = dec
	}
	return u.Host, strings.Join(segs, "/"), nil
}

// deepLinkView is the app (and hub) path for a parsed link.
func deepLinkView(project, path string) string {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return "/" + project + "/" + strings.Join(segs, "/")
}

func handleDesktopLink(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	project, path, err := parseDeepLink(r.URL.Query().Get("u"))
	if err != nil {
		http.Error(w, "BearDrive can't open this link: it is not a link to a file or folder.", http.StatusBadRequest)
		return
	}
	view := deepLinkView(project, path)
	_, connected := desktopMounts()[project]
	// Not on this Mac: say so, and offer the hub. Connecting is the user's
	// call, made in the app — never a link's.
	server := config.DefaultServer
	if s, _ := config.LoadSettings(); s.Server != "" {
		server = strings.TrimRight(s.Server, "/")
	}
	// The loaded app asks in JSON and moves in-app (frontend
	// lib/desktopLink.ts), so a link never reloads a page with unsaved edits.
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		if connected {
			writeDesktopJSON(w, map[string]string{"view": view})
		} else {
			writeDesktopJSON(w, map[string]string{"web": server + view})
		}
		return
	}
	if connected {
		http.Redirect(w, r, view, http.StatusSeeOther)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(`<!doctype html><meta charset="utf-8"><title>BearDrive</title>
<body style="font:15px -apple-system,system-ui,sans-serif;max-width:32rem;margin:15vh auto;padding:0 1.5rem;line-height:1.5">
<h1 style="font-size:1.25rem">This project is not connected on this Mac</h1>
<p>The link points to a project this Mac does not sync. You can open it in your browser, or connect the project from BearDrive first.</p>
<p><a id="open-in-browser" href="` + html.EscapeString(server+view) + `" style="display:inline-block;padding:.5rem 1rem;border-radius:6px;background:#1f6feb;color:#fff;text-decoration:none">Open in browser</a>
&nbsp; <a href="/">Back to BearDrive</a></p></body>`))
}
