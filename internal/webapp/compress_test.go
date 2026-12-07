package webapp

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// getEnc is get() with an Accept-Encoding, since that is the whole subject
// here.
func getEnc(t *testing.T, h http.Handler, url, accept string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", url, nil)
	if accept != "" {
		r.Header.Set("Accept-Encoding", accept)
	}
	h.ServeHTTP(rec, r)
	return rec
}

func TestJSONIsCompressedForClientsThatAskAndNotForOthers(t *testing.T) {
	// The tree carries names, not contents, so the fixture has to be MANY
	// files rather than big ones — which is also what the real payload is:
	// 5,734 nodes of highly repetitive paths, timestamps and author strings.
	files := map[string]string{}
	for i := 0; i < 120; i++ {
		files[fmt.Sprintf("areas/team/daily-meetings/2026-09/note-%03d.md", i)] = "x"
	}
	h := dirServer(t, files)

	asked := getEnc(t, h, "/api/tree", "gzip, deflate, br")
	if got := asked.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if !strings.Contains(asked.Header().Get("Vary"), "Accept-Encoding") {
		t.Error("a compressible response must Vary on Accept-Encoding")
	}
	if cl := asked.Header().Get("Content-Length"); cl != "" {
		t.Errorf("Content-Length %q survived compression — that is a truncated body", cl)
	}
	// Before the reader consumes it: this is the number that matters, and
	// comparing the raw body against the INFLATED one instead would be
	// comparing a thing to itself.
	onTheWire := asked.Body.Len()
	zr, err := gzip.NewReader(asked.Body)
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	body, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip body did not read to completion (missing trailer?): %v", err)
	}
	var root Node
	if err := json.Unmarshal(body, &root); err != nil {
		t.Fatalf("decompressed body is not the tree: %v", err)
	}

	plain := getEnc(t, h, "/api/tree", "")
	if got := plain.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q for a client that did not ask", got)
	}
	if plain.Body.Len() != len(body) {
		t.Errorf("the two clients got different documents: raw %d, inflated %d",
			plain.Body.Len(), len(body))
	}
	// A tree is repetitive enough that anything short of a large factor means
	// the compressor is not really running. Production measures 11x.
	if plain.Body.Len() < onTheWire*3 {
		t.Errorf("raw %d vs %d on the wire — barely compressed",
			plain.Body.Len(), onTheWire)
	}
}

func TestGzipIsRefusedByQZero(t *testing.T) {
	h := dirServer(t, map[string]string{"a.md": "x"})
	rec := getEnc(t, h, "/api/tree", "gzip;q=0, identity")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, but the client refused gzip", got)
	}
}

// flushRecorder counts flushes, which is the only way to tell a stream that
// arrives from one that is sitting in a compressor.
type flushRecorder struct {
	*httptest.ResponseRecorder
	flushes int
}

func (f *flushRecorder) Flush() {
	f.flushes++
	f.ResponseRecorder.Flush()
}

/*
An event stream is never compressed, and its flushes still reach the socket.

	This is the regression that shipped once behind an analytics middleware:
	a wrapper that buffers SSE leaves EventSource retrying a valid, empty,
	closed 200 forever — live updates and co-editing both dead, with nothing in
	any log to say so. See refuseUnstreamable in events.go.
*/
func TestEventStreamIsNeitherCompressedNorBuffered(t *testing.T) {
	h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "data: {\"type\":\"change\"}\n\n")
		w.(http.Flusher).Flush()
	}))

	rec := &flushRecorder{ResponseRecorder: httptest.NewRecorder()}
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/api/events", nil))

	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("event stream was compressed (Content-Encoding %q)", got)
	}
	if rec.flushes != 1 {
		t.Fatalf("flushes = %d, want 1 — the frame never left the handler", rec.flushes)
	}
	if !strings.Contains(rec.Body.String(), `data: {"type":"change"}`) {
		t.Fatalf("frame did not arrive verbatim: %q", rec.Body.String())
	}
}

// The same guard events.go runs before it writes a byte, asked both ways.
//
// Both answers matter, and the second is the one that cost a 15-minute test
// hang to find: a wrapper that ALWAYS implements Flush answers for a writer
// that cannot, so the guard stops at the wrapper, believes the chain is
// streamable, and the handler streams into a void forever.
func TestStreamabilityIsReportedHonestly(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/events", nil)

	over := &gzipWriter{ResponseWriter: httptest.NewRecorder()} // recorder flushes
	if refuseUnstreamable(&flushingGzipWriter{over}, req) {
		t.Error("a flushable chain was refused — SSE would 500 for no reason")
	}

	// Nothing under here can flush, and the wrapper must not pretend it can.
	blind := &gzipWriter{ResponseWriter: unflushable{httptest.NewRecorder()}}
	if !refuseUnstreamable(blind, req) {
		t.Error("an unflushable chain read as streamable — the handler would " +
			"stream into a void, which is the bug refuseUnstreamable exists for")
	}
}

// unflushable hides the recorder's Flush without hiding the rest of it.
type unflushable struct{ rec *httptest.ResponseRecorder }

func (u unflushable) Header() http.Header         { return u.rec.Header() }
func (u unflushable) Write(b []byte) (int, error) { return u.rec.Write(b) }
func (u unflushable) WriteHeader(code int)        { u.rec.WriteHeader(code) }

func TestAlreadyEncodedBodiesArePassedThrough(t *testing.T) {
	// A handler that encoded its own body. Deliberately NOT a /store/ URL:
	// that path is skipped wholesale (see TestStoreWireIsNeverTouched), and
	// this has to exercise the Content-Encoding branch itself.
	h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		io.WriteString(w, "pretend-this-is-already-gzip")
	}))
	rec := getEnc(t, h, "/api/p/x/history", "gzip")
	if got := rec.Header().Values("Content-Encoding"); len(got) != 1 || got[0] != "gzip" {
		t.Fatalf("Content-Encoding = %v, want exactly one gzip", got)
	}
	if rec.Body.String() != "pretend-this-is-already-gzip" {
		t.Fatalf("body was re-encoded: %q", rec.Body.String())
	}
}

/*
The sync wire is skipped by PATH, not by inspecting what it answered.

	syncer.pull skips a journal that did not grow and then resumes at a byte
	offset, so a length that means anything other than "bytes on this socket"
	makes it re-download forever or resume mid-stream. store.go owns encoding
	there, end to end.
*/
func TestStoreWireIsNeverTouched(t *testing.T) {
	h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.Repeat(`{"key":"blobs/abc","size":12},`, 200))
	}))
	rec := getEnc(t, h, "/api/p/x/store/list", "gzip")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("the sync wire was compressed by the middleware (%q)", got)
	}
	if rec.Header().Get("Vary") != "" {
		t.Errorf("Vary = %q on a path the middleware does not touch", rec.Header().Get("Vary"))
	}
}

func TestAlreadyCompressedFormatsAreLeftAlone(t *testing.T) {
	h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Write([]byte("\x89PNG\r\n\x1a\n"))
	}))
	rec := getEnc(t, h, "/api/p/x/file?path=a.png", "gzip")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("a PNG was gzipped (Content-Encoding %q) — that spends CPU to add bytes", got)
	}
}

/*
The tree revalidates instead of re-sending.

	The saving is the transfer, not the work: the body is still built and
	hashed to answer a 304. On a real project that is ~150 KB compressed
	against 30 bytes, every time a reload or the safety-net refetch asks.
*/
func TestTreeRevalidatesWithAnETag(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.md"), []byte("# A"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{Source: &DirSource{Root: root}, Volume: "local", Refresh: 0}
	h := s.Handler()

	first := get(t, h, "/api/tree")
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("no ETag on the tree")
	}
	if cc := first.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("Cache-Control = %q, want no-cache (revalidate, not reuse blindly)", cc)
	}

	rec := httptest.NewRecorder()
	again := httptest.NewRequest("GET", "/api/tree", nil)
	again.Header.Set("If-None-Match", etag)
	h.ServeHTTP(rec, again)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("status = %d, want 304", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("304 carried %d bytes of body", rec.Body.Len())
	}

	// A change has to break the tag, or the client would hold a stale tree
	// until something else invalidated it.
	if err := os.WriteFile(filepath.Join(root, "b.md"), []byte("# B"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	third := httptest.NewRequest("GET", "/api/tree", nil)
	third.Header.Set("If-None-Match", etag)
	h.ServeHTTP(rec, third)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d after a write, want 200", rec.Code)
	}
	if rec.Header().Get("ETag") == etag {
		t.Fatal("the ETag did not move when the tree did")
	}
}

func TestETagMatchesHandlesTheHeaderAsSent(t *testing.T) {
	for _, tc := range []struct {
		header, etag string
		want         bool
	}{
		{`"abc"`, `"abc"`, true},
		{`W/"abc"`, `"abc"`, true},
		{`"zzz", "abc"`, `"abc"`, true},
		{`*`, `"abc"`, true},
		{`"zzz"`, `"abc"`, false},
		{``, `"abc"`, false},
	} {
		if got := etagMatches(tc.header, tc.etag); got != tc.want {
			t.Errorf("etagMatches(%q, %q) = %v, want %v", tc.header, tc.etag, got, tc.want)
		}
	}
}

/*
Compressing a body destroys Content-Length, and something was reading it.

	The file viewer decides a body is too large to render BEFORE reading it
	(useBlob.ts fetchBlobText) — the difference between a "too large" card and
	pulling a 50 MB file into a tab. The plaintext size moves aside under its
	own name so that check survives.
*/
func TestCompressionKeepsTheSizeHintTheViewerNeeds(t *testing.T) {
	body := strings.Repeat("# a markdown file, served to a browser\n", 500)
	h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		io.WriteString(w, body)
	}))
	rec := getEnc(t, h, "/api/p/x/file?path=big.md", "gzip")
	if got := rec.Header().Get("Content-Length"); got != "" {
		t.Errorf("Content-Length %q describes bytes that are not there any more", got)
	}
	if got := rec.Header().Get("X-Uncompressed-Length"); got != fmt.Sprint(len(body)) {
		t.Fatalf("X-Uncompressed-Length = %q, want %d", got, len(body))
	}
}

// A range is an offset into the plaintext, so compressing the slice leaves
// Content-Range describing bytes that are no longer there. Reachable, not
// theoretical: http.FileServerFS serves the embedded assets and answers ranges.
func TestRangeResponsesAreNotCompressed(t *testing.T) {
	h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Content-Range", "bytes 0-99/100000")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, strings.Repeat("x", 100))
	}))
	rec := getEnc(t, h, "/assets/index-abc.js", "gzip")
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("a 206 was compressed (%q) — Content-Range now lies", got)
	}
	if rec.Body.Len() != 100 {
		t.Fatalf("partial body = %d bytes, want the 100 the range promised", rec.Body.Len())
	}
}

/*
?slim=1 drops what the children chain already says.

	Every node's path is its ancestors' names plus its own, so re-sending it
	was 29% of this response and 22% of it even after gzip. Opt-in, because a
	tab running a cached bundle still refetches this tree and a field it reads
	vanishing underneath it would break every link on the page.
*/
func TestSlimTreeOmitsDerivablePaths(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 40; i++ {
		files[fmt.Sprintf("areas/team/daily-meetings/2026-09/note-%02d.md", i)] = "x"
	}
	h := dirServer(t, files)

	full := get(t, h, "/api/tree")
	slim := get(t, h, "/api/tree?slim=1")
	if slim.Code != http.StatusOK {
		t.Fatalf("slim tree = %d", slim.Code)
	}
	if !strings.Contains(full.Body.String(), `"path"`) {
		t.Fatal("the default response must still carry paths — older clients read them")
	}
	if strings.Contains(slim.Body.String(), `"path"`) {
		t.Error("slim response still carries paths")
	}
	if slim.Body.Len() >= full.Body.Len() {
		t.Errorf("slim %d bytes is not smaller than full %d", slim.Body.Len(), full.Body.Len())
	}

	// The names and the shape are untouched: the client rebuilds paths from
	// exactly this, so anything missing here cannot be reconstructed.
	var root Node
	if err := json.Unmarshal(slim.Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}
	var walk func(n *Node, prefix string) int
	walk = func(n *Node, prefix string) int {
		seen := 0
		for _, c := range n.Children {
			if c.Name == "" {
				t.Error("a node with no name cannot have its path rebuilt")
			}
			p := c.Name
			if prefix != "" {
				p = prefix + "/" + c.Name
			}
			if c.Dir {
				seen += walk(c, p)
			} else {
				seen++
				if _, ok := files[p]; !ok {
					t.Errorf("rebuilt path %q is not a file that was served", p)
				}
			}
		}
		return seen
	}
	if n := walk(&root, ""); n != len(files) {
		t.Errorf("rebuilt %d files, served %d", n, len(files))
	}

	// And it still revalidates: the ETag is over what was actually sent.
	if slim.Header().Get("ETag") == full.Header().Get("ETag") {
		t.Error("slim and full share an ETag despite being different bodies")
	}
}

func TestGzipResponses_AbortPanicSkipsEOFempTrailer(t *testing.T) {
	rec := httptest.NewRecorder()
	h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"partial":true`)
		panic(http.ErrAbortHandler)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/tree", nil)
	req.Header.Set("Accept-Encoding", "gzip")

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		h.ServeHTTP(rec, req)
	}()
	if recovered != http.ErrAbortHandler {
		t.Fatalf("recovered = %v, want http.ErrAbortHandler", recovered)
	}
	// If gzip.Writer.Close ran during unwind, gunzip would return nil EOF on truncated JSON.
	gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
	if err == nil {
		defer gr.Close()
		_, rerr := io.ReadAll(gr)
		if rerr == nil {
			t.Fatalf("truncated gzipped response unpacked with nil error (trailer was falsely written)")
		}
	}
}

func TestConditionalCacheHeadersFileBlobAndRenderVersion(t *testing.T) {
	h, srv, c, p := permHub(t)
	putAs := func(path, content string, cookie *http.Cookie) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/upload/content?path="+path, strings.NewReader(content))
		r.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("upload %s: %d %s", path, rec.Code, rec.Body)
		}
		var out struct {
			Sha string `json:"sha"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Sha == "" {
			t.Fatalf("upload %s returned empty sha", path)
		}
		return out.Sha
	}
	getAs := func(url, inm string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, url, nil)
		if inm != "" {
			r.Header.Set("If-None-Match", inm)
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	sha := putAs("notes/doc.md", "# Versioned\n\nhello\n", c["alice"])
	privSha := putAs("secret/only.md", "# Secret\n\nhidden\n", c["alice"])
	if err := srv.Projects.SetFolder(p.ID, FolderRule{Prefix: "secret/", Default: PermNone}); err != nil {
		t.Fatalf("SetFolder: %v", err)
	}

	// /file conditional headers & weak/list 304 (including receipt Vary preservation & ?print=1 distinctness)
	rFile := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/file?path=notes/doc.md", nil)
	rFile.Header.Set(receiptHeader, "dev1:1:1")
	recFile := httptest.NewRecorder()
	rFile.AddCookie(c["alice"])
	h.ServeHTTP(recFile, rFile)
	if recFile.Code != http.StatusOK {
		t.Fatalf("GET /file = %d %s", recFile.Code, recFile.Body)
	}
	fileETag := recFile.Header().Get("ETag")
	if fileETag == "" {
		t.Fatal("/file missing ETag")
	}
	if got := recFile.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("/file Cache-Control = %q, want %q", got, "private, no-cache")
	}
	varyJoined := strings.Join(recFile.Header().Values("Vary"), ",")
	if !strings.Contains(varyJoined, "Accept-Encoding") || !strings.Contains(varyJoined, receiptHeader) {
		t.Fatalf("/file Vary = %q, want both Accept-Encoding and %s", varyJoined, receiptHeader)
	}

	// HTML ?print=1 must have a distinct ETag from plain HTML on /file.
	putAs("notes/page.html", "<h1>Hi</h1>", c["alice"])
	recHTML := getAs("/api/p/"+p.ID+"/file?path=notes/page.html", "", c["alice"])
	recHTMLPrint := getAs("/api/p/"+p.ID+"/file?path=notes/page.html&print=1", "", c["alice"])
	if recHTML.Code != http.StatusOK || recHTMLPrint.Code != http.StatusOK {
		t.Fatalf("HTML statuses = %d / %d", recHTML.Code, recHTMLPrint.Code)
	}
	if recHTML.Header().Get("ETag") == recHTMLPrint.Header().Get("ETag") {
		t.Fatalf("/file HTML plain and ?print=1 share ETag %q", recHTML.Header().Get("ETag"))
	}

	recFile304 := getAs("/api/p/"+p.ID+"/file?path=notes/doc.md", `"other", W/`+fileETag, c["alice"])
	if recFile304.Code != http.StatusNotModified {
		t.Fatalf("GET /file weak/multi INM = %d, want 304", recFile304.Code)
	}
	if got := recFile304.Header().Get("ETag"); got != fileETag {
		t.Fatalf("/file 304 ETag = %q, want %q", got, fileETag)
	}
	if got := recFile304.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("/file 304 Cache-Control = %q, want %q", got, "private, no-cache")
	}
	vary304 := strings.Join(recFile304.Header().Values("Vary"), ",")
	if !strings.Contains(vary304, "Accept-Encoding") || !strings.Contains(vary304, receiptHeader) {
		t.Fatalf("/file 304 Vary = %q, want both Accept-Encoding and %s", vary304, receiptHeader)
	}

	// /blob unnamed, named, print=1, and download=1 use private, no-cache and distinct ETags + 304
	recBlob := getAs("/api/p/"+p.ID+"/blob?sha="+sha, "", c["alice"])
	if recBlob.Code != http.StatusOK {
		t.Fatalf("GET /blob = %d %s", recBlob.Code, recBlob.Body)
	}
	if got, want := recBlob.Header().Get("ETag"), `"`+sha+`"`; got != want {
		t.Fatalf("/blob ETag = %q, want %q", got, want)
	}
	if got := recBlob.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("/blob Cache-Control = %q, want private, no-cache", got)
	}
	if !strings.Contains(strings.Join(recBlob.Header().Values("Vary"), ","), "Accept-Encoding") {
		t.Fatalf("/blob Vary = %q", recBlob.Header().Values("Vary"))
	}
	recBlob304 := getAs("/api/p/"+p.ID+"/blob?sha="+sha, `"`+sha+`"`, c["alice"])
	if recBlob304.Code != http.StatusNotModified || recBlob304.Header().Get("ETag") != `"`+sha+`"` {
		t.Fatalf("/blob 304 = %d etag=%q", recBlob304.Code, recBlob304.Header().Get("ETag"))
	}

	recBlobNamed := getAs("/api/p/"+p.ID+"/blob?sha="+sha+"&name=page.html", "", c["alice"])
	recBlobPrint := getAs("/api/p/"+p.ID+"/blob?sha="+sha+"&name=page.html&print=1", "", c["alice"])
	recBlobDL := getAs("/api/p/"+p.ID+"/blob?sha="+sha+"&name=page.html&download=1", "", c["alice"])
	eUnnamed, eNamed, ePrint, eDL := recBlob.Header().Get("ETag"), recBlobNamed.Header().Get("ETag"), recBlobPrint.Header().Get("ETag"), recBlobDL.Header().Get("ETag")
	if eNamed == eUnnamed || eNamed == ePrint || eNamed == eDL || ePrint == eDL {
		t.Fatalf("/blob representation ETag collision: unnamed=%q named=%q print=%q dl=%q", eUnnamed, eNamed, ePrint, eDL)
	}
	if rec := getAs("/api/p/"+p.ID+"/blob?sha="+sha+"&name=page.html&download=1", eDL, c["alice"]); rec.Code != http.StatusNotModified {
		t.Fatalf("/blob download=1 304 = %d, want 304", rec.Code)
	}

	// /render?sha= uses private, no-cache, varies ETag by path, and validates 304
	recRen := getAs("/api/p/"+p.ID+"/render?path=notes/doc.md&sha="+sha, "", c["alice"])
	if recRen.Code != http.StatusOK {
		t.Fatalf("GET /render?sha = %d %s", recRen.Code, recRen.Body)
	}
	renETag := recRen.Header().Get("ETag")
	if renETag == "" {
		t.Fatal("/render?sha missing ETag")
	}
	recRenOtherPath := getAs("/api/p/"+p.ID+"/render?path=other/copy.md&sha="+sha, "", c["alice"])
	if recRenOtherPath.Header().Get("ETag") == renETag {
		t.Fatalf("/render?sha ETag collided across paths: %q", renETag)
	}
	if got := recRen.Header().Get("Cache-Control"); got != "private, no-cache" {
		t.Fatalf("/render?sha Cache-Control = %q, want private, no-cache", got)
	}
	recRen304 := getAs("/api/p/"+p.ID+"/render?path=notes/doc.md&sha="+sha, renETag, c["alice"])
	if recRen304.Code != http.StatusNotModified || recRen304.Header().Get("ETag") != renETag {
		t.Fatalf("/render?sha 304 = %d etag=%q", recRen304.Code, recRen304.Header().Get("ETag"))
	}

	// Folder-hidden SHA with matching If-None-Match must return 404 to bob, not 304.
	if rec := getAs("/api/p/"+p.ID+"/blob?sha="+privSha, `"`+privSha+`"`, c["bob"]); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden /blob for bob with matching If-None-Match = %d, want 404", rec.Code)
	}
	if rec := getAs("/api/p/"+p.ID+"/render?path=secret/only.md&sha="+privSha, "*", c["bob"]); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden /render?sha for bob with If-None-Match * = %d, want 404", rec.Code)
	}

	// Nonexistent SHA even on a project with NO folder rules + If-None-Match: * must return 404, not 304.
	if err := srv.Projects.SetFolder(p.ID, FolderRule{Prefix: "secret/", Default: PermRead}); err != nil {
		t.Fatalf("clear FolderRule: %v", err)
	}
	missingSHA := strings.Repeat("e", 64)
	if rec := getAs("/api/p/"+p.ID+"/blob?sha="+missingSHA, "*", c["alice"]); rec.Code != http.StatusNotFound {
		t.Fatalf("nonexistent /blob with INM * = %d, want 404", rec.Code)
	}
	if rec := getAs("/api/p/"+p.ID+"/render?path=notes/doc.md&sha="+missingSHA, "*", c["alice"]); rec.Code != http.StatusNotFound {
		t.Fatalf("nonexistent /render?sha with INM * = %d, want 404", rec.Code)
	}
}

type errFlushRecorder struct {
	*httptest.ResponseRecorder
	flushErr error
	flushes  int
}

func (f *errFlushRecorder) Flush() {
	f.flushes++
	f.ResponseRecorder.Flush()
}

func (f *errFlushRecorder) FlushError() error {
	f.flushes++
	if f.flushErr != nil {
		return f.flushErr
	}
	return nil
}

func TestEventsStreamBypassesGzipMiddleware(t *testing.T) {
	errPipe := errors.New("broken pipe")
	for _, path := range []string{"/api/events", "/api/p/p-123/events"} {
		t.Run(path, func(t *testing.T) {
			var sawOriginal bool
			var flushErr error
			h := gzipResponses(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, sawOriginal = w.(*errFlushRecorder)
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, ": keepalive\n\n")
				flushErr = http.NewResponseController(w).Flush()
			}))
			rec := &errFlushRecorder{
				ResponseRecorder: httptest.NewRecorder(),
				flushErr:         errPipe,
			}
			r := httptest.NewRequest(http.MethodGet, path, nil)
			r.Header.Set("Accept-Encoding", "gzip, deflate, br")
			h.ServeHTTP(rec, r)

			if !sawOriginal {
				t.Fatalf("%s was wrapped by gzipResponses despite /events exclusion", path)
			}
			if !errors.Is(flushErr, errPipe) {
				t.Fatalf("FlushError = %v, want %v", flushErr, errPipe)
			}
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want empty", got)
			}
			if got := rec.Header().Get("Vary"); got != "" {
				t.Fatalf("Vary = %q, want empty", got)
			}
		})
	}
}

func TestFlushingGzipWriterPropagatesFlushError(t *testing.T) {
	errPipe := errors.New("broken pipe")
	for _, contentType := range []string{"text/plain", "application/json"} {
		t.Run(contentType, func(t *testing.T) {
			rec := &errFlushRecorder{
				ResponseRecorder: httptest.NewRecorder(),
				flushErr:         errPipe,
			}
			gw := &gzipWriter{ResponseWriter: rec}
			fgw := &flushingGzipWriter{gw}
			defer gw.close()

			fgw.Header().Set("Content-Type", contentType)
			fgw.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(fgw, "hello")
			err := http.NewResponseController(fgw).Flush()
			if !errors.Is(err, errPipe) {
				t.Fatalf("ResponseController.Flush() = %v, want %v", err, errPipe)
			}
			if rec.flushes == 0 {
				t.Fatal("underlying FlushError was not invoked")
			}
		})
	}
}
