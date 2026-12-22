package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/daemon"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
	"github.com/runbear-io/beardrive/internal/webapp"
)

// bdrive desktop — the BearDrive Desktop sidecar: a loopback-only server that
// renders THIS machine's mounts through the same web frontend a hub serves.
// Browsing and history come from the local volume stores (journals + blobs),
// so it works offline and needs no credentials; the read-heat dashboard is the
// one hub-backed surface, proxied per project with the saved device token.
//
// The server runs the ordinary hub mode (Root + Projects) with Auth, Dir,
// Devices, Shares and Reads all nil and Server.Desktop set: every project
// resolves to PermRead, so all write routes refuse through the existing perm
// gate and the frontend hides its write affordances off the perm it is told.
// Projects are keyed by their HUB project id (parsed from each mount's
// remote), which keeps projectIDRe valid, keeps URLs identical to the hub's,
// and makes the heat proxy a same-path pass-through.
func desktopCmd() *cobra.Command {
	var addr string
	var tokenStdin bool
	cmd := &cobra.Command{
		Use:    "desktop",
		Short:  "Serve the local desktop viewer (loopback only)",
		Hidden: true, // spawned by the BearDrive Desktop app, not typed by users
		Args:   cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			host, _, err := net.SplitHostPort(addr)
			if err != nil || host == "" || !net.ParseIP(host).IsLoopback() {
				return fmt.Errorf("desktop serves loopback only; got --addr %q", addr)
			}
			// The app hands over this launch's token on stdin (desktop_auth.go);
			// run by hand, draw one and print a one-time URL instead.
			token := randomHex(32)
			stdin := bufio.NewReader(cmd.InOrStdin())
			if tokenStdin {
				if token, err = readDesktopToken(stdin); err != nil {
					return err
				}
			}
			auth := newDesktopAuth(token)
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "BearDrive Desktop on http://%s\n", ln.Addr())
			var appGone atomic.Bool
			if tokenStdin {
				// The app keeps this pipe open while it lives; EOF = it died.
				go exitOnEOF(stdin, ln, &appGone)
			} else {
				fmt.Fprintf(out, "Open http://%s/desktop/auth?code=%s (one-time; expires in 15 minutes)\n", ln.Addr(), auth.mint(15*time.Minute))
			}
			startReadReporter(cmd.Context())
			refreshDesktopAgentHooks()
			h, closeHandler := newDesktopHandler(auth)
			defer closeHandler()
			if err := http.Serve(ln, h); err != nil && !appGone.Load() {
				return err
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8990", "loopback listen address")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "read this launch's bearer token from stdin (the app does this)")
	return cmd
}

// newDesktopHandler builds the full handler: the hub-mode webapp over the local
// volume stores, with GET /api/p/<id>/heat intercepted and proxied to the
// project's own hub.
// routeMode says where the desktop answers a per-project hub route.
type routeMode int

const (
	// routeLocal falls through to the embedded webapp.Server and is answered
	// from this machine's own state. Requires a written reason.
	routeLocal routeMode = iota
	// routeProxy forwards to the project's own hub with the device token.
	routeProxy
)

// desktopRoutes classifies every per-project route the hub serves, and the
// routeProxy rows are THE registration — desktopHandler ranges over this table
// rather than repeating it, so "classified as proxied" and "actually proxied"
// cannot drift apart.
//
// It exists because the desktop mux falls through to a local server, which
// makes forgetting a route invisible: the local registry answers plausibly and
// WRONGLY. That has shipped twice — an empty grants list (/permissions), then
// a project whose folder rules all vanished (/folders, /scope). Neither looked
// like a failure from the app.
//
// TestDesktopRoutesClassified fails when the hub grows a per-project route
// that is not listed here, so the next person gets a red build instead of a
// quiet wrong answer. It cannot tell you a routeLocal call was WRONG, only
// that somebody made it — but both misses so far were nobody deciding at all.
var desktopRoutes = []struct {
	pattern string
	mode    routeMode
	why     string // required for routeLocal: why local is the right answer
}{
	// Browsing and history are the whole point of the app: they read this
	// machine's working folder and volume store, and keep working offline.
	{"GET /api/projects/{project}", routeLocal, "name and created come from mounts.json; the level is PermRead by design"},
	{"GET /api/p/{project}/dir", routeLocal, "paginated local directory listing over SQL/local store"},
	{"GET /api/p/{project}/search", routeLocal, "local path search over SQL/local store"},
	{"GET /api/p/{project}/summary", routeLocal, "local file counts and freshness summary"},
	{"GET /api/p/{project}/resolve", routeLocal, "wikilink resolution over the local tree"},
	{"GET /api/p/{project}/file", routeLocal, "local bytes"},
	{"GET /api/p/{project}/download", routeLocal, "local bytes"},
	{"GET /api/p/{project}/render", routeLocal, "local bytes, rendered here"},
	{"GET /api/p/{project}/frame", routeLocal, "signed by this process, for the raw route below"},
	{"GET /api/p/{project}/raw/{token}/{path...}", routeLocal, "local bytes, for an HTML page's relative files"},
	{"GET /api/p/{project}/history", routeProxy, ""},
	{"GET /api/p/{project}/history/summary", routeProxy, ""},
	{"GET /api/p/{project}/history/emptied", routeProxy, ""},
	{"GET /api/p/{project}/blob", routeLocal, "old versions come from local blobs with on-demand hub fallback"},
	{"POST /api/p/{project}/grep", routeProxy, ""},
	{"GET /api/p/{project}/store/list", routeLocal, "the local volume store"},
	{"GET /api/p/{project}/store/object", routeLocal, "the local volume store"},
	{"GET /api/p/{project}/store/exists", routeLocal, "the local volume store"},

	// Writes never happen locally: one journal, one writer, and the daemon is
	// it. These reach the hub, which journals under this account and applies
	// its real permission; the local RemoteSource picks the change up on
	// refresh like any other peer edit.
	{"PUT /api/p/{project}/store/object", routeLocal, "refused, deliberately: the daemon is the volume store's only writer"},
	{"POST /api/p/{project}/store/append", routeLocal, "refused, deliberately: the daemon is the volume store's only writer"},
	{"POST /api/p/{project}/sync/push", routeLocal, "refused, deliberately: the daemon is the volume store's only writer"},
	{"GET /api/p/{project}/sync/pull", routeLocal, "local volume returns 404 so OpSyncer falls back cleanly; never proxied"},
	{"GET /api/p/{project}/sync/snapshot", routeLocal, "local volume returns 404 so SnapshotSyncer falls back cleanly; never proxied"},
	{"POST /api/p/{project}/store/sign", routeLocal, "refused: the local backend presigns nothing, and a device syncing this Mac talks to its hub directly"},
	{"POST /api/p/{project}/restore", routeProxy, ""},
	{"POST /api/p/{project}/remove", routeProxy, ""},
	{"POST /api/p/{project}/move", routeProxy, ""},
	{"POST /api/p/{project}/undo-run", routeProxy, ""},
	{"PATCH /api/projects/{project}", routeProxy, ""},
	{"DELETE /api/projects/{project}", routeProxy, ""},
	{"POST /api/p/{project}/upload/init", routeProxy, ""},
	{"PUT /api/p/{project}/upload/content", routeProxy, ""},
	{"POST /api/p/{project}/upload/commit", routeProxy, ""},

	// Hub-owned metadata. Every one of these is a list the local registry
	// would answer as empty, which reads as "nothing to see" rather than as a
	// failure — the exact shape of both misses so far.
	{"GET /api/p/{project}/heat", routeProxy, ""},
	{"GET /api/p/{project}/insights", routeProxy, ""},
	{"GET /api/p/{project}/shares", routeProxy, ""},
	{"POST /api/p/{project}/shares", routeProxy, ""},
	{"GET /api/p/{project}/comments", routeProxy, ""},
	{"POST /api/p/{project}/comments", routeProxy, ""},
	{"POST /api/p/{project}/comments/{thread}", routeProxy, ""},
	{"DELETE /api/p/{project}/comments/{thread}", routeProxy, ""},
	{"GET /api/p/{project}/permissions", routeProxy, ""},
	{"PUT /api/p/{project}/permissions", routeProxy, ""},
	{"PUT /api/p/{project}/permissions/{email}", routeProxy, ""},
	{"DELETE /api/p/{project}/permissions/{email}", routeProxy, ""},
	{"GET /api/p/{project}/scope", routeProxy, ""},
	{"GET /api/p/{project}/folders", routeProxy, ""},
	{"PUT /api/p/{project}/folders", routeProxy, ""},
	{"DELETE /api/p/{project}/folders", routeProxy, ""},
	// The data index is the hub's, in the hub's database; this Mac has none.
	{"PUT /api/p/{project}/data", routeProxy, ""},
	{"POST /api/p/{project}/data/query", routeProxy, ""},
	{"POST /api/p/{project}/data/describe", routeProxy, ""},

	// Live surfaces. Hub state for the same reason every write is: the desktop
	// never journals locally, so nothing here would ever publish, and a stream
	// served from local state would be a connection that is open and silent
	// forever.
	{"GET /api/p/{project}/events", routeProxy, ""},
	{"POST /api/p/{project}/presence", routeProxy, ""},
	// /ycollab carries the co-editing document. Proxied for a sharper reason
	// than a stream: the document IS hub state, so a desktop that answered
	// from local state would hand the editor a second, private document —
	// and the first thing that document does is get saved over the file.
	{"GET /api/p/{project}/ycollab", routeProxy, ""},
	// The same route one segment deeper: y-websocket appends its room
	// argument to the URL. Decoration — the hub names the room itself — but
	// it has to be classified, or the desktop answers it locally.
	{"GET /api/p/{project}/ycollab/{room...}", routeProxy, ""},
	{"POST /api/p/{project}/ycollab/sync", routeProxy, ""},

	{"POST /api/p/{project}/reads", routeLocal, "the sync client posts these straight to the hub, never through here; the app's own viewer reads go out through desktop_reads.go instead, as human traffic"},
}

func newDesktopHandler(auth *desktopAuth) (http.Handler, func() error) {
	// Sign-ins from here are the app's, not the CLI's: the hub records
	// "<host> (BearDrive Desktop)" for the device.
	appLabel = "BearDrive Desktop"
	vb := &volumesBackend{stores: map[string]*store.Store{}}
	srv := &webapp.Server{
		Root:     vb,
		Projects: mustProjects(),
		Volume:   "BearDrive",
		Refresh:  2 * time.Second,
		Desktop:  true,
		// Reported in /api/config so the frontend offers project creation
		// (canCreate); the create and its uploads are hub proxies below.
		// Local write routes stay refused through the PermRead resolver.
		Upload: webapp.UploadConfig{Enabled: true},
		// Viewer reads: this server keeps no ledger, so they go to the
		// project's own hub as human traffic (desktop_reads.go). Without it a
		// person reading in the Mac app was counted nowhere.
		ReportRead: spoolRead,
		DesktopMe: func() (string, string) {
			s, _ := config.LoadSettings()
			if s.Token == "" {
				return "", "" // signed out: no me, whatever stale fields remain
			}
			return s.Email, s.Name
		},
		DesktopDevice: func() string {
			// Signed in means login already loaded (minted) the identity;
			// signed out, don't mint one just to answer config.
			if s, _ := config.LoadSettings(); s.Token == "" {
				return ""
			}
			d, _ := config.LoadDevice()
			return d.Name
		},
	}
	mux := http.NewServeMux()
	localHandler := srv.Handler()
	// Every per-project hub route is classified in desktopRoutes below, and the
	// proxies are registered FROM it — see the table for why that matters.
	for _, rt := range desktopRoutes {
		if rt.mode != routeProxy {
			continue // falls through to srv, answered from this machine
		}
		h := http.HandlerFunc(proxyProject)
		switch rt.pattern {
		case "GET /api/p/{project}/insights":
			h = proxyOrLocal(localHandler)
		case "GET /api/p/{project}/history":
			h = proxyHistoryOrLocal(vb, localHandler)
		case "GET /api/p/{project}/history/summary":
			h = proxyHistorySummaryOrLocal(vb, localHandler)
		case "GET /api/p/{project}/history/emptied":
			h = proxyHistoryEmptiedOrLocal(vb, localHandler)
		default:
			if !strings.HasPrefix(rt.pattern, "GET ") {
				if contentWrites[rt.pattern] {
					h = wakeAfterWrite(h)
				}
				h = originGuard(h) // every proxied write, exactly as before
			}
		}
		mux.HandleFunc(rt.pattern, h)
	}
	// Project creation and its template seeding are hub writes (2026-08-20
	// owner decision): create goes to the signed-in hub, uploads go to the
	// project's hub — for a just-created project that's the default-hub
	// fallback in proxyProject. Known gap: the new project has no local
	// folder until `bdrive init` links one, so the app can't browse it yet.
	mux.HandleFunc("POST /api/projects", originGuard(proxyDefaultHub))
	// Orgs live on the hub: the local registry has none, so the empty list the
	// local handler returns would hide the user's real org (and with it the
	// invite link the onboarding success screen offers). But the app must keep
	// working with no hub at all — the whole point of local-first — and the
	// shell blocks on this list, so an unreachable hub answers "no orgs"
	// rather than hanging the window on Loading…
	mux.HandleFunc("GET /api/orgs", proxyOrEmpty)
	mux.HandleFunc("POST /api/orgs/{org}/invites", originGuard(proxyDefaultHub))
	mux.HandleFunc("PATCH /api/shares/{token}", originGuard(proxyDefaultHub))
	mux.HandleFunc("DELETE /api/shares/{token}", originGuard(proxyDefaultHub))
	mux.HandleFunc("GET /desktop/link", handleDesktopLink) // beardrive:// links (desktop_link.go)
	mux.HandleFunc("GET /api/desktop/status", desktopStatus)
	mux.HandleFunc("GET /api/desktop/session", desktopSession)
	mux.HandleFunc("POST /api/desktop/login", guarded(desktopLogin))
	mux.HandleFunc("POST /api/desktop/logout", guarded(desktopLogout))
	// Onboarding (desktop_onboard.go): inspect a candidate folder, then
	// create-and-connect a shared folder inside it. The writes are guarded
	// like every other side-effecting desktop route.
	mux.HandleFunc("GET /api/desktop/inspect", handleDesktopInspect)
	mux.HandleFunc("GET /api/desktop/init/status", handleDesktopInitStatus)
	mux.HandleFunc("POST /api/desktop/init", guarded(handleDesktopInit))
	mux.HandleFunc("POST /api/desktop/hooks", guarded(handleDesktopHooks))
	mux.HandleFunc("POST /api/desktop/choose-folder", guarded(handleDesktopChooseFolder))
	mux.HandleFunc("POST /api/desktop/p/{project}/pause", guarded(desktopPause))
	mux.HandleFunc("POST /api/desktop/p/{project}/resume", guarded(desktopResume))
	mux.HandleFunc("POST /api/desktop/p/{project}/sync", guarded(desktopSync))
	mux.HandleFunc("GET /api/desktop/p/{project}/absent", handleDesktopAbsent)
	mux.HandleFunc("POST /api/desktop/p/{project}/open", guarded(handleDesktopOpen))
	mux.HandleFunc("POST /api/desktop/p/{project}/keep", guarded(originGuard(handleDesktopKeep)))
	mux.HandleFunc("POST /api/desktop/p/{project}/free", guarded(originGuard(handleDesktopFree)))
	// The Mac app's editor saves here (desktop_write.go): into the working
	// folder, never through the hub. Not a hub route, so not in desktopRoutes.
	mux.HandleFunc("PUT /api/p/{project}/file", guarded(originGuard(handleDesktopWrite)))
	mux.Handle("/", localHandler)
	// Host first (a rebinding page never reaches the token check), then the
	// token: every request, every route, websockets included.
	return loopbackHostOnly(auth.gate(mux)), vb.Close
}

// loopbackHostOnly refuses every request whose Host is not this listener's own
// loopback address (127.0.0.1:<port>, [::1]:<port> — --addr takes any
// loopback IP — or localhost:<port>). The sidecar sits on
// a fixed port, so without it a page on evil.example:8990 whose name rebinds
// to 127.0.0.1 is same-origin with the app: it passes originGuard (Origin
// matches Host), may set X-Bdrive-Desktop itself, and could read files or
// launch them through /open. One check here covers every route.
func loopbackHostOnly(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		host, port, err := net.SplitHostPort(r.Host)
		ok := err == nil && local != nil && (net.ParseIP(host).IsLoopback() || strings.EqualFold(host, "localhost"))
		if ok {
			_, lport, lerr := net.SplitHostPort(local.String())
			ok = lerr == nil && port == lport
		}
		if !ok {
			http.Error(w, "this server answers only on its own loopback address", http.StatusMisdirectedRequest)
			return
		}
		h.ServeHTTP(w, r)
	})
}

type bufferedResponseWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (b *bufferedResponseWriter) Header() http.Header {
	if b.header == nil {
		b.header = make(http.Header)
	}
	return b.header
}

func (b *bufferedResponseWriter) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

func (b *bufferedResponseWriter) WriteHeader(statusCode int) {
	if b.status == 0 {
		b.status = statusCode
	}
}

func proxyOrLocal(localHandler http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		buf := &bufferedResponseWriter{}
		proxyProject(buf, r)
		switch buf.status {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, http.StatusInternalServerError, http.StatusNotFound:
			localHandler.ServeHTTP(w, r)
			return
		}
		for k, vals := range buf.header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		status := buf.status
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		_, _ = w.Write(buf.body.Bytes())
	}
}

// guarded refuses POSTs that lack the X-Bdrive-Desktop header. Loopback is
// reachable by any web page the user's browser has open — a cross-origin form
// POST fires without a preflight, so a drive-by page could pause syncing. A
// custom header forces the preflight, which this server never approves; the
// tray and the frontend set it trivially.
func guarded(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Bdrive-Desktop") == "" {
			http.Error(w, "missing X-Bdrive-Desktop header", http.StatusForbidden)
			return
		}
		h(w, r)
	}
}

// mountOf resolves the {project} path value, answering the request on a miss.
func mountOf(w http.ResponseWriter, r *http.Request) (desktopMount, bool) {
	m, ok := desktopMounts()[r.PathValue("project")]
	if !ok {
		http.Error(w, "no such project", http.StatusNotFound)
	}
	return m, ok
}
func mountsOf(w http.ResponseWriter, r *http.Request) ([]desktopMount, bool) {
	target := r.PathValue("project")
	mounts := desktopMountList()
	for _, m := range mounts {
		if m.id == target {
			return []desktopMount{m}, true
		}
	}
	matched := make([]desktopMount, 0)
	for _, m := range mounts {
		if m.hubID == target {
			matched = append(matched, m)
		}
	}
	if len(matched) > 0 {
		return matched, true
	}
	http.Error(w, "no such project", http.StatusNotFound)
	return nil, false
}

// unpushedCount is `bdrive status`'s "pending" for one volume: 0 when it
// cannot tell, so a read error never paints a healthy folder amber.
func unpushedCount(volDir, device string) int64 {
	if device == "" {
		return 0
	}
	st, err := store.Open(volDir)
	if err != nil {
		return 0
	}
	defer st.Close()
	ss, err := st.LoadSync()
	if err != nil {
		return 0
	}
	n, err := st.OwnUnpushedCount(device, ss.PushedSeq)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func writeDesktopJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// desktopStatus reports every mount's sync state: daemon liveness is the
// daemon.lock flock (never the pidfile), pause is the store's paused marker.
func desktopStatus(w http.ResponseWriter, _ *http.Request) {
	type mountStatus struct {
		ID      string `json:"id"`
		Project string `json:"project"`
		Name    string `json:"name"`
		Path    string `json:"path"`
		// Server is the project's hub base URL — what turns a desktop route
		// into a shareable web URL (hub and desktop use identical paths).
		Server  string `json:"server"`
		Running bool   `json:"running"`
		Pid     int    `json:"pid,omitempty"`
		Paused  bool   `json:"paused"`
		// Pending counts this device's changes the hub has not taken yet —
		// offline, signed out, or a failing push. The app's footer says
		// "synced" only when it is 0. Shared by sibling mounts of one volume.
		Pending int64 `json:"pending"`
		// HubUnreachable: the hub stopped answering (down, or hung — it
		// accepts the connection and never replies). The footer must not
		// say "synced" through an outage it cannot see otherwise.
		HubUnreachable bool `json:"hub_unreachable"`
	}
	out := []mountStatus{}
	mounts := desktopMountList()
	var dev config.Device
	if len(mounts) > 0 { // a mount means the identity exists; never mint one here
		dev, _ = config.LoadDevice()
	}
	for _, m := range mounts {
		pid, running := daemon.Running(m.volDir)
		out = append(out, mountStatus{
			ID: m.id, Project: m.hubID, Name: filepath.Base(m.path), Path: m.path, Server: m.server,
			Running: running, Pid: pid, Paused: store.PausedMount(m.volDir, m.id),
			Pending:        unpushedCount(m.volDir, dev.ID),
			HubUnreachable: hubUnreachable(m.server),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].ID < out[j].ID
	})
	writeDesktopJSON(w, map[string]any{"mounts": out})
}

// wakeAfterWrite wakes the sync engine after a proxied hub write succeeds.
// The write lands on the hub, but this window reads the LOCAL volume, which
// otherwise catches up only at the worker's next remote contact (up to 10 s):
// a resolved conflict copy stayed on screen until a reload. A wake makes the
// pull run now.
func wakeAfterWrite(h http.HandlerFunc) http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w, code: http.StatusOK}
		h.ServeHTTP(sw, r)
		if sw.code >= 200 && sw.code < 300 {
			wakeSync()
		}
	})
}

// contentWrites are the proxied routes that change a project's files, the only
// ones that wake the sync engine: a wake forces a full rescan and a hub
// contact on every mount, so presence, searches, data queries, the
// co-editing room's sync and comments must never cause one.
var contentWrites = map[string]bool{
	"POST /api/p/{project}/remove":        true,
	"POST /api/p/{project}/restore":       true,
	"POST /api/p/{project}/move":          true,
	"POST /api/p/{project}/undo-run":      true,
	"POST /api/p/{project}/upload/commit": true,
	"PUT /api/p/{project}/upload/content": true,
}

// wakeSync is daemon.WakeSupervisor; a var so tests can observe it.
var wakeSync = func() { daemon.WakeSupervisor() }

type statusWriter struct {
	http.ResponseWriter
	code int
}

func (s *statusWriter) WriteHeader(code int) {
	s.code = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// hubReach remembers, per hub, whether it answered its last probe. The probe
// runs in the background at most every 5 s, so the status call (polled by the
// app's footer) never waits on a hub that may be hung; a hub not probed yet
// reads as reachable.
var hubReach = struct {
	sync.Mutex
	m map[string]*reachState
}{m: map[string]*reachState{}}

type reachState struct {
	down, busy bool
	checked    time.Time
}

// No token: /api/config answers anyone, and a probe has no business carrying a credential.
var reachClient = &http.Client{Timeout: 4 * time.Second}

func hubUnreachable(server string) bool {
	hubReach.Lock()
	defer hubReach.Unlock()
	st := hubReach.m[server]
	if st == nil {
		st = &reachState{}
		hubReach.m[server] = st
	}
	if !st.busy && time.Since(st.checked) > 5*time.Second {
		st.busy = true
		go func() {
			down := true
			if resp, err := reachClient.Get(server + "/api/config"); err == nil {
				resp.Body.Close()
				down = resp.StatusCode >= 500
			}
			hubReach.Lock()
			st.down, st.busy, st.checked = down, false, time.Now()
			hubReach.Unlock()
		}()
	}
	return st.down
}

// desktopSession reports this device's saved sign-in, for the tray.
func desktopSession(w http.ResponseWriter, _ *http.Request) {
	s, _ := config.LoadSettings()
	server := s.Server
	if server == "" {
		server = config.DefaultServer
	}
	writeDesktopJSON(w, map[string]any{
		"server": server, "signed_in": s.Token != "", "email": s.Email, "name": s.Name,
		"offer_claude": offerClaude(),
	})
}

// loginMu serializes sign-ins: a second click while a browser flow waits
// would open a second tab racing the first for settings.json.
var loginMu sync.Mutex

// desktopLogin runs the same loopback-callback browser flow as `bdrive
// login`: it opens the user's default browser on the hub's sign-in page and
// blocks until the callback lands (browserLogin bounds the wait at 5
// minutes). The tray calls it from a background thread.
func desktopLogin(w http.ResponseWriter, r *http.Request) {
	if !loginMu.TryLock() {
		http.Error(w, "a sign-in is already waiting in the browser", http.StatusConflict)
		return
	}
	defer loginMu.Unlock()
	var req struct {
		Server string `json:"server"`
	}
	json.NewDecoder(io.LimitReader(r.Body, 1<<12)).Decode(&req) // empty body = remembered server
	settings, _ := config.LoadSettings()
	server := strings.TrimSuffix(req.Server, "/")
	if server == "" {
		server = settings.Server
	}
	if server == "" {
		server = config.DefaultServer
	}
	if u, err := url.Parse(server); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		http.Error(w, fmt.Sprintf("invalid server URL %q", server), http.StatusBadRequest)
		return
	}
	cfg, err := fetchServerConfig(server)
	if err != nil {
		http.Error(w, "cannot reach bdrive server at "+server+": "+err.Error(), http.StatusBadGateway)
		return
	}
	if !cfg.Auth.Enabled {
		if err := config.SaveSettings(config.Settings{Server: server}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeDesktopJSON(w, map[string]any{"ok": true, "signed_in": false, "server": server})
		return
	}
	loginPath := cfg.Auth.CLILogin
	if loginPath == "" {
		loginPath = "/auth/cli"
	}
	token, user, err := browserLogin(server, loginPath)
	if err != nil {
		http.Error(w, "sign-in failed: "+err.Error(), http.StatusBadGateway)
		return
	}
	if err := config.SaveSettings(config.Settings{Server: server, Token: token, Email: user.Email, Name: user.Name}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeDesktopJSON(w, map[string]any{"ok": true, "signed_in": true, "server": server, "email": user.Email, "name": user.Name})
}

// desktopLogout is `bdrive logout` without --forget: end the token on the hub
// first, clear it locally either way, keep the remembered server. A failed
// revocation is reported, never swallowed — the token then lives on
// server-side until the next logout reaches the hub.
func desktopLogout(w http.ResponseWriter, _ *http.Request) {
	settings, err := config.LoadSettings()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := map[string]any{"ok": true}
	if settings.Token != "" && settings.Server != "" {
		if err := revokeOnServer(settings.Server, settings.Token); err != nil {
			out["revoke_error"] = err.Error()
		}
	}
	settings.Token, settings.Email, settings.Name = "", "", ""
	settings.SignedOut = true
	if err := config.SaveSettings(settings); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeDesktopJSON(w, out)
}

// desktopPause is `bdrive stop` without --forget: stop the daemon, and leave
// a pause that outlives it so agent hooks don't silently resume.
func desktopPause(w http.ResponseWriter, r *http.Request) {
	mounts, ok := mountsOf(w, r)
	if !ok {
		return
	}
	stopped := false
	for _, m := range mounts {
		registry, err := config.LoadMounts()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		sibling := false
		for otherID, otherMI := range registry {
			if otherID == m.id || otherMI.Path == "" || !config.IsMount(otherMI.Path) {
				continue
			}
			ov, err := config.VolumeDir(otherID)
			if err != nil || ov != m.volDir || store.PausedMount(m.volDir, otherID) {
				continue
			}
			sibling = true
			break
		}
		if err := store.SetPausedMount(m.volDir, m.id, true); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !sibling {
			if err := store.SetPaused(m.volDir, true); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if sibling {
			_, running := daemon.Running(m.volDir)
			stopped = stopped || running
			daemon.WakeSupervisor()
		} else {
			didStop, err := daemon.Stop(m.volDir)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			stopped = stopped || didStop
		}
	}
	writeDesktopJSON(w, map[string]any{"ok": true, "stopped": stopped})
}

// desktopResume clears the pause and restarts the daemon — the same consent
// gesture as re-running `bdrive init` in the folder. The daemon start is
// best-effort: syncing is unpaused either way, and the next bdrive command in
// the folder starts a daemon regardless (self-heal on next touch).
func desktopResume(w http.ResponseWriter, r *http.Request) {
	mounts, ok := mountsOf(w, r)
	if !ok {
		return
	}
	out := map[string]any{"ok": true}
	for _, m := range mounts {
		if err := store.SetPausedMount(m.volDir, m.id, false); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if _, running := daemon.Running(m.volDir); !running {
			if pid, err := daemon.Start(m.path, m.volDir, 3*time.Second, 10*time.Second); err != nil {
				out["daemon_error"] = err.Error()
			} else if _, exists := out["pid"]; !exists {
				out["pid"] = pid
			}
		}
	}
	writeDesktopJSON(w, out)
}

// desktopSync runs one sync cycle now, exactly like `bdrive sync` in the
// folder: refused while paused, degrades to offline rather than failing.
func desktopSync(w http.ResponseWriter, r *http.Request) {
	mounts, ok := mountsOf(w, r)
	if !ok {
		return
	}
	var localOps, pulledOps, materialized int
	offline := false
	syncedAny := false
	firstMissing := false
	firstBlocked := ""
	for _, m := range mounts {
		proj, ok, err := config.LoadProject(m.path)
		if err != nil || !ok {
			firstMissing = true
			continue
		}
		if blocked := syncBlocked(proj); blocked != "" {
			if firstBlocked == "" {
				firstBlocked = blocked
			}
			continue
		}
		sess, _, err := openSession(r.Context(), m.path, true)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		res, cycleErr := sess.Cycle(r.Context())
		closeSession(sess)
		if cycleErr != nil {
			http.Error(w, cycleErr.Error(), http.StatusInternalServerError)
			return
		}
		syncedAny = true
		localOps += res.LocalOps
		pulledOps += res.PulledOps
		materialized += res.Materialized
		offline = offline || res.Offline
	}
	if !syncedAny {
		if firstBlocked != "" {
			http.Error(w, "syncing is "+firstBlocked+" for this folder", http.StatusConflict)
			return
		}
		if firstMissing {
			http.Error(w, "folder is not a beardrive project any more", http.StatusConflict)
			return
		}
	}
	writeDesktopJSON(w, map[string]any{
		"ok": true, "offline": offline, "local_ops": localOps,
		"pulled_ops": pulledOps, "materialized": materialized,
	})
}

func mustProjects() *webapp.ProjectDB {
	db, err := webapp.NewProjectDB(desktopProjects{})
	if err != nil {
		panic(err) // desktopProjects.Load never fails hard; see below
	}
	return db
}

// desktopMount is one entry of mounts.json resolved into hub-project shape.
type desktopMount struct {
	id     string // local mount id, for per-mount pause state
	hubID  string // project id on the hub, from the mount's remote URL
	server string // hub base URL, from the same remote
	path   string // working folder (display name source)
	volDir string // ~/.bdrive/volumes/<mount-id>
}

// desktopMountList enumerates this machine's mounts in stable local-ID order.
// Mounts whose remote is not a hub URL (nothing writes those any more) or
// whose folder config is unreadable are skipped, not fatal: the viewer shows
// what it can.
func desktopMountList() []desktopMount {
	mounts, err := config.LoadMounts()
	if err != nil {
		return nil
	}
	ids := make([]string, 0, len(mounts))
	for id := range mounts {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]desktopMount, 0, len(ids))
	for _, id := range ids {
		mi := mounts[id]
		proj, ok, err := config.LoadProject(mi.Path)
		remoteURL := mi.Remote
		if err == nil && ok && proj.Remote != "" {
			remoteURL = proj.Remote // folder config is the fresher truth
		}
		server, hubID, err := splitHubRemote(remoteURL)
		if err != nil {
			continue
		}
		volDir, err := config.VolumeDir(id)
		if err != nil {
			continue
		}
		out = append(out, desktopMount{
			id: id, hubID: hubID, server: server, path: mi.Path, volDir: volDir,
		})
	}
	return out
}

func preferDesktopMount(candidate, current desktopMount) bool {
	candidateLive := candidate.path != "" && config.IsMount(candidate.path)
	currentLive := current.path != "" && config.IsMount(current.path)
	if candidateLive != currentLive {
		return candidateLive
	}
	candidatePaused := store.PausedMount(candidate.volDir, candidate.id)
	currentPaused := store.PausedMount(current.volDir, current.id)
	if candidatePaused != currentPaused {
		return !candidatePaused
	}
	return false
}

func desktopMounts() map[string]desktopMount {
	out := make(map[string]desktopMount)
	for _, candidate := range desktopMountList() {
		current, ok := out[candidate.hubID]
		if !ok || preferDesktopMount(candidate, current) {
			out[candidate.hubID] = candidate
		}
	}
	return out
}

// desktopProjects is a read-only webapp.ProjectRepo over mounts.json. It
// re-enumerates on every Load (ProjectDB re-Loads a non-Versioned repo per
// read), so a `bdrive init` run while the app is open shows up without a
// restart — a couple of file reads per request, all local.
type desktopProjects struct{}

func (desktopProjects) Load() ([]webapp.Project, error) {
	var out []webapp.Project
	for _, m := range desktopMounts() {
		p := webapp.Project{ID: m.hubID, Name: filepath.Base(m.path), OtherHub: !tokenGoesTo(m.server)}
		if fi, err := os.Stat(m.path); err == nil {
			p.Created = fi.ModTime()
		}
		out = append(out, p)
	}
	return out, nil
}

func (desktopProjects) Put(webapp.Project) error { return errors.New("desktop projects are read-only") }
func (desktopProjects) Delete(string) error      { return errors.New("desktop projects are read-only") }

func desktopMountRoots(volDir string) map[string]string {
	roots := make(map[string]string)
	for _, m := range desktopMountList() {
		if m.volDir == volDir && m.path != "" && config.IsMount(m.path) {
			roots[m.id] = m.path
		}
	}
	return roots
}

// volumesBackend maps the hub storage layout the webapp reads
// (<project-id>/journal/<device>.jsonl, <project-id>/blobs/<sha>) onto the
// machine's local volume stores (SQLite ops in db/volume.db, blobs/<aa>/<sha>,
// and verified active worktree files). Strictly read-only: Put refuses, and
// nothing here ever mutates sync state — the daemon stays the volume store's
// only writer.
type volumesBackend struct {
	mu     sync.Mutex
	stores map[string]*store.Store // hub project id → opened store
}

func (b *volumesBackend) store(hubID string) (*store.Store, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if st, ok := b.stores[hubID]; ok {
		return st, nil
	}
	m, ok := desktopMounts()[hubID]
	if !ok {
		return nil, fs.ErrNotExist
	}
	st, err := store.Open(m.volDir)
	if err != nil {
		return nil, err
	}
	b.stores[hubID] = st
	return st, nil
}

// split carves "<hub-id>/<kind>/<rest>" into its store and in-store key.
func (b *volumesBackend) split(key string) (*store.Store, string, error) {
	hubID, rest, ok := strings.Cut(key, "/")
	if !ok {
		return nil, "", fs.ErrNotExist
	}
	st, err := b.store(hubID)
	if err != nil {
		return nil, "", err
	}
	return st, rest, nil
}

func (b *volumesBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	st, rest, err := b.split(key)
	if err != nil {
		return nil, err
	}
	switch {
	case strings.HasPrefix(rest, "journal/") && strings.HasSuffix(rest, ".jsonl"):
		dev := strings.TrimSuffix(strings.TrimPrefix(rest, "journal/"), ".jsonl")
		data, _, err := st.DeviceJournalBytes(dev)
		if err != nil {
			return nil, err
		}
		if len(data) == 0 {
			return nil, fs.ErrNotExist
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	case strings.HasPrefix(rest, "blobs/"):
		sha := strings.TrimPrefix(rest, "blobs/")
		if !isHexSHA256(sha) {
			return nil, fs.ErrNotExist
		}
		if f, err := st.OpenBlob(sha); err == nil {
			return f, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if f, err := st.FindMaterializedBlob(desktopMountRoots(st.Dir()), sha); err == nil {
			snap, serr := snapshotVerifiedBlob(f, sha)
			_ = f.Close()
			if serr == nil {
				return snap, nil
			}
			// Mutable worktree bytes may have changed concurrently after
			// FindMaterializedBlob verified them; fall back to the hub copy.
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		hubID, _, _ := strings.Cut(key, "/")
		return b.fetchHubBlob(ctx, hubID, sha)
	}
	return nil, fs.ErrNotExist // no chunks/ or manifests/ locally
}

type tempFileReadCloser struct {
	*os.File
}

func (f *tempFileReadCloser) Close() error {
	name := f.File.Name()
	cerr := f.File.Close()
	rerr := os.Remove(name)
	if cerr != nil {
		return cerr
	}
	if rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
		return rerr
	}
	return nil
}

func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func snapshotVerifiedBlob(r io.Reader, sha string) (io.ReadCloser, error) {
	tmp, err := os.CreateTemp("", "bdrive-desktop-blob-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() {
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), r); err != nil {
		cleanup()
		return nil, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sha {
		cleanup()
		return nil, fmt.Errorf("blob digest mismatch: got %s want %s", got, sha)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, err
	}
	return &tempFileReadCloser{File: tmp}, nil
}

// fetchHubBlob fetches a pruned/unjoined historical blob on demand from the mount's
// hub into an ephemeral scratch file and verifies its SHA-256 without mutating .bdrive/.
func (b *volumesBackend) fetchHubBlob(ctx context.Context, hubID, sha string) (io.ReadCloser, error) {
	if !isHexSHA256(sha) {
		return nil, fs.ErrNotExist
	}
	m, ok := desktopMounts()[hubID]
	if !ok || strings.TrimSpace(m.server) == "" {
		return nil, fs.ErrNotExist
	}
	if ctx == nil {
		ctx = context.Background()
	}
	u := strings.TrimRight(m.server, "/") + "/api/p/" + url.PathEscape(hubID) + "/blob?sha=" + url.QueryEscape(sha)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	settings, _ := config.LoadSettings()
	token := os.Getenv("BDRIVE_TOKEN")
	if token == "" {
		token = settings.Token
	}
	if token != "" && tokenGoesTo(m.server) {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	remote.ApplyClientVersionHeaders(req)

	resp, err := streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fs.ErrNotExist
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("hub blob %s: HTTP %d", sha[:12], resp.StatusCode)
	}
	return snapshotVerifiedBlob(resp.Body, sha)
}

func (b *volumesBackend) List(_ context.Context, prefix string) ([]remote.Object, error) {
	hubID, rest, _ := strings.Cut(prefix, "/")
	if rest != "journal/" {
		return nil, nil // the webapp only ever lists journals
	}
	st, err := b.store(hubID)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	stats, err := st.JournalStats()
	if err != nil {
		return nil, err
	}
	out := make([]remote.Object, 0, len(stats))
	for _, s := range stats {
		out = append(out, remote.Object{
			Key:      hubID + "/journal/" + s.Device + ".jsonl",
			Size:     s.Size,
			Modified: s.LatestTime,
		})
	}
	return out, nil
}

func (b *volumesBackend) Exists(_ context.Context, key string) (bool, error) {
	st, rest, err := b.split(key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if sha, ok := strings.CutPrefix(rest, "blobs/"); ok {
		if st.HasBlob(sha) {
			return true, nil
		}
		f, ferr := st.FindMaterializedBlob(desktopMountRoots(st.Dir()), sha)
		if ferr != nil {
			if errors.Is(ferr, fs.ErrNotExist) {
				return false, nil
			}
			return false, ferr
		}
		_ = f.Close()
		return true, nil
	}
	rc, err := b.Get(context.Background(), key)
	if err != nil {
		return false, nil
	}
	rc.Close()
	return true, nil
}

func (b *volumesBackend) Put(context.Context, string, io.Reader, int64) error {
	return errors.New("the desktop viewer is read-only")
}

func (b *volumesBackend) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	var firstErr error
	for hubID, st := range b.stores {
		if st != nil {
			if err := st.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		delete(b.stores, hubID)
	}
	return firstErr
}

// originGuard refuses browser writes that did not come from our own page.
// Loopback is reachable by any website the user has open, and a cross-site
// fetch/form POST fires without a preflight; browsers stamp those with the
// attacker's Origin. Absent Origin = not a browser (curl, the tray) = fine.
func originGuard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || u.Host != r.Host {
				http.Error(w, "cross-origin write refused", http.StatusForbidden)
				return
			}
		}
		h(w, r)
	}
}

// proxyProject forwards a per-project request to that project's own hub,
// authenticated with this device's saved token. Same path both sides — the
// desktop keys projects by hub id — so only host and Authorization change,
// and the hub enforces the caller's real permission on its side.
func proxyProject(w http.ResponseWriter, r *http.Request) {
	// Only a real project id is ever forwarded. Anything else (a %2F-laden
	// segment, a traversal) would otherwise fall through to the default hub
	// with the device token attached.
	if !webapp.ValidProjectID(r.PathValue("project")) {
		http.Error(w, "invalid project id", http.StatusNotFound)
		return
	}
	if m, ok := desktopMounts()[r.PathValue("project")]; ok {
		proxyHub(w, r, m.server)
		return
	}
	// Not one of this machine's mounts — but it may still be the caller's
	// project on the signed-in hub (a project just created from the app has
	// no local folder yet; template seeding uploads into it immediately).
	// The hub enforces membership either way.
	proxyDefaultHub(w, r)
}

// proxyDefaultHub forwards a token-scoped request (share revoke/expiry —
// nothing in the path names a project) to the signed-in hub.
// ponytail: a mount syncing through a DIFFERENT hub than the signed-in one
// can't manage its shares from the app; per-token server resolution needs a
// share→project index the desktop doesn't have.
// proxyOrEmpty forwards a read to the signed-in hub and degrades to an empty
// list when that is not possible (signed out, offline, hub error). Sync itself
// degrades to offline rather than failing; a read the UI blocks on must too.
func proxyOrEmpty(w http.ResponseWriter, r *http.Request) {
	settings, _ := config.LoadSettings()
	if settings.Server == "" || settings.Token == "" {
		writeDesktopJSON(w, map[string]any{"orgs": []any{}})
		return
	}
	rec := httptest.NewRecorder()
	proxyHub(rec, r, settings.Server)
	if rec.Code != http.StatusOK {
		writeDesktopJSON(w, map[string]any{"orgs": []any{}})
		return
	}
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.Code)
	w.Write(rec.Body.Bytes())
}

func proxyDefaultHub(w http.ResponseWriter, r *http.Request) {
	settings, _ := config.LoadSettings()
	if settings.Server == "" {
		http.Error(w, "not signed in to a hub", http.StatusBadGateway)
		return
	}
	proxyHub(w, r, settings.Server)
}

func proxyHub(w http.ResponseWriter, r *http.Request, server string) {
	settings, _ := config.LoadSettings()
	token := os.Getenv("BDRIVE_TOKEN")
	if token == "" {
		token = settings.Token
	}
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		proxyHubSocket(w, r, server, token)
		return
	}
	// The escaped path, byte for byte as it arrived: decoding here would turn
	// a %2F or %3F inside one segment into new segments or a query on the hub.
	u := server + r.URL.EscapedPath()
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	// Streamed, not buffered: upload/content bodies are whole files, and the
	// sha the hub checks is a property of the exact bytes.
	req, err := http.NewRequestWithContext(r.Context(), r.Method, u, r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	req.ContentLength = r.ContentLength
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if token != "" && tokenGoesTo(server) {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	remote.ApplyClientVersionHeaders(req)
	// A long-lived stream cannot use initClient: its 10s whole-request timeout
	// is right for every JSON call here and fatal for a connection whose whole
	// job is to stay open with nothing to say.
	client := initClient
	if streaming(r) {
		client = streamClient
	}
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, "hub unreachable: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	if v := resp.Header.Get("X-Bdrive-History-Order"); v != "" {
		w.Header().Set("X-Bdrive-History-Order", v)
	}
	if v := resp.Header.Get("X-Bdrive-History-Display"); v != "" {
		w.Header().Set("X-Bdrive-History-Display", v)
	}
	w.WriteHeader(resp.StatusCode)
	if isEventStream(resp) {
		// io.Copy alone buffers: an SSE frame is ~100 bytes and the response
		// writer holds 4 KiB, so events would sit here until something else
		// filled the buffer — which, on an idle project, is never.
		copyFlushing(w, resp.Body)
		return
	}
	io.Copy(w, resp.Body)
}

// proxyHubSocket carries the co-editing socket (/ycollab) to the hub. The
// request/response proxy above cannot: it drops the upgrade headers and has
// no way to hand the connection over, so the room was never reachable from
// the Mac app. ReverseProxy does both.
//
// A websocket is never preflighted, and loopback is reachable by every site
// the user has open, so a page elsewhere could otherwise open this socket
// with the device's token attached: the same Origin rule as originGuard.
// The browser's Origin and cookies stay here — toward the hub this is a
// native client presenting the device token, which is what the hub's
// same-origin check (ygo checkOrigin) lets through.
func proxyHubSocket(w http.ResponseWriter, r *http.Request, server, token string) {
	if o := r.Header.Get("Origin"); o != "" {
		if u, err := url.Parse(o); err != nil || u.Host != r.Host {
			http.Error(w, "cross-origin socket refused", http.StatusForbidden)
			return
		}
	}
	target, err := url.Parse(server)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			if token != "" && tokenGoesTo(server) {
				pr.Out.Header.Set("Authorization", "Bearer "+token)
			}
			remote.ApplyClientVersionHeaders(pr.Out)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			http.Error(w, "hub unreachable: "+err.Error(), http.StatusBadGateway)
		},
	}
	rp.ServeHTTP(w, r)
}

// streaming reports whether this request is for a long-lived response, which
// is a property of the ROUTE (the client asks for one) rather than of the
// answer — the client has to be chosen before the answer exists.
func streaming(r *http.Request) bool {
	return strings.HasSuffix(r.URL.Path, "/events") ||
		// A websocket is long-lived in the way that matters here — the client
		// asks for a connection, not an answer — even though it is an upgrade
		// rather than a stream of frames the proxy can read.
		strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

func isEventStream(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
}

// streamClient has no whole-request timeout. Everything else about it matches
// initClient, redirect policy included: a stream must not carry this device's
// token off-origin either.
var streamClient = &http.Client{CheckRedirect: dropTokenOffOrigin}

func copyFlushing(w http.ResponseWriter, r io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if ferr := rc.Flush(); ferr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
