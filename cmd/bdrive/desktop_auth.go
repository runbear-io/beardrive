package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

/*
The sidecar's bearer token.

The sidecar sits on a fixed loopback port, and loopback is reachable by every
process on the Mac — another user's included. loopbackHostOnly, originGuard
and the X-Bdrive-Desktop header stop a web PAGE; none of them stops a local
program, which sets any Host, Origin or header it likes. So every request must
also carry a secret that only the app that spawned this process knows.

  - The token is fresh per launch: the Tauri shell draws 32 random bytes and
    writes them to the sidecar's STDIN (--token-stdin). Not argv — every
    local user can read any process's arguments with ps — and not the
    environment, which children (the sync daemon, the login browser) would
    inherit. The shell keeps that pipe open for its whole life; EOF means the
    app is gone (Quit, crash, Force Quit, SIGKILL — the kernel closes the fd
    in every case), and the sidecar exits rather than hold :8990 with a token
    nobody has.
  - The tray presents the token as `Authorization: Bearer <token>`. The web
    view presents a separate per-launch SESSION value in the bdrive_desktop
    cookie; the cookie never carries the bearer token itself.
  - The web view never sees either in a URL. The shell asks for a one-time
    code (POST /api/desktop/auth/code, with the bearer) and opens
    /desktop/auth?code=<code>, which swaps it for an HttpOnly,
    SameSite=Strict cookie and redirects to /. The code is single-use and
    expires, so a URL that lands in history or a log is spent.
  - What SameSite does and does NOT do here: it keeps the cookie off requests
    a page on ANOTHER SITE starts (a drive-by page on example.com). It does
    not separate loopback ports — cookies ignore ports, and to SameSite
    http://127.0.0.1:8990 and http://127.0.0.1:9999 are the same site. So any
    request our own document makes to another 127.0.0.1 port would carry the
    cookie to whoever listens there (another local user included). Two
    things close that: on_navigation in the shell keeps top-level navigation
    on :8990, and desktopCSP keeps every subresource (a synced markdown
    file's ![](http://127.0.0.1:9999/x.png), a fetch, a frame) on this origin,
    https:, data: or blob: — never another http: origin.
  - Everything is gated except that swap and the signed raw-frame route:
    a sandboxed HTML preview has an opaque origin, so the browser withholds
    the SameSite cookie on its own subresource loads; that route carries its
    own HMAC capability, minted only through the gated /frame (frame.go).
  - Run by hand (no --token-stdin), the sidecar draws its own token and
    prints a one-time URL. There is no switch that turns the gate off.
*/

const (
	desktopCookie  = "bdrive_desktop"
	desktopCodeTTL = 2 * time.Minute
	// A token shorter than this is not a secret; refuse to start on one.
	desktopMinToken = 32
)

// desktopRawRe is the one route that authenticates itself (frame.go's
// frameRouteRe): GET /api/[p/<project>/]raw/<token>/<path>.
var desktopRawRe = regexp.MustCompile(`^/api/(?:p/[^/]+/)?raw/[^/]+/`)

type desktopAuth struct {
	token   []byte // the shell's bearer
	session []byte // the web view's cookie value, drawn here, never the token
	mu      sync.Mutex
	codes   map[string]time.Time // one-time code → expiry
}

func newDesktopAuth(token string) *desktopAuth {
	return &desktopAuth{token: []byte(token), session: []byte(randomHex(32)), codes: map[string]time.Time{}}
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on a supported OS
	}
	return hex.EncodeToString(b)
}

// readDesktopToken reads the token the shell writes to stdin, one line.
func readDesktopToken(r io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, 4096)).ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		return "", errors.New("--token-stdin: no token on stdin")
	}
	tok := strings.TrimSpace(line)
	if len(tok) < desktopMinToken {
		return "", errors.New("--token-stdin: token too short")
	}
	return tok, nil
}

func equalSecret(v string, want []byte) bool {
	return v != "" && subtle.ConstantTimeCompare([]byte(v), want) == 1
}

// authorized: the bearer carries this launch's token, or the cookie carries
// this launch's session value.
func (a *desktopAuth) authorized(r *http.Request) bool {
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && equalSecret(v, a.token) {
		return true
	}
	c, err := r.Cookie(desktopCookie)
	return err == nil && equalSecret(c.Value, a.session)
}

// mint issues a one-time code for the web view's cookie swap.
func (a *desktopAuth) mint(ttl time.Duration) string {
	code := randomHex(32)
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	for c, exp := range a.codes {
		if now.After(exp) {
			delete(a.codes, c)
		}
	}
	a.codes[code] = now.Add(ttl)
	return code
}

// redeem spends a code: true at most once per code, and only before expiry.
// Every outstanding code is compared in constant time (there are one or two).
func (a *desktopAuth) redeem(code string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	hit := ""
	for c := range a.codes {
		if subtle.ConstantTimeCompare([]byte(c), []byte(code)) == 1 {
			hit = c
		}
	}
	if hit == "" {
		return false
	}
	exp := a.codes[hit]
	delete(a.codes, hit)
	return time.Now().Before(exp)
}

// gate wraps the whole sidecar mux. See the comment at the top of the file.
func (a *desktopAuth) gate(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w = &cspWriter{ResponseWriter: w, csp: desktopCSP(r.Host)}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/desktop/auth":
			a.swap(w, r)
			return
		// The ESCAPED path, because that is what ServeMux routes on: judged
		// on the decoded one, /api/p/X%2Fraw%2Fy/<proxied route> looked like
		// a raw-frame URL here while the mux sent it to a hub proxy.
		case r.Method == http.MethodGet && desktopRawRe.MatchString(r.URL.EscapedPath()):
			h.ServeHTTP(w, r)
			return
		case !a.authorized(r):
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "BearDrive Desktop: open the app (or the one-time URL `bdrive desktop` printed)", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/desktop/auth/code" {
			w.Header().Set("Cache-Control", "no-store")
			writeDesktopJSON(w, map[string]string{"code": a.mint(desktopCodeTTL)})
			return
		}
		// Nothing below this layer needs the token; don't hand it on.
		r.Header.Del("Authorization")
		h.ServeHTTP(w, r)
	})
}

// swap trades a one-time code for the session cookie and leaves the code's
// URL at once (replace, so it is not a history entry to go back to).
func (a *desktopAuth) swap(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	if !a.redeem(r.URL.Query().Get("code")) {
		http.Error(w, "this sign-in link was already used or has expired", http.StatusUnauthorized)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: desktopCookie, Value: string(a.session), Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	// A window the shell opened for a beardrive:// link lands on that link
	// (desktop_link.go) — and only there: next is never an arbitrary URL.
	next := r.URL.Query().Get("next")
	if !strings.HasPrefix(next, "/desktop/link?") {
		next = "/"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// desktopCSP confines every fetch our documents make to this exact origin,
// https:, data: and blob:. It exists for the cookie: cookies ignore ports, so
// a subresource on http://127.0.0.1:<any other port> would carry the session
// to whatever listens there. The origin is spelled out (not only 'self')
// because a sandboxed HTML preview has an opaque origin that 'self' does not
// name, and its relative files live on this origin. Host is already pinned
// to loopback:<our port> by loopbackHostOnly.
func desktopCSP(host string) string {
	own := "http://" + host
	fetch := "'self' " + own + " data: blob: https:"
	return "default-src " + fetch +
		"; script-src 'self' " + own + " 'unsafe-inline' https:" +
		"; style-src " + fetch + " 'unsafe-inline'" +
		"; connect-src " + fetch + " ws://" + host +
		"; object-src 'none'; base-uri 'self'"
}

// cspWriter ADDS the desktop policy just before the header goes out, so a
// route that Sets its own (the shell's frame-ancestors, a preview's sandbox)
// keeps it and gets ours too: a browser enforces every policy it is sent.
// Flush and Hijack pass through — the change stream and the co-editing
// socket run under this writer.
type cspWriter struct {
	http.ResponseWriter
	csp     string
	stamped bool
}

func (c *cspWriter) stamp() {
	if !c.stamped {
		c.stamped = true
		c.ResponseWriter.Header().Add("Content-Security-Policy", c.csp)
	}
}

func (c *cspWriter) WriteHeader(code int) { c.stamp(); c.ResponseWriter.WriteHeader(code) }

func (c *cspWriter) Write(b []byte) (int, error) { c.stamp(); return c.ResponseWriter.Write(b) }

func (c *cspWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

func (c *cspWriter) Flush() {
	c.stamp()
	_ = http.NewResponseController(c.ResponseWriter).Flush()
}

func (c *cspWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(c.ResponseWriter).Hijack()
}

// exitOnEOF closes ln once r reaches EOF: the app holds the other end of the
// sidecar's stdin for as long as it runs.
func exitOnEOF(r io.Reader, ln net.Listener, gone *atomic.Bool) {
	_, _ = io.Copy(io.Discard, r)
	gone.Store(true)
	ln.Close()
}
