package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/webapp"
)

// The local `bdrive mcp` comment tools. Comments live only on the hub and are
// never cached here, so a stale thread can never be shown as the truth: these
// call the hub's comment API with the device token, exactly as `bdrive
// comments` does, and print with the same functions the hub's own MCP uses
// (webapp/mcpcomments.go). Offline, they say so.

var errCommentsNeedHub = errors.New("comments need the hub, and it cannot be reached right now; try again when online")

type lComments struct {
	Path   string `json:"path,omitempty" jsonschema:"A file or folder relative to the project root; empty for the whole project"`
	Status string `json:"status,omitempty" jsonschema:"open (default), resolved or all"`
}

type lComment struct {
	Path    string `json:"path,omitempty" jsonschema:"The file to comment on, relative to the project root. Not needed with thread."`
	Text    string `json:"text,omitempty" jsonschema:"The comment, reply, or (with resolve) a note saying what changed"`
	Quote   string `json:"quote,omitempty" jsonschema:"New comment only: the exact text in the file it is about"`
	Thread  string `json:"thread,omitempty" jsonschema:"Reply to or resolve this thread (its id from comments) instead of starting one"`
	Resolve bool   `json:"resolve,omitempty" jsonschema:"With thread: resolve it, text optional"`
}

// commentAPI calls the hub's comment API for this project: sub is "" or
// "?query" or "/<thread>". The hub's error text comes back unchanged, as the
// hub MCP passes it through (callErr).
func (m *localMCP) commentAPI(method, sub string, body []byte) ([]byte, string, string, error) {
	server, project, err := splitHubRemote(m.v.proj.Remote)
	if err != nil {
		return nil, "", "", err
	}
	settings, _ := config.LoadSettings()
	resp, err := serverDo(method, server+"/api/p/"+url.PathEscape(project)+"/comments"+sub, settings.Token, body)
	if err != nil {
		if strings.Contains(err.Error(), "bdrive login") {
			return nil, "", "", err
		}
		return nil, "", "", errCommentsNeedHub
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, "", "", errCommentsNeedHub
	}
	if resp.StatusCode != http.StatusOK {
		msg := strings.TrimSpace(string(data))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return nil, "", "", hubErr{resp.StatusCode, msg}
	}
	return data, server, project, nil
}

// hubErr is a comment API refusal: the hub's own text, plus its status so a
// caller can branch without matching words.
type hubErr struct {
	code int
	msg  string
}

func (e hubErr) Error() string { return e.msg }

func (m *localMCP) comments(_ context.Context, in lComments) (string, error) {
	status, err := webapp.CommentsStatus(in.Status)
	if err != nil {
		return "", err
	}
	rel, err := cleanToolPath(in.Path)
	if err != nil {
		return "", err
	}
	q := url.Values{"status": {status}}
	if rel != "" {
		q.Set("prefix", rel)
	}
	data, server, project, err := m.commentAPI(http.MethodGet, "?"+q.Encode(), nil)
	if err != nil {
		return "", err
	}
	list, err := webapp.DecodeComments(data)
	if err != nil {
		return "", err
	}
	return webapp.FormatComments(list, status,
		func(t *webapp.CommentThread) string { return t.Path },
		func(t *webapp.CommentThread) string { return webapp.CommentURL(server, project, t.Path, t.ID) }), nil
}

func (m *localMCP) comment(_ context.Context, in lComment) (string, error) {
	rel, err := cleanToolPath(in.Path)
	if err != nil {
		return "", err
	}
	sub, body, err := webapp.CommentRequest(rel, in.Text, in.Quote, in.Thread, in.Resolve)
	if err != nil {
		return "", err
	}
	data, _, _, err := m.commentAPI(http.MethodPost, sub, body)
	if err != nil {
		// Write-then-comment: the file is here and syncs, the push just has
		// not landed on the hub yet.
		var he hubErr
		if in.Thread == "" && errors.As(err, &he) && he.code == http.StatusNotFound && m.v.sess.Writable(rel) == nil {
			if fi, serr := os.Lstat(filepath.Join(m.v.root, filepath.FromSlash(rel))); serr == nil && fi.Mode().IsRegular() {
				return "", fmt.Errorf("%s is not on the hub yet — retry in a few seconds", rel)
			}
		}
		if in.Thread == "" && errors.As(err, &he) && he.code == http.StatusNotFound {
			if hint := m.didYouMean(rel); hint != "" {
				return "", fmt.Errorf("%v%s", err, hint)
			}
		}
		return "", err
	}
	return webapp.CommentResult(in.Thread, in.Resolve, data, func(p string) string { return p })
}
