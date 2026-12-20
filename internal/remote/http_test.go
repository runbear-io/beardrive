package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// Every hub endpoint must turn a 403 into ErrForbidden: that sentinel is what
// tells the syncer "you were refused" rather than "the network is down", and a
// miss on any one call would put that path back into a silent forever-retry.
func TestHubForbiddenIsSentinel(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "you have read-only access to this project", http.StatusForbidden)
	}))
	defer ts.Close()

	be, err := Open(context.Background(), ts.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	ctx := context.Background()

	calls := map[string]func() error{
		"List":   func() error { _, err := be.List(ctx, "journal/"); return err },
		"Get":    func() error { _, err := be.Get(ctx, "journal/d.jsonl"); return err },
		"Exists": func() error { _, err := be.Exists(ctx, "journal/d.jsonl"); return err },
		"Put":    func() error { return be.Put(ctx, "blobs/abc", strings.NewReader("hi"), 2) },
	}
	for name, call := range calls {
		err := call()
		if err == nil {
			t.Errorf("%s: no error on 403", name)
			continue
		}
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("%s: %v does not wrap ErrForbidden", name, err)
		}
		if !strings.Contains(err.Error(), "read-only") {
			t.Errorf("%s: the server's message is lost: %v", name, err)
		}
	}
	if rr, ok := be.(ReadReporter); ok {
		if err := rr.ReportReads(ctx, ReadKindAgent, []ReadEvent{{Path: "a.md"}}); !errors.Is(err, ErrForbidden) {
			t.Errorf("ReportReads: %v does not wrap ErrForbidden", err)
		}
	}
}

// A 403 relayed from the object store is an expired presigned URL, not an
// authorization answer. Mapping it would park a healthy device in permanent
// read-only over a transient signing problem.
func TestPresignedForbiddenIsNotAuthz(t *testing.T) {
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", http.StatusForbidden)
	}))
	defer storage.Close()

	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/store/sign") {
			http.Error(w, "unexpected", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"mode":"direct","exists":false,"url":"` + storage.URL + `/blob","method":"PUT"}`))
	}))
	defer hub.Close()

	be, err := Open(context.Background(), hub.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	err = be.Put(context.Background(), "blobs/abc", bytes.NewReader([]byte("hi")), 2)
	if err == nil {
		t.Fatal("direct upload to a 403 target should fail")
	}
	if errors.Is(err, ErrForbidden) {
		t.Fatalf("a presigned-target 403 must not be ErrForbidden: %v", err)
	}
}

func TestHTTPBackend_SharesTransportAndIsolatesProjectHeadersAndStreams(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	// Project URLs require at least four characters, so use accepted IDs.
	tokens := map[string]string{"p-0001": "token-one", "p-0002": "token-two"}
	sendEvent := make(chan struct{}, 1)
	streamClosed := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		project, endpoint, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/p/"), "/")
		token, known := tokens[project]
		if !ok || !known {
			t.Errorf("unexpected project path: %s", r.URL.Path)
			http.Error(w, "unknown project", http.StatusNotFound)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer "+token {
			t.Errorf("%s authorization = %q, want its own token", project, got)
			http.Error(w, "wrong token", http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get("X-Bdrive-Device"); got != "device-"+project {
			t.Errorf("%s device = %q, want its own device", project, got)
		}
		if got := r.Header.Get("X-Bdrive-Device-Name"); got != "name-"+project {
			t.Errorf("%s device name = %q, want its own name", project, got)
		}
		if got := r.Header.Get(PermsCapability); got != "1" {
			t.Errorf("%s permissions capability = %q, want 1", project, got)
		}
		switch endpoint {
		case "events":
			if project != "p-0001" || r.Header.Get("Accept") != "text/event-stream" {
				t.Errorf("unexpected event request: %s", r.URL.Path)
			}
			defer close(streamClosed)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Write([]byte(": ready\n\n"))
			w.(http.Flusher).Flush()
			select {
			case <-sendEvent:
				w.Write([]byte("data: changed\n\n"))
				w.(http.Flusher).Flush()
			case <-r.Context().Done():
				return
			}
			<-r.Context().Done()
		case "store/object":
			if got := r.URL.Query().Get("key"); got != "blobs/"+project {
				t.Errorf("%s object key = %q, want its own key", project, got)
			}
			w.Write([]byte(project))
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Setenv("BDRIVE_TOKEN", tokens["p-0001"])
	first, err := newHTTPBackend(ts.URL + "/p/p-0001")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	t.Setenv("BDRIVE_TOKEN", tokens["p-0002"])
	second, err := newHTTPBackend(ts.URL + "/p/p-0002")
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	for _, b := range []*httpBackend{first, second} {
		b.device.ID = "device-" + b.project
		b.device.Name = "name-" + b.project
		if b.hc.Transport != sharedHTTPTransport {
			t.Fatal("backend does not use the shared transport")
		}
		if b.hc.Timeout != 5*time.Minute {
			t.Fatalf("store timeout = %s, want 5m", b.hc.Timeout)
		}
	}
	if sharedHTTPTransport == http.DefaultTransport {
		t.Fatal("shared transport must be a clone, not the default transport")
	}
	if sharedHTTPTransport.MaxIdleConns != 100 || sharedHTTPTransport.MaxIdleConnsPerHost != 20 ||
		sharedHTTPTransport.IdleConnTimeout != 90*time.Second || !sharedHTTPTransport.ForceAttemptHTTP2 {
		t.Fatal("shared transport does not have the global daemon pooling settings")
	}

	readProject := func(b *httpBackend) httptrace.GotConnInfo {
		t.Helper()
		var conn httptrace.GotConnInfo
		requestCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { conn = info },
		})
		body, err := b.Get(requestCtx, "blobs/"+b.project)
		if err != nil {
			t.Fatal(err)
		}
		data, readErr := io.ReadAll(body)
		closeErr := body.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("read %s: read=%v, close=%v", b.project, readErr, closeErr)
		}
		if string(data) != b.project {
			t.Fatalf("%s received another project's content: %q", b.project, data)
		}
		return conn
	}
	firstConn := readProject(first)
	secondConn := readProject(second)
	if !secondConn.Reused || secondConn.Conn != firstConn.Conn {
		t.Fatal("projects did not reuse the same pooled connection")
	}
	var streamConn httptrace.GotConnInfo
	streamCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { streamConn = info },
	})
	events, err := first.Watch(streamCtx)
	if err != nil {
		t.Fatal(err)
	}
	if !streamConn.Reused || streamConn.Conn != secondConn.Conn {
		t.Fatal("Watch did not use the shared connection pool")
	}

	// The HTTP/1 stream holds its connection open; another project must still
	// complete store requests, even without HTTP/2 multiplexing.
	concurrentConn := readProject(second)
	select {
	case <-streamClosed:
		t.Fatal("Watch closed before the concurrent store request completed")
	default:
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	afterClose := readProject(second)
	if !afterClose.Reused || afterClose.Conn != concurrentConn.Conn {
		t.Fatal("closing one project discarded a sibling's idle connection")
	}
	sendEvent <- struct{}{}
	select {
	case _, ok := <-events:
		if !ok {
			t.Fatal("closing the backend interrupted its caller-owned Watch")
		}
	case <-ctx.Done():
		t.Fatal("Watch did not deliver an event after concurrent store requests")
	}
	cancel()
	select {
	case _, ok := <-events:
		if ok {
			t.Fatal("Watch emitted an unexpected extra event")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not close after cancellation")
	}
}

// An announcement reaches OnAnnounce before its wakeup is queued, and a
// keepalive never does: the daemon withdraws its vouch there, so nothing that
// acts on the wakeup can run while the vouch still stands.
func TestHTTPBackend_OnAnnounceRunsBeforeTheWakeup(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "token")
	send := make(chan string, 2)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		for frame := range send {
			w.Write([]byte(frame))
			w.(http.Flusher).Flush()
		}
	}))
	defer ts.Close()
	defer close(send)
	b, err := newHTTPBackend(ts.URL + "/p/p-0001")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var heard atomic.Int32
	b.OnAnnounce(func() { heard.Add(1) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := b.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	send <- ": keepalive\n\n"
	send <- "data: changed\n\n"
	select {
	case <-events:
	case <-ctx.Done():
		t.Fatal("no wakeup for the announcement")
	}
	if n := heard.Load(); n != 1 {
		t.Fatalf("OnAnnounce ran %d times by the wakeup, want once for the one announcement", n)
	}
}

// The stream ending reaches OnAnnounce before its channel closes: whatever it
// would have announced next is lost, and a vouch resting on it must go first.
func TestHTTPBackend_OnAnnounceRunsWhenTheStreamEnds(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "token")
	end := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(": keepalive\n\n"))
		w.(http.Flusher).Flush()
		<-end
	}))
	defer ts.Close()
	b, err := newHTTPBackend(ts.URL + "/p/p-0001")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var heard atomic.Int32
	b.OnAnnounce(func() { heard.Add(1) })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	events, err := b.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	close(end)
	for range events {
	}
	if n := heard.Load(); n != 1 {
		t.Fatalf("OnAnnounce ran %d times by the time the stream closed, want once for its end", n)
	}
}

func TestHTTPBackend_VerifiedBlobsSkipRepeatedSignAndExists(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "token")
	var signCalls, existsCalls atomic.Int32
	shaOK := strings.Repeat("a", 64)
	shaBlocked := strings.Repeat("b", 64)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/store/sign"):
			signCalls.Add(1)
			var req struct {
				Key string `json:"key"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Key == "blobs/"+shaBlocked {
				http.Error(w, "quota exceeded", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"mode":"direct","exists":true}`))
		case strings.HasSuffix(r.URL.Path, "/store/exists"):
			existsCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"exists":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	b, err := newHTTPBackend(ts.URL + "/p/p-0001")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()

	// Cycle 1: shaOK is confirmed via sign + exists (1 call each), shaBlocked fails with 403.
	if err := b.Put(ctx, "blobs/"+shaOK, strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("first Put(shaOK): %v", err)
	}
	if err := b.Put(ctx, "blobs/"+shaBlocked, strings.NewReader("world"), 5); err == nil {
		t.Fatal("expected Put(shaBlocked) to fail with 403")
	}
	if gotS, gotE := signCalls.Load(), existsCalls.Load(); gotS != 2 || gotE != 1 {
		t.Fatalf("cycle 1 sign=%d exists=%d, want sign=2 exists=1", gotS, gotE)
	}

	// Cycle 2 retry: shaOK is already verified on this backend instance, so neither sign nor exists is called again.
	if !b.IsVerified("blobs/" + shaOK) {
		t.Fatal("expected blobs/shaOK to be marked verified after cycle 1")
	}
	if b.IsVerified("blobs/" + shaBlocked) {
		t.Fatal("did not expect failed blobs/shaBlocked to be marked verified")
	}
	if err := b.Put(ctx, "blobs/"+shaOK, strings.NewReader("hello"), 5); err != nil {
		t.Fatalf("second Put(shaOK): %v", err)
	}
	if ok, err := b.Exists(ctx, "blobs/"+shaOK); err != nil || !ok {
		t.Fatalf("Exists(shaOK) = %v, %v", ok, err)
	}
	if gotS, gotE := signCalls.Load(), existsCalls.Load(); gotS != 2 || gotE != 1 {
		t.Fatalf("retry cycle made extra network calls for verified blob: sign=%d exists=%d, want 2 and 1", gotS, gotE)
	}
}

func TestSetClientVersionHeaders(t *testing.T) {
	prev := clientVersion()
	SetClientVersion("0.20.0")
	t.Cleanup(func() { SetClientVersion(prev) })

	var gotVer, gotUA string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotVer = r.Header.Get(ClientVersionHeader)
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"exists":true}`))
	}))
	defer ts.Close()

	b, err := newHTTPBackend(ts.URL + "/p/p-ver")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if _, err := b.Exists(context.Background(), "blobs/"+strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if gotVer != "0.20.0" || gotUA != "beardrive/0.20.0" {
		t.Fatalf("got %s=%q User-Agent=%q, want 0.20.0 and beardrive/0.20.0", ClientVersionHeader, gotVer, gotUA)
	}
}

func TestHTTPBackendScopeCacheAndInvalidations(t *testing.T) {
	var scopeCalls atomic.Int32
	var scopeTag atomic.Value
	scopeTag.Store("tag-1")
	frameCh := make(chan string, 8)
	var denyNextPull atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/p-scope/events":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(": keepalive\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			for {
				select {
				case <-r.Context().Done():
					return
				case frame, ok := <-frameCh:
					if !ok {
						return
					}
					_, _ = w.Write([]byte("data: " + frame + "\n\n"))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
			}
		case "/api/p/p-scope/scope":
			scopeCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"readonly": []string{},
				"deny":     []string{},
				"scope":    scopeTag.Load().(string),
			})
		case "/api/p/p-scope/sync/pull":
			if denyNextPull.Swap(false) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ops":       []any{},
				"scope_tag": "tag-2",
			})
		}
	}))
	defer ts.Close()

	b, err := newHTTPBackend(ts.URL + "/p/p-scope")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// Without an active stream, Scope always hits the hub.
	ctx := context.Background()
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if scopeCalls.Load() != 2 {
		t.Fatalf("scopeCalls without stream = %d, want 2", scopeCalls.Load())
	}

	// Open Watch stream -> first Scope populates cache, second hits cache.
	watchCtx, cancelWatch := context.WithCancel(ctx)
	defer cancelWatch()
	ch, err := b.Watch(watchCtx)
	if err != nil {
		t.Fatal(err)
	}
	// Send a change frame so StreamFrame is definitely populated.
	frameCh <- `{"type":"change","paths":["a.md"]}`
	<-ch

	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if scopeCalls.Load() != 3 {
		t.Fatalf("scopeCalls under live stream = %d, want 3", scopeCalls.Load())
	}

	// Another "presence" or "comments" frame keeps the cache valid and does not wake Watch.
	frameCh <- `{"type":"presence","people":[]}`
	frameCh <- `{"type":"comments","comment_rev":2}`
	frameCh <- `{"type":"change","paths":["b.md"]}`
	<-ch
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if scopeCalls.Load() != 3 {
		t.Fatalf("scopeCalls after presence/comments/change = %d, want 3", scopeCalls.Load())
	}

	// "scope" frame invalidates cache.
	frameCh <- `{"type":"scope"}`
	<-ch
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if scopeCalls.Load() != 4 {
		t.Fatalf("scopeCalls after scope frame = %d, want 4", scopeCalls.Load())
	}

	// PullOps with mismatched scope_tag invalidates cache.
	if _, err := b.PullOps(ctx, 0, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if scopeCalls.Load() != 5 {
		t.Fatalf("scopeCalls after PullOps drift = %d, want 5", scopeCalls.Load())
	}

	// 403 response invalidates cache.
	denyNextPull.Store(true)
	_, _ = b.PullOps(ctx, 0, 10)
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if scopeCalls.Load() != 6 {
		t.Fatalf("scopeCalls after 403 = %d, want 6", scopeCalls.Load())
	}

	// Stream close invalidates cache.
	close(frameCh)
	<-ch
	if _, err := b.Scope(ctx); err != nil {
		t.Fatal(err)
	}
	if scopeCalls.Load() != 7 {
		t.Fatalf("scopeCalls after stream close = %d, want 7", scopeCalls.Load())
	}
}

func TestHubConflictIsSentinelWithRetryAfter(t *testing.T) {
	var retryHdr atomic.Value
	retryHdr.Store("42")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, _ := retryHdr.Load().(string); h != "" {
			w.Header().Set("Retry-After", h)
		}
		http.Error(w, "a journal is append-only; this push drops ops the hub already holds", http.StatusConflict)
	}))
	defer ts.Close()

	be, err := Open(context.Background(), ts.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	osync := be.(OpSyncer)
	ctx := context.Background()

	_, err = osync.PushOps(ctx, "dev-1", nil)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("PushOps 409 error = %v, want ErrConflict", err)
	}
	if ra, ok := ConflictRetryAfter(err); !ok || ra != 42*time.Second {
		t.Fatalf("ConflictRetryAfter = (%v, %v), want (42s, true)", ra, ok)
	}

	// Missing or invalid Retry-After defaults to 60s.
	retryHdr.Store("not-a-number")
	err = be.Put(ctx, "journal/dev-1.jsonl", strings.NewReader("{}\n"), 3)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("Put 409 error = %v, want ErrConflict", err)
	}
	if ra, ok := ConflictRetryAfter(err); !ok || ra != 60*time.Second {
		t.Fatalf("default ConflictRetryAfter = (%v, %v), want (60s, true)", ra, ok)
	}

	// Legacy /append 409 keeps returning ErrJournalPrefixMismatch so PUT fallback still works.
	ap := be.(JournalAppender)
	err = ap.AppendJournal(ctx, JournalAppendRequest{Device: "dev-1", PrevSize: 10, PrevSHA256: "abc", Data: []byte("{}\n")})
	if !errors.Is(err, ErrJournalPrefixMismatch) || errors.Is(err, ErrConflict) {
		t.Fatalf("AppendJournal 409 = %v, want ErrJournalPrefixMismatch (not ErrConflict)", err)
	}
}

func TestHTTPBackendWatchIgnoresPresenceAndCommentsFrames(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	t.Setenv("BDRIVE_TOKEN", "token")
	send := make(chan string, 4)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		for frame := range send {
			_, _ = w.Write([]byte(frame))
			w.(http.Flusher).Flush()
		}
	}))
	defer ts.Close()
	defer close(send)

	b, err := newHTTPBackend(ts.URL + "/p/p-0001")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	var announced atomic.Int32
	b.OnAnnounce(func() { announced.Add(1) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	events, err := b.Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}

	send <- "data: {\"type\":\"presence\",\"people\":[]}\n\n"
	send <- "data: {\"type\":\"comments\",\"comment_rev\":1}\n\n"
	select {
	case <-events:
		t.Fatal("Watch emitted wakeup for presence/comments frame")
	case <-time.After(150 * time.Millisecond):
	}
	if got := announced.Load(); got != 0 {
		t.Fatalf("OnAnnounce called %d times for presence/comments, want 0", got)
	}
	if b.StreamFrame().IsZero() {
		t.Fatal("StreamFrame should record liveness on presence/comments frames")
	}

	send <- "data: {\"type\":\"change\",\"paths\":[\"a.md\"]}\n\n"
	select {
	case <-events:
	case <-ctx.Done():
		t.Fatal("Watch did not wake on change frame")
	}
	if got := announced.Load(); got != 1 {
		t.Fatalf("OnAnnounce = %d after change, want 1", got)
	}
}

func TestHubRateLimitIsSentinelWithRetryAfter(t *testing.T) {
	var retryHdr atomic.Value
	retryHdr.Store("25")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, _ := retryHdr.Load().(string); h != "" {
			w.Header().Set("Retry-After", h)
		}
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer ts.Close()

	be, err := Open(context.Background(), ts.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	osync := be.(OpSyncer)
	ctx := context.Background()

	_, err = osync.PullOps(ctx, 0, 10)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("PullOps 429 error = %v, want ErrRateLimited", err)
	}
	if ra, ok := RateLimitRetryAfter(err); !ok || ra != 25*time.Second {
		t.Fatalf("RateLimitRetryAfter = (%v, %v), want (25s, true)", ra, ok)
	}

	// Missing or invalid Retry-After defaults to 60s.
	retryHdr.Store("bad-header")
	_, err = osync.PushOps(ctx, "dev-1", nil)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("PushOps 429 error = %v, want ErrRateLimited", err)
	}
	if ra, ok := RateLimitRetryAfter(err); !ok || ra != 60*time.Second {
		t.Fatalf("default RateLimitRetryAfter = (%v, %v), want (60s, true)", ra, ok)
	}
}

func TestHTTPBackend_PullSnapshotAndV020Fallback(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	var mode atomic.Value
	mode.Store("ok")
	var lastAfter, lastLimit atomic.Value

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/p/p-0123abcd/scope":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"scope":"tag-old","readonly":[],"deny":[]}`))
		case "/api/p/p-0123abcd/sync/snapshot":
			lastAfter.Store(r.URL.Query().Get("after_path"))
			lastLimit.Store(r.URL.Query().Get("limit"))
			switch mode.Load().(string) {
			case "v020-404":
				w.Header().Set("X-Bdrive-Sync", "2")
				http.NotFound(w, r)
			case "v020-501":
				w.Header().Set("X-Bdrive-Sync", "2")
				http.Error(w, "not implemented", http.StatusNotImplemented)
			case "v021-404":
				w.Header().Set("X-Bdrive-Sync", "2")
				w.Header().Set("X-Bdrive-Snapshot", "1")
				http.Error(w, "no such project", http.StatusNotFound)
			case "v021-501":
				w.Header().Set("X-Bdrive-Snapshot", "1")
				http.Error(w, "op store unavailable", http.StatusNotImplemented)
			case "403":
				w.Header().Set("X-Bdrive-Snapshot", "1")
				http.Error(w, "forbidden", http.StatusForbidden)
			case "429":
				w.Header().Set("X-Bdrive-Snapshot", "1")
				w.Header().Set("Retry-After", "15")
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			default:
				w.Header().Set("X-Bdrive-Sync", "2")
				w.Header().Set("X-Bdrive-Snapshot", "1")
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(SyncSnapshotPage{
					Ops: []journal.Op{
						{Seq: 3, Lamport: 9, Kind: journal.KindPut, Path: "a.md", Blob: "abc", Size: 5, Device: "dev-1"},
					},
					NextPath:   "tok-page-2",
					HasMore:    true,
					Seq:        12,
					MaxLamport: 20,
					ScopeTag:   "tag-new",
					OwnMaxSeq:  4,
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	be, err := Open(context.Background(), ts.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	ss := be.(SnapshotSyncer)
	ctx := context.Background()

	// Happy path decodes full payload and preserves query params.
	page, err := ss.PullSnapshot(ctx, "tok-page-1", 250)
	if err != nil {
		t.Fatalf("PullSnapshot ok: %v", err)
	}
	if lastAfter.Load() != "tok-page-1" || lastLimit.Load() != "250" {
		t.Fatalf("query params = (%v, %v), want (tok-page-1, 250)", lastAfter.Load(), lastLimit.Load())
	}
	if len(page.Ops) != 1 || page.Ops[0].Path != "a.md" || page.NextPath != "tok-page-2" ||
		!page.HasMore || page.Seq != 12 || page.MaxLamport != 20 || page.ScopeTag != "tag-new" || page.OwnMaxSeq != 4 {
		t.Fatalf("unexpected page: %+v", page)
	}

	// v0.20 hub 404 (without X-Bdrive-Snapshot) and any 501 (with or without X-Bdrive-Snapshot) -> ErrSnapshotUnsupported.
	for _, m := range []string{"v020-404", "v020-501", "v021-501"} {
		mode.Store(m)
		if _, err := ss.PullSnapshot(ctx, "", 10); !errors.Is(err, ErrSnapshotUnsupported) {
			t.Fatalf("%s: err = %v, want ErrSnapshotUnsupported", m, err)
		}
	}

	// v0.21 404 WITH X-Bdrive-Snapshot: 1 (e.g. missing project) must NOT map to ErrSnapshotUnsupported.
	mode.Store("v021-404")
	_, err = ss.PullSnapshot(ctx, "", 10)
	if err == nil || errors.Is(err, ErrSnapshotUnsupported) {
		t.Fatalf("v021-404: err = %v, must not be ErrSnapshotUnsupported", err)
	}

	mode.Store("403")
	if _, err := ss.PullSnapshot(ctx, "", 10); !errors.Is(err, ErrForbidden) {
		t.Fatalf("403 err = %v, want ErrForbidden", err)
	}

	mode.Store("429")
	_, err = ss.PullSnapshot(ctx, "", 10)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("429 err = %v, want ErrRateLimited", err)
	}
	if ra, ok := RateLimitRetryAfter(err); !ok || ra != 15*time.Second {
		t.Fatalf("429 retry-after = (%v, %v), want (15s, true)", ra, ok)
	}
}

func TestHTTPBackend_GetHistory(t *testing.T) {
	t.Setenv("BDRIVE_HOME", t.TempDir())
	var gotQuery atomic.Value
	var status atomic.Int32
	status.Store(http.StatusOK)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/p/p-0123abcd/history" {
			http.NotFound(w, r)
			return
		}
		gotQuery.Store(r.URL.RawQuery)
		if code := int(status.Load()); code != http.StatusOK {
			http.Error(w, "denied", code)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bdrive-History-Order", "causal")
		w.Header().Set("X-Bdrive-History-Display", "mtime")
		_, _ = w.Write([]byte(`{
			"entries": [
				{
					"time": "2026-12-17T10:00:00Z",
					"op_time": "2026-12-17T10:00:00.123456789Z",
					"mtime": "2026-12-17T09:59:59.5Z",
					"kind": "add",
					"path": "docs/a.md",
					"size": 10,
					"blob": "sha-add",
					"user": "alice@x.io",
					"user_name": "Alice",
					"author": "alice",
					"device": {"id": "dev-a", "name": "Mac", "os": "darwin"},
					"note": "init",
					"session": "sess-1",
					"seq": 1,
					"lamport": 42
				},
				{
					"time": "2026-12-17T10:01:00Z",
					"kind": "edit",
					"path": "docs/a.md",
					"size": 12,
					"blob": "sha-edit",
					"prev": "sha-add",
					"device": {"id": "dev-b", "name": "Linux", "os": "linux"},
					"seq": 2
				},
				{
					"time": "2026-12-17T10:02:00Z",
					"kind": "delete",
					"path": "docs/b.md",
					"prev": "sha-old",
					"device": {"id": "dev-b"},
					"seq": 3
				}
			],
			"current_blob": "sha-edit",
			"next_cursor": "cur-2"
		}`))
	}))
	defer ts.Close()

	be, err := Open(context.Background(), ts.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()
	hc := be.(HistoryClient)
	ctx := context.Background()

	// path XOR prefix enforced client-side.
	if _, err := hc.GetHistory(ctx, HistoryRequest{Path: "a.md", Prefix: "docs/"}); err == nil {
		t.Fatal("expected error when both Path and Prefix are set")
	}

	page, err := hc.GetHistory(ctx, HistoryRequest{Path: "docs/a.md", Limit: 50, Cursor: "cur-1"})
	if err != nil {
		t.Fatalf("GetHistory path: %v", err)
	}
	q, _ := gotQuery.Load().(string)
	if !strings.Contains(q, "path=docs%2Fa.md") || strings.Contains(q, "prefix=") ||
		!strings.Contains(q, "n=50") || !strings.Contains(q, "cursor=cur-1") {
		t.Fatalf("unexpected query for path request: %q", q)
	}
	if page.NextCursor != "cur-2" || page.CurrentBlob != "sha-edit" || len(page.Ops) != 3 {
		t.Fatalf("unexpected page metadata: %+v", page)
	}
	if page.Ops[0].Kind != journal.KindPut || page.Ops[0].Device != "dev-a" || page.Ops[0].DeviceName != "Mac" ||
		page.Ops[0].User != "alice@x.io" || page.Ops[0].Session != "sess-1" || page.Ops[0].Seq != 1 || page.Ops[0].Lamport != 42 ||
		page.Ops[0].Time.Nanosecond() != 123456789 || page.Ops[0].Mtime.Nanosecond() != 500000000 || !page.HasCausalOrder || !page.HasDisplayOrder {
		t.Fatalf("add op mismatch: %+v HasCausalOrder=%v HasDisplayOrder=%v", page.Ops[0], page.HasCausalOrder, page.HasDisplayOrder)
	}
	if page.Ops[1].Kind != journal.KindPut || page.Ops[1].Base != "sha-add" || page.Ops[1].Blob != "sha-edit" {
		t.Fatalf("edit op mismatch: %+v", page.Ops[1])
	}
	if page.Ops[2].Kind != journal.KindDelete || page.Ops[2].Base != "sha-old" {
		t.Fatalf("delete op mismatch: %+v", page.Ops[2])
	}

	// Prefix query sets prefix= and omits path=.
	if _, err := hc.GetHistory(ctx, HistoryRequest{Prefix: "docs/", Limit: 25}); err != nil {
		t.Fatalf("GetHistory prefix: %v", err)
	}
	pq, _ := gotQuery.Load().(string)
	if !strings.Contains(pq, "prefix=docs%2F") || strings.Contains(pq, "path=") || !strings.Contains(pq, "n=25") {
		t.Fatalf("unexpected query for prefix request: %q", pq)
	}

	status.Store(http.StatusForbidden)
	if _, err := hc.GetHistory(ctx, HistoryRequest{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("403 err = %v, want ErrForbidden", err)
	}

	// Legacy v0.20 hub omitting lamport, op_time, and X-Bdrive-History-Order -> HasCausalOrder == false.
	legacyHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"entries":[{"time":"2026-12-17T10:00:00Z","kind":"add","path":"a.md","blob":"sha-1","device":{"id":"d1"},"seq":1}]}`)
	}))
	defer legacyHub.Close()
	lbe, err := Open(ctx, legacyHub.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer lbe.Close()
	lpage, err := lbe.(HistoryClient).GetHistory(ctx, HistoryRequest{Path: "a.md"})
	if err != nil {
		t.Fatalf("legacy GetHistory: %v", err)
	}
	if lpage.HasCausalOrder {
		t.Fatalf("expected HasCausalOrder=false for legacy v0.20 hub response, got true")
	}

	// Causal-header-only hub (without X-Bdrive-History-Display: mtime and without entry mtime)
	// sets HasCausalOrder=true while HasDisplayOrder=false so log -n falls back to local store.
	causalOnlyHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bdrive-History-Order", "causal")
		_, _ = io.WriteString(w, `{"entries":[{"time":"2026-12-17T10:00:00Z","op_time":"2026-12-17T10:00:00.25Z","kind":"add","path":"a.md","blob":"sha-1","device":{"id":"d1"},"seq":1,"lamport":7}]}`)
	}))
	defer causalOnlyHub.Close()
	cobe, err := Open(ctx, causalOnlyHub.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer cobe.Close()
	copage, err := cobe.(HistoryClient).GetHistory(ctx, HistoryRequest{Path: "a.md"})
	if err != nil {
		t.Fatalf("causal-only GetHistory: %v", err)
	}
	if !copage.HasCausalOrder || copage.HasDisplayOrder {
		t.Fatalf("causal-only hub: HasCausalOrder=%v (want true), HasDisplayOrder=%v (want false)",
			copage.HasCausalOrder, copage.HasDisplayOrder)
	}

	// Partial response without X-Bdrive-History-Order where lamport is present but op_time is missing -> HasCausalOrder == false.
	partialHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"entries":[{"time":"2026-12-17T10:00:00Z","kind":"add","path":"a.md","blob":"sha-1","device":{"id":"d1"},"seq":1,"lamport":7}]}`)
	}))
	defer partialHub.Close()
	pbe, err := Open(ctx, partialHub.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer pbe.Close()
	ppage, err := pbe.(HistoryClient).GetHistory(ctx, HistoryRequest{Path: "a.md"})
	if err != nil {
		t.Fatalf("partial GetHistory: %v", err)
	}
	if ppage.HasCausalOrder {
		t.Fatalf("expected HasCausalOrder=false when op_time and header are missing even with lamport>0")
	}

	// Without explicit header, complete (op_time + lamport) on every entry sets HasCausalOrder=true,
	// while omitting mtime leaves HasDisplayOrder=false so log -n falls back to local Mtime order.
	completeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"entries":[{"time":"2026-12-17T10:00:00Z","op_time":"2026-12-17T10:00:00.25Z","kind":"add","path":"a.md","blob":"sha-1","device":{"id":"d1"},"seq":1,"lamport":7}]}`)
	}))
	defer completeHub.Close()
	cbe, err := Open(ctx, completeHub.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer cbe.Close()
	cpage, err := cbe.(HistoryClient).GetHistory(ctx, HistoryRequest{Path: "a.md"})
	if err != nil {
		t.Fatalf("complete GetHistory: %v", err)
	}
	if !cpage.HasCausalOrder || cpage.HasDisplayOrder || cpage.Ops[0].Time.Nanosecond() != 250000000 {
		t.Fatalf("expected HasCausalOrder=true HasDisplayOrder=false without mtime/header, got %+v", cpage)
	}

	// Non-UTF-8 paths recover via path_raw only when lossy(path_raw) matches path; forged path_raw is ignored.
	rawPath := "caf\xe9\xff.md"
	rawB64 := journal.EncodePathRaw(rawPath)
	rawHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Bdrive-History-Order", "causal")
		w.Header().Set("X-Bdrive-History-Display", "mtime")
		_, _ = fmt.Fprintf(w, `{"entries":[{"time":"2026-12-17T10:00:00Z","op_time":"2026-12-17T10:00:00Z","kind":"add","path":"caf\ufffd\ufffd.md","path_raw":%q,"blob":"sha-raw","device":{"id":"d1"},"seq":1,"lamport":1},{"time":"2026-12-17T10:01:00Z","op_time":"2026-12-17T10:01:00Z","kind":"add","path":"safe.md","path_raw":"ZXZpbC5tZA==","blob":"sha-forged","device":{"id":"d1"},"seq":2,"lamport":2}]}`, rawB64)
	}))
	defer rawHub.Close()
	rbe, err := Open(ctx, rawHub.URL+"/p/p-0123abcd")
	if err != nil {
		t.Fatal(err)
	}
	defer rbe.Close()
	rpage, err := rbe.(HistoryClient).GetHistory(ctx, HistoryRequest{})
	if err != nil {
		t.Fatalf("raw GetHistory: %v", err)
	}
	if len(rpage.Ops) != 2 || rpage.Ops[0].Path != rawPath || rpage.Ops[1].Path != "safe.md" {
		t.Fatalf("path_raw resolution mismatch: got [%q, %q], want [%q, %q]",
			rpage.Ops[0].Path, rpage.Ops[1].Path, rawPath, "safe.md")
	}
}

func TestHTTPBackend_PullSnapshotCursorInvalid(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Bdrive-Snapshot", "1")
		http.Error(w, "invalid after_path", http.StatusBadRequest)
	}))
	defer ts.Close()

	be, err := Open(context.Background(), ts.URL+"/p/p-snap400")
	if err != nil {
		t.Fatal(err)
	}
	defer be.Close()

	ss := be.(SnapshotSyncer)
	if _, err := ss.PullSnapshot(context.Background(), "sealed-cursor-1", 100); !errors.Is(err, ErrSnapshotCursorInvalid) {
		t.Fatalf("PullSnapshot(afterPath!=empty) err = %v, want ErrSnapshotCursorInvalid", err)
	}
	if _, err := ss.PullSnapshot(context.Background(), "", 100); err == nil || errors.Is(err, ErrSnapshotCursorInvalid) {
		t.Fatalf("PullSnapshot(afterPath==empty) err = %v, want non-cursor error", err)
	}
}
