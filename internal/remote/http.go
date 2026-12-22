package remote

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
)

// maxListBytes caps the JSON listing a hub can make a device allocate.
const maxListBytes = 8 << 20

// maxJSONBytes caps every other JSON body a hub answers with. Round 7 bounded
// List and round 8 the journal/blob bodies, but `sign` — the call every blob
// push starts with — and `Exists` still decoded straight off the wire, so the
// hub chose the allocation on the device's hottest path. One constant, applied
// wherever this file decodes the hub.
const maxJSONBytes = 1 << 20

// maxKeySegment bounds one path component of a key the hub names. Listed keys
// become local file paths (syncer.pull → store.JournalPath) and tar member
// names (`bdrive export`); NAME_MAX is 255 everywhere beardrive runs, so a
// longer segment is not a filename, it is an error the OS reports as something
// other than "does not exist" — which is how one listed key hid every peer.
const maxKeySegment = 255

// sharedHTTPTransport pools hub connections across all projects and their
// change streams. It owns no project credentials; doWith attaches those to
// each request. Its lifetime is the process, not any one backend's Close.
var sharedHTTPTransport = func() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 100
	tr.MaxIdleConnsPerHost = 20
	tr.IdleConnTimeout = 90 * time.Second
	tr.ForceAttemptHTTP2 = true
	return tr
}()

// httpBackend syncs one project through a bdrive web server instead of
// talking to an object store. The client device is storage-blind: it only
// knows the server URL and a project id (https://host:4173/p/<project-id>,
// written by `bdrive init`); the storage location and credentials live on
// the server. Blob uploads go directly to the object store through
// short-lived presigned URLs when the server can mint them, and are relayed
// through the server otherwise.
//
// The server exposes the project's store under /api/p/<id>/store/* (list,
// object, exists, sign). Key layout and semantics are identical to any other
// backend, so the whole sync machinery works unchanged.
type httpBackend struct {
	base    string // scheme://host[:port]
	project string
	token   string // device token from `bdrive login`; empty on open servers
	device  config.Device
	hc      *http.Client
	// verifiedBlobs remembers immutable content-addressed objects confirmed
	// present by this backend instance so retry cycles after a partial push
	// failure do not re-query /store/sign and /store/exists for every already
	// verified blob. Bounded by maxVerifiedBlobs so long-lived daemons cannot
	// accumulate unbounded keys.
	verifiedMu    sync.Mutex
	verifiedBlobs map[string]struct{}
	verifiedOrder []string
	noAppend      atomic.Bool
	// lastFrame is when the open change stream last delivered anything,
	// keepalives included (unix nanoseconds, zero when none is open).
	lastFrame atomic.Int64
	// onAnnounce is called for each announcement read; see OnAnnounce.
	onAnnounce atomic.Pointer[func()]

	scopeMu    sync.Mutex
	scopeGen   atomic.Uint64
	scopeValid bool
	scopeVal   Scope
	streamOpen atomic.Bool
}

const scopeStreamAliveFor = 30 * time.Second

func (b *httpBackend) invalidateScope() {
	b.scopeGen.Add(1)
	b.scopeMu.Lock()
	b.scopeValid = false
	b.scopeVal = Scope{}
	b.scopeMu.Unlock()
}

const maxVerifiedBlobs = 16384

// isContentAddressedKey identifies immutable objects whose presence can be
// remembered safely for the life of this backend.
func isContentAddressedKey(key string) bool {
	return strings.HasPrefix(key, "blobs/") || strings.HasPrefix(key, "chunks/")
}

// IsVerified reports whether this backend has already confirmed an immutable
// content-addressed object at the hub. The syncer uses this to avoid opening a
// local blob before a cached remote-presence answer short-circuits Put.
func (b *httpBackend) IsVerified(key string) bool {
	if !isContentAddressedKey(key) {
		return false
	}
	b.verifiedMu.Lock()
	defer b.verifiedMu.Unlock()
	_, ok := b.verifiedBlobs[key]
	return ok
}

func (b *httpBackend) markVerified(key string) {
	if !isContentAddressedKey(key) {
		return
	}
	b.verifiedMu.Lock()
	defer b.verifiedMu.Unlock()
	if b.verifiedBlobs == nil {
		b.verifiedBlobs = make(map[string]struct{})
	}
	if _, exists := b.verifiedBlobs[key]; exists {
		return
	}
	if len(b.verifiedOrder) >= maxVerifiedBlobs {
		oldest := b.verifiedOrder[0]
		b.verifiedOrder = b.verifiedOrder[1:]
		delete(b.verifiedBlobs, oldest)
	}
	b.verifiedBlobs[key] = struct{}{}
	b.verifiedOrder = append(b.verifiedOrder, key)
}

// The id is whatever the hub minted (a UUID today, `p-xxxxxxxx` on older
// hubs), so this only checks the shape of a URL segment — the hub is the
// authority on which ids exist.
var projectPathRe = regexp.MustCompile(`^/p/([A-Za-z0-9._-]{4,64})/?$`)

func newHTTPBackend(raw string) (*httpBackend, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("server remote needs a URL like https://host:4173/p/<project-id>, got %q", raw)
	}
	m := projectPathRe.FindStringSubmatch(u.Path)
	if m == nil {
		return nil, fmt.Errorf("server remote %q has no project (want https://host:4173/p/<project-id>; run `bdrive init`)", raw)
	}
	base := (&url.URL{Scheme: u.Scheme, Host: u.Host}).String()
	dev, _ := config.LoadDevice()
	hc := &http.Client{Transport: sharedHTTPTransport, Timeout: 5 * time.Minute, CheckRedirect: refuseOffOriginRedirect}
	return &httpBackend{base: base, project: m[1], token: deviceToken(base), device: dev, hc: hc}, nil
}

// HasCredential reports whether a sync against raw would carry a credential.
// It is true for any non-hub remote; for an http(s) hub it is false exactly
// when deviceToken would send none — signed out, or signed in to another hub.
func HasCredential(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return true
	}
	return deviceToken((&url.URL{Scheme: u.Scheme, Host: u.Host}).String()) != ""
}

// deviceToken finds this device's credential for the server at base:
// BDRIVE_TOKEN wins (tests, CI), otherwise the token `bdrive login` stored in
// settings — but only for the server it was issued for.
//
// The remote URL comes from a folder's .bdrive/config.json, which travels with
// the folder: without the origin check, a folder someone shares with you
// chooses where your hub credential is sent, plaintext http included. The same
// binding covers `bdrive login <other-hub>`, after which every old mount would
// otherwise ship the new hub's token to the old host.
func deviceToken(base string) string {
	if t := os.Getenv("BDRIVE_TOKEN"); t != "" {
		return t
	}
	s, err := config.LoadSettings()
	if err != nil || s.Token == "" || !sameOrigin(base, s.Server) {
		return ""
	}
	return s.Token
}

// sameOrigin compares scheme+host, the only thing that decides who receives a
// bearer token. A bare host in settings is read as https, which is what
// `bdrive login` writes it as.
//
// The comparison is on the ORIGIN, not on the URL's spelling: the scheme's
// default port, the case of the host and an FQDN's trailing dot all name the
// same server. Comparing url.Host verbatim made "https://hub:443" a different
// server from "https://hub", so the token was silently dropped and every sync
// 401'd forever — and `bdrive login` could not fix it, because it writes the
// same string back. Fail-closed is still the direction: anything that does not
// parse, or has no host, matches nothing.
func sameOrigin(a, b string) bool { return SameOrigin(a, b) }

// SameOrigin is the exported form, for the CLI. It is the one rule that
// decides who may receive this device's bearer token, and it is needed at two
// doors: the sync backend's (here) and `bdrive share`/`init`'s HTTP client
// (cmd/bdrive). It used to be spelled twice — which is exactly how round 7's
// journal-path finding happened — so there is one copy and cmd/bdrive calls it.
func SameOrigin(a, b string) bool {
	x, y := originOf(a), originOf(b)
	return x != "" && x == y
}

func originOf(raw string) string {
	if raw != "" && !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ""
	}
	if strings.Contains(host, ":") { // IPv6 literal
		host = "[" + host + "]"
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host
}

// refuseOffOriginRedirect stops a hub's 3xx from taking this device
// anywhere but the hub itself.
func refuseOffOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if len(via) > 0 && !sameOrigin(req.URL.String(), via[0].URL.String()) {
		// Refused, not followed with a smaller payload. Every endpoint this
		// backend calls is the hub's own store API, where a 3xx is not part of
		// the contract — and following one handed a third-party host this
		// device's id, machine name and OS (and, before round 4, its token:
		// net/http only strips Authorization when the HOSTNAME changes, so a
		// port change, an https->http downgrade or a sibling subdomain kept
		// it).
		return fmt.Errorf("refusing a redirect off %s to %s", via[0].URL.Host, req.URL.Host)
	}
	return nil
}

// do sends the request with this device's credential attached, plus the
// identity headers the server's device registry records for history (name,
// OS; the server observes the IP itself).
//
// It deliberately does NOT set Accept-Encoding. net/http adds `gzip` itself
// whenever the caller has not, and transparently inflates the response — which
// is the entire pull half of transport compression, free and backward
// compatible. Setting the header here turns that off silently: the hub would
// still answer `Content-Encoding: gzip`, nothing would inflate it, and every
// blob would fail its sha check while looking like a corrupt hub.
// ClientVersionHeader identifies the running bdrive CLI release version on HTTP
// hub requests so operators can measure fleet upgrade adoption cleanly.
const ClientVersionHeader = "X-Bdrive-Version"

var clientVersionPtr atomic.Pointer[string]

// SetClientVersion configures the version reported in X-Bdrive-Version and the
// default User-Agent on outbound hub requests.
func SetClientVersion(v string) {
	v = strings.TrimSpace(v)
	clientVersionPtr.Store(&v)
}

func clientVersion() string {
	p := clientVersionPtr.Load()
	if p == nil {
		return ""
	}
	return *p
}

// ApplyClientVersionHeaders sets X-Bdrive-Version and a default User-Agent on
// outbound HTTP requests to a BearDrive hub when SetClientVersion was set.
func ApplyClientVersionHeaders(req *http.Request) {
	if req == nil {
		return
	}
	if v := clientVersion(); v != "" {
		req.Header.Set(ClientVersionHeader, v)
		if req.Header.Get("User-Agent") == "" {
			req.Header.Set("User-Agent", "beardrive/"+v)
		}
	}
}

// PermsCapability is what a client sends to say it understands a hub that
// serves per-account filtered journals: it tracks the scope tag from the store
// listing and re-pulls from zero when it changes. A hub with folder rules
// refuses a client that does not send it, because such a client resumes from a
// byte offset into a stream whose shape it cannot know has moved.
const PermsCapability = "X-Bdrive-Perms"

func (b *httpBackend) do(req *http.Request) (*http.Response, error) {
	return b.doWith(b.hc, req)
}

// doWith is do against a caller-chosen client. It exists for Watch, whose
// stream must not inherit b.hc's whole-request timeout; everything else uses
// do. The headers are the same either way — that is the point of the split.
func (b *httpBackend) doWith(hc *http.Client, req *http.Request) (*http.Response, error) {
	if b.token != "" {
		req.Header.Set("Authorization", "Bearer "+b.token)
	}
	req.Header.Set(PermsCapability, "1")
	ApplyClientVersionHeaders(req)
	if b.device.ID != "" {
		// A journal request already named its device (nameJournalDevice); the
		// name and OS describe this machine either way.
		if req.Header.Get("X-Bdrive-Device") == "" {
			req.Header.Set("X-Bdrive-Device", b.device.ID)
		}
		req.Header.Set("X-Bdrive-Device-Name", b.device.Name)
		req.Header.Set("X-Bdrive-Os", runtime.GOOS+"/"+runtime.GOARCH)
	}
	resp, err := hc.Do(req)
	if err == nil && resp.StatusCode == http.StatusForbidden {
		b.invalidateScope()
	}
	return resp, err
}

var journalKeyRe = regexp.MustCompile(`^journal/([A-Za-z0-9._-]+)\.jsonl$`)

// nameJournalDevice tells the hub which device a journal request is about.
// The hub holds one request to one device's journal — the one-writer
// invariant it can't otherwise check — and a session's device is not
// necessarily this process's identity file (the sync engine only ever writes
// its own journal, so the key is the authority here).
func nameJournalDevice(req *http.Request, key string) {
	if m := journalKeyRe.FindStringSubmatch(key); m != nil {
		req.Header.Set("X-Bdrive-Device", m[1])
	}
}

func (b *httpBackend) endpoint(name string, q url.Values) string {
	s := b.base + "/api/p/" + b.project + "/store/" + name
	if len(q) > 0 {
		s += "?" + q.Encode()
	}
	return s
}

func (b *httpBackend) syncEndpoint(name string, q url.Values) string {
	s := b.base + "/api/p/" + b.project + "/sync/" + name
	if len(q) > 0 {
		s += "?" + q.Encode()
	}
	return s
}

func parseRetryAfter(resp *http.Response, fallback time.Duration) time.Duration {
	raw := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if raw == "" {
		return fallback
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > time.Hour {
			d = time.Hour
		}
		return d
	}
	if t, err := http.ParseTime(raw); err == nil {
		if d := time.Until(t); d > 0 {
			if d > time.Hour {
				d = time.Hour
			}
			return d
		}
	}
	return fallback
}

// httpError turns a non-2xx response into an error carrying the server's
// message. A 403 additionally wraps ErrForbidden; a 409 wraps ErrConflict;
// a 429 wraps ErrRateLimited; a 426 wraps ErrUpgradeRequired.
func httpError(resp *http.Response) error {
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	err := fmt.Errorf("server: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	switch resp.StatusCode {
	case http.StatusForbidden:
		return fmt.Errorf("%w: %w", ErrForbidden, err)
	case http.StatusConflict:
		return &ConflictError{RetryAfter: parseRetryAfter(resp, 60*time.Second), Err: err}
	case http.StatusTooManyRequests:
		return &RateLimitError{RetryAfter: parseRetryAfter(resp, 60*time.Second), Err: err}
	case http.StatusUpgradeRequired:
		return fmt.Errorf("%w: %w", ErrUpgradeRequired, err)
	}
	return err
}

func (b *httpBackend) PushOps(ctx context.Context, device string, ops []journal.Op) (PushOpsResult, error) {
	var res PushOpsResult
	payload, err := json.Marshal(struct {
		Ops []journal.Op `json:"ops"`
	}{Ops: ops})
	if err != nil {
		return res, err
	}
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	if _, err := zw.Write(payload); err != nil {
		return res, err
	}
	if err := zw.Close(); err != nil {
		return res, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.syncEndpoint("push", nil), bytes.NewReader(gzBuf.Bytes()))
	if err != nil {
		return res, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")
	if device != "" {
		req.Header.Set("X-Bdrive-Device", device)
	}
	resp, err := b.do(req)
	if err != nil {
		return res, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && resp.Header.Get("X-Bdrive-Sync") == "" {
		return res, ErrOpSyncUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		return res, httpError(resp)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(&res)
	return res, err
}

func (b *httpBackend) PullOps(ctx context.Context, afterSeq int64, limit int) (PullOpsPage, error) {
	var page PullOpsPage
	q := url.Values{"after_seq": {strconv.FormatInt(afterSeq, 10)}}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.syncEndpoint("pull", q), nil)
	if err != nil {
		return page, err
	}
	resp, err := b.do(req)
	if err != nil {
		return page, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound && resp.Header.Get("X-Bdrive-Sync") == "" {
		return page, ErrOpSyncUnsupported
	}
	if resp.StatusCode != http.StatusOK {
		return page, httpError(resp)
	}
	// Limit pull page to 64 MiB (10k ops JSON is typically ~2-4 MiB).
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&page)
	if err == nil {
		b.scopeMu.Lock()
		staleTag := b.scopeValid && page.ScopeTag != b.scopeVal.Tag
		b.scopeMu.Unlock()
		if staleTag {
			b.invalidateScope()
		}
	}
	return page, err
}

func (b *httpBackend) PullSnapshot(ctx context.Context, afterPath string, limit int) (SyncSnapshotPage, error) {
	var page SyncSnapshotPage
	q := url.Values{}
	if afterPath != "" {
		q.Set("after_path", afterPath)
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.syncEndpoint("snapshot", q), nil)
	if err != nil {
		return page, err
	}
	resp, err := b.do(req)
	if err != nil {
		return page, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotImplemented || (resp.StatusCode == http.StatusNotFound && resp.Header.Get("X-Bdrive-Snapshot") == "") {
		return page, ErrSnapshotUnsupported
	}
	if resp.StatusCode == http.StatusBadRequest && resp.Header.Get("X-Bdrive-Snapshot") != "" && afterPath != "" {
		return page, ErrSnapshotCursorInvalid
	}
	if resp.StatusCode != http.StatusOK {
		return page, httpError(resp)
	}
	// Limit snapshot page to 64 MiB (matching PullOps).
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&page)
	if err == nil {
		b.scopeMu.Lock()
		staleTag := b.scopeValid && page.ScopeTag != b.scopeVal.Tag
		b.scopeMu.Unlock()
		if staleTag {
			b.invalidateScope()
		}
	}
	return page, err
}

func (b *httpBackend) GetHistory(ctx context.Context, req HistoryRequest) (HistoryPage, error) {
	var page HistoryPage
	if req.Path != "" && req.Prefix != "" {
		return page, fmt.Errorf("history request cannot specify both path and prefix")
	}
	q := url.Values{}
	if req.Path != "" {
		q.Set("path", req.Path)
		if req.ExactPath {
			q.Set("exact", "1")
		}
	} else if req.Prefix != "" {
		q.Set("prefix", req.Prefix)
	}
	if req.Limit > 0 {
		q.Set("n", strconv.Itoa(req.Limit))
	}
	if req.Cursor != "" {
		q.Set("cursor", req.Cursor)
	}
	u := b.base + "/api/p/" + b.project + "/history"
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return page, err
	}
	resp, err := b.do(httpReq)
	if err != nil {
		return page, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return page, httpError(resp)
	}
	var wire struct {
		Entries []struct {
			Time     string `json:"time"`
			OpTime   string `json:"op_time"`
			Mtime    string `json:"mtime"`
			Kind     string `json:"kind"`
			Path     string `json:"path"`
			PathRaw  string `json:"path_raw"`
			Size     int64  `json:"size"`
			Blob     string `json:"blob"`
			Prev     string `json:"prev"`
			User     string `json:"user"`
			UserName string `json:"user_name"`
			Author   string `json:"author"`
			Device   struct {
				ID   string `json:"id"`
				Name string `json:"name"`
				OS   string `json:"os"`
			} `json:"device"`
			Note    string `json:"note"`
			Session string `json:"session"`
			Seq     int64  `json:"seq"`
			Lamport int64  `json:"lamport"`
		} `json:"entries"`
		NextCursor  string `json:"next_cursor"`
		CurrentBlob string `json:"current_blob"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&wire); err != nil {
		return page, err
	}
	ops := make([]journal.Op, 0, len(wire.Entries))
	headerCausal := resp.Header.Get("X-Bdrive-History-Order") == "causal"
	headerDisplay := resp.Header.Get("X-Bdrive-History-Display") == "mtime"
	// Require either explicit capability headers (X-Bdrive-History-Order: causal /
	// X-Bdrive-History-Display: mtime) or complete per-entry metadata.
	allEntriesCausal := len(wire.Entries) > 0
	allEntriesDisplay := len(wire.Entries) > 0
	for _, e := range wire.Entries {
		var ts time.Time
		if e.OpTime != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, e.OpTime); err == nil {
				ts = parsed
			}
		}
		if ts.IsZero() || e.Lamport <= 0 {
			allEntriesCausal = false
		}
		if ts.IsZero() && e.Time != "" {
			ts, _ = time.Parse(time.RFC3339Nano, e.Time)
		}
		var mtime time.Time
		if e.Mtime != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, e.Mtime); err == nil {
				mtime = parsed
			}
		}
		if e.OpTime == "" || ts.IsZero() || mtime.IsZero() {
			allEntriesDisplay = false
		}
		kind := e.Kind
		switch kind {
		case "add", "edit", journal.KindPut:
			kind = journal.KindPut
		case journal.KindDelete:
			kind = journal.KindDelete
		}
		ops = append(ops, journal.Op{
			Seq:        e.Seq,
			Lamport:    e.Lamport,
			Time:       ts,
			Mtime:      mtime,
			Device:     e.Device.ID,
			DeviceName: e.Device.Name,
			Author:     e.Author,
			User:       e.User,
			UserName:   e.UserName,
			Kind:       kind,
			Path:       journal.ResolvePathRaw(e.Path, e.PathRaw),
			Blob:       e.Blob,
			Base:       e.Prev,
			Size:       e.Size,
			Note:       e.Note,
			Session:    e.Session,
		})
	}
	page.Ops = ops
	page.NextCursor = wire.NextCursor
	page.CurrentBlob = wire.CurrentBlob
	page.HasCausalOrder = headerCausal || allEntriesCausal
	page.HasDisplayOrder = headerDisplay || allEntriesDisplay
	return page, nil
}

func (b *httpBackend) List(ctx context.Context, prefix string) ([]Object, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		b.endpoint("list", url.Values{"prefix": {prefix}}), nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, httpError(resp)
	}
	var out struct {
		Objects []Object `json:"objects"`
	}
	// Bounded like every other body this package reads (httpError caps at 512
	// bytes): List is the first call of every sync cycle on every device, and
	// the hub alone chooses how much JSON it answers with — including a hub the
	// user was merely handed the URL of. Unbounded, one listing is one
	// allocation of whatever size it likes, again on the next tick.
	//
	// ponytail: 8 MiB is ~95k blob entries. Only `bdrive export` ever lists
	// blobs; a project past that needs a paginated list endpoint, not a bigger
	// cap. Truncation surfaces as a decode error, which is the retry posture.
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxListBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("read listing: %w", err)
	}
	// The hub names its own objects, and the device believes it: these keys
	// become local journal file names (syncer.pull) and tar member names
	// (`bdrive export`). Nothing downstream re-checks the shape, so a hostile
	// or compromised hub would be choosing paths on the victim's disk. Keys
	// that are not keys are dropped rather than fatal — one bad listing must
	// not stop the rest of the project syncing.
	//
	// The rule is journal.SafePath, the repo's single spelling of "a path a
	// stranger named" — already applied at both hub ingest doors and to every
	// peer op path. Spelling it a second time here is exactly how round 7's
	// journal-path finding happened, so this calls it.
	kept := out.Objects[:0]
	for _, o := range out.Objects {
		if !safeListedKey(o.Key) {
			continue
		}
		if o.Size < 0 {
			// Not a size. It is read as a memory bound (syncer.sizeBound) and
			// written straight into a tar header by `bdrive export`.
			o.Size = 0
		}
		kept = append(kept, o)
	}
	return kept, nil
}

// safeListedKey is journal.SafePath plus a length bound per component. SafePath
// refuses control bytes, absolute and non-Clean spellings and `..`; it says
// nothing about length, and length is what turns a key into an open() the OS
// refuses with something that is not IsNotExist.
func safeListedKey(key string) bool {
	if !journal.SafePath(key) {
		return false
	}
	for _, seg := range strings.Split(key, "/") {
		if len(seg) > maxKeySegment {
			return false
		}
	}
	return true
}

func (b *httpBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		b.endpoint("object", url.Values{"key": {key}}), nil)
	if err != nil {
		return nil, err
	}
	resp, err := b.do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, httpError(resp)
	}
	return resp.Body, nil
}

func (b *httpBackend) GetJournalTail(ctx context.Context, key string, offset int64, prefixSHA256 string) (io.ReadCloser, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		b.endpoint("object", url.Values{
			"key": {key}, "offset": {strconv.FormatInt(offset, 10)},
			"prefix_sha256": {prefixSHA256},
		}), nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := b.do(req)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		defer resp.Body.Close()
		return nil, false, httpError(resp)
	}
	appended := resp.StatusCode == http.StatusPartialContent ||
		resp.Header.Get("X-Bdrive-Tail-Offset") == strconv.FormatInt(offset, 10)
	return resp.Body, appended, nil
}

func (b *httpBackend) AppendJournal(ctx context.Context, req JournalAppendRequest) error {
	if b.noAppend.Load() {
		return ErrJournalAppendUnsupported
	}
	key := "journal/" + req.Device + ".jsonl"
	body, compress, err := Compressible(bytes.NewReader(req.Data))
	if err != nil {
		return err
	}
	if compress {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		if _, err := io.Copy(gz, body); err != nil {
			gz.Close()
			return err
		}
		if err := gz.Close(); err != nil {
			return err
		}
		body = bytes.NewReader(buf.Bytes())
	}
	reqHTTP, err := http.NewRequestWithContext(ctx, http.MethodPost,
		b.endpoint("append", url.Values{
			"key": {key}, "prev_size": {strconv.FormatInt(req.PrevSize, 10)},
			"prev_sha256": {req.PrevSHA256},
		}), body)
	if err != nil {
		return err
	}
	reqHTTP.Header.Set("Content-Type", "application/octet-stream")
	nameJournalDevice(reqHTTP, key)
	if compress {
		reqHTTP.Header.Set("Content-Encoding", "gzip")
	}
	resp, err := b.do(reqHTTP)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		b.noAppend.Store(true)
		return ErrJournalAppendUnsupported
	case http.StatusConflict:
		return ErrJournalPrefixMismatch
	}
	if resp.StatusCode >= 300 {
		return fmt.Errorf("append journal: %w", httpError(resp))
	}
	return nil
}

func (b *httpBackend) Exists(ctx context.Context, key string) (bool, error) {
	if b.IsVerified(key) {
		return true, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		b.endpoint("exists", url.Values{"key": {key}}), nil)
	if err != nil {
		return false, err
	}
	resp, err := b.do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, httpError(resp)
	}
	var out struct {
		Exists bool `json:"exists"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(&out); err != nil {
		return false, err
	}
	if out.Exists {
		b.markVerified(key)
	}
	return out.Exists, nil
}

// Put asks the server how to upload this key first: "direct" carries a
// presigned URL and the bytes bypass the server entirely; "server" relays
// them through it. The reader is only consumed once the destination is known.
func (b *httpBackend) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	if b.IsVerified(key) {
		return nil
	}
	plan, err := b.sign(ctx, key, size)
	if err != nil {
		return err
	}
	if plan.Mode == "direct" {
		// "Already stored" is the one boolean that lets push advance its
		// cursor without sending a byte, and the hub writes it. Believed on
		// its own it publishes an op naming content nothing holds — the
		// device never retries, because the op is behind the cursor forever,
		// which breaks "blobs are pushed before the journal". A lying hub
		// cannot be fully caught, but it now has to lie on a SECOND endpoint,
		// and the honest failure (a storage race, a half-deleted object) is
		// caught outright. Unconfirmed means upload, never skip.
		if plan.Exists {
			vctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			ok, err := b.Exists(vctx, key)
			cancel()
			if err == nil && ok {
				return nil
			}
		}
		if plan.URL != "" && directTargetOK(b.base, plan.URL) {
			if err := b.putDirect(ctx, plan, r, size); err != nil {
				return err
			}
			b.markVerified(key)
			return nil
		}
		// No usable destination: relay through the hub, which already holds
		// this device's credential and is the party it chose to trust.
	}
	if err := b.putViaServer(ctx, plan, key, r, size); err != nil {
		return err
	}
	b.markVerified(key)
	return nil
}

// directTargetOK decides whether this device will hand a file's bytes to the
// host a hub named. Round 4 read this as "not a new capability, the hub
// already holds the data" — but at the moment the hub names the destination it
// does NOT hold the data; that is what the upload is for, so one injected sign
// response was an exfiltration channel the hub itself never sees.
//
// The device has nothing local to check a bucket hostname against, so the rule
// it can enforce is transport: a presigned upload goes over TLS, or it does not
// leave this device. S3 and GCS presign https; a plaintext object store must
// relay through the hub instead. The hub's own origin is allowed as-is, since
// that is the party the user already pointed this folder at.
//
// ponytail: transport only. Closing "an https host the hub named" needs a
// device-side storage-host allowlist — a config surface and a product
// decision, not a defense this file can invent.
func directTargetOK(base, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.User != nil {
		return false // credentials in the URL are not part of any presign
	}
	return strings.EqualFold(u.Scheme, "https") || SameOrigin(base, raw)
}

type putPlan struct {
	Mode    string            `json:"mode"`
	Exists  bool              `json:"exists"`
	URL     string            `json:"url"`
	Method  string            `json:"method"`
	Headers map[string]string `json:"headers"`
	// AcceptEncoding is what the hub will accept on the relayed PUT body.
	// Push cannot be unilateral the way pull is: a gzipped body posted to a
	// hub that does not inflate is stored verbatim under the sha256 of its
	// PLAINTEXT — a 400 for a blob, and a silently mis-stored journal. So the
	// client compresses only when the hub says so, and an older hub says
	// nothing at all (absent field → nil → raw). sign() runs before every
	// single put, so this costs no extra round trip and needs no config flag.
	AcceptEncoding []string `json:"accept_encoding"`
}

func (p putPlan) acceptsGzip() bool {
	for _, enc := range p.AcceptEncoding {
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") {
			return true
		}
	}
	return false
}

func (b *httpBackend) sign(ctx context.Context, key string, size int64) (putPlan, error) {
	var plan putPlan
	body, err := json.Marshal(map[string]any{"key": key, "size": size})
	if err != nil {
		return plan, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.endpoint("sign", nil), bytes.NewReader(body))
	if err != nil {
		return plan, err
	}
	req.Header.Set("Content-Type", "application/json")
	nameJournalDevice(req, key)
	resp, err := b.do(req)
	if err != nil {
		return plan, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return plan, httpError(resp)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(&plan)
	return plan, err
}

func (b *httpBackend) putDirect(ctx context.Context, plan putPlan, r io.Reader, size int64) error {
	method := plan.Method
	if method == "" {
		method = http.MethodPut
	}
	req, err := http.NewRequestWithContext(ctx, method, plan.URL, r)
	if err != nil {
		return err
	}
	req.ContentLength = size
	for k, v := range plan.Headers {
		req.Header.Set(k, v)
	}
	resp, err := b.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Deliberately not httpError: this response comes from the object
		// store, not the hub, and its 403 means an expired presigned URL —
		// mapping it to ErrForbidden would park the device in permanent
		// read-only over a transient signing problem.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("direct upload: %s: %s", resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

// putViaServer relays the bytes through the hub, gzipping them when the hub
// advertised that it inflates (plan.AcceptEncoding) and the content is worth
// compressing. putDirect deliberately stays raw: a presigned upload lands in
// the object store under the sha256 of the plaintext, with no hub in the path
// to inflate it, so compressing that leg would corrupt content addressing at
// rest.
func (b *httpBackend) putViaServer(ctx context.Context, plan putPlan, key string, r io.Reader, size int64) error {
	gzipped := false
	if plan.acceptsGzip() {
		probed, worth, err := Compressible(r)
		if err != nil {
			return err
		}
		r, gzipped = probed, worth
	}
	if gzipped {
		pr, pw := io.Pipe()
		src := r
		go func() {
			gz := gzip.NewWriter(pw)
			_, err := io.Copy(gz, src)
			if cerr := gz.Close(); err == nil {
				err = cerr
			}
			pw.CloseWithError(err)
		}()
		r = pr
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		b.endpoint("object", url.Values{"key": {key}}), r)
	if err != nil {
		return err
	}
	nameJournalDevice(req, key)
	req.ContentLength = size
	if gzipped {
		req.Header.Set("Content-Encoding", "gzip")
		// The compressed length is not knowable without compressing twice, so
		// the request goes out chunked. The hub's spool() already treats a -1
		// length as the normal case — it is why it measures the body instead of
		// believing a header.
		req.ContentLength = -1
	}
	resp, err := b.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpError(resp)
	}
	return nil
}

// ReportReads sends queued reads to the hub's read ledger. An empty or
// "agent" kind counts as device traffic (actor = this device); "human" is a
// person reading in a viewer and the hub keys it by the signed-in account.
func (b *httpBackend) ReportReads(ctx context.Context, kind string, reads []ReadEvent) error {
	payload := map[string]any{"reads": reads}
	if kind != "" {
		payload["kind"] = kind
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		b.base+"/api/p/"+b.project+"/reads", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return httpError(resp)
	}
	return nil
}

// maxGrepResponse bounds one hub grep answer: matches are line-clipped by the
// hub and capped by MaxMatches, so this is headroom, not a limit in use.
const maxGrepResponse = 32 << 20

// Grep runs one page of a hub-side search (see GrepRequest).
func (b *httpBackend) Grep(ctx context.Context, in GrepRequest) (GrepResponse, error) {
	var out GrepResponse
	body, err := json.Marshal(in)
	if err != nil {
		return out, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		b.base+"/api/p/"+b.project+"/grep", bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return out, httpError(resp)
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, maxGrepResponse)).Decode(&out)
	if err == nil && (out.Scanned < 0 || out.Scanned > len(in.Paths)) {
		err = fmt.Errorf("hub grep: scanned %d of %d paths", out.Scanned, len(in.Paths))
	}
	return out, err
}

// maxEventLine bounds one line of the hub's event stream. The daemon reads
// this from a server a folder's config chose, so a stream that never sends a
// newline must not be able to grow the process without limit. The frames are
// a few hundred bytes; this is four orders of magnitude of headroom.
const maxEventLine = 1 << 20

// Watch opens the hub's change stream and reports each announcement as one
// wakeup. See remote.Watcher for the contract.
func (b *httpBackend) Watch(ctx context.Context) (<-chan struct{}, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		b.base+"/api/p/"+b.project+"/events", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	// b.hc carries a 5 minute whole-request timeout, which is right for every
	// other call here and fatal for this one: a stream that is working
	// perfectly and simply has nothing to say would be severed on the dot.
	// Same pool and redirect policy — the token must not follow a hub off-origin.
	streamClient := &http.Client{Transport: sharedHTTPTransport, Timeout: 0, CheckRedirect: refuseOffOriginRedirect}
	resp, err := b.doWith(streamClient, req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, httpError(resp)
	}
	b.streamOpen.Store(true)
	b.invalidateScope()
	ch := make(chan struct{}, 1)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		// The stream's end counts as an announcement: whatever it would
		// have carried next is unknown, so nothing it vouched for stands.
		defer func() {
			b.streamOpen.Store(false)
			b.invalidateScope()
			if f := b.onAnnounce.Load(); f != nil {
				(*f)()
			}
		}()
		defer b.lastFrame.Store(0)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 4096), maxEventLine)
		for sc.Scan() {
			b.lastFrame.Store(time.Now().UnixNano())
			// Only data frames are news. Blank separators and ": keepalive"
			// comments are how the stream stays open, not something happening.
			payload, ok := bytes.CutPrefix(sc.Bytes(), []byte("data: "))
			if !ok {
				continue
			}
			var ev struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(payload, &ev) != nil || (ev.Type != "change" && ev.Type != "presence" && ev.Type != "comments") {
				b.invalidateScope()
			}
			// Browser-only presence and comment frames do not change synced files
			// or journals; skipping wakeup avoids needless daemon remote syncs.
			if ev.Type == "presence" || ev.Type == "comments" {
				continue
			}
			if f := b.onAnnounce.Load(); f != nil {
				(*f)()
			}
			// Coalesce: a buffer of one means a burst of pushes costs one
			// cycle, and a daemon busy syncing never makes the hub's writer
			// block behind it.
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}()
	return ch, nil
}

// OnAnnounce sets the function called for each announcement the change stream
// reads. See remote.AnnounceNotifier.
func (b *httpBackend) OnAnnounce(f func()) {
	b.onAnnounce.Store(&f)
}

// StreamFrame reports when the open change stream last delivered a frame,
// keepalives included; zero when no stream is open. See remote.StreamLiveness.
func (b *httpBackend) StreamFrame() time.Time {
	if n := b.lastFrame.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// Scope asks the hub what this account may write in this project. A hub that
// predates folder permissions answers 404, which is reported as ErrNoScope so
// the caller can tell "this hub has no opinion" from "the hub is unreachable"
// — the first means sync everything, the second means keep the last answer.
func (b *httpBackend) Scope(ctx context.Context) (Scope, error) {
	streamAlive := func() bool {
		if !b.streamOpen.Load() {
			return false
		}
		sf := b.StreamFrame()
		return !sf.IsZero() && time.Since(sf) < scopeStreamAliveFor
	}
	if streamAlive() {
		b.scopeMu.Lock()
		valid := b.scopeValid
		cached := b.scopeVal
		b.scopeMu.Unlock()
		if valid {
			return cached, nil
		}
	}
	gen := b.scopeGen.Load()
	var sc Scope
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		b.base+"/api/p/"+b.project+"/scope", nil)
	if err != nil {
		return sc, err
	}
	resp, err := b.do(req)
	if err != nil {
		return sc, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return sc, ErrNoScope
	}
	if resp.StatusCode != http.StatusOK {
		return sc, httpError(resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&sc); err != nil {
		return sc, err
	}
	if streamAlive() && b.scopeGen.Load() == gen {
		b.scopeMu.Lock()
		if b.scopeGen.Load() == gen && streamAlive() {
			b.scopeVal = sc
			b.scopeValid = true
		}
		b.scopeMu.Unlock()
	}
	return sc, nil
}

// Close leaves the process-wide connection pool intact for sibling projects.
// Watch streams are owned by their caller's context, not this backend.
func (b *httpBackend) Close() error { return nil }
