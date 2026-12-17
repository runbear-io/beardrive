// Package remote abstracts the cloud object store a volume syncs through.
// beardrive is provider-agnostic: any backend that can put/get/list immutable
// objects works. Built-in schemes:
//
//	file:///abs/path      local or network-drive directory (also used in tests)
//	s3://bucket/prefix    Amazon S3 (or S3-compatible via AWS_ENDPOINT_URL)
//	gs://bucket/prefix    Google Cloud Storage
//	https://host:4173     a bdrive web server brokering one of the above —
//	                      the device needs no storage credentials at all
//
// Remote layout: blobs/<sha256> for content, journal/<device>.jsonl for op
// logs. Each device writes only its own journal, so there are no concurrent
// writers per object and no server-side coordination is needed.
package remote

import (
	gcs "cloud.google.com/go/storage"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// ErrForbidden marks a refusal by the hub's authorization — the device asked
// correctly and was told no, which is a different thing from being offline.
// The syncer keys its degraded states off it: a refused push means read-only
// (keep pulling), a refused pull means access is gone (pause, touch nothing).
var ErrForbidden = errors.New("forbidden")

// ErrConflict marks a hub state/append-only conflict (HTTP 409) on write/push.
var ErrConflict = errors.New("conflict")

// ConflictError wraps a 409 Conflict response with a server-advised retry delay.
type ConflictError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *ConflictError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s", ErrConflict, e.Err)
	}
	return ErrConflict.Error()
}

func (e *ConflictError) Unwrap() []error {
	if e.Err != nil {
		return []error{ErrConflict, e.Err}
	}
	return []error{ErrConflict}
}

// ConflictRetryAfter extracts any Retry-After delay attached to an ErrConflict error.
func ConflictRetryAfter(err error) (time.Duration, bool) {
	var ce *ConflictError
	if errors.As(err, &ce) && ce.RetryAfter > 0 {
		return ce.RetryAfter, true
	}
	return 0, false
}

// ErrRateLimited marks a hub rate-limit response (HTTP 429 Too Many Requests).
var ErrRateLimited = errors.New("rate limited")

// RateLimitError wraps a 429 Too Many Requests response with a server-advised retry delay.
type RateLimitError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("%s: %s", ErrRateLimited, e.Err)
	}
	return ErrRateLimited.Error()
}

func (e *RateLimitError) Unwrap() []error {
	if e.Err != nil {
		return []error{ErrRateLimited, e.Err}
	}
	return []error{ErrRateLimited}
}

// RateLimitRetryAfter extracts any Retry-After delay attached to an ErrRateLimited error.
func RateLimitRetryAfter(err error) (time.Duration, bool) {
	var re *RateLimitError
	if errors.As(err, &re) && re.RetryAfter > 0 {
		return re.RetryAfter, true
	}
	return 0, false
}

type Object struct {
	Key  string
	Size int64
	// Modified is when the store last wrote this object, when the backend
	// reports it (S3, GCS) and the zero time when it does not. It is how the
	// hub decides an object can no longer change — see RemoteSource.verify.
	Modified time.Time
	// Version, ImmutableVersion, and CRC32C carry internal storage revision
	// metadata from List when the backend supplies it. Tagged json:"-" so
	// /store/list never leaks cloud generation numbers or changes wire format.
	Version          Version `json:"-"`
	ImmutableVersion bool    `json:"-"`
	CRC32C           uint32  `json:"-"`
}

// RangeGetter is the optional tail-read capability offered by backends that
// can seek without downloading the prefix first.
type RangeGetter interface {
	GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error)
}

// VersionedRangeGetter reads a byte range pinned to the object's current
// version and returns that version alongside the reader.
type VersionedRangeGetter interface {
	GetVersionedRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, Version, error)
}

// VersionedModGetter is the optional single-GET capability for backends whose
// reader headers already carry the object's version and modification time,
// avoiding a separate Stat/Attrs round-trip.
type VersionedModGetter interface {
	GetVersionedWithMod(ctx context.Context, key string) (io.ReadCloser, Version, time.Time, error)
}

// ObjectStatter is the optional single-key metadata capability offered by
// backends that can inspect one object directly without a prefix List scan.
// Returns ok=false, err=nil when the object does not exist.
type ObjectStatter interface {
	Stat(ctx context.Context, key string) (Object, bool, error)
}

// ObjectMeta describes an object's current storage revision, byte length,
// optional CRC32C checksum, and normalized lowercase user metadata.
type ObjectMeta struct {
	Version  Version
	Size     int64
	CRC32C   uint32
	Metadata map[string]string
}

// VersionedPutter writes an object and returns the backend revision assigned to
// the newly stored bytes without an extra stat round-trip.
type VersionedPutter interface {
	PutVersioned(ctx context.Context, key string, r io.Reader, size int64) (Version, error)
}

// VersionedMetaBackend is the optional capability of object stores (GCS, S3)
// that attach custom metadata atomically to each conditional object revision.
type VersionedMetaBackend interface {
	ConditionalPutter
	VersionedPutter
	RangeGetter
	VersionedRangeGetter
	GetVersionedWithMeta(ctx context.Context, key string) (io.ReadCloser, ObjectMeta, error)
	PutIfWithMeta(ctx context.Context, key string, r io.Reader, size int64, expect Version, meta map[string]string) (ObjectMeta, error)
	GetVersionedRangeWithMeta(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error)
}

func normalizeMeta(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[strings.ToLower(k)] = v
	}
	return out
}

func boundedReadCloser(rc io.ReadCloser, length int64) io.ReadCloser {
	if length <= 0 {
		return rc
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(rc, length), rc}
}

// SignedPut is a presigned direct-upload request: whoever holds the URL can
// PUT that one object until Expires, without ever seeing storage credentials.
type SignedPut struct {
	URL     string            // upload here
	Method  string            // always "PUT"
	Headers map[string]string // headers that must be sent verbatim (they are signed)
	Expires time.Time
}

// PutSigner is implemented by backends that can mint presigned upload URLs
// so clients write to storage directly. Backends without that capability
// (file://) simply don't implement it, and callers fall back to uploading
// through the server.
type PutSigner interface {
	SignPut(ctx context.Context, key string, size int64, ttl time.Duration) (*SignedPut, error)
}

type Backend interface {
	Put(ctx context.Context, key string, r io.Reader, size int64) error
	Get(ctx context.Context, key string) (io.ReadCloser, error)
	List(ctx context.Context, prefix string) ([]Object, error)
	Exists(ctx context.Context, key string) (bool, error)
	Close() error
}

var (
	ErrJournalAppendUnsupported = errors.New("journal append not supported by remote")
	ErrJournalPrefixMismatch    = errors.New("journal prefix mismatch")
	ErrUpgradeRequired          = errors.New("server requires upgraded bdrive CLI (brew upgrade beardrive)")
	ErrOpSyncUnsupported        = errors.New("sync/pull not supported by server")
	ErrSnapshotUnsupported      = errors.New("sync/snapshot not supported by server")
	ErrSnapshotCursorInvalid    = errors.New("snapshot cursor invalidated")
)

// PushOpsResult summarizes one atomic /sync/push commit on the hub.
type PushOpsResult struct {
	Committed int    `json:"committed"`
	Skipped   int    `json:"skipped"`
	Seq       int64  `json:"seq"`
	Rev       int64  `json:"rev"`
	Receipt   string `json:"receipt"`
}

// PullOpsPage holds one paginated batch of ops returned by /sync/pull.
type PullOpsPage struct {
	Ops       []journal.Op `json:"ops"`
	NextSeq   int64        `json:"next_seq"`
	HasMore   bool         `json:"has_more"`
	ScopeTag  string       `json:"scope_tag"`
	OwnMaxSeq int64        `json:"own_max_seq,omitempty"`
}

// OpSyncer replaces whole-journal object reads and writes with paginated
// server-seq pulls and transactional batched op pushes.
type OpSyncer interface {
	PushOps(ctx context.Context, device string, ops []journal.Op) (PushOpsResult, error)
	PullOps(ctx context.Context, afterSeq int64, limit int) (PullOpsPage, error)
}

// SyncSnapshotPage holds one paginated batch of live files returned by /sync/snapshot.
type SyncSnapshotPage struct {
	Ops        []journal.Op `json:"ops"`
	NextPath   string       `json:"next_path"`
	HasMore    bool         `json:"has_more"`
	Seq        int64        `json:"seq"`
	MaxLamport int64        `json:"max_lamport"`
	ScopeTag   string       `json:"scope_tag"`
	OwnMaxSeq  int64        `json:"own_max_seq,omitempty"`
}

// SnapshotSyncer seeds cold joins with a paginated snapshot of live project files
// anchored to a single server_seq and max_lamport.
type SnapshotSyncer interface {
	PullSnapshot(ctx context.Context, afterPath string, limit int) (SyncSnapshotPage, error)
}

// HistoryRequest queries paginated project history from the hub.
// Path and Prefix are mutually exclusive.
type HistoryRequest struct {
	Path      string
	Prefix    string
	ExactPath bool
	Limit     int
	Cursor    string
}

// HistoryPage holds one paginated batch of history entries mapped to journal.Op.
type HistoryPage struct {
	Ops             []journal.Op
	NextCursor      string
	CurrentBlob     string
	HasCausalOrder  bool
	HasDisplayOrder bool
}

// HistoryClient queries paginated history directly from a hub.
type HistoryClient interface {
	GetHistory(ctx context.Context, req HistoryRequest) (HistoryPage, error)
}

// JournalAppendRequest extends one device's journal only if its stored prefix
// still matches the bytes that device previously pushed.
type JournalAppendRequest struct {
	Device     string
	PrevSize   int64
	PrevSHA256 string
	Data       []byte
}

type JournalAppender interface {
	AppendJournal(ctx context.Context, req JournalAppendRequest) error
}

// JournalTailGetter returns either a verified extension or the complete object.
// appended is true only when the supplied prefix matched.
type JournalTailGetter interface {
	GetJournalTail(ctx context.Context, key string, offset int64, prefixSHA256 string) (rc io.ReadCloser, appended bool, err error)
}

/*
Version identifies one stored revision of an object.

	Opaque on purpose: a GCS generation, an S3 ETag and a file backend's
	fingerprint have nothing in common but equality, and the moment anything
	parses one it has made a promise the next backend cannot keep. Only ever
	compared, never inspected.
*/
type Version string

// VersionAbsent is the version of an object that does not exist. Passing it to
// PutIf means "create this, and fail if somebody beat me to it".
const VersionAbsent Version = ""

// ErrVersionMismatch is PutIf's answer when the object moved since the caller
// read it. It is not a failure so much as an instruction: re-read, redo the
// work against what is there now, and try again.
var ErrVersionMismatch = errors.New("object changed since it was read")

/*
ConditionalPutter is the optional compare-and-swap capability, in the

	PutSigner and Watcher mold: a backend that cannot do it simply does not
	implement it, and callers keep exactly the behaviour they had.

	It exists because a journal append is a READ-MODIFY-WRITE of one object,
	and Put is last-writer-wins. Inside one process a mutex is enough and that
	is what the hub has always used. Across two it is not: both read the same
	journal, both append their own ops, and whichever writes second silently
	erases the other's — no error anywhere, because both writes succeeded. That
	is the lost update the "each device writes only its own journal" invariant
	has always prevented BETWEEN devices, reappearing inside one device id the
	moment the hub runs more than once (docs/hub-load-prd.md Stage 10).

	Implemented for GCS, which is what the managed hub stores in, and for
	file:// under a lock on the directory (local_cas.go — local filesystems
	only). Not for S3 (conditional PutObject is recent and unevenly
	supported), and not for the https:// client — that one talks to a hub,
	and the hub is the process doing the conditional write.
*/
type ConditionalPutter interface {
	// GetVersioned reads an object and reports the version it was at, so a
	// later PutIf can say "only if this has not moved".
	GetVersioned(ctx context.Context, key string) (io.ReadCloser, Version, error)
	// PutIf writes only if the object is still at expect, and reports the
	// version it wrote. ErrVersionMismatch means somebody else got there.
	PutIf(ctx context.Context, key string, r io.Reader, size int64, expect Version) (Version, error)
}

// CreateOnlyPutter is the narrower half of ConditionalPutter: write an object
// only if none exists, ErrVersionMismatch otherwise. It is enough for a value
// created once and never changed (the hub's frame-token key) and is what S3's
// If-None-Match: * offers. A store without it answers with an error, never a
// silent overwrite.
type CreateOnlyPutter interface {
	PutIfAbsent(ctx context.Context, key string, r io.Reader, size int64) error
}

// IsNotExist reports whether err means "no such object", across backends that
// each spell it differently (GCS has its own sentinel, a file backend uses
// os.ErrNotExist). One place, so a caller does not have to know which backend
// it is holding to tell "absent" from "broken" — and getting that wrong means
// treating a transient failure as an empty journal.
func IsNotExist(err error) bool {
	return err != nil && (errors.Is(err, os.ErrNotExist) || errors.Is(err, gcs.ErrObjectNotExist))
}

// ReadEvent is one agent file read reported to the hub for its read heatmap.
type ReadEvent struct {
	Path string `json:"path"`
	// Session is the agent session the read happened in, so the hub can join
	// a run's reads to the writes journal.Op.Session carries. A client string
	// — the hub pins each recorded row to the device it validated, never to
	// anything in this body (see handleReadReport).
	Session string    `json:"session,omitempty"`
	Time    time.Time `json:"time,omitzero"`
}

// Scope is what one account may do inside one project, as the hub sees it.
// Only ReadOnly is carried: a prefix the caller may not READ at all is
// deliberately not reported, because naming it would hand every member of a
// project the name of every hidden folder. See docs/folder-permissions-prd.md.
type Scope struct {
	// Tag identifies this account's current visibility. It changes whenever
	// what this account can see does, and only then.
	Tag string `json:"scope"`
	// ReadOnly are slash-terminated prefixes this device may sync down but
	// must never journal a change to.
	ReadOnly []string `json:"readonly"`
	// Deny are slash-terminated prefixes this account may not read at all.
	// The hub sends no ops for them, so nothing materializes there; this list
	// exists so the device also never JOURNALS anything a local file at such a
	// path would otherwise produce — which the hub would refuse, wedging the
	// device's whole journal. See the note on handleProjectScope for the
	// disclosure this represents and why there is no alternative.
	Deny []string `json:"deny"`
}

// Scoper is the optional "what may I write here?" capability, in the PutSigner
// mold. A hub knows about folder permissions; a raw object store has no
// account to answer for, so the object-store backends simply do not implement
// it and nothing is restricted — which is right, since a device talking
// straight to a bucket already holds credentials for all of it.
type Scoper interface {
	Scope(ctx context.Context) (Scope, error)
}

// ErrNoScope is Scope's answer from a hub too old to have folder permissions.
// Distinct from a transport error on purpose: "this hub has no opinion" means
// sync everything, "the hub is unreachable" means keep the last answer.
var ErrNoScope = errors.New("this server does not report project scope")

// ReadReporter is the optional read-telemetry capability, in the PutSigner
// mold: backends that sync through a hub report the device's agent reads so
// the heat view can split human from agent traffic. Object-store backends
// simply don't implement it — there is no hub to tell.
// The read kinds a client may report. They mirror internal/webapp's own
// constants; duplicated rather than imported because remote must not depend
// on the server package it talks to.
const (
	ReadKindAgent = "agent"
	ReadKindHuman = "human"
)

type ReadReporter interface {
	// ReportReads sends queued reads. kind is "" or "agent" for device
	// traffic (the actor is this device) and "human" for a person reading in
	// a viewer (the actor is the signed-in account, resolved by the hub).
	ReportReads(ctx context.Context, kind string, reads []ReadEvent) error
}

// Grepper is the optional hub-side search capability, in the ReadReporter
// mold: a hub greps file content it holds so a lazy device need not download
// it first. Object stores do not implement it.
type Grepper interface {
	Grep(ctx context.Context, req GrepRequest) (GrepResponse, error)
}

// GrepRequest searches an explicit list of paths (the files the caller does
// not hold locally). The hub scans them in order within a per-request budget
// and reports how many it consumed, so a caller pages by resending the rest —
// a search is never cut silently.
type GrepRequest struct {
	Pattern    string   `json:"pattern"`
	IgnoreCase bool     `json:"ignore_case,omitempty"`
	FilesOnly  bool     `json:"files_only,omitempty"`
	Paths      []string `json:"paths"`
	MaxMatches int      `json:"max_matches,omitempty"`
}

// GrepMatch is one matching line.
type GrepMatch struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

// GrepResponse: Scanned is how many of the request's Paths were searched
// (a prefix of them); the caller resends Paths[Scanned:] for the rest.
// Missing are paths the hub does not hold or the caller may not read;
// Binary and Unreadable were skipped. Total counts every match found, even
// past MaxMatches.
type GrepResponse struct {
	Matches    []GrepMatch `json:"matches"`
	Files      []string    `json:"files"`
	Scanned    int         `json:"scanned"`
	Total      int         `json:"total"`
	Missing    []string    `json:"missing,omitempty"`
	Binary     []string    `json:"binary,omitempty"`
	Unreadable []string    `json:"unreadable,omitempty"`
}

// Watcher is the optional change-notification capability, in the PutSigner
// mold: a hub can tell a device that a peer pushed, so the daemon syncs on the
// news instead of waiting out its remote interval. Object-store backends
// simply don't implement it — a bucket has nobody to do the telling, and the
// daemon keeps polling exactly as it does today.
//
// The channel carries no payload on purpose. The only question the daemon asks
// is "is it worth talking to the remote now", and the answer to a burst of
// changes is one cycle, not one per change — so an implementation coalesces
// and the daemon can never fall behind the stream. A closed channel means the
// notification path is gone (hub down, connection dropped, an older hub with
// no such route): callers fall back to polling and may re-dial. It is an
// accelerator, never a correctness input — nothing may depend on a signal
// arriving, because for most backends none ever will.
type Watcher interface {
	Watch(ctx context.Context) (<-chan struct{}, error)
}

// StreamLiveness is a Watcher that can tell a quiet stream from a dead one:
// the hub sends keepalives on an idle stream, so a recent frame of any kind
// means announcements would still be getting through.
type StreamLiveness interface {
	StreamFrame() time.Time
}

// AnnounceNotifier is a Watcher that reports each announcement as it reads it,
// on the stream's own goroutine and before the wakeup is queued, so whatever
// the announcement invalidates is invalidated before anything can act on the
// wakeup or miss it. The stream ending is reported the same way, before its
// channel closes: announcements may have been lost with it.
type AnnounceNotifier interface {
	OnAnnounce(func())
}

// Open creates a backend from a remote URL.
func Open(ctx context.Context, raw string) (Backend, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid remote %q: %w", raw, err)
	}
	switch u.Scheme {
	case "file":
		return newLocal(u.Path)
	case "s3":
		return newS3(ctx, u.Host, strings.Trim(u.Path, "/"))
	case "gs":
		return newGCS(ctx, u.Host, strings.Trim(u.Path, "/"))
	case "http", "https":
		return newHTTPBackend(raw)
	default:
		return nil, fmt.Errorf("unsupported remote scheme %q (supported: file://, s3://, gs://, https://)", u.Scheme)
	}
}
