package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/daemon"
)

// A bug report is a prefilled GitHub new-issue URL that a human opens and
// submits. Nothing here touches the network: the report is built from local
// facts (version, OS, the tail of the daemon log), scrubbed, and handed back.
// File content never goes in — only what bdrive itself logged.

const (
	bugRepoURL   = "https://github.com/runbear-io/beardrive/issues/new"
	bugLogLines  = 50
	bugLineMax   = 300  // one runaway log line must not eat the URL budget
	bugURLMax    = 7000 // GitHub refuses URLs somewhere past 8 KB; stay well under
	bugTitleMax  = 120
	bugTailBytes = 64 << 10
)

type bugReport struct {
	Title string
	Body  string // the full report, for pasting when the URL had to be cut
	URL   string
	Cut   bool // the URL carries a shortened body
}

var (
	reURLCreds = regexp.MustCompile(`://[^/\s:@]+:[^/\s@]+@`)
	reQuery    = regexp.MustCompile(`(?i)([?&][a-z0-9_.-]*(?:token|key|sig|signature|credential|secret|password|auth|code)[a-z0-9_.-]*=)[^&\s"']+`)
	reHome     = regexp.MustCompile(`(?:/Users|/home|[A-Za-z]:\\Users)[/\\][^/\\\s:"']+`)
	reEmail    = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
	reShare    = regexp.MustCompile(`/(s|join)/[A-Za-z0-9_-]{12,}`)
	reToken    = regexp.MustCompile(`\b(?:bdt|bda|bdd|mcp[agtr]|sk|ghp|gho|ghs|github_pat|xox[abps])[_-][A-Za-z0-9_-]{6,}|\bAKIA[0-9A-Z]{16}\b|\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_.-]+`)
	reKV       = regexp.MustCompile(`(?i)\b(token|api[_-]?key|secret|password|passwd|authorization|cookie|session)(["']?\s*[:=]\s*["']?)[^\s"'&,;]{8,}`)
	reBearer   = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[^\s"'&,;]{8,}`)
)

// redactor scrubs a line of anything that identifies the user or grants
// access. It errs toward over-redaction: a report missing a detail costs a
// follow-up question; a report carrying a token costs a rotation.
type redactor struct {
	home  string
	names []string // device name, hostname, git author: printed verbatim in worker logs
}

func (rd redactor) redact(s string) string {
	s = reURLCreds.ReplaceAllString(s, "://<redacted>@")
	s = reQuery.ReplaceAllString(s, "${1}<redacted>")
	s = reShare.ReplaceAllString(s, "/${1}/<redacted>")
	if rd.home != "" && rd.home != "/" {
		s = strings.ReplaceAll(s, rd.home, "~")
	}
	for _, n := range rd.names {
		if len(n) >= 3 {
			s = regexp.MustCompile(`(?i)`+regexp.QuoteMeta(n)).ReplaceAllLiteralString(s, "<name>")
		}
	}
	s = reHome.ReplaceAllString(s, "~")
	s = reEmail.ReplaceAllString(s, "<email>")
	s = reToken.ReplaceAllString(s, "<token>")
	s = reKV.ReplaceAllString(s, "${1}${2}<redacted>")
	s = reBearer.ReplaceAllString(s, "${1} <redacted>")
	return s
}

// logTail returns up to n trailing whole lines of the file, unredacted.
func logTail(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	seeked := false
	if st, err := f.Stat(); err == nil && st.Size() > bugTailBytes {
		_, err = f.Seek(-bugTailBytes, io.SeekEnd)
		seeked = err == nil
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimRight(string(bytes.ToValidUTF8(b, []byte("?"))), "\n"), "\n")
	if seeked && len(lines) > 0 {
		lines = lines[1:] // starts mid-line: a token there would have lost its prefix
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	if len(lines) == 0 || len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

func truncRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func bugBody(what, ver, osArch, logName string, logs []string, cutLines int) string {
	var b strings.Builder
	if what == "" {
		what = "_Describe what you did, what you expected, and what happened._"
	}
	fmt.Fprintf(&b, "### What happened\n\n%s\n\n### Environment\n\n- bdrive: %s\n- OS/arch: %s\n\n### Daemon log (last lines, redacted)\n\n", what, ver, osArch)
	switch {
	case logName == "":
		b.WriteString("_no daemon log found_\n")
		return b.String()
	case len(logs) == 0:
		b.WriteString("_log omitted to fit the link; the full report was printed for pasting_\n")
		return b.String()
	}
	fmt.Fprintf(&b, "%s\n\n", logName)
	b.WriteString("```\n")
	if cutLines > 0 {
		fmt.Fprintf(&b, "[%d earlier lines cut to fit the link]\n", cutLines)
	}
	b.WriteString(strings.Join(logs, "\n"))
	b.WriteString("\n```\n")
	return b.String()
}

func issueURL(title, body string) string {
	return bugRepoURL + "?" + url.Values{"title": {title}, "body": {body}}.Encode()
}

// buildBugReport assembles the report from already-collected facts; it is
// pure so the tests pin redaction, truncation and the URL without a daemon.
func buildBugReport(title, what, ver, osArch, logName string, rawLogs []string, rd redactor) bugReport {
	title = truncRunes(strings.TrimSpace(rd.redact(title)), bugTitleMax)
	if title == "" {
		title = "Bug report"
	}
	what = strings.TrimSpace(rd.redact(what))
	logs := make([]string, len(rawLogs))
	for i, l := range rawLogs {
		// Redact BEFORE capping: a cut through a secret leaves a stub no
		// pattern recognises.
		logs[i] = truncRunes(rd.redact(l), bugLineMax)
	}
	full := bugBody(what, ver, osArch, logName, logs, 0)
	r := bugReport{Title: title, Body: full, URL: issueURL(title, full)}
	// Too long: drop the oldest log lines first (the newest are the ones
	// next to the failure), then shorten the description as a last resort.
	for cut := 1; len(r.URL) > bugURLMax && cut <= len(logs); cut++ {
		r.URL, r.Cut = issueURL(title, bugBody(what, ver, osArch, logName, logs[cut:], cut)), true
	}
	for n := len([]rune(what)); len(r.URL) > bugURLMax && n > 0; n -= 200 {
		r.URL, r.Cut = issueURL(title, bugBody(truncRunes(what, n), ver, osArch, logName, nil, 0)), true
	}
	return r
}

// collectBugReport gathers the local facts and builds the report. No
// network, no file content: version, GOOS/GOARCH, and the tail of the sync
// worker's log for the project containing folder (where cycle errors land),
// else the supervisor's.
func collectBugReport(title, what, folder string) bugReport {
	rd := redactor{}
	rd.home, _ = os.UserHomeDir()
	if h, err := os.Hostname(); err == nil {
		rd.names = append(rd.names, h, strings.TrimSuffix(h, ".local"))
	}
	if home, err := config.Home(); err == nil {
		// Read, never LoadDevice: that would mint a device identity.
		var dev config.Device
		if b, err := os.ReadFile(filepath.Join(home, "device.json")); err == nil && json.Unmarshal(b, &dev) == nil {
			rd.names = append(rd.names, dev.Name, dev.Author)
		}
	}
	var logName string
	var logs []string
	if _, proj, err := findProject(folder); err == nil {
		if vdir, err := config.VolumeDir(proj.ID); err == nil {
			if logs = logTail(daemon.LogPath(vdir), bugLogLines); logs != nil {
				logName = "project sync worker log"
			}
		}
	}
	if logs == nil {
		if p, err := daemon.GlobalLogPath(); err == nil {
			if logs = logTail(p, bugLogLines); logs != nil {
				logName = "supervisor log"
			}
		}
	}
	return buildBugReport(title, what, resolvedVersion(), runtime.GOOS+"/"+runtime.GOARCH, logName, logs, rd)
}

func (r bugReport) String() string {
	var b strings.Builder
	b.WriteString("Open this link to file the issue on GitHub (nothing has been sent):\n\n")
	b.WriteString(r.URL + "\n")
	if r.Cut {
		b.WriteString("\nThe link carries a shortened report; paste the full one below into the issue.\n")
	}
	b.WriteString("\n--- report ---\n" + r.Body)
	return b.String()
}

func bugCmd() *cobra.Command {
	var what, folder string
	c := &cobra.Command{
		Use:   "bug [title]",
		Short: "Prepare a GitHub bug report (prints a prefilled issue link; sends nothing)",
		Long: `Builds a prefilled GitHub new-issue link for runbear-io/beardrive with your
bdrive version, OS/arch, and the last 50 lines of this project's sync log (or
the daemon supervisor's). Tokens, keys, emails, device/host names and
home-folder paths are redacted, and no file content is included.
Nothing is sent: open the link, review the report, and submit it yourself.`,
		Example: `  bdrive bug "sync stuck after rename" -m "renamed docs/ to wiki/, daemon stopped"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if folder == "" {
				folder, _ = os.Getwd()
			}
			fmt.Fprint(cmd.OutOrStdout(), collectBugReport(strings.Join(args, " "), what, folder))
			return nil
		},
	}
	c.Flags().StringVarP(&what, "message", "m", "", "what happened: what you did, expected, and saw")
	c.Flags().StringVar(&folder, "folder", "", "the synced project whose sync log to include (default: the current folder)")
	return c
}

type lBug struct {
	Title       string `json:"title" jsonschema:"One-line summary of the bug"`
	Description string `json:"description,omitempty" jsonschema:"What the user did, expected and saw; steps to reproduce. Never paste file contents."`
}

// registerBugTool adds report_bug outside localTool: a bug report is most
// wanted when the project view is broken, so it must not depend on refresh.
func registerBugTool(srv *mcp.Server, folder string) {
	closed := false
	mcp.AddTool(srv, &mcp.Tool{
		Name:  "report_bug",
		Title: "Prepare a bug report",
		Description: "Prepare a BearDrive bug report: returns a prefilled GitHub new-issue link plus the report body " +
			"(bdrive version, OS/arch, last 50 daemon log lines, redacted, no file content). Nothing is sent — " +
			"give the link to the user to review and submit.",
		Annotations: &mcp.ToolAnnotations{Title: "Prepare a bug report", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: &closed},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in lBug) (*mcp.CallToolResult, any, error) {
		r := collectBugReport(in.Title, in.Description, folder)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: r.String()}}}, nil, nil
	})
}
