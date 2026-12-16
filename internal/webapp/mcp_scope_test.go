package webapp

import (
	"encoding/json"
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
