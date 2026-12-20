package webapp

import (
	"net/url"
	"regexp"
	"strings"
	"testing"
)

var threadIDRe = regexp.MustCompile(`comment ([0-9a-f]{12}) on`)

// The comment tools see what the caller may read and nothing else: a path a
// folder rule hides is "no such file" for both tools, never an empty list or
// a permission error, and a listing of the project never names its threads.
func TestMCPCommentsHonorFolderRules(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	for _, p := range []string{"public/open.md", "private/secret.md"} {
		if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/upload/content?path="+p, "text of "+p, f.cookies["alice"]); rec.Code != 200 {
			t.Fatalf("seed %s: %d %s", p, rec.Code, rec.Body)
		}
	}
	alice := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, alice, "comment", map[string]any{"path": root + "/private/secret.md", "text": "SECRET-THREAD"})
	mustCall(t, alice, "comment", map[string]any{"path": root + "/public/open.md", "text": "public note", "quote": "text of"})
	if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/folders",
		map[string]any{"prefix": "private/", "default": PermNone}, f.cookies["alice"]); rec.Code != 200 {
		t.Fatalf("set folder rule: %d %s", rec.Code, rec.Body)
	}

	bob := f.session(f.connect("bob", f.wiki.ID))
	out := mustCall(t, bob, "comments", map[string]any{"path": root})
	if strings.Contains(out, "SECRET") || strings.Contains(out, "secret.md") || !strings.Contains(out, "public note") {
		t.Fatalf("project listing:\n%s", out)
	}
	if !strings.Contains(out, `on: "text of"`) {
		t.Fatalf("quote missing from listing:\n%s", out)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"comments", map[string]any{"path": root + "/private/secret.md"}},
		{"comments", map[string]any{"path": root + "/private"}},
		{"comment", map[string]any{"path": root + "/private/secret.md", "text": "hi"}},
	} {
		out, isErr := callTool(t, bob, c.tool, c.args)
		if !isErr || !strings.Contains(out, "no such file") {
			t.Errorf("%s %v: isErr=%v %q, want no such file", c.tool, c.args, isErr, out)
		}
	}
	// A thread id on a hidden file is "no such comment" for reply and
	// resolve alike, and nothing is written to it.
	m := regexp.MustCompile(`(?m)^([0-9a-f]{12})  `).FindStringSubmatch(mustCall(t, alice, "comments", map[string]any{"path": root + "/private/secret.md"}))
	if m == nil {
		t.Fatal("no thread id for the hidden file")
	}
	for _, args := range []map[string]any{
		{"path": root, "thread": m[1], "text": "bob was here"},
		{"path": root, "thread": m[1], "resolve": true},
	} {
		if out, isErr := callTool(t, bob, "comment", args); !isErr || !strings.Contains(out, "no such comment") {
			t.Errorf("comment %v on a hidden thread: isErr=%v %q", args, isErr, out)
		}
	}
	if out := mustCall(t, alice, "comments", map[string]any{"path": root + "/private"}); strings.Contains(out, "bob was here") || strings.Contains(out, "resolved") {
		t.Fatalf("a refused reply or resolve landed:\n%s", out)
	}
	// A visible path with no file lists empty, as the viewer expects; only a
	// hidden one is "no such file".
	if out := mustCall(t, bob, "comments", map[string]any{"path": root + "/public/nope.md"}); out != "No open comments.\n" {
		t.Fatalf("visible missing path: %q", out)
	}
	if rec := doAs(t, f.h, "GET", "/api/p/"+f.wiki.ID+"/comments?path=public/nope.md", nil, f.cookies["bob"]); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"comments":[]`) {
		t.Fatalf("viewer list of a visible missing path: %d %s", rec.Code, rec.Body)
	}
	// Alice still sees her thread there.
	if out := mustCall(t, alice, "comments", map[string]any{"path": root + "/private"}); !strings.Contains(out, "SECRET-THREAD") {
		t.Fatalf("owner lost the thread:\n%s", out)
	}
}

// A read-only connection can review: it leaves, replies to and resolves
// comments, and still cannot change a file.
func TestMCPReadOnlyGrantCanCommentNotWrite(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	full := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, full, "write", map[string]any{"path": root + "/a.md", "content": "draft\n"})

	ro := f.session(f.connectWith("alice", url.Values{"read_only": {"1"}}, f.wiki.ID))
	out := mustCall(t, ro, "comment", map[string]any{"path": root + "/a.md", "text": "tighten this", "quote": "draft"})
	m := threadIDRe.FindStringSubmatch(out)
	if m == nil || !strings.HasPrefix(out, "added comment") {
		t.Fatalf("comment: %q", out)
	}
	id := m[1]
	if out := mustCall(t, ro, "comment", map[string]any{"path": root, "thread": id, "text": "on it"}); !strings.HasPrefix(out, "replied to comment "+id) {
		t.Fatalf("reply: %q", out)
	}
	if out := mustCall(t, ro, "comment", map[string]any{"path": root, "thread": id, "resolve": true}); !strings.HasPrefix(out, "resolved comment "+id) {
		t.Fatalf("resolve: %q", out)
	}
	if out := mustCall(t, ro, "comments", map[string]any{"path": root + "/a.md"}); !strings.Contains(out, "No open comments") {
		t.Fatalf("resolved thread still open:\n%s", out)
	}
	out = mustCall(t, ro, "comments", map[string]any{"path": root + "/a.md", "status": "resolved"})
	if !strings.Contains(out, id) || !strings.Contains(out, "on it") || !strings.Contains(out, "(resolved)") {
		t.Fatalf("resolved listing:\n%s", out)
	}
	if out, isErr := callTool(t, ro, "write", map[string]any{"path": root + "/a.md", "content": "hacked\n"}); !isErr || !strings.Contains(out, "read-only") {
		t.Fatalf("read-only write: isErr=%v %q", isErr, out)
	}
	if out := mustCall(t, full, "read", map[string]any{"path": root + "/a.md"}); !strings.Contains(out, "draft") {
		t.Fatalf("file changed: %s", out)
	}
	// Argument errors are the tool's, not a hub round trip.
	for args, want := range map[string]map[string]any{
		"resolve needs the thread id": {"path": root + "/a.md", "resolve": true},
		"thread must be a comment id": {"path": root, "thread": "zz", "text": "x"},
		"a reply needs some text":     {"path": root, "thread": id},
	} {
		if out, isErr := callTool(t, ro, "comment", want); !isErr || !strings.Contains(out, args) {
			t.Errorf("comment %v: isErr=%v %q, want %q", want, isErr, out, args)
		}
	}
}
