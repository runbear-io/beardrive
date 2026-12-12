package webapp

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A connection ticked "Read only" at consent reads and searches, and every
// write tool refuses it with an error that says why — without touching the
// file.
func TestMCPReadOnlyGrantRefusesEveryWriteTool(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	full := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, full, "write", map[string]any{"path": root + "/a.txt", "content": "one\n"})
	mustCall(t, full, "write", map[string]any{"path": root + "/a.txt", "content": "two\n"})
	sha := firstVersionSHA(t, f, "a.txt")

	ro := f.session(f.connectWith("alice", url.Values{"read_only": {"1"}}, f.wiki.ID))
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"list", map[string]any{"path": root}},
		{"read", map[string]any{"path": root + "/a.txt"}},
		{"glob", map[string]any{"pattern": "**/*.txt"}},
		{"grep", map[string]any{"pattern": "two"}},
		{"history", map[string]any{"path": root + "/a.txt"}},
	} {
		mustCall(t, ro, c.tool, c.args)
	}

	writes := map[string]map[string]any{
		"write":   {"path": root + "/a.txt", "content": "hacked\n"},
		"edit":    {"path": root + "/a.txt", "old_string": "two", "new_string": "hacked"},
		"delete":  {"path": root + "/a.txt"},
		"move":    {"from": root + "/a.txt", "to": root + "/b.txt"},
		"restore": {"path": root + "/a.txt", "sha": sha},
	}
	// Every tool the server marks destructive must be in the table above, so
	// a new write tool cannot ship without a refusal test.
	tools, err := ro.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tl := range tools.Tools {
		if tl.Annotations != nil && tl.Annotations.DestructiveHint != nil && *tl.Annotations.DestructiveHint {
			if _, ok := writes[tl.Name]; !ok {
				t.Errorf("write tool %q has no read-only refusal case", tl.Name)
			}
		}
	}
	for name, args := range writes {
		out, isErr := callTool(t, ro, name, args)
		if !isErr || !strings.Contains(out, "read-only") {
			t.Errorf("%s on a read-only connection: isErr=%v %q", name, isErr, out)
		}
	}
	if out := mustCall(t, full, "read", map[string]any{"path": root + "/a.txt"}); !strings.Contains(out, "two") {
		t.Fatalf("a refused write changed the file: %s", out)
	}
	if existsIn(t, f, f.wiki.ID, "b.txt") {
		t.Fatal("a refused move created the destination")
	}
	// And the full connection made alongside it still writes.
	mustCall(t, full, "write", map[string]any{"path": root + "/a.txt", "content": "three\n"})
}

// The consent screen offers the box unticked, and the grant records what was
// chosen; the connections list reports it.
func TestMCPConsentReadOnlyCheckbox(t *testing.T) {
	f := newMCPHub(t)
	f.connect("alice", f.wiki.ID)
	grants := f.srv.MCP.List("alice@x.io") // newest first
	if len(grants) != 1 || grants[0].Level != "" || grants[0].readOnly() {
		t.Fatalf("an unticked box must keep full access: %+v", grants)
	}
	f.connectWith("alice", url.Values{"read_only": {"1"}}, f.wiki.ID)
	grants = f.srv.MCP.List("alice@x.io")
	if len(grants) != 2 || grants[0].Level != PermRead {
		t.Fatalf("ticked box did not make a read-only grant: %+v", grants)
	}

	// GET renders the checkbox, not pre-checked.
	c, _ := f.srv.MCP.client(grants[0].ClientID)
	q := url.Values{}
	q.Set("client_id", c.ID)
	q.Set("redirect_uri", c.RedirectURIs[0])
	q.Set("response_type", "code")
	q.Set("code_challenge", "x")
	q.Set("code_challenge_method", "S256")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/oauth/authorize?"+q.Encode(), nil)
	req.AddCookie(f.cookies["alice"])
	f.h.ServeHTTP(rec, req)
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(body, `name=read_only value=1>`) {
		t.Fatalf("consent page has no read-only box: %d %s", rec.Code, body)
	}
	if strings.Contains(body, "read_only value=1 checked") {
		t.Fatal("read-only box is pre-checked")
	}

	// A POST refused for picking no project keeps the box ticked.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest("POST", "/oauth/authorize?"+q.Encode(), strings.NewReader("read_only=1"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(f.cookies["alice"])
	f.h.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "name=read_only value=1 checked>") {
		t.Fatalf("refused POST dropped the read-only tick: %d %s", rec.Code, rec.Body)
	}

	rec = doAs(t, f.h, "GET", "/api/mcp/grants", nil, f.cookies["alice"])
	if !strings.Contains(rec.Body.String(), `"level":"read"`) {
		t.Fatalf("connections list does not report the level: %s", rec.Body)
	}
}

// capByGrant is the ceiling every route resolves through: a read-only grant
// never exceeds read, a full one is unchanged, and an unknown level fails
// closed.
func TestCapByGrantReadOnly(t *testing.T) {
	with := func(level string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		return withGrant(r, MCPGrant{Projects: []string{"p"}, Level: level})
	}
	for _, c := range []struct{ level, have, want string }{
		{"", PermAdmin, PermAdmin},
		{"", PermWrite, PermWrite},
		{PermWrite, PermWrite, PermWrite},
		{PermRead, PermAdmin, PermRead},
		{PermRead, PermWrite, PermRead},
		{PermRead, PermRead, PermRead},
		{PermRead, PermNone, PermNone},
		{"bogus", PermWrite, PermRead},
	} {
		if got := capByGrant(with(c.level), "p", c.have); got != c.want {
			t.Errorf("level %q, have %s: got %s, want %s", c.level, c.have, got, c.want)
		}
	}
	if got := capByGrant(with(PermRead), "other", PermAdmin); got != PermNone {
		t.Errorf("uncovered project: %s", got)
	}
}

// A folder rule may raise a member above their project level; it must not
// raise a read-only grant above read.
func TestReadOnlyGrantHoldsInsideAWritableFolder(t *testing.T) {
	f := newMCPHub(t)
	p := f.wiki
	if err := f.srv.Projects.SetPerm(p.ID, "bob@x.io", PermRead); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.Projects.SetFolder(p.ID, FolderRule{Prefix: "drop/", Perms: map[string]string{"bob@x.io": PermWrite}}); err != nil {
		t.Fatal(err)
	}
	p, _ = f.srv.Projects.Get(p.ID)
	r := withUser(httptest.NewRequest("GET", "/", nil), User{Email: "bob@x.io"})
	if got := f.srv.pathPermOf(r, p, "drop/x.txt"); got != PermWrite {
		t.Fatalf("fixture: bob without a grant in drop/ = %s, want write", got)
	}
	ro := withGrant(r, MCPGrant{Projects: []string{p.ID}, Level: PermRead})
	if got := f.srv.pathPermOf(ro, p, "drop/x.txt"); got != PermRead {
		t.Fatalf("read-only grant in a writable folder = %s, want read", got)
	}
	if got := f.srv.pathPerm(ro, p, "drop/x.txt"); got != PermRead {
		t.Fatalf("collab pathPerm under a read-only grant = %s, want read", got)
	}
}

// The level round-trips through every store, and a grant written without one
// reads back as full access.
func TestMCPGrantLevelPersists(t *testing.T) {
	for name, open := range map[string]func(t *testing.T, dir string) MCPRepo{
		"file": func(t *testing.T, dir string) MCPRepo { return newFileMCPRepo(filepath.Join(dir, "mcp.json")) },
		"sqlite": func(t *testing.T, dir string) MCPRepo {
			s, err := OpenSQLStore("sqlite", filepath.Join(dir, "meta.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			return s.MCP()
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			repo := open(t, dir)
			now := time.Now().UTC().Truncate(time.Second)
			for _, g := range []MCPGrant{
				{ID: "ro", Account: "a@x.io", Projects: []string{"p"}, Level: PermRead, Created: now},
				{ID: "full", Account: "a@x.io", Projects: []string{"p"}, Created: now},
			} {
				if err := repo.PutGrant(g); err != nil {
					t.Fatal(err)
				}
			}
			gs, err := repo.LoadGrants()
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, g := range gs {
				got[g.ID] = g.Level
			}
			if got["ro"] != PermRead || got["full"] != "" {
				t.Fatalf("levels = %v", got)
			}
		})
	}
}

// Upgrading a schema-3 store: the column is added and every grant already
// there keeps full access. Losing the column again later (a rollback) is
// refused rather than silently re-opening read-only grants.
func TestMigrateAddsMCPGrantLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "meta.db")
	s, err := OpenSQLStore("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	// Rewind to what a schema-3 hub left behind: no level column, one grant.
	for _, st := range []string{
		`ALTER TABLE mcp_grants DROP COLUMN level`,
		`INSERT INTO mcp_grants (id, account, projects) VALUES ('old', 'a@x.io', 'p')`,
		`UPDATE schema_meta SET value = '3' WHERE key = 'version'`,
	} {
		if _, err := raw.Exec(st); err != nil {
			t.Fatal(err)
		}
	}
	s, err = OpenSQLStore("sqlite", path)
	if err != nil {
		t.Fatalf("schema-3 store did not migrate: %v", err)
	}
	gs, err := s.MCP().LoadGrants()
	s.Close()
	if err != nil || len(gs) != 1 || gs[0].Level != "" || gs[0].readOnly() {
		t.Fatalf("pre-migration grant after upgrade: %+v %v", gs, err)
	}

	// Now at schema 4 with a grant: dropping the column is a rollback. A
	// fresh connection, so it sees the column the migration added.
	raw.Close()
	if raw, err = sql.Open("sqlite", path); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`ALTER TABLE mcp_grants DROP COLUMN level`); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenSQLStore("sqlite", path); err == nil || !strings.Contains(err.Error(), "mcp_grants.level") {
		if s != nil {
			s.Close()
		}
		t.Fatalf("a schema-4 store missing mcp_grants.level opened: %v", err)
	}
}

// A consent code minted by a binary that predates the level carries none, and
// redeems to a full-access grant.
func TestMCPOldPendingCodeKeepsFullAccess(t *testing.T) {
	var c mcpCode
	if err := json.Unmarshal([]byte(`{"grant_id":"g","account":"a@x.io","projects":["p"]}`), &c); err != nil {
		t.Fatal(err)
	}
	if g := (MCPGrant{Projects: c.Projects, Level: c.Level}); g.readOnly() {
		t.Fatal("a pre-level code produced a read-only grant")
	}
}
