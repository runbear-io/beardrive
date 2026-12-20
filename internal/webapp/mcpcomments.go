package webapp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Comments over MCP: `comments` lists threads, `comment` starts, replies to
// or resolves one. Both servers (the hub's /mcp and the local `bdrive mcp`)
// send the same request to the same /api/p/<id>/comments routes — the hub
// through its own mux as the grant's account, the local server over HTTPS
// with the device token — and print the answer with the functions below, so
// names, arguments, result text and error text cannot drift apart. Errors are
// the routes' own text, passed through.
//
// Comment routes need read permission only (server.go), so `comment` is
// neither read-only nor destructive: a read-only grant may leave notes it
// cannot act on.

// CommentsStatus checks the comments tool's status argument; "" is open.
func CommentsStatus(s string) (string, error) {
	switch s {
	case "":
		return "open", nil
	case "open", "resolved", "all":
		return s, nil
	}
	return "", fmt.Errorf("status must be open, resolved or all")
}

// CommentRequest maps the comment tool's arguments onto the comment API:
// the path below /api/p/<id>/comments ("" or "/<thread>") and the JSON body.
// rest is the project-relative file, needed only to start a thread.
func CommentRequest(rest, text, quote, thread string, resolve bool) (sub string, body []byte, err error) {
	thread = strings.ToLower(strings.TrimSpace(thread))
	if thread == "" {
		if resolve {
			return "", nil, fmt.Errorf("resolve needs the thread id, from comments")
		}
		if rest == "" {
			return "", nil, fmt.Errorf("name the file to comment on")
		}
		req := map[string]any{"path": rest, "body": text}
		if q := strings.TrimSpace(quote); q != "" {
			req["anchor"] = map[string]string{"quote": q}
		}
		body, err = json.Marshal(req)
		return "", body, err
	}
	if !commentThreadRe.MatchString(thread) {
		return "", nil, fmt.Errorf("thread must be a comment id as comments prints it (12 hex characters)")
	}
	action := "reply"
	if resolve {
		action = "resolve"
	}
	body, err = json.Marshal(map[string]string{"action": action, "body": text})
	return "/" + thread, body, err
}

// CommentResult is the comment tool's answer, from the route's JSON reply.
func CommentResult(thread string, resolve bool, reply []byte, show func(string) string) (string, error) {
	var resp struct {
		Comment CommentThread `json:"comment"`
	}
	if err := json.Unmarshal(reply, &resp); err != nil {
		return "", fmt.Errorf("could not read the hub's answer: %v", err)
	}
	verb := "added"
	switch {
	case strings.TrimSpace(thread) == "":
	case resolve:
		verb = "resolved"
	default:
		verb = "replied to"
	}
	return fmt.Sprintf("%s comment %s on %s\n", verb, resp.Comment.ID, show(resp.Comment.Path)), nil
}

// DecodeComments reads a comment list reply.
func DecodeComments(reply []byte) ([]*CommentThread, error) {
	var resp struct {
		Comments []*CommentThread `json:"comments"`
	}
	if err := json.Unmarshal(reply, &resp); err != nil {
		return nil, fmt.Errorf("could not read the hub's answer: %v", err)
	}
	return resp.Comments, nil
}

// FormatComments is the comments tool's answer. show is a thread's
// path as this server prints it; link, when non-nil, is the viewer page that
// opens the thread.
func FormatComments(threads []*CommentThread, status string, show, link func(*CommentThread) string) string {
	word := map[string]string{"open": "open ", "resolved": "resolved ", "all": ""}[status]
	if len(threads) == 0 {
		return fmt.Sprintf("No %scomments.\n", word)
	}
	noun := "comments"
	if len(threads) == 1 {
		noun = "comment"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d %s%s\n", len(threads), word, noun)
	for _, t := range threads {
		var notes []string
		if t.Resolved {
			notes = append(notes, "resolved")
		}
		switch {
		case t.Missing:
			notes = append(notes, "file no longer exists")
		case t.Outdated:
			notes = append(notes, "file changed since")
		}
		fmt.Fprintf(&b, "\n%s  %s", t.ID, show(t))
		if len(notes) > 0 {
			fmt.Fprintf(&b, "  (%s)", strings.Join(notes, "; "))
		}
		b.WriteString("\n")
		// The anchor's prefix/suffix are page text beside the selection, not
		// anything the reviewer wrote: never printed (see cmd/bdrive comments).
		switch {
		case t.Anchor.Quote != "":
			fmt.Fprintf(&b, "  on: %q\n", strings.Join(strings.Fields(t.Anchor.Quote), " "))
		case t.Anchor.Element != "":
			fmt.Fprintf(&b, "  on element: %s\n", t.Anchor.Element)
		default:
			b.WriteString("  on: the whole file\n")
		}
		for i, m := range t.Messages {
			who := m.Name
			if who == "" {
				who = m.Author
			} else if m.Author != "" && m.Author != m.Name {
				who += " <" + m.Author + ">"
			}
			if who == "" {
				who = "someone"
			}
			lead := "  "
			if i > 0 {
				lead = "    ↳ "
			}
			fmt.Fprintf(&b, "%s%s, %s:\n", lead, who, m.Time.UTC().Format("2006-01-02 15:04Z"))
			pad := strings.Repeat(" ", len([]rune(lead)))
			for _, line := range strings.Split(m.Body, "\n") {
				fmt.Fprintf(&b, "%s%s\n", pad, line)
			}
		}
		if link != nil {
			if u := link(t); u != "" {
				fmt.Fprintf(&b, "  url: %s\n", u)
			}
		}
	}
	if status != "resolved" {
		b.WriteString("\nReply with comment {thread, text}; resolve with comment {thread, resolve: true, text: what you changed}.\n")
	}
	return b.String()
}

// CommentURL is the viewer page that opens one thread.
func CommentURL(base, project, path, id string) string {
	if base == "" || project == "" {
		return ""
	}
	return base + "/" + url.PathEscape(project) + "/" + encodeSegments(path) + "?comment=" + id
}

// ---- hub tools ----

type commentsIn struct {
	Path   string `json:"path,omitempty" jsonschema:"A file or folder, e.g. /my-project/docs. Default: every connected project."`
	Status string `json:"status,omitempty" jsonschema:"open (default), resolved or all"`
}

type commentIn struct {
	Path    string `json:"path,omitempty" jsonschema:"The file to comment on, e.g. /my-project/report.md. Not needed with thread."`
	Text    string `json:"text,omitempty" jsonschema:"The comment, reply, or (with resolve) a note saying what changed"`
	Quote   string `json:"quote,omitempty" jsonschema:"New comment only: the exact text in the file it is about"`
	Thread  string `json:"thread,omitempty" jsonschema:"Reply to or resolve this thread (its id from comments) instead of starting one"`
	Resolve bool   `json:"resolve,omitempty" jsonschema:"With thread: resolve it, text optional"`
}

func (s *Server) mcpComments(ctx context.Context, in commentsIn) (string, error) {
	status, err := CommentsStatus(in.Status)
	if err != nil {
		return "", err
	}
	targets, rest, err := s.resolveSearchTargets(ctx, in.Path)
	if err != nil {
		return "", err
	}
	labels := s.projectLabels(ctx)
	var out []*CommentThread
	project := map[*CommentThread]string{}
	for _, p := range targets {
		q := url.Values{"status": {status}}
		if rest != "" {
			q.Set("prefix", rest)
		}
		w, err := s.call(ctx, http.MethodGet, "/api/p/"+url.PathEscape(p.ID)+"/comments?"+q.Encode(), nil)
		if err != nil {
			return "", err
		}
		if w.code != http.StatusOK {
			if len(targets) > 1 && w.code == http.StatusNotFound {
				continue // a project this server keeps no comments for
			}
			return "", callErr(w)
		}
		list, err := DecodeComments(w.body.Bytes())
		if err != nil {
			return "", err
		}
		for _, t := range list {
			project[t] = p.ID
			out = append(out, t)
		}
	}
	base, _ := ctx.Value(mcpBaseKey{}).(string)
	return FormatComments(out, status,
		func(t *CommentThread) string { return labelPath(labels, project[t], t.Path) },
		func(t *CommentThread) string { return CommentURL(base, project[t], t.Path, t.ID) }), nil
}

func (s *Server) mcpComment(ctx context.Context, in commentIn) (string, error) {
	var ids []string
	rest := ""
	if strings.TrimSpace(in.Path) == "" && strings.TrimSpace(in.Thread) != "" {
		// A reply or resolve names its thread; the thread's project is
		// whichever one the grant reaches knows it, as on the local server.
		// ponytail: one POST per project until one knows the thread; a
		// thread→project index if grants ever span many projects.
		for _, p := range s.grantProjects(ctx) {
			ids = append(ids, p.ID)
		}
	} else {
		project, r, err := s.splitPath(ctx, in.Path)
		if err != nil {
			return "", err
		}
		if project == "" {
			return "", fmt.Errorf("path must name a file inside a project, e.g. /%s/README.md", exampleProject(s, ctx))
		}
		id, err := s.resolveProject(ctx, project)
		if err != nil {
			return "", err
		}
		if g, ok := grantFrom(ctx); ok && !g.covers(id) {
			return "", fmt.Errorf("no such project %q", id)
		}
		ids, rest = []string{id}, r
	}
	sub, body, err := CommentRequest(rest, in.Text, in.Quote, in.Thread, in.Resolve)
	if err != nil {
		return "", err
	}
	labels := s.projectLabels(ctx)
	for i, id := range ids {
		w, err := s.call(ctx, http.MethodPost, "/api/p/"+url.PathEscape(id)+"/comments"+sub, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		// Only a 404 moves on: handleCommentUpdate answers a hidden or absent
		// thread with the same 404, and before that only project-independent
		// 400s. A project-specific refusal added there (403, quota) would end
		// the search here and hide a thread in a later project.
		if w.code == http.StatusNotFound && i < len(ids)-1 {
			continue // not this project's thread
		}
		if w.code != http.StatusOK {
			return "", callErr(w)
		}
		return CommentResult(in.Thread, in.Resolve, w.body.Bytes(),
			func(p string) string { return labelPath(labels, id, p) })
	}
	return "", fmt.Errorf("no such comment")
}
