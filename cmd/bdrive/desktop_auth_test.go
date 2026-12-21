package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
)

// e2eDesktopToken is the Playwright harnesses' launch token
// (e2e/desktop-auth.setup.ts swaps a code for the cookie with it, exactly as
// the shell does). One value for every harness: cookies ignore ports.
const e2eDesktopToken = "e2e-desktop-token-0123456789abcdef0123456789"

// testDesktopToken is what every in-process desktop test presents; not a
// secret, just this suite's launch token.
const testDesktopToken = "test-desktop-token-0123456789abcdef0123456789"

// desktopHandler is the sidecar as the app runs it, gated by the token, with
// the bearer the shell would send added to any request that brings no
// credential of its own. Tests about the gate itself use gatedDesktopHandler.
func desktopHandler() http.Handler {
	h := gatedDesktopHandler(testDesktopToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie(desktopCookie); err != nil && r.Header.Get("Authorization") == "" {
			r.Header.Set("Authorization", "Bearer "+testDesktopToken)
		}
		h.ServeHTTP(w, r)
	})
}

func gatedDesktopHandler(token string) http.Handler {
	h, _ := newDesktopHandler(newDesktopAuth(token))
	return h
}

// Every route — reads, the editor's save, the tray's control API, the
// co-editing websocket, the SPA shell — refuses a caller without this launch's
// token, or with the wrong one; the bearer and the swapped cookie both pass.
func TestDesktopTokenGatesEveryRoute(t *testing.T) {
	folder := grepMount(t)
	proj, _, _ := config.LoadProject(folder)
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(vdir, 0o755)
	grepWrite(t, folder, "docs/a.md", "v1\n")
	sess, _, err := openSession(context.Background(), folder, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sess.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	closeSession(sess)
	app := httptest.NewServer(gatedDesktopHandler(testDesktopToken))
	defer app.Close()

	type call struct {
		name, method, path, body string
		hdr                      map[string]string
	}
	ws := map[string]string{"Connection": "Upgrade", "Upgrade": "websocket", "Sec-WebSocket-Version": "13", "Sec-WebSocket-Key": "dGhlIHNhbXBsZSBub25jZQ=="}
	calls := []call{
		{"file read", "GET", "/api/p/p-12345678/file?path=docs/a.md", "", nil},
		{"file write", "PUT", "/api/p/p-12345678/file?path=docs/a.md&base=" + shaOf("v1\n"), "evil\n", map[string]string{"X-Bdrive-Desktop": "1"}},
		{"tray status", "GET", "/api/desktop/status", "", nil},
		{"tray pause", "POST", "/api/desktop/p/p-12345678/pause", "", map[string]string{"X-Bdrive-Desktop": "1"}},
		{"auth code", "POST", "/api/desktop/auth/code", "", nil},
		{"websocket", "GET", "/api/p/p-12345678/ycollab?path=docs/a.md", "", ws},
		{"spa shell", "GET", "/", "", nil},
		{"config", "GET", "/api/config", "", nil},
		// The one route past the gate: it is its own credential, so a forged
		// one is refused by the route itself.
		{"raw frame", "GET", "/api/p/p-12345678/raw/forged/docs/a.md", "", nil},
	}
	do := func(c call, auth string) int {
		t.Helper()
		req, _ := http.NewRequest(c.method, app.URL+c.path, strings.NewReader(c.body))
		for k, v := range c.hdr {
			req.Header.Set(k, v)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range calls {
		for _, bad := range []string{"", "Bearer wrong-token-0123456789abcdef0123456789", "Bearer " + testDesktopToken + "x", testDesktopToken} {
			if code := do(c, bad); code != http.StatusUnauthorized {
				t.Errorf("%s with Authorization %q: %d, want 401", c.name, bad, code)
			}
		}
	}
	if b, _ := os.ReadFile(filepath.Join(folder, "docs", "a.md")); string(b) != "v1\n" {
		t.Fatalf("an unauthenticated write reached the file: %q", b)
	}
	if t.Failed() {
		return
	}

	// The right bearer passes the gate on every one (the route then answers
	// on its own terms; none of them says 401).
	good := "Bearer " + testDesktopToken
	for _, c := range calls {
		if c.name == "file write" || c.name == "tray pause" || c.name == "websocket" || c.name == "raw frame" {
			continue // side effects or a hub dial; covered below
		}
		if code := do(c, good); code != http.StatusOK {
			t.Errorf("%s with the token: %d, want 200", c.name, code)
		}
	}
	if code := do(calls[1], good); code != http.StatusOK {
		t.Errorf("file write with the token: %d, want 200", code)
	}
	if b, _ := os.ReadFile(filepath.Join(folder, "docs", "a.md")); string(b) != "evil\n" {
		t.Errorf("the authorized write did not land: %q", b)
	}
	if code := do(calls[5], good); code == http.StatusUnauthorized {
		t.Errorf("websocket with the token: 401, want it past the gate")
	}

	// The web view's path: a one-time code, swapped for the cookie, then
	// plain same-origin requests with no header at all.
	req, _ := http.NewRequest("POST", app.URL+"/api/desktop/auth/code", nil)
	req.Header.Set("Authorization", good)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Code string }
	json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if len(out.Code) < 32 {
		t.Fatalf("code %q", out.Code)
	}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	resp, err = browser.Get(app.URL + "/desktop/auth?code=" + out.Code)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Request.URL.Path != "/" {
		t.Fatalf("code swap: %d at %s: %s", resp.StatusCode, resp.Request.URL, body)
	}
	u, _ := url.Parse(app.URL)
	var ck *http.Cookie
	for _, c := range jar.Cookies(u) {
		if c.Name == desktopCookie {
			ck = c
		}
	}
	if ck == nil {
		t.Fatal("no session cookie after the swap")
	}
	resp, _ = browser.Get(app.URL + "/api/p/p-12345678/file?path=docs/a.md")
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("file read with the cookie: %d", resp.StatusCode)
	}
	// The cookie's attributes are the browser's half of the gate.
	resp, _ = func() (*http.Response, error) {
		req, _ := http.NewRequest("POST", app.URL+"/api/desktop/auth/code", nil)
		req.Header.Set("Authorization", good)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, err
		}
		json.NewDecoder(r.Body).Decode(&out)
		r.Body.Close()
		noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		return noFollow.Get(app.URL + "/desktop/auth?code=" + out.Code)
	}()
	sc := resp.Header.Get("Set-Cookie")
	resp.Body.Close()
	for _, want := range []string{"HttpOnly", "SameSite=Strict", "Path=/"} {
		if !strings.Contains(sc, want) {
			t.Errorf("Set-Cookie %q lacks %s", sc, want)
		}
	}
	if resp.Header.Get("Location") != "/" {
		t.Errorf("swap redirects to %q, want /", resp.Header.Get("Location"))
	}
	// A wrong cookie is no better than none.
	req, _ = http.NewRequest("GET", app.URL+"/api/desktop/status", nil)
	req.AddCookie(&http.Cookie{Name: desktopCookie, Value: "wrong-token-0123456789abcdef0123456789"})
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("wrong cookie: %d, want 401", resp.StatusCode)
	}
}

// A code is single-use, expires, and a guess is just a 401.
func TestDesktopAuthCodeIsOneTime(t *testing.T) {
	a := newDesktopAuth(testDesktopToken)
	c := a.mint(time.Minute)
	if a.redeem("") || a.redeem("nope") || a.redeem(testDesktopToken) {
		t.Fatal("redeemed a code that was never issued")
	}
	if !a.redeem(c) || a.redeem(c) {
		t.Fatal("a code must redeem exactly once")
	}
	if old := a.mint(-time.Second); a.redeem(old) {
		t.Fatal("an expired code redeemed")
	}

	app := httptest.NewServer(gatedDesktopHandler(testDesktopToken))
	defer app.Close()
	resp, _ := http.Get(app.URL + "/desktop/auth?code=" + strings.Repeat("0", 64))
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("a guessed code: %d, cookie %q", resp.StatusCode, resp.Header.Get("Set-Cookie"))
	}
}

// The shell hands the token over on stdin; a missing or short one refuses to
// start rather than run with a guessable secret.
func TestReadDesktopToken(t *testing.T) {
	if tok, err := readDesktopToken(strings.NewReader(testDesktopToken + "\n")); err != nil || tok != testDesktopToken {
		t.Fatalf("%q %v", tok, err)
	}
	if tok, err := readDesktopToken(strings.NewReader(testDesktopToken)); err != nil || tok != testDesktopToken {
		t.Fatalf("no newline: %q %v", tok, err)
	}
	for _, in := range []string{"", "\n", "short\n"} {
		if _, err := readDesktopToken(strings.NewReader(in)); err == nil {
			t.Errorf("accepted %q", in)
		}
	}
}
