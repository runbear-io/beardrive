package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBugRedact(t *testing.T) {
	rd := redactor{home: "/Users/alice", names: []string{"alices-mbp", "Al Ice", "x"}}
	cases := map[string]string{
		"open /Users/alice/.bdrive/mounts.json: too many open files":                               "open ~/.bdrive/mounts.json: too many open files",
		"mkdir /home/bob/work/x: denied":                                                           "mkdir ~/work/x: denied",
		`open C:\Users\carol\proj: denied`:                                                         `open ~\proj: denied`,
		"signed in as alice@example.com":                                                           "signed in as <email>",
		"token bdt_9f8e7d6c5b4a3210 rejected":                                                      "token <token> rejected",
		"using bda_0123456789abcdef":                                                               "using <token>",
		"Authorization: Bearer abcdefghijklmnop":                                                   "Authorization: Bearer <redacted>",
		"GET https://x.s3.amazonaws.com/b?X-Amz-Signature=deadbeef&X-Amz-Credential=AKIA1234&ok=1": "GET https://x.s3.amazonaws.com/b?X-Amz-Signature=<redacted>&X-Amz-Credential=<redacted>&ok=1",
		"remote https://u:hunter2@hub.example/p/1":                                                 "remote https://<redacted>@hub.example/p/1",
		"key AKIAABCDEFGHIJKLMNOP leaked":                                                          "key <token> leaked",
		`api_key="supersecretvalue"`:                                                               `api_key="<redacted>"`,
		"cycle ok: 3 files pushed":                                                                 "cycle ok: 3 files pushed",
		"token rejected by hub":                                                                    "token rejected by hub",
		"mcp access mcpt_abcdef123456 refresh mcpr_abcdef123456":                                   "mcp access <token> refresh <token>",
		`Get "https://hub.example/s/0123456789abcdef0123": EOF`:                                    `Get "https://hub.example/s/<redacted>": EOF`,
		"open https://hub.example/join/abcdef0123456789?p=1":                                       "open https://hub.example/join/<redacted>?p=1",
		"https://storage.googleapis.com/b/o?X-Goog-Signature=abc123&X-Goog-Date=1":                 "https://storage.googleapis.com/b/o?X-Goog-Signature=<redacted>&X-Goog-Date=1",
		"worker started: device=Alices-MBP(48eca397e278) author=Al Ice":                            "worker started: device=<name>(48eca397e278) author=<name>",
	}
	for in, want := range cases {
		if got := rd.redact(in); got != want {
			t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestBugReportURL(t *testing.T) {
	r := buildBugReport("sync stuck for alice@example.com", "renamed docs/", "0.21.0", "darwin/arm64", "worker log",
		[]string{"line one", "open /Users/alice/x: boom"}, redactor{home: "/Users/alice"})
	u, err := url.Parse(r.URL)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != bugRepoURL {
		t.Fatalf("issue URL base = %q", got)
	}
	q := u.Query()
	if q.Get("title") != "sync stuck for <email>" {
		t.Fatalf("title = %q", q.Get("title"))
	}
	body := q.Get("body")
	for _, want := range []string{"renamed docs/", "bdrive: 0.21.0", "OS/arch: darwin/arm64", "open ~/x: boom"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(r.URL, "alice") || r.Cut || body != r.Body {
		t.Fatalf("unexpected report: cut=%v url=%s", r.Cut, r.URL)
	}
	if e := buildBugReport("  ", "", "v", "o", "", nil, redactor{}); e.Title != "Bug report" || !strings.Contains(e.Body, "no daemon log") {
		t.Fatalf("empty report = %+v", e)
	}
}

func TestBugReportTruncates(t *testing.T) {
	var logs []string
	for i := 0; i < bugLogLines; i++ {
		logs = append(logs, "LINE"+strings.Repeat("x", bugLineMax))
	}
	logs[len(logs)-1] = "NEWEST failure here"
	r := buildBugReport(strings.Repeat("t", 500), "short", "v", "o", "worker log", logs, redactor{})
	if len(r.URL) > bugURLMax || !r.Cut {
		t.Fatalf("url len %d cut=%v", len(r.URL), r.Cut)
	}
	if n := len([]rune(r.Title)); n > bugTitleMax+1 {
		t.Fatalf("title not truncated: %d runes", n)
	}
	body, _ := url.Parse(r.URL)
	b := body.Query().Get("body")
	if !strings.Contains(b, "NEWEST failure here") || !strings.Contains(b, "earlier lines cut") {
		t.Fatalf("truncation should keep newest lines:\n%s", b)
	}
	if strings.Count(r.Body, "LINE") != bugLogLines-1 {
		t.Fatal("full body should keep every line")
	}

	// A huge description alone still fits.
	huge := buildBugReport("t", strings.Repeat("é", 20000), "v", "o", "worker log", logs, redactor{})
	if len(huge.URL) > bugURLMax || !huge.Cut || !strings.Contains(huge.URL, "log+omitted") {
		t.Fatalf("huge description: url len %d", len(huge.URL))
	}

	// A secret straddling the per-line cap is redacted whole, not cut into
	// a stub the patterns no longer recognise.
	pad := strings.Repeat("p", bugLineMax-8)
	sec := buildBugReport("t", "", "v", "o", "worker log", []string{pad + " alice@example.com bdt_abcdef123456"}, redactor{})
	if strings.Contains(sec.Body, "alice") || strings.Contains(sec.Body, "bdt_ab") || !strings.Contains(sec.Body, "…") {
		t.Fatalf("secret leaked across the cap:\n%s", sec.Body)
	}
}

func TestBugLogTail(t *testing.T) {
	p := filepath.Join(t.TempDir(), "daemon.log")
	var sb strings.Builder
	for i := 0; i < 80; i++ {
		sb.WriteString("l" + strings.Repeat("y", i%3) + "\n")
	}
	sb.WriteString(strings.Repeat("z", 1000) + "\n")
	if err := os.WriteFile(p, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	got := logTail(p, bugLogLines)
	if len(got) != bugLogLines || len(got[len(got)-1]) != 1000 {
		t.Fatalf("tail = %d lines, last %d bytes", len(got), len(got[len(got)-1]))
	}

	// Past the tail window the read starts mid-line; that partial line
	// (which could hold a token missing its prefix) is dropped.
	big := filepath.Join(t.TempDir(), "big.log")
	line := strings.Repeat("q", 99) + "\n"
	if err := os.WriteFile(big, []byte("bdt_"+strings.Repeat(line, bugTailBytes/len(line)+5)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, l := range logTail(big, 1<<20) {
		if l != line[:99] {
			t.Fatalf("partial line kept: %q", l)
		}
	}
	if logTail(filepath.Join(t.TempDir(), "missing"), 5) != nil {
		t.Fatal("missing log should give nil")
	}
}
