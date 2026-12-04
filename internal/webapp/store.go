package webapp

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

func isLegacyCompatClient(r *http.Request) bool {
	return r.Header.Get(remote.PermsCapability) != ""
}

// The store API (/api/store/*) lets other devices sync through this server
// instead of talking to the object store themselves: the server is the only
// machine that knows where the storage is or holds credentials. It exposes
// the same key space every backend uses (blobs/<sha256>, journal/<dev>.jsonl)
// so the regular sync machinery works unchanged over it.
//
// Reads are always allowed (this is the same data the viewer serves). Writes
// follow the server's upload setting and go direct-to-storage via presigned
// URLs when the backend can sign, exactly like browser uploads.

var (
	blobKeyRe    = regexp.MustCompile(`^blobs/[0-9a-f]{64}$`)
	journalKeyRe = regexp.MustCompile(`^journal/` + deviceIDPattern + `\.jsonl$`)
	// Delta sync (docs/delta-sync-prd.md): a chunk is one content-defined
	// piece of a large file, keyed by its own sha256; a manifest is the chunk
	// list for the whole file with that sha256 — so Op.Blob alone locates it
	// and the journal format never changes. Both are immutable and never
	// deleted, exactly like blobs.
	chunkKeyRe    = regexp.MustCompile(`^chunks/[0-9a-f]{64}$`)
	manifestKeyRe = regexp.MustCompile(`^manifests/[0-9a-f]{64}$`)
)

// fileShaKey reports whether a store key is addressed by the FILE's sha256 —
// blobs/ and manifests/ both are, and both must therefore answer the same
// question about the same content. chunks/ is not: its key is the chunk's own
// hash, which no op ever names.
func fileShaKey(key string) (string, bool) {
	for _, p := range []string{"blobs/", "manifests/"} {
		if sha, ok := strings.CutPrefix(key, p); ok {
			return sha, true
		}
	}
	return "", false
}

func validStoreKey(key string) bool {
	return blobKeyRe.MatchString(key) || journalKeyRe.MatchString(key) ||
		chunkKeyRe.MatchString(key) || manifestKeyRe.MatchString(key)
}

// storeAcceptEncoding is what handleStoreSign tells a client this hub will
// inflate on a relayed PUT. A hub older than this answers without the field,
// and the client sends raw — which is the whole mixed-fleet story for the push
// leg (the pull leg needs no negotiation at all, see remote/compress.go).
var storeAcceptEncoding = []string{"gzip"}

// maxInflatedPut bounds what one compressed PUT may write to the hub's disk.
//
// spool() is unbounded, which is safe exactly as long as a byte on the wire
// costs a byte on disk. Content-Encoding breaks that: a 1 MB body can inflate
// to an arbitrary write, and it lands BEFORE CheckWrite can refuse it, because
// nothing knows the size until the inflate is done. The bound applies only when
// the body declares an encoding, so no honest raw push that works today can
// start failing.
//
// ponytail: 256 MiB, mirroring maxImportBlob on the archive path — a precedent,
// not a measurement. A real workload that hits it wants a server-side knob, not
// a bigger constant.
const maxInflatedPut = 256 << 20

// storeSource returns the volume's RemoteSource; only real beardrive
// remotes have a store to expose.
func storeSource(v *volume, w http.ResponseWriter) *RemoteSource {
	rs, ok := v.source.(*RemoteSource)
	if !ok {
		http.Error(w, "this server does not front a beardrive remote", http.StatusNotFound)
		return nil
	}
	return rs
}

func (s *Server) storeKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := r.URL.Query().Get("key")
	if !validStoreKey(key) {
		http.Error(w, fmt.Sprintf("invalid store key %q", key), http.StatusBadRequest)
		return "", false
	}
	return key, true
}

func (s *Server) ownDevice(w http.ResponseWriter, r *http.Request, dev string) bool {
	// The hub's own journal has one writer, the hub, which appends to it in
	// storage (appendOpsIf) and never through this door. No request writes
	// it, the recovery path below included: every op the hub stamps takes
	// its seq from that journal.
	if s.Device.ID != "" && dev == canonDeviceID(s.Device.ID) {
		http.Error(w, "the hub's own journal is written only by the hub", http.StatusForbidden)
		return false
	}
	// Matching the key against the header binds nothing on its own: the same
	// request supplies both, so moving them together satisfies the check by
	// construction and any member could replace any peer's journal object —
	// their ops gone, every peer replaying the forged ones, History crediting
	// them to the victim. The device has to belong to the ACCOUNT as well.
	//
	// Ownership is DeviceRegistry.OwnerOf: hub-wide, first claim, ownerless
	// rows claiming nothing. Three things this deliberately does not do, each
	// because doing it was a hole:
	//
	//   - it does not consult the row this request would create. Every /store
	//     handler used to register the caller's header before asking who owns
	//     it, so an unclaimed id authorized whoever named it first. The
	//     callers observe AFTER this returns.
	//   - it does not treat "unclaimed" as permission. An id nothing has ever
	//     synced under is not this caller's to write.
	//   - it does not scope the claim to the project's org, so offboarding a
	//     teammate does not release her journal to the org she left.
	//
	// A hub with no registry cannot resolve ownership at all (single-volume,
	// auth-less, or a fixture): there is nobody to impersonate, and projectPerm
	// answers admin for exactly those configurations.
	if s.Devices != nil {
		me := normEmail(s.requestUser(r).Email)
		owner, _ := s.Devices.OwnerOf(dev)
		switch {
		case normEmail(owner) != "" && normEmail(owner) == me:
			// My device, my journal.
		case atLeast(s.projectPerm(r, r.PathValue("project")), PermAdmin):
			// Project admin is the recovery path — the answer to "a squatted id
			// is a permanent lockout". The device's own remedy is in the body.
		default:
			// There is no "first writer claims an unowned id" arm any more.
			// It used to admit `!known && journalNames(dev, ops)` — every op in
			// the body naming the device — which reads a field the WRITER
			// writes, so it cost one request to take any id that had not yet
			// pushed a journal. That included every device of every read-only
			// member, permanently, because a device that syncs with READ can
			// never reach this door to claim its own id in the first place.
			//
			// A device id is now bound to its account when the hub mints that
			// machine's token (DeviceRegistry.Bind), which is a moment the hub
			// authenticates and the machine cannot forge. So an unowned id is
			// simply not anybody's to write, and the remedy is to sign in.
			// A hub that has never bound ANY device is not refusing this
			// caller — it is refusing everyone, and no amount of signing in
			// will change it, because its auth provider is not calling the
			// binder (AuthProvider.UseDeviceBinder). The user-facing text
			// cannot say that: a brand-new hub also holds no bindings, and
			// telling its first user the server is broken would be wrong. The
			// operator is the one who can act, so this goes to the log, once.
			if s.Devices != nil && !s.Devices.AnyOwned() {
				s.unboundOnce.Do(func() {
					log.Printf("beardrive: refused a journal write and NO device is registered on this hub — " +
						"if this hub uses a custom AuthProvider, it must call the binder handed to " +
						"UseDeviceBinder at every point it mints a CLI token, or every push from every " +
						"device will be refused no matter how often anyone signs in")
				})
			}
			// "run `bdrive login`" alone sent one user in a circle for an
			// afternoon: the binding is made by the login request naming its
			// device, which a CLI older than this gate does not do, so signing in
			// again succeeded, changed nothing, and every push kept 403ing with
			// the same sentence. The hub and the CLI deploy separately, so the
			// skew is the expected state right after this ships — the refusal has
			// to name the upgrade, not just the command.
			http.Error(w, "this device is not registered to your account on this hub; "+
				"update bdrive, then run `bdrive login` on this machine (an older CLI signs in "+
				"without registering its device). If the id belongs to someone else, delete "+
				"device.json in your BearDrive home first, or ask a project admin",
				http.StatusForbidden)
			return false
		}
	}
	return true
}

func (s *Server) ownJournal(w http.ResponseWriter, r *http.Request, key string) bool {
	if !strings.HasPrefix(key, "journal/") {
		return true
	}
	dev := deviceID(r)
	if dev == "" {
		http.Error(w, "a journal write must identify its device (X-Bdrive-Device)", http.StatusBadRequest)
		return false
	}
	if key != "journal/"+dev+".jsonl" {
		http.Error(w, "a device may only write its own journal", http.StatusForbidden)
		return false
	}
	return s.ownDevice(w, r, dev)
}

func (s *Server) storeJournalListObjects(ctx context.Context, rs *RemoteSource, r *http.Request) ([]remote.Object, error) {
	project := projectID(r)
	if err := rs.ops.EnsureBackfilled(ctx, project, rs.Backend); err != nil {
		return nil, err
	}
	jobs, err := rs.ops.ListJournals(ctx, project)
	if err != nil {
		return nil, err
	}
	f := s.visibility(r)
	if !f.hides() {
		return jobs, nil
	}
	out := make([]remote.Object, 0, len(jobs))
	for _, o := range jobs {
		dev := strings.TrimSuffix(strings.TrimPrefix(o.Key, "journal/"), ".jsonl")
		sz, err := rs.ops.FilteredJournalSize(ctx, project, dev, f)
		if err != nil {
			return nil, err
		}
		if sz == 0 {
			continue
		}
		o.Size = sz
		out = append(out, o)
	}
	return out, nil
}

func (s *Server) handleStoreList(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	s.refreshDevice(r)
	prefix := r.URL.Query().Get("prefix")
	isJournalPrefix := prefix == "journal" || strings.HasPrefix(prefix, "journal/")
	if rs.ops != nil && isJournalPrefix && !isLegacyCompatClient(r) {
		http.Error(w, errLegacyJournalMsg, http.StatusUpgradeRequired)
		return
	}
	if prefix != "" &&
		!strings.HasPrefix(prefix, "journal/") && !strings.HasPrefix(prefix, "blobs/") &&
		!strings.HasPrefix(prefix, "chunks/") && !strings.HasPrefix(prefix, "manifests/") {
		http.Error(w, fmt.Sprintf("invalid prefix %q", prefix), http.StatusBadRequest)
		return
	}
	// A sync cycle starts here, which makes it the hub's regular opportunity to
	// confirm what its presigned grants actually delivered.
	s.reconcileGrants(r.Context(), r.PathValue("project"), rs.Backend)
	if rs.ops != nil && isJournalPrefix {
		jobs, err := s.storeJournalListObjects(r.Context(), rs, r)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
			return
		}
		writeStoreJSON(w, r, map[string]any{"objects": jobs})
		return
	}
	objs, err := rs.Backend.List(r.Context(), prefix)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	// Review comments live beside the sync layout but are not part of it: a
	// device has no use for them, and their keys would tell a member whose
	// folder view is filtered how many threads exist on files they cannot see.
	objs = slices.DeleteFunc(objs, func(o remote.Object) bool {
		if strings.HasPrefix(o.Key, commentsPrefix) ||
			strings.HasPrefix(o.Key, "hub-cache/") ||
			strings.HasPrefix(o.Key, "ydoc/") ||
			strings.HasPrefix(o.Key, "archive/") {
			return true
		}
		if rs.ops != nil && strings.HasPrefix(o.Key, "journal/") {
			return true
		}
		return false
	})
	objs, err = s.visibleObjects(r, rs, objs)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	if rs.ops != nil && prefix == "" && isLegacyCompatClient(r) {
		jobs, jerr := s.storeJournalListObjects(r.Context(), rs, r)
		if jerr != nil {
			storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", jerr)
			return
		}
		objs = append(objs, jobs...)
	}
	// No scope tag here. It was added on the theory that a device should
	// notice its view moved from the listing it already fetches — but the
	// client learns its scope from /api/p/<id>/scope before every scan
	// (loadScope), so it never read this one. A field nothing consumes, with a
	// comment calling it load-bearing, is worse than no field.
	writeStoreJSON(w, r, map[string]any{"objects": objs})
}

// writeStoreJSON is writeJSON that compresses when the caller accepts it. The
// listing is the first call of every sync cycle on every device, it is JSON,
// and it is highly repetitive — one key per blob — so it is compressed without
// probing. Only this route uses it: writeJSON serves the whole browser API and
// is out of this change's scope, and handleStoreExists answers one boolean,
// which is smaller than a gzip header.
func writeStoreJSON(w http.ResponseWriter, r *http.Request, v any) {
	w.Header().Set("Content-Type", "application/json")
	if !remote.AcceptsGzip(r) {
		json.NewEncoder(w).Encode(v)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	gz := gzip.NewWriter(w)
	defer gz.Close()
	json.NewEncoder(gz).Encode(v)
}

// visibleObjects rewrites a store listing for one account: journals are
// reported at their FILTERED length, and blobs the account may not read are
// dropped entirely.
//
// The size is the load-bearing part. syncer.pull skips a journal whose listed
// size did not grow and then resumes parsing at a BYTE OFFSET into what it
// already holds — so a filtered body served against the stored size makes
// every device re-download every journal forever, and a stored size against a
// filtered body makes it resume mid-stream. The two must be computed from the
// same bytes, which is why this calls the same filter the GET does.
func (s *Server) visibleObjects(r *http.Request, rs *RemoteSource, objs []remote.Object) ([]remote.Object, error) {
	f := s.visibility(r)
	if !f.hides() {
		return objs, nil
	}
	var shas map[string]struct{}
	var chunks map[string]bool
	out := make([]remote.Object, 0, len(objs))
	for _, o := range objs {
		switch {
		case strings.HasPrefix(o.Key, "chunks/"):
			// A chunk's key is its own hash, so it is in no visible-sha set.
			// Dropping them all was safe but wrong: `bdrive export` enumerates
			// chunks/, so a filtered member's archive kept the manifest of
			// every large file and none of its content — an archive that
			// silently cannot reconstruct what it claims to hold.
			//
			// So the set is built the only way that is both complete and
			// leak-free: read the manifests of the shas this account may see
			// and take the chunks they name. Listing all of them instead would
			// have leaked roughly how much hidden content exists, and listing
			// none breaks export. This costs one manifest fetch per visible
			// large file, on a listing only `export` ever asks for — the
			// syncer reaches chunks through a manifest, never a listing.
			if chunks == nil {
				var err error
				if chunks, err = f.visibleChunks(r.Context(), rs); err != nil {
					return nil, err
				}
			}
			if sha, ok := strings.CutPrefix(o.Key, "chunks/"); ok && chunks[sha] {
				out = append(out, o)
			}
		case strings.HasPrefix(o.Key, "blobs/"), strings.HasPrefix(o.Key, "manifests/"):
			if shas == nil {
				var err error
				if shas, err = f.visibleSHASet(r.Context(), rs); err != nil {
					return nil, err
				}
			}
			if sha, keyed := fileShaKey(o.Key); keyed {
				if _, ok := shas[sha]; ok {
					out = append(out, o)
				}
			}
		default:
			out = append(out, o)
		}
	}
	return out, nil
}

func (s *Server) handleStoreGet(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	s.refreshDevice(r)
	key, ok := s.storeKey(w, r)
	if !ok {
		return
	}
	if rs.ops != nil && strings.HasPrefix(key, "journal/") {
		if !isLegacyCompatClient(r) {
			http.Error(w, errLegacyJournalMsg, http.StatusUpgradeRequired)
			return
		}
		s.handleStoreGetJournal(rs, w, r, key)
		return
	}
	// Blobs go through OpenBlob so a presigned write cannot make this route
	// serve content that does not hash to the key it is stored under.
	var rc io.ReadCloser
	var err error
	f := s.visibility(r)
	if sha, keyed := fileShaKey(key); keyed && !f.visibleSHA(r.Context(), rs, sha) {
		http.Error(w, "no such object", http.StatusNotFound)
		return
	}
	if blob, isBlob := strings.CutPrefix(key, "blobs/"); isBlob {
		rc, err = rs.OpenBlob(r.Context(), blob)
	} else {
		rc, err = rs.Backend.Get(r.Context(), key)
	}
	if err != nil {
		// Fixed message: os.Open's error names the hub's absolute storage
		// path, and S3's names the bucket and key.
		storageErr(w, http.StatusNotFound, "no such object", err)
		return
	}
	defer rc.Close()
	// Compression is decided before a single header is written, because
	// Content-Encoding cannot be added after the first Write.
	var src io.Reader = rc
	gzipOK := false
	if remote.AcceptsGzip(r) {
		src, gzipOK, err = remote.Compressible(rc)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "could not read the object", err)
			return
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	// The sync proxy is a stored-bytes door like the other two: a
	// cookie-authenticated GET whose URL one member can hand another, answering
	// with content the attacker wrote under a Content-Type the hub chose.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Measured, never checked. Refusing a device here surfaces as
	// ErrForbidden, which the syncer reads as "access is gone — pause and
	// touch nothing". And measured on its OWN meter: reported to RecordEgress,
	// a teammate's pull landed in the counter CheckRead enforces on public
	// share links, and a team's own syncing spent the share allowance until
	// every link in the org refused its readers.
	//
	// The counter wraps the SOCKET and gzip writes into it, never the other way
	// round: this is a bandwidth meter, so it has to report what left the
	// machine. Inverted, it silently meters plaintext for every compressed
	// response and no test fails.
	cw := &countingWriter{w: w}
	if gzipOK {
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(cw)
		copyOrAbort(gz, src)
		gz.Close()
	} else {
		copyOrAbort(cw, src)
	}
	if m, ok := s.quota().(SyncEgressRecorder); ok {
		m.RecordSyncEgress(s.orgOf(r.PathValue("project")), cw.n)
	}
}

const largeLegacyJournalBytes = 8 << 20

type bestEffortTee struct {
	primary  io.Writer
	cache    io.Writer
	cacheErr error
}

func (t *bestEffortTee) Write(p []byte) (int, error) {
	n, err := t.primary.Write(p)
	if err == nil && t.cache != nil && t.cacheErr == nil {
		if _, cerr := t.cache.Write(p[:n]); cerr != nil {
			t.cacheErr = cerr
		}
	}
	return n, err
}

// maxLegacyJournalStreamBytes caps one legacy journal object response below
// the client syncer's pull ceiling (100 MiB) on a complete JSONL line boundary
// so truncated mid-line reads do not cause infinite offset=100MiB re-downloads.
var (
	legacyJournalCacheMinBytes  int64 = largeLegacyJournalBytes
	maxLegacyJournalStreamBytes int64 = 100 << 20
	errLegacyJournalCap               = errors.New("legacy journal chunk cap")
)

func (s *Server) handleStoreGetJournal(rs *RemoteSource, w http.ResponseWriter, r *http.Request, key string) {
	project := projectID(r)
	if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	dev := strings.TrimSuffix(strings.TrimPrefix(key, "journal/"), ".jsonl")
	f := s.visibility(r)
	q := r.URL.Query()
	offsetStr, prefixSHA := q.Get("offset"), strings.ToLower(q.Get("prefix_sha256"))
	offset, perr := strconv.ParseInt(offsetStr, 10, 64)
	hasOff := offsetStr != "" && prefixSHA != "" && perr == nil && offset >= 0

	var afterSeq, maxSeq, headBytes int64
	var headSHA string
	tailHdr := ""
	var exists, tailHit bool
	var err error
	if hasOff {
		if f.hides() {
			afterSeq, headBytes, headSHA, exists, tailHit, err = rs.ops.FindFilteredJournalTail(r.Context(), project, dev, offset, prefixSHA, f)
		} else {
			afterSeq, maxSeq, headBytes, headSHA, exists, tailHit, err = rs.ops.FindJournalTail(r.Context(), project, dev, offset, prefixSHA)
		}
	} else {
		maxSeq, headBytes, headSHA, exists, err = rs.ops.JournalHead(r.Context(), project, dev)
		exists = exists && headBytes > 0
	}
	if err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	if !exists {
		http.Error(w, "no such object", http.StatusNotFound)
		return
	}
	if tailHit {
		tailHdr = strconv.FormatInt(offset, 10)
	}

	limitSQL := afterSeq == 0 && headBytes >= largeLegacyJournalBytes

	cw := &countingWriter{w: w}
	var gz *gzip.Writer
	var cacheGZ *gzip.Writer
	started := false
	useGzip := remote.AcceptsGzip(r)
	writeHeaders := func(compressed bool) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if tailHdr != "" {
			w.Header().Set("X-Bdrive-Tail-Offset", tailHdr)
		}
		if compressed {
			w.Header().Set("Content-Encoding", "gzip")
		}
	}

	applyCap := hasOff && maxLegacyJournalStreamBytes > 0
	cacheEligible := !f.hides() && afterSeq == 0 && headBytes >= legacyJournalCacheMinBytes && headSHA != "" && maxSeq > 0 && (!applyCap || headBytes <= maxLegacyJournalStreamBytes)
	var cacheBackend remote.Backend
	var cacheKey string
	if cacheEligible {
		// Isolate hub journal caches under the bucket-root hub-cache/ prefix in
		// hub mode so GCS lifecycle rules targeting matches_prefix = ["hub-cache/"]
		// never intersect project-scoped ydoc/head/, lease/, or archive/ops/ keys.
		if s.Root != nil && project != "" {
			cacheBackend = s.Root
			cacheKey = fmt.Sprintf("hub-cache/%s/journal/%s.%d.%s.jsonl.gz", project, dev, maxSeq, strings.ToLower(headSHA))
		} else {
			cacheBackend = rs.Backend
			cacheKey = fmt.Sprintf("hub-cache/journal/%s.%d.%s.jsonl.gz", dev, maxSeq, strings.ToLower(headSHA))
		}
		if rc, gerr := cacheBackend.Get(r.Context(), cacheKey); gerr == nil {
			if useGzip {
				writeHeaders(true)
				copyOrAbort(cw, rc)
				_ = rc.Close()
				if m, ok := s.quota().(SyncEgressRecorder); ok {
					m.RecordSyncEgress(s.orgOf(project), cw.n)
				}
				return
			}
			gr, zerr := gzip.NewReader(rc)
			if zerr == nil {
				writeHeaders(false)
				copyOrAbort(cw, gr)
				if cerr := gr.Close(); cerr != nil {
					_ = rc.Close()
					panic(http.ErrAbortHandler)
				}
				_ = rc.Close()
				if m, ok := s.quota().(SyncEgressRecorder); ok {
					m.RecordSyncEgress(s.orgOf(project), cw.n)
				}
				return
			}
			_ = rc.Close()
		}
	}

	var tmpFile *os.File
	var cacheWriteErr error
	var gzTee *bestEffortTee
	if cacheKey != "" {
		if tf, terr := os.CreateTemp("", "bdrive-jcache-*"); terr == nil {
			tmpFile = tf
			defer func() {
				_ = tf.Close()
				_ = os.Remove(tf.Name())
			}()
		}
	}

	var cacheHash [sha256.Size]byte
	var cacheSum = sha256.New()
	var emitted int64
	capped := false
	streamMaxSeq := int64(0)
	if cacheKey != "" {
		streamMaxSeq = maxSeq
	}
	err = rs.ops.StreamJournalOpsBounded(r.Context(), project, dev, afterSeq, streamMaxSeq, f, limitSQL, func(line []byte) error {
		if applyCap && emitted > 0 && emitted+int64(len(line)) > maxLegacyJournalStreamBytes {
			return errLegacyJournalCap
		}
		emitted += int64(len(line))
		if tmpFile != nil {
			_, _ = cacheSum.Write(line)
		}
		if !started {
			started = true
			writeHeaders(useGzip)
			if useGzip {
				if tmpFile != nil {
					gzTee = &bestEffortTee{primary: cw, cache: tmpFile}
					gz = gzip.NewWriter(gzTee)
				} else {
					gz = gzip.NewWriter(cw)
				}
			} else if tmpFile != nil {
				cacheGZ = gzip.NewWriter(tmpFile)
			}
		}
		if gz != nil {
			_, werr := gz.Write(line)
			return werr
		}
		if _, werr := cw.Write(line); werr != nil {
			return werr
		}
		if cacheGZ != nil && cacheWriteErr == nil {
			if _, werr := cacheGZ.Write(line); werr != nil {
				cacheWriteErr = werr
			}
		}
		return nil
	})
	if errors.Is(err, errLegacyJournalCap) {
		capped = true
		err = nil
	}
	if err != nil {
		if !started {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				http.Error(w, "large journal stream busy; retry", http.StatusServiceUnavailable)
				return
			}
			storageErr(w, http.StatusBadGateway, "could not stream the journal", err)
			return
		}
		// Never seal a partial journal stream with gz.Close(): abort immediately so
		// clients detect an incomplete response instead of trusting truncated ops.
		panic(http.ErrAbortHandler)
	}
	var gzCloseErr error
	if !started {
		writeHeaders(false)
	} else if gz != nil {
		gzCloseErr = gz.Close()
		if gzCloseErr != nil {
			panic(http.ErrAbortHandler)
		}
		if gzTee != nil && gzTee.cacheErr != nil {
			cacheWriteErr = gzTee.cacheErr
		}
	} else if cacheGZ != nil {
		gzCloseErr = cacheGZ.Close()
	}
	if m, ok := s.quota().(SyncEgressRecorder); ok {
		m.RecordSyncEgress(s.orgOf(project), cw.n)
	}
	if started && !capped && tmpFile != nil && gzCloseErr == nil && cacheWriteErr == nil {
		copy(cacheHash[:], cacheSum.Sum(nil))
		if emitted == headBytes && hex.EncodeToString(cacheHash[:]) == strings.ToLower(headSHA) {
			if fi, serr := tmpFile.Stat(); serr == nil && fi.Size() > 0 {
				if _, skErr := tmpFile.Seek(0, io.SeekStart); skErr == nil {
					_, perr, _ := rs.flight.Do("jcache\x00"+cacheKey, func() (any, error) {
						return nil, cacheBackend.Put(context.WithoutCancel(r.Context()), cacheKey, tmpFile, fi.Size())
					})
					if perr != nil {
						log.Printf("beardrive: cache legacy journal %s: %v", cacheKey, perr)
					}
				}
			}
		}
	}
}

func (s *Server) handleStoreExists(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	s.refreshDevice(r)
	key, ok := s.storeKey(w, r)
	if !ok {
		return
	}
	if rs.ops != nil && strings.HasPrefix(key, "journal/") {
		if !isLegacyCompatClient(r) {
			http.Error(w, errLegacyJournalMsg, http.StatusUpgradeRequired)
			return
		}
		project := projectID(r)
		if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
			storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
			return
		}
		dev := strings.TrimSuffix(strings.TrimPrefix(key, "journal/"), ".jsonl")
		exists, err := rs.ops.JournalExists(r.Context(), project, dev)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
			return
		}
		if exists {
			if f := s.visibility(r); f.hides() {
				sz, serr := rs.ops.FilteredJournalSize(r.Context(), project, dev, f)
				if serr != nil {
					storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", serr)
					return
				}
				exists = sz > 0
			}
		}
		writeJSON(w, map[string]any{"exists": exists})
		return
	}
	// "Does this content exist?" is a read of the fact, so it answers no for
	// content this account may not fetch — otherwise a member confirms what is
	// in a hidden folder one sha at a time.
	if sha, keyed := fileShaKey(key); keyed {
		if f := s.visibility(r); !f.visibleSHA(r.Context(), rs, sha) {
			writeJSON(w, map[string]any{"exists": false})
			return
		}
	}
	exists, err := rs.Backend.Exists(r.Context(), key)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	writeJSON(w, map[string]any{"exists": exists})
}

// handleStoreSign answers how a client should upload a key: a presigned
// direct-to-storage URL when the backend can sign, through the server
// otherwise — same contract as browser uploads.
func (s *Server) handleStoreSign(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	if !s.Upload.Enabled {
		http.Error(w, "uploads are disabled on this server", http.StatusForbidden)
		return
	}
	var req struct {
		Key  string `json:"key"`
		Size int64  `json:"size"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !validStoreKey(req.Key) || req.Size < 0 {
		http.Error(w, fmt.Sprintf("invalid store key %q", req.Key), http.StatusBadRequest)
		return
	}
	// Ownership is deliberately NOT consulted here. Signing grants nothing for
	// a journal — journals are never presigned, the answer is always "come
	// through the server" — so the only thing asking could do is turn
	// OwnerOf's hub-wide answer into a status code on a route any org member
	// may call: a plain member of one org probed a device id belonging to a
	// separate tenant and the response told him whether it existed. The write
	// itself is where ownership is enforced, and that is the only place it
	// needs to be.
	s.refreshDevice(r)
	project := r.PathValue("project")
	org := ""
	if pObj, ok := projectFromCtx(r); ok {
		org = pObj.Org
	} else {
		org = s.orgOf(project)
	}
	checkQuota := func() bool {
		// The cap is checked against this write PLUS everything already
		// granted and not yet accounted for, so concurrent grants cannot
		// oversubscribe an allowance that no single one of them exceeds.
		if err := s.quota().CheckWrite(org, req.Size+s.reservedBytes(org)); err != nil {
			if s.reservedBytes(org) > 0 {
				s.reconcileGrants(r.Context(), project, rs.Backend)
				if err2 := s.quota().CheckWrite(org, req.Size+s.reservedBytes(org)); err2 == nil {
					return true
				} else {
					err = err2
				}
			}
			http.Error(w, err.Error(), http.StatusForbidden)
			return false
		}
		return true
	}
	// Only blobs and chunks are presigned. They are content-addressed and
	// immutable, so a leaked URL can at worst re-upload identical bytes.
	// Journals are mutable state and always flow through the server — and so
	// do manifests: their key is the whole FILE's sha, not their own content
	// hash, so a presigned manifest write would be an unexamined claim about
	// bytes the hub never saw.
	blob, isBlob := strings.CutPrefix(req.Key, "blobs/")
	if !isBlob {
		blob, isBlob = strings.CutPrefix(req.Key, "chunks/")
	}
	if isBlob {
		if !sizeFitsContentAddress(blob, req.Size) {
			http.Error(w, "declared size does not match the content address", http.StatusForbidden)
			return
		}
		if exists, err := rs.Backend.Exists(r.Context(), req.Key); err == nil && exists {
			writeJSON(w, map[string]any{"mode": "direct", "exists": true, "accept_encoding": storeAcceptEncoding})
			return
		}
		if !checkQuota() {
			return
		}
		if signer, ok := rs.Backend.(remote.PutSigner); ok {
			// Reserved, not charged: the bytes go straight to storage, so this
			// grant counts against the cap immediately and is billed when the
			// object is confirmed there (reconcileGrants), or released for
			// free when the URL expires unused. Booking it here outright
			// charged 20 GiB for 20 JSON posts. The check and the reservation
			// are one critical section, so concurrent callers cannot all read
			// the same zero and oversubscribe.
			if err := s.reserveIfFits(project, org, req.Key, req.Size, s.Upload.ttl()); err != nil {
				if s.reservedBytes(org) > 0 {
					s.reconcileGrants(r.Context(), project, rs.Backend)
					if err2 := s.reserveIfFits(project, org, req.Key, req.Size, s.Upload.ttl()); err2 == nil {
						goto signedPut
					} else {
						err = err2
					}
				}
				http.Error(w, err.Error(), http.StatusForbidden)
				return
			}
		signedPut:
			if signed, err := signer.SignPut(r.Context(), req.Key, req.Size, s.Upload.ttl()); err == nil {
				writeJSON(w, map[string]any{
					"mode": "direct", "url": signed.URL, "method": signed.Method,
					"headers": signed.Headers, "expires": signed.Expires.UTC(),
					"accept_encoding": storeAcceptEncoding,
				})
				return
			}
			s.claimGrant(project, req.Key) // nothing was granted: give it back
		}
	}
	if !isBlob && !checkQuota() {
		return
	}
	writeJSON(w, map[string]any{"mode": "server", "accept_encoding": storeAcceptEncoding})
}

// opsNameTheirAuthor refuses a journal whose ops credit an account other than
// the one that owns the device writing them.
//
// Op.User/Op.UserName are what History serves and what the frontend's
// whoChanged() renders as THE answer to "who changed this file?" — the hub's
// only audit surface. They arrived as fields the pushing client typed, so bob
// pushed an op declaring alice and the audit log named Alice. The hub already
// holds the truth on this very request: ownJournal has just resolved the
// account the device id in the key belongs to.
//
// It refuses rather than overwrites: a journal object is the device's own log
// byte for byte, every peer replays exactly these bytes, and rewriting a body
// mid-push would make the hub a second author of a log the design says has
// exactly one.
//
// An op that names nobody at all is fine — journals from before accounts
// existed have no User and History falls back to Author. A NAME with no account
// is not: it is an attribution with nothing behind it, rendered the same way.
//
// "Names nobody" has to include Author, and that was the bypass: this checked
// User alone and explicitly waved through an op with neither User nor UserName,
// while whoChanged() falls back to Author — unchecked peer text — as THE answer
// to "who changed this file?". So bob pushed an op naming nobody, put
// "Alice <alice@x.io>" in author, and the audit surface credited Alice again,
// one field over from the fix. A device the hub has bound got its token from a
// login, so it has an account to name; if it names anything, it names that one.
func (s *Server) opsNameTheirAuthor(w http.ResponseWriter, r *http.Request, ops []journal.Op) bool {
	if s.Devices == nil || len(ops) == 0 {
		return true // nobody to impersonate (single-volume, auth-less, fixture)
	}
	owner, _ := s.Devices.OwnerOf(deviceID(r))
	if normEmail(owner) == "" {
		return true // no binding to check against; ownJournal already ruled on the write
	}
	for _, op := range ops {
		if op.User == "" && op.UserName == "" && op.Author == "" {
			continue
		}
		if normEmail(op.User) != normEmail(owner) {
			http.Error(w, "an op must name the account this device is registered to as its author",
				http.StatusForbidden)
			return false
		}
	}
	return true
}

// opsWithinScope refuses a journal whose ops name a folder this account may
// not write. Folder rules narrow the project level over a subtree (folders.go);
// proj() has already established the caller may write the PROJECT.
func sameReplayOp(a, b journal.Op) bool {
	return a.Seq == b.Seq &&
		a.Lamport == b.Lamport &&
		a.Time.Equal(b.Time) &&
		a.Device == b.Device &&
		a.DeviceName == b.DeviceName &&
		a.Author == b.Author &&
		a.User == b.User &&
		a.UserName == b.UserName &&
		a.Kind == b.Kind &&
		a.Path == b.Path &&
		a.Blob == b.Blob &&
		a.Base == b.Base &&
		a.Link == b.Link &&
		a.Size == b.Size &&
		a.Mode == b.Mode &&
		a.Note == b.Note &&
		a.Session == b.Session &&
		a.Mtime.Equal(b.Mtime)
}

// storePutBody hands back the plaintext of a PUT body, inflating it when the
// client declared an encoding, and reports whether it did. The reader it
// returns is capped one byte past maxInflatedPut so a bomb can never write more
// than that to disk before the caller measures it and refuses.
//
// It answers the client itself on the two ways this can be the client's fault:
// an encoding this hub does not implement, and a body that says gzip and is
// not one (gzip.NewReader reads the header eagerly, so that is caught here
// rather than halfway through a spool).
func storePutBody(w http.ResponseWriter, r *http.Request) (io.Reader, bool, bool) {
	enc := strings.TrimSpace(r.Header.Get("Content-Encoding"))
	if enc == "" {
		return r.Body, false, true
	}
	if !strings.EqualFold(enc, "gzip") {
		http.Error(w, "unsupported Content-Encoding "+enc, http.StatusUnsupportedMediaType)
		return nil, false, false
	}
	gz, err := gzip.NewReader(r.Body)
	if err != nil {
		http.Error(w, "body declares Content-Encoding: gzip but is not gzip", http.StatusBadRequest)
		return nil, false, false
	}
	return io.LimitReader(gz, maxInflatedPut+1), true, true
}

func (s *Server) handleStorePut(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	if !s.Upload.Enabled {
		http.Error(w, "uploads are disabled on this server", http.StatusForbidden)
		return
	}
	key, ok := s.storeKey(w, r)
	if !ok {
		return
	}
	if rs.ops != nil && strings.HasPrefix(key, "journal/") {
		if !isLegacyCompatClient(r) {
			http.Error(w, errLegacyJournalMsg, http.StatusUpgradeRequired)
			return
		}
		s.handleStorePutJournal(v, rs, w, r, key)
		return
	}
	// Spool the body before storing any of it. Everything this handler has to
	// be sure of is a property of the bytes, not of the headers the client
	// sent: what a blob key promises (its sha256), what the write costs
	// (Content-Length is -1 on any chunked request, which made every unsized
	// put free), and how many ops a journal write actually authors.
	// Cost: one temp file per put on the hub's busiest write path.
	//
	// Inflating sits ABOVE the spool, because every single thing this handler
	// goes on to be sure of is a property of the plaintext: the sha a blob key
	// promises, the ops journalOps counts, the size CheckWrite bills, and the
	// append-only check. Nothing below this line knows compression happened.
	body, inflated, ok := storePutBody(w, r)
	if !ok {
		return
	}
	tmp, size, sum, err := spool(body)
	if err != nil {
		if inflated {
			// A gzip stream that truncates or fails its CRC is the client's
			// body, not the hub's storage; 502 would blame the wrong machine.
			http.Error(w, "could not decompress the body", http.StatusBadRequest)
			return
		}
		storageErr(w, http.StatusBadGateway, "could not store the object", err)
		return
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if inflated && size > maxInflatedPut {
		http.Error(w, "compressed body inflates past this hub's limit", http.StatusRequestEntityTooLarge)
		return
	}
	// Blobs and chunks are content-addressed: the key IS the content's hash.
	// Manifests are not — their key is the whole FILE's sha, which the hub
	// cannot check without reading every chunk; readers verify by reassembly.
	if blob, isBlob := strings.CutPrefix(key, "blobs/"); isBlob && blob != sum {
		http.Error(w, "content does not hash to its key", http.StatusBadRequest)
		return
	}
	if chunk, isChunk := strings.CutPrefix(key, "chunks/"); isChunk && chunk != sum {
		http.Error(w, "content does not hash to its key", http.StatusBadRequest)
		return
	}
	s.refreshDevice(r)
	project := r.PathValue("project")
	s.reconcileGrants(r.Context(), project, rs.Backend)
	org := s.orgOf(project)
	if manifestKeyRe.MatchString(key) {
		defer s.lockPath(project, key)()
	}
	billed, billErr := billableBytes(r.Context(), rs.Backend, key, size)
	if billErr != nil {
		storageErr(w, http.StatusBadGateway, "could not check the stored object", billErr)
		return
	}
	if err := s.quota().CheckWrite(org, billed+s.reservedBytes(org)); err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	// A manifest is the one member-writable object that is neither
	// content-addressed nor hash-checkable at ingest, so it is WRITE-ONCE:
	// overwriting one was the only way a member could re-point an existing
	// file's chunk list after the fact. Re-putting identical bytes stays a
	// no-op — the retry after an interrupted push (chunks and manifest up,
	// sync/push not yet) must keep working.
	if strings.HasPrefix(key, "manifests/") {
		// Every chunk a manifest names must already be in the store. This is
		// what makes "a manifest exists ⟹ its chunks exist" an INVARIANT
		// rather than an honest-client convention: the manifest key is the
		// one member-writable object that is not content-addressed, and a
		// member who can read a file can publish its true chunk hashes
		// without uploading a byte — poisoning the slot under a whole-pushed
		// blob so a later honest push skips chunks that do not exist. The
		// honest client writes chunks before the manifest, so this always
		// passes for it; a refusal falls back to a whole-blob push on the
		// client (pushChunked), so even a race costs one full upload, never
		// a wedge.
		var man struct {
			Chunks []struct {
				H string `json:"h"`
			} `json:"chunks"`
		}
		if err := json.NewDecoder(io.LimitReader(tmp, 8<<20)).Decode(&man); err != nil {
			http.Error(w, "unreadable manifest body", http.StatusBadRequest)
			return
		}
		if _, err := tmp.Seek(0, io.SeekStart); err != nil {
			storageErr(w, http.StatusBadGateway, "could not store the object", err)
			return
		}
		for _, c := range man.Chunks {
			if !blobRe.MatchString(c.H) {
				http.Error(w, "manifest names an invalid chunk", http.StatusBadRequest)
				return
			}
			ok, err := rs.Backend.Exists(r.Context(), "chunks/"+c.H)
			if err != nil {
				storageErr(w, http.StatusBadGateway, "could not verify the manifest's chunks", err)
				return
			}
			if !ok {
				http.Error(w, "manifest names a chunk the store does not hold", http.StatusBadRequest)
				return
			}
		}
		// Exists first, then Get: `if Get succeeds, compare` fails OPEN on a
		// transient storage error — exactly the flakiness that must not
		// reopen the overwrite door this guard exists to close.
		exists, eerr := rs.Backend.Exists(r.Context(), key)
		if eerr != nil {
			storageErr(w, http.StatusBadGateway, "could not check the stored manifest", eerr)
			return
		}
		if exists {
			rc, gerr := rs.Backend.Get(r.Context(), key)
			if gerr != nil {
				storageErr(w, http.StatusBadGateway, "could not read the stored manifest", gerr)
				return
			}
			stored, rerr := io.ReadAll(io.LimitReader(rc, 8<<20))
			rc.Close()
			fresh, ferr := io.ReadAll(tmp)
			if _, serr := tmp.Seek(0, io.SeekStart); rerr != nil || ferr != nil || serr != nil {
				storageErr(w, http.StatusBadGateway, "could not compare the stored manifest", errors.Join(rerr, ferr, serr))
				return
			}
			if !bytes.Equal(stored, fresh) {
				http.Error(w, "a manifest is write-once; this key already holds a different one",
					http.StatusConflict)
				return
			}
			writeJSON(w, map[string]any{"ok": true})
			return
		}
	}
	if manifestKeyRe.MatchString(key) {
		if cp, ok := rs.Backend.(remote.ConditionalPutter); ok {
			_, err := cp.PutIf(r.Context(), key, tmp, size, remote.VersionAbsent)
			if err == nil {
				// continue with common post-write handling
			} else if errors.Is(err, remote.ErrVersionMismatch) {
				rc, gerr := rs.Backend.Get(r.Context(), key)
				if gerr != nil {
					storageErr(w, http.StatusBadGateway, "could not read the stored manifest", gerr)
					return
				}
				stored, rerr := io.ReadAll(io.LimitReader(rc, 8<<20))
				rc.Close()
				_, serr := tmp.Seek(0, io.SeekStart)
				fresh, ferr := io.ReadAll(tmp)
				if rerr != nil || serr != nil || ferr != nil {
					storageErr(w, http.StatusBadGateway, "could not compare the stored manifest", errors.Join(rerr, serr, ferr))
					return
				}
				if bytes.Equal(stored, fresh) {
					writeJSON(w, map[string]any{"ok": true})
				} else {
					http.Error(w, "a manifest is write-once; a different manifest already exists at "+key, http.StatusConflict)
				}
				return
			} else {
				storageErr(w, http.StatusBadGateway, "could not store the object", err)
				return
			}
		} else if err := rs.Backend.Put(r.Context(), key, tmp, size); err != nil {
			storageErr(w, http.StatusBadGateway, "could not store the object", err)
			return
		}
	} else if strings.HasPrefix(key, "blobs/") {
		if err := rs.putBlob(r.Context(), sum, tmp, size); err != nil {
			storageErr(w, http.StatusBadGateway, "could not store the object", err)
			return
		}
	} else if err := rs.Backend.Put(r.Context(), key, tmp, size); err != nil {
		storageErr(w, http.StatusBadGateway, "could not store the object", err)
		return
	}
	// These bytes came through the hub, so they are charged here — drop any
	// reservation for the same key rather than charging it twice.
	s.claimGrant(project, key)
	if billed > 0 {
		s.quota().RecordUsage(org, billed)
	}
	writeJSON(w, map[string]any{"ok": true})
}

func parseLegacyJournalRequest(w http.ResponseWriter, r *http.Request, dev string) ([]journal.Op, bool) {
	body, inflated, ok := storePutBody(w, r)
	if !ok {
		return nil, false
	}
	tmp, size, _, err := spool(io.LimitReader(body, maxInflatedPut+1))
	if err != nil {
		if inflated {
			http.Error(w, "could not decompress the body", http.StatusBadRequest)
		} else {
			storageErr(w, http.StatusBadGateway, "could not store the object", err)
		}
		return nil, false
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if size > maxInflatedPut {
		http.Error(w, "compressed body inflates past this hub's limit", http.StatusRequestEntityTooLarge)
		return nil, false
	}
	raw, err := io.ReadAll(tmp)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "could not read the journal", err)
		return nil, false
	}
	lines := bytes.Split(raw, []byte{'\n'})
	ops := make([]journal.Op, 0, len(lines))
	for _, rawLine := range lines {
		trimmed := bytes.TrimSpace(rawLine)
		if len(trimmed) == 0 {
			continue
		}
		var op journal.Op
		if err := json.Unmarshal(trimmed, &op); err != nil {
			http.Error(w, "invalid journal body", http.StatusBadRequest)
			return nil, false
		}
		if msg, code := validateIncomingOp(dev, op); code != 0 {
			http.Error(w, msg, code)
			return nil, false
		}
		ops = append(ops, op)
	}
	return ops, true
}

func (s *Server) handleStorePutJournal(v *volume, rs *RemoteSource, w http.ResponseWriter, r *http.Request, key string) {
	dev := strings.TrimSuffix(strings.TrimPrefix(key, "journal/"), ".jsonl")
	if !s.ownJournal(w, r, key) {
		return
	}
	s.refreshDevice(r)
	ops, ok := parseLegacyJournalRequest(w, r, dev)
	if !ok {
		return
	}
	if !s.opsNameTheirAuthor(w, r, ops) {
		return
	}
	project := projectID(r)
	if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	if len(ops) == 0 {
		exists, err := rs.ops.JournalExists(r.Context(), project, dev)
		if err != nil {
			storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
			return
		}
		if exists {
			http.Error(w, "a journal is append-only; this body drops ops the hub already holds", http.StatusConflict)
			return
		}
		writeJSON(w, map[string]any{"ok": true})
		return
	}
	res, ok := s.commitAndPublishSyncOps(v, rs, w, r, dev, ops, true)
	if !ok {
		return
	}
	resp := map[string]any{"ok": true}
	stampReceipt(w, resp, res.Receipt)
	writeJSON(w, resp)
}

func (s *Server) handleStoreAppend(v *volume, w http.ResponseWriter, r *http.Request) {
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	if rs.ops == nil {
		http.Error(w, "op store unavailable on this server", http.StatusNotImplemented)
		return
	}
	if !s.Upload.Enabled {
		http.Error(w, "uploads are disabled on this server", http.StatusForbidden)
		return
	}
	key, ok := s.storeKey(w, r)
	if !ok {
		return
	}
	if !strings.HasPrefix(key, "journal/") {
		http.Error(w, fmt.Sprintf("invalid store key %q", key), http.StatusBadRequest)
		return
	}
	if !isLegacyCompatClient(r) {
		http.Error(w, errLegacyJournalMsg, http.StatusUpgradeRequired)
		return
	}
	if !s.ownJournal(w, r, key) {
		return
	}
	s.refreshDevice(r)
	dev := strings.TrimSuffix(strings.TrimPrefix(key, "journal/"), ".jsonl")
	tailOps, ok := parseLegacyJournalRequest(w, r, dev)
	if !ok {
		return
	}
	if len(tailOps) == 0 {
		http.Error(w, "invalid journal body", http.StatusBadRequest)
		return
	}
	if !s.opsNameTheirAuthor(w, r, tailOps) {
		return
	}
	var prevTailSeq int64
	for _, op := range tailOps {
		if op.Seq <= prevTailSeq {
			http.Error(w, "a journal is append-only; this body drops ops the hub already holds", http.StatusConflict)
			return
		}
		prevTailSeq = op.Seq
	}
	project := projectID(r)
	if err := rs.ops.EnsureBackfilled(r.Context(), project, rs.Backend); err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	q := r.URL.Query()
	var prevSize int64
	if raw := q.Get("prev_size"); raw != "" {
		n, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || n < 0 {
			http.Error(w, "invalid prev_size", http.StatusBadRequest)
			return
		}
		prevSize = n
	}
	prevSHA := strings.TrimSpace(q.Get("prev_sha256"))
	maxSeq, headBytes, headSHA, _, err := rs.ops.JournalHead(r.Context(), project, dev)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "storage is temporarily unavailable", err)
		return
	}
	exactPrefix := (prevSHA != "" && prevSize == headBytes && strings.EqualFold(prevSHA, headSHA)) ||
		(prevSHA == "" && prevSize == 0 && headBytes == 0)
	if !exactPrefix && tailOps[0].Seq > maxSeq+1 {
		http.Error(w, "journal prefix mismatch", http.StatusConflict)
		return
	}
	res, ok := s.commitAndPublishSyncOps(v, rs, w, r, dev, tailOps, false)
	if !ok {
		return
	}
	resp := map[string]any{"ok": true}
	stampReceipt(w, resp, res.Receipt)
	writeJSON(w, resp)
}

type bytesSlicesReader struct {
	slices [][]byte
	total  int64
	pos    int64
}

func newBytesSlicesReader(parts ...[]byte) *bytesSlicesReader {
	var kept [][]byte
	var total int64
	for _, p := range parts {
		if len(p) > 0 {
			kept = append(kept, p)
			total += int64(len(p))
		}
	}
	return &bytesSlicesReader{slices: kept, total: total}
}

func (r *bytesSlicesReader) Read(p []byte) (int, error) {
	if r.pos >= r.total {
		return 0, io.EOF
	}
	off := r.pos
	idx := 0
	for idx < len(r.slices) && off >= int64(len(r.slices[idx])) {
		off -= int64(len(r.slices[idx]))
		idx++
	}
	copied := 0
	for copied < len(p) && idx < len(r.slices) {
		n := copy(p[copied:], r.slices[idx][off:])
		copied += n
		r.pos += int64(n)
		idx++
		off = 0
	}
	return copied, nil
}

func (r *bytesSlicesReader) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = r.pos + offset
	case io.SeekEnd:
		abs = r.total + offset
	default:
		return 0, errors.New("bytesSlicesReader.Seek: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("bytesSlicesReader.Seek: negative position")
	}
	r.pos = abs
	return abs, nil
}

func readVersionedWithMeta(ctx context.Context, be remote.Backend, cp remote.ConditionalPutter, key string) (io.ReadCloser, remote.ObjectMeta, error) {
	if mb, ok := be.(remote.VersionedMetaBackend); ok {
		return mb.GetVersionedWithMeta(ctx, key)
	}
	rc, ver, err := cp.GetVersioned(ctx, key)
	if err != nil {
		return nil, remote.ObjectMeta{}, err
	}
	return rc, remote.ObjectMeta{Version: ver}, nil
}

func readBytesVersionedWithMeta(ctx context.Context, be remote.Backend, cp remote.ConditionalPutter, key string) ([]byte, remote.ObjectMeta, error) {
	rc, meta, err := readVersionedWithMeta(ctx, be, cp, key)
	if err != nil {
		if remote.IsNotExist(err) {
			return nil, remote.ObjectMeta{Version: remote.VersionAbsent}, nil
		}
		return nil, remote.ObjectMeta{}, err
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		return nil, remote.ObjectMeta{}, err
	}
	if meta.Size == 0 {
		meta.Size = int64(len(body))
	}
	return body, meta, nil
}
