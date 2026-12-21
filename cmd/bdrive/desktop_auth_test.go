package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// e2eDesktopHandler is the gated sidecar the Playwright harnesses serve. The
// cookie value is a random per-process session in production; here every
// harness shares one, because cookies ignore ports and the single swap in
// desktop-auth.setup.ts has to hold on :8994–:8998 alike.
func e2eDesktopHandler() http.Handler {
	a := newDesktopAuth(e2eDesktopToken)
	a.session = []byte("e2e-desktop-session-0123456789abcdef0123456789")
	h, _ := newDesktopHandler(a)
	return h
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
		{"keep on this Mac", "POST", "/api/desktop/p/p-12345678/keep", `{"path":"docs/a.md","keep":true}`, map[string]string{"X-Bdrive-Desktop": "1"}},
		{"free up space", "POST", "/api/desktop/p/p-12345678/free", `{"path":"docs/a.md"}`, map[string]string{"X-Bdrive-Desktop": "1"}},
		{"keep state", "GET", "/api/desktop/p/p-12345678/absent?prefix=docs", "", nil},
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
	if p, _, _ := config.LoadProject(folder); len(p.Lazy.Pinned) != 0 {
		t.Fatalf("an unauthenticated keep pinned %v", p.Lazy.Pinned)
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
		if c.name == "keep on this Mac" || c.name == "free up space" {
			// Past the gate; the route answers on its own terms (this
			// mount is not lazy, so free says no in words).
			if code := do(c, good); code == http.StatusUnauthorized {
				t.Errorf("%s with the token: 401, want it past the gate", c.name)
			}
			continue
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
	if code := do(calls[slices.IndexFunc(calls, func(c call) bool { return c.name == "websocket" })], good); code == http.StatusUnauthorized {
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
	if ck.Value == testDesktopToken {
		t.Fatal("the cookie carries the bearer token itself; it must be a separate session value")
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

// Nothing below the gate ever sees the bearer: a proxy that copied headers
// wholesale would otherwise hand this launch's token to a hub.
func TestDesktopGateStripsAuthorization(t *testing.T) {
	var seen []string
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
	})
	a := newDesktopAuth(testDesktopToken)
	ts := httptest.NewServer(a.gate(stub))
	defer ts.Close()
	req, _ := http.NewRequest("GET", ts.URL+"/api/config", nil)
	req.Header.Set("Authorization", "Bearer "+testDesktopToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(seen) != 1 || seen[0] != "" {
		t.Fatalf("the handler below the gate saw Authorization %q", seen)
	}
}

// The session cookie is not port-scoped, and to SameSite every port on
// 127.0.0.1 is the same site: a synced markdown file's
// ![](http://127.0.0.1:9999/x.png) would carry it to whatever listens there.
// The desktop's CSP is what stops that: no fetch directive admits http: at
// all, so only this origin (and https:, data:, blob:) can be loaded.
func TestDesktopCSPBlocksOtherLoopbackPorts(t *testing.T) {
	folder := grepMount(t)
	grepWrite(t, folder, "docs/a.html", "<p>hi</p>")
	seedCycle(t, folder)
	app := httptest.NewServer(desktopHandler())
	defer app.Close()
	for _, p := range []string{"/", "/p-12345678/docs/a.md", "/api/p/p-12345678/file?path=docs/a.html", "/api/config"} {
		resp, err := http.Get(app.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		policies := resp.Header.Values("Content-Security-Policy")
		var desk string
		for _, pol := range policies {
			if strings.Contains(pol, "default-src") {
				desk = pol
			}
		}
		if desk == "" {
			t.Errorf("%s: no desktop CSP among %q", p, policies)
			continue
		}
		for _, d := range strings.Split(desk, ";") {
			f := strings.Fields(d)
			if len(f) == 0 || !strings.HasSuffix(f[0], "-src") {
				continue
			}
			for _, src := range f[1:] {
				own := src == app.URL || src == "ws://"+strings.TrimPrefix(app.URL, "http://")
				if !own && (src == "*" || src == "http:" || src == "ws:" || strings.HasPrefix(src, "http://") || strings.HasPrefix(src, "ws://") || strings.Contains(src, "127.0.0.1:9999")) {
					t.Errorf("%s: %s admits %s", p, f[0], src)
				}
			}
		}
		if !strings.Contains(desk, "default-src 'self' "+app.URL+" data: blob: https:") {
			t.Errorf("%s: desktop CSP %q", p, desk)
		}
	}
	// The shell keeps its own anti-framing policy beside the desktop one.
	resp, _ := http.Get(app.URL + "/")
	resp.Body.Close()
	if !strings.Contains(strings.Join(resp.Header.Values("Content-Security-Policy"), "|"), "frame-ancestors 'none'") {
		t.Errorf("the shell lost frame-ancestors: %q", resp.Header.Values("Content-Security-Policy"))
	}
}

func seedCycle(t *testing.T, folder string) {
	t.Helper()
	proj, _, _ := config.LoadProject(folder)
	vdir, err := config.VolumeDir(proj.ID)
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(vdir, 0o755)
	sess, _, err := openSession(context.Background(), folder, false)
	if err != nil {
		t.Fatal(err)
	}
	defer closeSession(sess)
	if _, err := sess.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// The app keeps the sidecar's stdin open for its whole life. When the app
// goes — Quit, crash, Force Quit, SIGKILL — the OS closes that pipe, and the
// sidecar must go with it: an orphan would hold :8990 with a token nobody
// has, and every relaunch would find the port taken and get 401s.
func TestDesktopExitsWhenTheAppGoes(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	pr, pw := io.Pipe()
	out := &lockedBuf{}
	cmd := desktopCmd()
	cmd.SetIn(pr)
	cmd.SetOut(out)
	cmd.SetArgs([]string{"--addr", "127.0.0.1:0", "--token-stdin"})
	done := make(chan error, 1)
	go func() { done <- cmd.ExecuteContext(context.Background()) }()
	if _, err := io.WriteString(pw, testDesktopToken+"\n"); err != nil {
		t.Fatal(err)
	}
	var base string
	for i := 0; i < 100 && base == ""; i++ {
		if _, after, ok := strings.Cut(out.String(), "BearDrive Desktop on "); ok {
			base = strings.TrimSpace(strings.SplitN(after, "\n", 2)[0])
		}
		time.Sleep(20 * time.Millisecond)
	}
	if base == "" {
		t.Fatalf("sidecar never announced its address: %q", out.String())
	}
	req, _ := http.NewRequest("GET", base+"/api/config", nil)
	req.Header.Set("Authorization", "Bearer "+testDesktopToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("sidecar not serving with its token: %v %v", resp, err)
	}
	resp.Body.Close()
	select {
	case err := <-done:
		t.Fatalf("sidecar exited while the app was still there: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	pw.Close() // the app died
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("exit on stdin EOF: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("sidecar outlived the app's stdin pipe")
	}
	if _, err := http.Get(base + "/api/config"); err == nil {
		t.Fatal("the port still answers after the sidecar exited")
	}
}

type lockedBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The raw-route exemption must judge the path the MUX routes on. ServeMux
// matches the escaped path, so a %2F inside {project} once made the decoded
// path look like /api/p/X/raw/<t>/… to the gate while the mux sent it to a
// PROXIED route — and proxyHub forwarded the decoded `..` path to the hub
// with the device token. Neither request may get past the gate, and the hub
// must never hear of them.
func TestDesktopEscapedRawPathDoesNotSkipTheGate(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	var hits atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.WriteString(w, "HUBSECRET "+r.URL.String())
	}))
	defer hub.Close()
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "DEVICE-TOKEN-xyz9", Email: "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(gatedDesktopHandler(testDesktopToken))
	defer app.Close()
	for _, p := range []string{
		"/api/p/REAL%2Fraw%2Fx/ycollab/..%2F..%2F..%2Ffile?path=secret.md",
		"/api/p/REAL%2Fraw%2Fx%2F..%2F..%2Ffile%3Fpath%3Dsecret.md%23/heat",
	} {
		resp, err := http.Get(app.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized || strings.Contains(string(body), "HUBSECRET") {
			t.Errorf("%s without a token: %d %q, want 401", p, resp.StatusCode, body)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("the hub received %d request(s) from an unauthenticated caller", n)
	}
}

// Defense in depth below the gate: even an authorized caller cannot steer a
// project route at an arbitrary hub path. A {project} that is not a project
// id is refused before any proxying, and the hub URL keeps the escaped path.
func TestDesktopProxyRefusesBadProjectIDs(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	var got []string
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.EscapedPath())
		io.WriteString(w, "{}")
	}))
	defer hub.Close()
	if err := config.SaveSettings(config.Settings{Server: hub.URL, Token: "DEVICE-TOKEN-xyz9", Email: "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(desktopHandler()) // carries the bearer
	defer app.Close()
	for _, p := range []string{
		"/api/p/REAL%2Fraw%2Fx/ycollab/..%2F..%2F..%2Ffile?path=secret.md",
		"/api/p/REAL%2F..%2F..%2Fapi%2Fx/heat",
		"/api/p/not-a-project/heat",
	} {
		resp, err := http.Get(app.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", p, resp.StatusCode)
		}
	}
	if len(got) != 0 {
		t.Fatalf("bad project ids reached the hub: %q", got)
	}
	// A real id still goes through, on the escaped path.
	resp, err := http.Get(app.URL + "/api/p/p-0000abcd/heat?prefix=a%2Fb")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || len(got) != 1 || got[0] != "/api/p/p-0000abcd/heat" {
		t.Fatalf("a valid id: %d, hub saw %q", resp.StatusCode, got)
	}
	// Under a valid id, an escaped segment stays ONE segment on the hub: a
	// decoded forward would hand the hub a ../.. path of the caller's choosing.
	resp, err = http.Get(app.URL + "/api/p/p-0000abcd/ycollab/a%2F..%2F..%2Ffile")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(got) != 2 || got[1] != "/api/p/p-0000abcd/ycollab/a%2F..%2F..%2Ffile" {
		t.Fatalf("hub saw %q, want the escaped room path unchanged", got)
	}
}

// The shell treats "BearDrive Desktop on …" as proof our sidecar bound the
// port, so it must never print when the bind failed (someone else has it).
func TestDesktopAnnouncesOnlyAfterBinding(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	out := &lockedBuf{}
	cmd := desktopCmd()
	cmd.SetIn(strings.NewReader(testDesktopToken + "\n"))
	cmd.SetOut(out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--addr", taken.Addr().String(), "--token-stdin"})
	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("bound a port someone else holds")
	}
	if strings.Contains(out.String(), "BearDrive Desktop on") {
		t.Fatalf("announced a server it never started: %q", out.String())
	}
}
