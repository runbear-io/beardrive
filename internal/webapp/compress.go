package webapp

import (
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"sync"
)

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return w
	},
}

// Response compression for everything the viewer serves.
//
// The hub shipped every JSON response and every static asset raw. On a real
// project that is a 1.65 MB file tree that gzips to 148 KB, a 1.34 MB script
// bundle that gzips to 431 KB, and a browser that asked for
// `Accept-Encoding: gzip, br` on every one of them. See
// docs/network-efficiency-prd.md for the measurements.
//
// This is deliberately NOT the /store/* sync wire, which negotiates its own
// encoding end to end (store.go, remote/compress.go) and is passed through
// untouched here — a response that already carries Content-Encoding is never
// compressed twice.
//
// The dangerous case is streaming. A ResponseWriter wrapper that implements
// neither Flush nor Unwrap leaves SSE unflushable, which is how live updates
// and co-editing once died behind an analytics middleware (see
// refuseUnstreamable in events.go, which exists because of it). gzipWriter
// implements both, and text/event-stream is excluded from compression
// outright: the frames are small and the stream is long-lived, so buffering
// them to save bytes trades the whole point of the stream for nothing.

// gzipResponses compresses responses whose content type benefits, for clients
// that asked. The decision is made at WriteHeader, because Content-Type is
// what decides it and the handler sets that.
func gzipResponses(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The sync wire is left alone WHOLESALE, not just when it has already
		// encoded a body. /store/* answers are read by syncer.pull, which
		// skips a journal that did not grow and then resumes at a BYTE
		// OFFSET — a length that means something other than "bytes on this
		// socket" is how that loop re-downloads forever or resumes
		// mid-stream. store.go negotiates its own encoding end to end and is
		// the only thing that gets to decide there.
		/* An upgrade is not a response to compress, it is a connection to
		   hand over.

		   A websocket handshake ends with the handler HIJACKING the socket,
		   and a wrapper that does not implement http.Hijacker makes that
		   impossible — the upgrade fails and the client sees a 500 it cannot
		   explain. Browsers send Accept-Encoding on the handshake like any
		   other request, so without this the co-editing document is
		   unreachable from a browser and reachable from Go's own dialer,
		   which sends no such header. That is exactly how it presented.

		   Skipped rather than made hijackable: there is nothing to gzip here,
		   and a Hijack method on a compressing writer is a trapdoor that
		   returns a socket somebody may already have written a gzip header
		   to. */
		if isUpgrade(r) ||
			strings.Contains(r.URL.Path, "/store/") ||
			strings.HasSuffix(r.URL.Path, "/events") ||
			!acceptsGzip(r.Header.Get("Accept-Encoding")) {
			h.ServeHTTP(w, r)
			return
		}
		gw := &gzipWriter{ResponseWriter: w}
		defer gw.close()
		// Flush is advertised only when the writer underneath can actually
		// flush. A wrapper that always implements it ANSWERS FOR a writer
		// that cannot: refuseUnstreamable stops its walk at the first
		// Flusher, so a permanently unflushable chain would read as
		// streamable and the handler would stream into a void. Two types is
		// the only way to say "sometimes" about a Go interface.
		if _, ok := w.(http.Flusher); ok {
			h.ServeHTTP(&flushingGzipWriter{gw}, r)
			gw.completed = true
			return
		}
		h.ServeHTTP(gw, r)
		gw.completed = true
	})
}

// isUpgrade reports whether this request asks to stop being HTTP. Both
// headers are checked because Connection is a comma-separated list in the
// wild ("keep-alive, Upgrade") and some proxies rewrite one but not the other.
func isUpgrade(r *http.Request) bool {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return false
	}
	for _, tok := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
			return true
		}
	}
	return false
}

// acceptsGzip is a token scan, not a substring test: "gzip;q=0" means the
// client has explicitly refused it, and a Contains check reads that as yes.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		token, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(token), "gzip") {
			continue
		}
		for _, p := range strings.Split(params, ";") {
			if k, v, ok := strings.Cut(p, "="); ok &&
				strings.EqualFold(strings.TrimSpace(k), "q") &&
				strings.TrimSpace(v) == "0" {
				return false
			}
		}
		return true
	}
	return false
}

// addVary appends token to a single comma-joined Vary header so callers using
// Header.Get("Vary") observe every Vary key rather than only the first slice entry.
func addVary(h http.Header, token string) {
	var parts []string
	found := false
	for _, raw := range h.Values("Vary") {
		for _, p := range strings.Split(raw, ",") {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if strings.EqualFold(p, token) {
				if !found {
					parts = append(parts, p)
					found = true
				}
				continue
			}
			parts = append(parts, p)
		}
	}
	if !found {
		parts = append(parts, token)
	}
	h.Set("Vary", strings.Join(parts, ", "))
}

type gzipWriter struct {
	http.ResponseWriter
	gz *gzip.Writer
	// decided is set the first time headers are committed — by WriteHeader, or
	// by the implicit 200 the first Write produces. Everything about whether
	// this response is compressed is settled there and never revisited.
	decided   bool
	completed bool
}

func (g *gzipWriter) WriteHeader(code int) {
	g.decide(code)
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipWriter) decide(code int) {
	if g.decided {
		return
	}
	g.decided = true
	h := g.Header()
	// Whether this body is compressed depends on the request's
	// Accept-Encoding, so any cache holding it has to key on that — true
	// whichever way the decision below goes.
	if compressible(h.Get("Content-Type")) {
		addVary(h, "Accept-Encoding")
	}
	switch {
	case h.Get("Content-Encoding") != "":
		return // already encoded by the handler: /store/* blobs
	case !compressible(h.Get("Content-Type")):
		return
	case code == http.StatusNoContent, code == http.StatusNotModified:
		return // no body to compress, and a body here would be a bug
	case code == http.StatusPartialContent, h.Get("Content-Range") != "":
		// A range is a byte offset into the PLAINTEXT. Compressing the slice
		// leaves Content-Range describing bytes that are no longer there.
		// http.FileServerFS serves the embedded assets and answers ranges, so
		// this is reachable, not theoretical.
		return
	}
	h.Set("Content-Encoding", "gzip")
	// The handler measured the plaintext. Whatever it said is now wrong, and
	// a wrong Content-Length is a truncated response, not a slow one.
	//
	// It is kept under another name rather than dropped: the file viewer
	// decides whether a body is too large to render BEFORE reading it
	// (useBlob.ts), and that check is the difference between a "too large"
	// card and pulling a 50 MB file into a tab. Same-origin, so fetch() can
	// read it; every caller treats it as the hint Content-Length already was.
	if cl := h.Get("Content-Length"); cl != "" {
		h.Set("X-Uncompressed-Length", cl)
	}
	h.Del("Content-Length")
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	g.decide(http.StatusOK)
	if g.gz == nil {
		return g.ResponseWriter.Write(b)
	}
	return g.gz.Write(b)
}

// flushingGzipWriter is the wrapper used when the writer underneath is a real
// Flusher — which is every production response, and deliberately not every
// test one.
type flushingGzipWriter struct{ *gzipWriter }

// Flush reaches the socket THROUGH the gzip writer rather than around it:
// flushing the socket alone would leave the frame sitting in the compressor,
// which is a stream that silently stops arriving.
func (g *flushingGzipWriter) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	g.ResponseWriter.(http.Flusher).Flush()
}

// FlushError flushes any buffered gzip frame and delegates to the underlying
// ResponseWriter via http.ResponseController so broken-pipe flush errors are
// never swallowed.
func (g *flushingGzipWriter) FlushError() error {
	if g.gz != nil {
		if err := g.gz.Flush(); err != nil {
			return err
		}
	}
	return http.NewResponseController(g.ResponseWriter).Flush()
}

// Unwrap is what http.ResponseController and refuseUnstreamable walk, so a
// handler can still find the real writer's capabilities through this one.
func (g *gzipWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *gzipWriter) close() {
	if g.gz != nil {
		// Only emit the gzip EOF trailer when the downstream handler returned
		// cleanly; abort panics (ErrAbortHandler) must leave the stream
		// unsealed so clients detect a truncated download instead of partial data.
		if g.completed {
			_ = g.gz.Close()
		}
		g.gz.Reset(io.Discard)
		gzipWriterPool.Put(g.gz)
		g.gz = nil
	}
}

/*
compressible is an allowlist, and the direction matters: an unknown type is

	left alone rather than compressed hopefully.

	Everything this hub serves that is already compressed — images, fonts, PDFs,
	the export tarball, blobs the sync wire encoded — is binary with a type of
	its own, so a denylist would have to be complete to be safe and an allowlist
	only has to be right. Re-compressing a PNG spends CPU to add bytes.

	ponytail: no minimum size, so a 12-byte {"ok":true} gains ~20 bytes of gzip
	framing. Add a buffer-until-threshold if tiny JSON responses ever dominate
	a profile; they do not today, and the buffering is where the bugs live.
*/
func compressible(contentType string) bool {
	ct, _, _ := strings.Cut(contentType, ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	if strings.HasPrefix(ct, "text/") {
		// The one text type that must never be buffered: see the note above.
		return ct != "text/event-stream"
	}
	switch ct {
	case "application/json", "application/javascript", "application/xml",
		"application/wasm", "image/svg+xml":
		return true
	}
	return false
}
