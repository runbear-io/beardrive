package webapp

import (
	"regexp"
	"strings"
	"testing"
)

// One tool surface (design §3): on a grant that reaches exactly one project,
// the hub takes the local server's project-relative paths ("media",
// "docs/a.md") as well as its own "/<project>/media".
func TestMCPSingleProjectGrantTakesRelativePaths(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	cs := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, cs, "write", map[string]any{"path": "media/a.md", "content": "hello\n"})
	if out := mustCall(t, cs, "list", map[string]any{"path": "media"}); !strings.Contains(out, "a.md") {
		t.Fatalf("relative list:\n%s", out)
	}
	if out := mustCall(t, cs, "list", map[string]any{"path": root + "/media"}); !strings.Contains(out, "a.md") {
		t.Fatalf("absolute list still works:\n%s", out)
	}
	if out := mustCall(t, cs, "read", map[string]any{"path": "media/a.md"}); !strings.Contains(out, "hello") {
		t.Fatalf("relative read:\n%s", out)
	}
	// A leading slash is always the hub's absolute form: an unknown first
	// segment is still "no such project", never a folder in this one.
	if out, isErr := callTool(t, cs, "write", map[string]any{"path": "/media/x.md", "content": "x"}); !isErr || !strings.Contains(out, "no such project") {
		t.Fatalf("absolute path, unknown project: isErr=%v %s", isErr, out)
	}
	mustCall(t, cs, "move", map[string]any{"from": "media/a.md", "to": "media/b.md"})
	if !liveIn(t, f, "media/b.md") || liveIn(t, f, "media/a.md") {
		t.Fatal("relative move did not rename")
	}

	// Two projects: a bare folder name is ambiguous, so it stays a project.
	other := f.secondProject("other")
	two := f.session(f.connect("alice", f.wiki.ID, other.ID))
	if out, isErr := callTool(t, two, "list", map[string]any{"path": "media"}); !isErr || !strings.Contains(out, "no such project") {
		t.Fatalf("two-project grant, relative path: isErr=%v %s", isErr, out)
	}
}

// Reply and resolve name their thread; the path is optional, as on the local
// server.
func TestMCPCommentReplyNeedsNoPath(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	mustCall(t, f.session(f.connect("alice", f.wiki.ID)), "write", map[string]any{"path": root + "/plan.md", "content": "plan\n"})
	other := f.secondProject("other")
	cs := f.session(f.connect("alice", other.ID, f.wiki.ID))
	m := regexp.MustCompile(`comment ([0-9a-f]{12}) on`).FindStringSubmatch(
		mustCall(t, cs, "comment", map[string]any{"path": root + "/plan.md", "text": "move it to Thursday?"}))
	if m == nil {
		t.Fatal("no thread id")
	}
	if out := mustCall(t, cs, "comment", map[string]any{"thread": m[1], "text": "done"}); !strings.Contains(out, "replied to comment "+m[1]) {
		t.Fatalf("reply without path: %s", out)
	}
	if out := mustCall(t, cs, "comment", map[string]any{"thread": m[1], "resolve": true, "text": "done"}); !strings.Contains(out, "resolved comment "+m[1]) {
		t.Fatalf("resolve without path: %s", out)
	}
	if out, isErr := callTool(t, cs, "comment", map[string]any{"thread": "0123456789ab", "text": "x"}); !isErr || !strings.Contains(out, "no such comment") {
		t.Fatalf("unknown thread: isErr=%v %s", isErr, out)
	}
}

// A taken destination is refused in the /move endpoint's one sentence — no
// size, no sha — the same words the local server uses.
func TestMCPMoveTakenSaysTheEndpointSentence(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	cs := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, cs, "write", map[string]any{"path": root + "/a.md", "content": "A\n"})
	mustCall(t, cs, "write", map[string]any{"path": root + "/b.md", "content": "B\n"})
	if out, isErr := callTool(t, cs, "move", map[string]any{"from": root + "/a.md", "to": root + "/b.md"}); !isErr || out != root+"/b.md already exists" {
		t.Fatalf("taken destination: isErr=%v %q", isErr, out)
	}
}
