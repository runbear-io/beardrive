package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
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
    inherit.
  - Two ways to present it, either passes: `Authorization: Bearer <token>`
    (the shell's tray calls) or the bdrive_desktop cookie (the web view).
  - The web view never sees the token in a URL. The shell asks for a one-time
    code (POST /api/desktop/auth/code, with the bearer) and opens
    /desktop/auth?code=<code>, which swaps it for an HttpOnly,
    SameSite=Strict cookie and redirects to /. The code is single-use and
    expires, so a URL that lands in history or a log is spent.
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
	token []byte
	mu    sync.Mutex
	codes map[string]time.Time // one-time code → expiry
}

func newDesktopAuth(token string) *desktopAuth {
	return &desktopAuth{token: []byte(token), codes: map[string]time.Time{}}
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

func (a *desktopAuth) match(v string) bool {
	return v != "" && subtle.ConstantTimeCompare([]byte(v), a.token) == 1
}

// authorized: the bearer header or the cookie carries this launch's token.
func (a *desktopAuth) authorized(r *http.Request) bool {
	if v, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && a.match(v) {
		return true
	}
	c, err := r.Cookie(desktopCookie)
	return err == nil && a.match(c.Value)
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
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/desktop/auth":
			a.swap(w, r)
			return
		case r.Method == http.MethodGet && desktopRawRe.MatchString(r.URL.Path):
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
		Name: desktopCookie, Value: string(a.token), Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}
