package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDeepLinkParse(t *testing.T) {
	ok := map[string]string{
		"beardrive://p-12345678/":                                   "/p-12345678/",
		"beardrive://p-12345678":                                    "/p-12345678/",
		"beardrive://p-12345678/notes/plan.md":                      "/p-12345678/notes/plan.md",
		"beardrive://p-12345678/notes/a%20b.md":                     "/p-12345678/notes/a%20b.md",
		"beardrive://p-12345678/activity/notes":                     "/p-12345678/activity/notes",
		"beardrive://11111111-2222-4333-8444-555555555555/index.md": "/11111111-2222-4333-8444-555555555555/index.md",
	}
	for in, want := range ok {
		project, path, err := parseDeepLink(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if got := deepLinkView(project, path); got != want {
			t.Errorf("%s → %s, want %s", in, got, want)
		}
	}
	bad := []string{
		"",
		"https://p-12345678/a.md",             // wrong scheme
		"beardrive://evil.example/a.md",       // not a project id
		"beardrive://P-12345678/a.md",         // ids are lowercase
		"beardrive://p-12345678:80/a.md",      // port
		"beardrive://u@p-12345678/a.md",       // userinfo
		"beardrive://p-12345678/../x",         // traversal
		"beardrive://p-12345678/a/%2e%2e/b",   // encoded traversal
		"beardrive://p-12345678/a/./b",        // dot segment
		"beardrive://p-12345678//etc/passwd",  // absolute
		"beardrive://p-12345678/a//b",         // empty segment
		"beardrive://p-12345678/a%5Cb",        // backslash
		"beardrive://p-12345678/a%00b",        // NUL
		"beardrive://p-12345678/a.md?share=1", // query
		"beardrive://p-12345678/a.md?",        // empty query
		"beardrive://p-12345678/a.md#x",       // fragment
		"beardrive:p-12345678/a.md",           // opaque
		"beardrive://p-12345678/a%2Fb",        // encoded slash
	}
	for _, in := range bad {
		if p, path, err := parseDeepLink(in); err == nil {
			t.Errorf("%q accepted as %q %q", in, p, path)
		}
	}
}

// A link to a connected project redirects to the same view the hub URL
// shows; one to a project this Mac doesn't have explains itself and offers
// the browser; a bad one is refused. None of them change anything.
func TestDesktopDeepLinkRoute(t *testing.T) {
	grepMount(t) // mounts p-12345678 from https://hub.example.com
	app := httptest.NewServer(gatedDesktopHandler(testDesktopToken))
	defer app.Close()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(link, auth string) (int, string, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", app.URL+"/desktop/link?u="+url.QueryEscape(link), nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Location"), string(b)
	}

	if code, loc, _ := get("beardrive://p-12345678/docs/a.md", testDesktopToken); code != http.StatusSeeOther || loc != "/p-12345678/docs/a.md" {
		t.Fatalf("connected: %d %q", code, loc)
	}
	code, _, body := get("beardrive://p-87654321/docs/a.md", testDesktopToken)
	if code != http.StatusOK || !strings.Contains(body, "not connected on this Mac") ||
		!strings.Contains(body, `href="https://beardrive.ai/p-87654321/docs/a.md"`) {
		t.Fatalf("unknown project: %d %s", code, body)
	}
	if code, _, _ := get("beardrive://p-12345678/../secrets", testDesktopToken); code != http.StatusBadRequest {
		t.Fatalf("traversal: %d", code)
	}
	// Gated like every other route.
	if code, _, _ := get("beardrive://p-12345678/", ""); code != http.StatusUnauthorized {
		t.Fatalf("ungated: %d", code)
	}
}

// The app opened by a link starts with no cookie: the one-time code's swap
// carries the link on, and nothing but the link route.
func TestDesktopAuthSwapCarriesOnlyALink(t *testing.T) {
	for next, want := range map[string]string{
		"/desktop/link?u=beardrive%3A%2F%2Fp-12345678%2F": "/desktop/link?u=beardrive%3A%2F%2Fp-12345678%2F",
		"https://evil.example/":                           "/",
		"//evil.example/desktop/link?u=x":                 "/",
		"/api/desktop/logout":                             "/",
	} {
		a := newDesktopAuth(strings.Repeat("t", 64))
		r := httptest.NewRequest("GET", "/desktop/auth?code="+a.mint(desktopCodeTTL)+"&next="+url.QueryEscape(next), nil)
		w := httptest.NewRecorder()
		a.swap(w, r)
		if got := w.Header().Get("Location"); got != want {
			t.Errorf("next=%q → %q, want %q", next, got, want)
		}
	}
}

// The loaded app asks in JSON so it can move in-app; same answers, no redirect.
func TestDesktopDeepLinkJSON(t *testing.T) {
	grepMount(t)
	app := httptest.NewServer(gatedDesktopHandler(testDesktopToken))
	defer app.Close()
	ask := func(link string) (int, string) {
		req, _ := http.NewRequest("GET", app.URL+"/desktop/link?u="+url.QueryEscape(link), nil)
		req.Header.Set("Authorization", "Bearer "+testDesktopToken)
		req.Header.Set("Accept", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	if code, body := ask("beardrive://p-12345678/docs/a.md"); code != 200 || body != `{"view":"/p-12345678/docs/a.md"}` {
		t.Fatalf("connected: %d %s", code, body)
	}
	if code, body := ask("beardrive://p-87654321/docs/a.md"); code != 200 || body != `{"web":"https://beardrive.ai/p-87654321/docs/a.md"}` {
		t.Fatalf("unknown: %d %s", code, body)
	}
	if code, _ := ask("beardrive://p-12345678/a?x=1"); code != http.StatusBadRequest {
		t.Fatalf("bad: %d", code)
	}
}
