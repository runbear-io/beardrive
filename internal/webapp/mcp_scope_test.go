package webapp

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A client that asks for bdrive.projects.read gets a read-only grant even
// when the consent form arrives with the box unticked, every write tool
// refuses it, and the token response reports the read scope.
func TestMCPReadScopeMakesAReadOnlyGrant(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	full := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, full, "write", map[string]any{"path": root + "/a.txt", "content": "one\n"})

	tok, scope := f.connectScoped("alice", mcpScopeRead, url.Values{}, f.wiki.ID)
	if scope != mcpScopeRead {
		t.Fatalf("token scope = %q, want %q", scope, mcpScopeRead)
	}
	grants := f.srv.MCP.List("alice@x.io") // newest first
	if len(grants) != 2 || grants[0].Level != PermRead {
		t.Fatalf("read scope did not make a read-only grant: %+v", grants)
	}
	ro := f.session(tok)
	if out := mustCall(t, ro, "read", map[string]any{"path": root + "/a.txt"}); !strings.Contains(out, "one") {
		t.Fatalf("read-scoped connection cannot read: %s", out)
	}
	for name, args := range map[string]map[string]any{
		"write":  {"path": root + "/a.txt", "content": "hacked\n"},
		"edit":   {"path": root + "/a.txt", "old_string": "one", "new_string": "hacked"},
		"delete": {"path": root + "/a.txt"},
		"move":   {"from": root + "/a.txt", "to": root + "/b.txt"},
	} {
		if out, isErr := callTool(t, ro, name, args); !isErr || !strings.Contains(out, "read-only") {
			t.Errorf("%s on a read-scoped connection: isErr=%v %q", name, isErr, out)
		}
	}
	if out := mustCall(t, full, "read", map[string]any{"path": root + "/a.txt"}); !strings.Contains(out, "one") {
		t.Fatalf("a refused write changed the file: %s", out)
	}
}

// Asking for the full scope, both scopes, an unknown scope or none keeps
// what a grant has always meant: full access, capped by the member's level.
func TestMCPScopesThatKeepFullAccess(t *testing.T) {
	for _, scope := range []string{"", mcpScopeFull, mcpScopeFull + " " + mcpScopeRead, "openid"} {
		f := newMCPHub(t)
		_, got := f.connectScoped("alice", scope, url.Values{}, f.wiki.ID)
		grants := f.srv.MCP.List("alice@x.io")
		if len(grants) != 1 || grants[0].readOnly() || got != mcpScopeFull {
			t.Errorf("scope %q: grant %+v, token scope %q", scope, grants, got)
		}
	}
}

// The consent screen for a read-scoped request shows "Read only" ticked and
// locked and does not promise changes; the plain one is unchanged.
func TestMCPConsentForReadScope(t *testing.T) {
	f := newMCPHub(t)
	f.connect("alice", f.wiki.ID)
	c, _ := f.srv.MCP.client(f.srv.MCP.List("alice@x.io")[0].ClientID)
	page := func(scope string) string {
		q := url.Values{}
		q.Set("client_id", c.ID)
		q.Set("redirect_uri", c.RedirectURIs[0])
		q.Set("response_type", "code")
		q.Set("code_challenge", "x")
		q.Set("code_challenge_method", "S256")
		if scope != "" {
			q.Set("scope", scope)
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil)
		req.AddCookie(f.cookies["alice"])
		f.h.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("consent %q: %d %s", scope, rec.Code, rec.Body)
		}
		return rec.Body.String()
	}
	ro := page(mcpScopeRead)
	if !strings.Contains(ro, "name=read_only value=1 checked disabled>") {
		t.Fatalf("read scope: box not ticked and locked: %s", ro)
	}
	if strings.Contains(ro, "read and change") || !strings.Contains(ro, "asked for read-only access") {
		t.Fatalf("read scope: note still promises changes: %s", ro)
	}
	plain := page("")
	if strings.Contains(plain, "disabled>") || !strings.Contains(plain, "read and change") {
		t.Fatalf("no scope: consent page changed: %s", plain)
	}
}

// Both discovery documents advertise the read scope, so a client can find it.
func TestMCPMetadataAdvertisesReadScope(t *testing.T) {
	f := newMCPHub(t)
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-authorization-server"} {
		rec := httptest.NewRecorder()
		f.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		var meta struct {
			Scopes []string `json:"scopes_supported"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &meta); err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if strings.Join(meta.Scopes, " ") != mcpScopeFull+" "+mcpScopeRead {
			t.Errorf("%s scopes_supported = %v", path, meta.Scopes)
		}
	}
}

// An older hub binary looks codes up under pendingMCPCode and tokens up by
// their bare hash. A read-only consent must be invisible to both, so during a
// rolling deploy an old instance refuses it instead of redeeming it as full.
func TestMCPReadOnlyCredentialsAreFencedFromOlderBinaries(t *testing.T) {
	f := newMCPHub(t)
	tok, _ := f.connectScoped("alice", mcpScopeRead, url.Values{}, f.wiki.ID)
	id := f.srv.MCP.List("alice@x.io")[0].ID
	f.srv.MCP.mu.Lock()
	g := f.srv.MCP.grants[id]
	f.srv.MCP.mu.Unlock()
	if !strings.HasPrefix(g.TokenDigest, roDigest) || !strings.HasPrefix(g.RefreshDigest, roDigest) {
		t.Fatalf("read-only digests are not fenced: %q %q", g.TokenDigest, g.RefreshDigest)
	}
	f.srv.MCP.mu.Lock()
	_, oldFinds := f.srv.MCP.byToken[hashToken(tok)]
	f.srv.MCP.mu.Unlock()
	if oldFinds {
		t.Fatal("a bare-hash lookup (an older binary) finds the read-only token")
	}

	// A prefixed digest is read-only even when the level did not survive.
	g.Level = ""
	if err := f.srv.MCP.repo.PutGrant(g); err != nil {
		t.Fatal(err)
	}
	f.srv.MCP.ver.noteMutation()
	got, ok := f.srv.MCP.Grant(tok)
	if !ok || !got.readOnly() {
		t.Fatalf("level-less grant behind a read-only digest: ok=%v %+v", ok, got)
	}

	// The code itself: stored under the read-only kind, so a Take under the
	// old kind misses it.
	c, _ := f.srv.MCP.client(g.ClientID)
	q := url.Values{}
	q.Set("client_id", c.ID)
	q.Set("redirect_uri", c.RedirectURIs[0])
	q.Set("response_type", "code")
	q.Set("code_challenge", "x")
	q.Set("code_challenge_method", "S256")
	q.Set("scope", mcpScopeRead)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/oauth/authorize?"+q.Encode(), strings.NewReader("project="+f.wiki.ID))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(f.cookies["alice"])
	f.h.ServeHTTP(rec, req)
	loc, _ := url.Parse(rec.Header().Get("Location"))
	code := loc.Query().Get("code")
	if code == "" {
		t.Fatalf("no code: %d %s", rec.Code, rec.Body)
	}
	if _, found, err := f.srv.MCP.pending.Take(pendingMCPCode, code); err != nil || found {
		t.Fatalf("an older binary's lookup found the read-only code: found=%v err=%v", found, err)
	}
	if _, found, err := f.srv.MCP.pending.Take(pendingMCPCodeRO, code); err != nil || !found {
		t.Fatalf("read-only code not under its own kind: found=%v err=%v", found, err)
	}
}

// The read-only ceiling takes away writing, never reading: an org owner, who
// is admin everywhere, still reads a folder a rule closes to everyone else.
func TestReadOnlyGrantKeepsAnAdminsFolderVisibility(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	full := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, full, "write", map[string]any{"path": root + "/secret/plan.md", "content": "hidden plan\n"})
	if err := f.srv.Projects.SetFolder(f.wiki.ID, FolderRule{Prefix: "secret/", Default: PermNone}); err != nil {
		t.Fatal(err)
	}
	tok, _ := f.connectScoped("alice", mcpScopeRead, url.Values{}, f.wiki.ID)
	ro := f.session(tok)
	if out := mustCall(t, ro, "read", map[string]any{"path": root + "/secret/plan.md"}); !strings.Contains(out, "hidden plan") {
		t.Fatalf("read-only owner cannot read a restricted folder: %s", out)
	}
	if out := mustCall(t, ro, "glob", map[string]any{"pattern": "**/*.md"}); !strings.Contains(out, "plan.md") {
		t.Fatalf("read-only owner's glob hides a restricted folder: %s", out)
	}
	p, _ := f.srv.Projects.Get(f.wiki.ID)
	r := withGrant(withUser(httptest.NewRequest("GET", "/", nil), User{Email: "alice@x.io"}),
		MCPGrant{Projects: []string{p.ID}, Level: PermRead})
	if got := f.srv.pathPermOf(r, p, "secret/plan.md"); got != PermRead {
		t.Fatalf("read-only owner in a closed folder = %s, want read", got)
	}
	if out, isErr := callTool(t, ro, "write", map[string]any{"path": root + "/secret/plan.md", "content": "x\n"}); !isErr {
		t.Fatalf("read-only owner wrote: %s", out)
	}
}

// The consent form posts to consentPath, a route an older hub binary does
// not have, so a page this binary rendered (with Read only on offer) is never
// submitted to an instance that would ignore it and issue a full grant.
func TestMCPConsentPostsWhereOlderBinariesCannot(t *testing.T) {
	f := newMCPHub(t)
	f.connect("alice", f.wiki.ID)
	c, _ := f.srv.MCP.client(f.srv.MCP.List("alice@x.io")[0].ClientID)
	q := url.Values{}
	q.Set("client_id", c.ID)
	q.Set("redirect_uri", c.RedirectURIs[0])
	q.Set("response_type", "code")
	q.Set("code_challenge", "x")
	q.Set("code_challenge_method", "S256")
	q.Set("scope", mcpScopeRead)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil)
	req.AddCookie(f.cookies["alice"])
	f.h.ServeHTTP(rec, req)
	want := `action="` + html.EscapeString(consentPath+"?"+q.Encode()) + `"`
	if !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("consent form does not post to %s: %s", consentPath, rec.Body)
	}

	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", consentPath+"?"+q.Encode(), strings.NewReader("project="+f.wiki.ID))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(f.cookies["alice"])
	f.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "code=") {
		t.Fatalf("consent POST: %d %s", rec.Code, rec.Body)
	}
	if g := f.srv.MCP.List("alice@x.io"); len(g) != 1 {
		t.Fatalf("grants before exchange: %+v", g)
	}

	// An older binary registers the authorize route and the SPA fallback but
	// not consentPath: the same POST gets no code there.
	old := http.NewServeMux()
	old.HandleFunc("POST /oauth/authorize", func(w http.ResponseWriter, _ *http.Request) {
		t.Error("an old instance would have issued a code")
	})
	old.HandleFunc("GET /", func(http.ResponseWriter, *http.Request) {})
	rec = httptest.NewRecorder()
	old.ServeHTTP(rec, httptest.NewRequest("POST", consentPath+"?"+q.Encode(), strings.NewReader("project="+f.wiki.ID)))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("old routes answered the consent POST with %d", rec.Code)
	}
}
