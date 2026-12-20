package webapp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The whole review loop through the real binary: a person comments on a
// rendered quote in the browser, the agent lists open comments and finds the
// source line the quote is on, then resolves the thread with a note.
func TestCLICommentsSweep(t *testing.T) {
	e := newCLIEnv(t)
	run := e.run

	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, "wiki"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "# Q3 report\n\nIntro paragraph.\n\nRevenue grew by **12%** this quarter.\n"
	if err := os.WriteFile(filepath.Join(work, "wiki", "report.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := run(work, "init", "--name", "review", "--yes"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	defer run(work, "stop", work)
	if out, err := run(work, "sync"); err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	id := projectIDByName(t, e.browser, e.hub.URL, "review")

	// What the viewer sends: the RENDERED text — no ** — with its context.
	body, _ := json.Marshal(map[string]any{
		"path": "wiki/report.md",
		"body": "Finance says 14%.",
		"anchor": map[string]string{
			"quote": "grew by 12% this", "prefix": "Revenue ", "suffix": " quarter.",
		},
	})
	resp, err := e.browser.Post(e.hub.URL+"/api/p/"+id+"/comments", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("browser comment: %d", resp.StatusCode)
	}

	out, err := run(filepath.Join(work, "wiki"), "comments", "--json")
	if err != nil {
		t.Fatalf("comments --json: %v\n%s", err, out)
	}
	var list []struct {
		ID       string `json:"id"`
		Path     string `json:"path"`
		Line     int    `json:"line"`
		Located  bool   `json:"located"`
		URL      string `json:"url"`
		Messages []struct {
			Body string `json:"body"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		t.Fatalf("comments --json is not JSON: %v\n%s", err, out)
	}
	if len(list) != 1 || list[0].Path != "wiki/report.md" || list[0].Line != 5 || !list[0].Located {
		t.Fatalf("listing = %+v", list)
	}
	if list[0].Messages[0].Body != "Finance says 14%." || !strings.Contains(list[0].URL, "?comment="+list[0].ID) {
		t.Fatalf("listing = %+v", list)
	}
	// The page-reported context located the quote; it is not what the
	// reviewer said, and is not handed to the agent.
	if strings.Contains(out, `"prefix"`) || strings.Contains(out, `"suffix"`) {
		t.Fatalf("--json carries the anchor context:\n%s", out)
	}

	text, err := run(work, "comments", "wiki")
	if err != nil || !strings.Contains(text, "wiki/report.md:5") || !strings.Contains(text, "Finance says 14%.") {
		t.Fatalf("text listing: %v\n%s", err, text)
	}

	if out, err := run(work, "comments", "resolve", list[0].ID[:5], "-m", "Changed to 14%"); err != nil || !strings.Contains(out, "resolved "+list[0].ID) {
		t.Fatalf("resolve: %v\n%s", err, out)
	}
	if out, _ := run(work, "comments"); !strings.Contains(out, "No open comments.") {
		t.Fatalf("after resolve, open listing:\n%s", out)
	}
	if out, _ := run(work, "comments", "--all"); !strings.Contains(out, "resolved") || !strings.Contains(out, "Changed to 14%") {
		t.Fatalf("--all listing:\n%s", out)
	}
	if out, err := run(work, "comments", "reply", list[0].ID, "-m", ""); err == nil {
		t.Fatalf("an empty reply was sent:\n%s", out)
	}
}

// An agent beside a synced folder reviews through the local `bdrive mcp`: it
// lists a thread a person left in the browser, replies to it and resolves it,
// and the viewer's API shows the result. With the hub gone, the tools say
// comments need the hub rather than show anything stale.
func TestCLILocalMCPComments(t *testing.T) {
	e := newCLIEnv(t)
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "plan.md"), []byte("# Plan\n\nShip on Friday.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := e.run(work, "init", "--name", "mcpreview", "--yes", "--no-autostart"); err != nil {
		t.Fatalf("init: %v\n%s", err, out)
	}
	defer e.run(work, "stop", work)
	if out, err := e.run(work, "sync"); err != nil {
		t.Fatalf("sync: %v\n%s", err, out)
	}
	id := projectIDByName(t, e.browser, e.hub.URL, "mcpreview")
	body, _ := json.Marshal(map[string]any{"path": "plan.md", "body": "Friday is a holiday.", "anchor": map[string]string{"quote": "Ship on Friday."}})
	resp, err := e.browser.Post(e.hub.URL+"/api/p/"+id+"/comments", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("browser comment: %d", resp.StatusCode)
	}

	ctx := context.Background()
	cmd := exec.Command(e.bin, "mcp", "--folder", work)
	cmd.Env = append(envWithout("HOME", "BDRIVE_HOME"), "HOME="+e.home, "BDRIVE_HOME="+filepath.Join(e.home, ".bdrive"))
	sess, err := mcp.NewClient(&mcp.Implementation{Name: "e2e"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	call := func(name string, args map[string]any) (string, bool) {
		t.Helper()
		res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var sb strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				sb.WriteString(tc.Text)
			}
		}
		return sb.String(), res.IsError
	}

	out, isErr := call("comments", nil)
	m := regexp.MustCompile(`(?m)^([0-9a-f]{12})  plan\.md$`).FindStringSubmatch(out)
	if isErr || m == nil || !strings.Contains(out, "Friday is a holiday.") || !strings.Contains(out, `on: "Ship on Friday."`) {
		t.Fatalf("comments:\n%s", out)
	}
	thread := m[1]
	if !strings.Contains(out, e.hub.URL+"/"+id+"/plan.md?comment="+thread) {
		t.Fatalf("no viewer link:\n%s", out)
	}
	if out, isErr := call("comment", map[string]any{"thread": thread, "text": "Moved to Thursday."}); isErr || out != "replied to comment "+thread+" on plan.md\n" {
		t.Fatalf("reply: %q", out)
	}
	if out, isErr := call("comment", map[string]any{"thread": thread, "resolve": true}); isErr || !strings.HasPrefix(out, "resolved comment "+thread) {
		t.Fatalf("resolve: %q", out)
	}
	if out, isErr := call("comments", map[string]any{"path": "plan.md"}); isErr || out != "No open comments.\n" {
		t.Fatalf("open after resolve: %q", out)
	}

	// The viewer sees it resolved, with the agent's reply.
	r, err := e.browser.Get(e.hub.URL + "/api/p/" + id + "/comments?status=all&path=plan.md")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Comments []CommentThread `json:"comments"`
	}
	err = json.NewDecoder(r.Body).Decode(&got)
	r.Body.Close()
	if err != nil || len(got.Comments) != 1 || !got.Comments[0].Resolved || len(got.Comments[0].Messages) != 2 ||
		got.Comments[0].Messages[1].Body != "Moved to Thursday." {
		t.Fatalf("viewer API: %v %+v", err, got)
	}

	e.hub.CloseClientConnections()
	e.hub.Close()
	for _, c := range []struct {
		tool string
		args map[string]any
	}{{"comments", nil}, {"comment", map[string]any{"path": "plan.md", "text": "x"}}} {
		if out, isErr := call(c.tool, c.args); !isErr || !strings.Contains(out, "comments need the hub") {
			t.Fatalf("%s offline: isErr=%v %q", c.tool, isErr, out)
		}
	}
}
