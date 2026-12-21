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

// A relative path whose first segment is BOTH the project's name and a path
// in the project means two different files. It is refused, never guessed:
// read as the project it once deleted root old.md for "WIKI/old.md" while
// wiki/old.md stayed. The refusal echoes only what the caller typed, so a
// hidden wiki/ reads the same as a visible one. With no such path, the old
// slashless "<project>/x" form still names the project.
func TestMCPRelativePathNamingProjectAndFolderIsAmbiguous(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID // the fixture project is named "wiki"
	alice := f.session(f.connect("alice", f.wiki.ID))
	mustCall(t, alice, "write", map[string]any{"path": root + "/notes/x.md", "content": "x\n"})
	if out := mustCall(t, alice, "read", map[string]any{"path": "wiki/notes/x.md"}); !strings.Contains(out, "x") {
		t.Fatalf("slashless <project>/x with no wiki/ path: %s", out)
	}
	mustCall(t, alice, "write", map[string]any{"path": root + "/old.md", "content": "root\n"})
	mustCall(t, alice, "write", map[string]any{"path": root + "/wiki/old.md", "content": "folder\n"})
	var aliceText string
	for _, p := range []string{"WIKI/old.md", "wiki/old.md"} {
		for _, tool := range []string{"delete", "read"} {
			out, isErr := callTool(t, alice, tool, map[string]any{"path": p})
			if !isErr || !strings.Contains(out, "ambiguous") {
				t.Fatalf("%s %s: isErr=%v %s", tool, p, isErr, out)
			}
			if p == "wiki/old.md" && tool == "delete" {
				aliceText = out
			}
		}
	}
	if !liveIn(t, f, "old.md") || !liveIn(t, f, "wiki/old.md") {
		t.Fatal("an ambiguous delete removed a file")
	}
	if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/folders",
		map[string]any{"prefix": "wiki/", "default": PermNone}, f.cookies["alice"]); rec.Code != 200 {
		t.Fatalf("set folder rule: %d %s", rec.Code, rec.Body)
	}
	bob := f.session(f.connect("bob", f.wiki.ID))
	if out, _ := callTool(t, bob, "delete", map[string]any{"path": "wiki/old.md"}); out != aliceText {
		t.Fatalf("hidden wiki/ reads differently:\n bob:   %q\n alice: %q", out, aliceText)
	}
	if !liveIn(t, f, "old.md") {
		t.Fatal("bob's ambiguous delete removed root old.md")
	}
}

// The casing the agent types can differ from both the folder and the project
// name ("WIKI" for project wiki and folder Wiki/): a case-insensitive disk —
// the local server on macOS — reads it as the folder, so it must be refused
// here too, never stripped to the project root. And a path that is only the
// project's name says what it is in words, not with an empty file name.
func TestMCPRelativePathAnyCasingOfAFolderIsAmbiguous(t *testing.T) {
	run := func(t *testing.T, f *mcpFixture) {
		for _, p := range []string{"old.md", "Wiki/old.md"} {
			if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/upload/content?path="+p, []byte(p), f.cookies["alice"]); rec.Code != 200 {
				t.Fatalf("seed %s: %d %s", p, rec.Code, rec.Body)
			}
		}
		cs := f.session(f.connect("alice", f.wiki.ID))
		for _, tool := range []string{"read", "delete"} {
			if out, isErr := callTool(t, cs, tool, map[string]any{"path": "WIKI/old.md"}); !isErr || !strings.Contains(out, "ambiguous") {
				t.Fatalf("%s WIKI/old.md: isErr=%v %s", tool, isErr, out)
			}
		}
		if !liveIn(t, f, "old.md") || !liveIn(t, f, "Wiki/old.md") {
			t.Fatal("an ambiguous delete removed a file")
		}
		out, isErr := callTool(t, cs, "list", map[string]any{"path": "wiki"})
		if !isErr || !strings.Contains(out, "ambiguous") || strings.Contains(out, "own \n") || strings.HasSuffix(strings.TrimSpace(out), "own") {
			t.Fatalf("list wiki: isErr=%v %q", isErr, out)
		}
		if !strings.Contains(out, "the project's root") {
			t.Fatalf("list wiki should name the project's root: %q", out)
		}
	}
	t.Run("snapshot", func(t *testing.T) {
		f := newMCPHub(t)
		_, v, err := f.srv.projectVolume(f.wiki.ID)
		if err != nil {
			t.Fatal(err)
		}
		v.source.(*RemoteSource).ops = nil
		run(t, f)
	})
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		f := newMCPHub(t)
		f.srv.Ops = ops
		_, v, err := f.srv.projectVolume(f.wiki.ID)
		if err != nil {
			t.Fatal(err)
		}
		v.source.(*RemoteSource).ops = ops
		run(t, f)
	})
}
