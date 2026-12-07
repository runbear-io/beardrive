// Package webapp serves the bdrive web server: a browsable web view of
// synced files (file tree reconstructed from the journals, rendered
// markdown, downloads), browser uploads, and — in hub mode — the sync API
// that lets storage-blind client devices sync whole projects through this
// server.
//
// Two modes:
//
//   - single-volume: Source is set (a DirSource for a plain folder, or a
//     RemoteSource in tests); the classic viewer.
//   - hub: Root + Projects are set; the server hosts many projects, each a
//     volume stored under <root>/<project-id>/ in the object store, managed
//     by a file-backed project registry.
//
// The client — browser or syncing device — is deliberately told nothing
// about the storage: no remote URL, bucket, or credentials ever appear in an
// API response.
package webapp

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	goredis "github.com/redis/go-redis/v9"
	"github.com/reearth/ygo/cluster"
	ygows "github.com/reearth/ygo/provider/websocket"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/secrets"
	"github.com/runbear-io/beardrive/internal/templates"
)

// all:, not a bare `static` — a bare embed silently skips every file whose
// name begins with `_` or `.`, and Vite names shared chunks after the module
// they came from (`_commonjsHelpers-<hash>.js` is the first one this build
// produces). The miss is invisible at build time and total at runtime: the
// chunk 404s, the SPA fallback answers with index.html, and the browser
// refuses the whole entry over its MIME type — a blank app, not a degraded one.
//
//go:embed all:static
var staticFiles embed.FS

// Source supplies the file set and content of one volume. Implementations:
// RemoteSource (a beardrive remote) and DirSource (a plain local folder).
type Source interface {
	Files(ctx context.Context) (map[string]FileInfo, error)
	Open(ctx context.Context, path string, fi FileInfo) (io.ReadCloser, error)
}

// Server renders volumes as a website and, in hub mode, brokers sync for
// client devices.
type Server struct {
	// Single-volume mode: serve exactly this source.
	Source Source
	Volume string // display only

	// Hub mode (when Root is set): many projects on one storage root.
	Root     remote.Backend
	Projects *ProjectDB

	// Device identifies this server in ops it journals for browser uploads.
	Device  Identity
	Refresh time.Duration
	Upload  UploadConfig
	// Auth, when set, gates the whole API behind sign-in. Nil means the
	// historical trusted-network behavior: no accounts, everyone welcome.
	Auth AuthProvider
	// Devices, when set, records what the server observes about syncing
	// devices (name, OS, public IP, last activity) for history.
	Devices *DeviceRegistry
	// Shares, when set, enables public share links (/s/<token>).
	Shares *ShareDB
	// MCP, when set, serves the agent door at /mcp plus its OAuth endpoints.
	// Nil means the hub has no MCP surface at all — not an unauthenticated
	// one. See MCPConfig.
	MCP *MCPAuth
	// apiMux is this server's own handler, kept so MCP tools can re-enter it
	// as internal clients (mcp.go). Set by Handler; nil before it is called.
	apiMux http.Handler
	// One mutex per (project, path) so a check-then-write on a file cannot
	// interleave with another request's. See lockPath.
	pathLocks sync.Map
	// The document server, built on first use. See ycollab.go.
	yOnce sync.Once
	y     *ygows.Server
	// Live co-editing rooms, so a snapshot can find the document ygo handed
	// us when the room was created. See ycollab.go.
	roomOnce sync.Once
	roomReg  *roomRegistry
	// Collab is how co-editing crosses hub processes. See collab_relay.go.
	Collab CollabConfig
	// collabRelay carries document updates between processes; nil means
	// one process holds each document (lease.go).
	collabRelay cluster.Relay
	// collabRedis, collabFlushSub, and collabFlushRooms power the direct B->A
	// Redis flush/sync RPC when Co-editing runs across multiple hub instances.
	collabRedis      *goredis.Client
	collabFlushStop  func()
	collabFlushMu    sync.Mutex
	collabFlushSub   *goredis.PubSub
	collabFlushRooms map[string]bool
	// collabMu protects the process-lifetime collab context and the caller
	// context exposed only while Close is tearing rooms down.
	collabMu      sync.Mutex
	collabBG      context.Context
	collabCancel  context.CancelFunc
	collabClosing context.Context
	// This process's name on a room lease (lease.go).
	nodeOnce sync.Once
	node     string

	// Review comments (comments.go), built on first use.
	commentsOnce sync.Once
	comments     *commentCache

	mcpOnce sync.Once
	mcpSrv  *mcp.Server // the tool registry, built once (see mcpServer)

	// Signing key for frame tokens, loaded on first use (frame.go).
	frameMu  sync.Mutex
	frameKey []byte
	// Reads, when set, aggregates read telemetry (viewer, share, and agent
	// reads) for the heat API. Nil means read tracking is off.
	Reads *ReadLedger
	// Data, when set, indexes the JSON and Markdown frontmatter of projects
	// whose Data setting is on, for /data/query (dataindex.go). Nil means the
	// hub answers data queries with 404.
	Data *DataIndex
	// Apps, when set, enables app principals and their bda_ keys (apps.go).
	Apps          *AppDB
	dataState     sync.Map // project id -> *dataProject
	dataLimitOnce sync.Once
	dataLimit     *rateLimiter
	dataBootOnce  sync.Once
	// routes is what Handler registered, filled in by Handler itself. Read
	// through APIRoutes; see recordingMux for why it is captured at all.
	routes []string
	// Dir, when set, walls projects off by organization membership and owns
	// every org read and write the hub performs. LocalDirectory is the
	// built-in implementation; a managed deployment supplies its own so that
	// orgs come from the same place identities do. Nil means single-volume
	// mode: no orgs, every authenticated request passes.
	Dir Directory
	// Quota, when set, enforces plan limits (managed deployments). Nil
	// means UnlimitedQuota: the open-source server never says no.
	Quota QuotaProvider
	// Billing, when set, surfaces a billing entry in the frontend's account
	// menu: the billing page URL plus the signed-in user's current plan name
	// (/api/config `billing`). The OSS hub has no billing; managed
	// deployments plug this in. Nil — or ok=false for a user with no org —
	// hides the entry. The mirror of the Quota seam: Quota enforces the
	// plan, Billing displays it.
	Billing func(email string) (plan, url string, ok bool)
	// Analytics, when its Key is set, tells the frontend to load PostHog
	// (/api/config `analytics`). The third managed-deployment seam beside
	// Quota and Billing, and deliberately server-supplied rather than
	// bundled: with no key the OSS frontend ships no analytics code and
	// makes no third-party request, so a self-hosted hub cannot phone home
	// even by accident.
	Analytics AnalyticsConfig
	// ShareRPM is the per-IP request rate on public share links (/s/*);
	// 0 means DefaultShareRPM.
	ShareRPM int
	// Desktop marks the loopback sidecar posture (`bdrive desktop`): this
	// server fronts the machine's own local volume stores, not a hub. Every
	// project resolves to PermRead for every caller — the desktop viewer is
	// read-only and the existing perm machinery is the one gate — and
	// /api/config carries desktop:true plus reads.enabled (heat is proxied to
	// the hub by the desktop command, not served by a local ledger).
	Desktop bool
	// ReportRead, when set, is handed every viewer read this server serves.
	// It exists for the desktop sidecar: that server answers the viewer routes
	// from local state and keeps no ledger, so a person reading a file in the
	// Mac app reached no ledger at all while the same file opened in the web
	// app counted. The hook lets the sidecar forward the read to the project's
	// hub as human traffic. Nil on a hub, where Reads records it directly.
	// Must not block: it is called on the request path.
	ReportRead func(project, path string)
	// DesktopMe, when set alongside Desktop, supplies the signed-in account
	// for /api/config `me` — the desktop has no Auth provider, its session
	// is the device's saved sign-in (settings.json), which the tray can
	// change at runtime, hence a func rather than a field.
	DesktopMe func() (email, name string)

	// TrustProxy honors X-Forwarded-For from ANY peer. Only needed for a
	// proxy on a public address: a proxy on loopback or a private network is
	// already trusted without it (see clientIP). Setting it on a directly-
	// reachable hub lets any client pick its own rate-limit bucket.
	TrustProxy bool

	xffWarnOnce sync.Once
	// unboundOnce logs, at most once, that this hub refused a journal write
	// while holding no device binding at all — the signature of a provider that
	// never calls the binder. See ownJournal.
	unboundOnce  sync.Once
	shareLimOnce sync.Once
	shareLim     *rateLimiter
	authLimOnce  sync.Once
	authLim      *rateLimiter

	volOnce sync.Once
	vol     *volume

	volsMu sync.Mutex
	vols   map[string]*volume // hub mode: per-project, keyed by project id

	// evStop / StreamMaxAge: StreamMaxAge overrides the default 45m SSE stream
	// lifetime when positive (always kept strictly below Cloud Run's 3600s limit).
	StreamMaxAge time.Duration
	evOnce       sync.Once
	ev           *eventHub // live change fan-out (events.go)

	// Revision names the running hub revision (e.g. K_REVISION on Cloud Run).
	// Empty disables cross-revision rollout-overlap detection and drain.
	Revision string
	// Rollout drain timing overrides for tests; zero uses production defaults.
	DrainPollInterval time.Duration
	DrainConfirmDelay time.Duration
	DrainQuietWindow  time.Duration
	DrainActiveTTL    time.Duration
	DrainGrace        time.Duration

	rolloutMu          sync.Mutex
	rolloutDraining    bool
	rolloutDrainCh     chan struct{}
	rolloutStarted     bool
	rolloutStopped     bool
	rolloutCancel      context.CancelFunc
	rolloutLastTraffic atomic.Int64 // UnixNano of last real non-stream request on this instance
	rolloutBeatCh      chan struct{}
	rolloutBeatOnce    sync.Once
	rolloutBeatPending atomic.Bool
	rolloutBeatLastNS  atomic.Int64
	rolloutWG          sync.WaitGroup

	presOnce sync.Once
	pres     *presenceHub // who is looking at what (presence.go)

	resMu          sync.Mutex
	resGen         uint64
	grants         []grant // outstanding presigned upload reservations (reserve.go)
	resFlight      singleflight.Group
	grantSweepOnce sync.Once

	// Ops persists the authoritative per-project op log and materialized tables.
	// Optional in unit tests: when nil in non-Desktop Hub mode, Server opens a
	// temporary SQLite OpStore lazily and closes it in Server.Close.
	Ops      *OpStore
	opsOnce  sync.Once
	opsOwned *OpStore
	opsDir   string

	// joinMu serializes invite redemption: the seat check reads the member
	// count and the join adds to it, and two clicks on the same link at the
	// same moment would otherwise both see the last seat free.
	// ponytail: one hub-wide lock; redemption is a rare, human-paced request —
	// make it per-org if that ever stops being true.
	joinMu sync.Mutex

	archMu     sync.Mutex
	arch       map[string]*archiveEntry
	archClosed bool
	bgWG       sync.WaitGroup

	wikiLinkCache      sync.Map // blob SHA -> bool (whether rendered HTML has href="wiki:")
	wikiLinkCacheCount atomic.Int64
	testWikiHook       func(stage string) error
}

func (s *Server) requirePostgresOpStore() {
	if s != nil && !s.Desktop && s.Root != nil && s.Projects != nil && s.Data != nil && s.Data.d == dialectPostgres && s.Ops == nil {
		panic("beardrive: postgres server requires Server.Ops (*OpStore); refusing ephemeral SQLite fallback")
	}
}

func (s *Server) opStore() *OpStore {
	if s == nil || s.Desktop || s.Root == nil || s.Projects == nil {
		return nil
	}
	if s.Ops != nil {
		return s.Ops
	}
	s.requirePostgresOpStore()
	s.opsOnce.Do(func() {
		dir, err := os.MkdirTemp("", "bdrive-ops-*")
		if err != nil {
			log.Printf("beardrive: create temp opstore dir: %v", err)
			return
		}
		ops, err := OpenOpStore("sqlite", filepath.Join(dir, "ops.db"))
		if err != nil {
			_ = os.RemoveAll(dir)
			log.Printf("beardrive: open temp opstore: %v", err)
			return
		}
		s.opsDir = dir
		s.opsOwned = ops
	})
	return s.opsOwned
}

var (
	archiveDebounce = 2 * time.Second
	archiveMaxWait  = 30 * time.Second
)

type archiveEntry struct {
	timer   *time.Timer
	firstAt time.Time
	running bool
	dirty   bool
	be      remote.Backend
}

func (s *Server) scheduleArchive(project string, be remote.Backend) {
	ops := s.opStore()
	if ops == nil || be == nil || project == "" {
		return
	}
	s.archMu.Lock()
	defer s.archMu.Unlock()
	if s.archClosed || s.collabContext().Err() != nil {
		return
	}
	if s.arch == nil {
		s.arch = map[string]*archiveEntry{}
	}
	ent := s.arch[project]
	if ent == nil {
		ent = &archiveEntry{}
		s.arch[project] = ent
	}
	ent.be = be
	if ent.running {
		ent.dirty = true
		return
	}
	now := time.Now()
	if ent.timer != nil {
		if now.Sub(ent.firstAt) < archiveMaxWait {
			ent.timer.Reset(archiveDebounce)
		}
		return
	}
	ent.firstAt = now
	ent.timer = time.AfterFunc(archiveDebounce, func() { s.runArchive(project, ops) })
}

func (s *Server) runArchive(project string, ops *OpStore) {
	s.archMu.Lock()
	ent := s.arch[project]
	if s.archClosed || s.collabContext().Err() != nil || ent == nil || ent.running {
		if ent != nil {
			ent.timer = nil
			if !ent.running {
				delete(s.arch, project)
			}
		}
		s.archMu.Unlock()
		return
	}
	ent.timer = nil
	ent.running = true
	ent.dirty = false
	be := ent.be
	s.bgWG.Add(1)
	s.archMu.Unlock()

	defer func() {
		s.archMu.Lock()
		if ent := s.arch[project]; ent != nil {
			ent.running = false
			if ent.dirty && !s.archClosed && s.collabContext().Err() == nil {
				ent.dirty = false
				ent.firstAt = time.Now()
				ent.timer = time.AfterFunc(archiveDebounce, func() { s.runArchive(project, ops) })
			} else {
				delete(s.arch, project)
			}
		}
		s.archMu.Unlock()
		s.bgWG.Done()
	}()

	ctx, cancel := context.WithTimeout(s.collabContext(), 30*time.Second)
	defer cancel()
	for {
		n, err := ops.ArchiveBatch(ctx, project, be, 1000)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("beardrive: archive batch %s: %v", project, err)
			return
		}
		if n < 1000 {
			return
		}
	}
}

func (s *Server) stopArchiveTimers() {
	s.archMu.Lock()
	defer s.archMu.Unlock()
	s.archClosed = true
	for project, ent := range s.arch {
		if ent.timer != nil {
			ent.timer.Stop()
			ent.timer = nil
		}
		if !ent.running {
			delete(s.arch, project)
		}
	}
}

// UploadConfig controls whether and how clients may write.
type UploadConfig struct {
	Enabled bool
	// TTL bounds the lifetime of presigned direct-upload URLs.
	TTL time.Duration
}

// AnalyticsConfig points the frontend at a PostHog project. The key is a
// public write-only project token, not a credential — it is served to signed-
// out visitors too, because the app shell loads before login.
type AnalyticsConfig struct {
	Key  string // PostHog project key; empty disables analytics entirely
	Host string // PostHog API host; empty means DefaultAnalyticsHost
}

// DefaultAnalyticsHost is PostHog's US cloud ingestion host.
const DefaultAnalyticsHost = "https://us.i.posthog.com"

// Endpoint is Host with the default applied. Exported because the same
// config drives more than the app shell in a managed deployment (the cloud
// module's marketing pages render their own loader from it).
func (a AnalyticsConfig) Endpoint() string {
	if a.Host != "" {
		return a.Host
	}
	return DefaultAnalyticsHost
}

// DefaultUploadTTL is used when UploadConfig.TTL is unset: long enough for a
// slow upload, short enough that a leaked URL goes stale quickly.
const DefaultUploadTTL = 15 * time.Minute

func (c UploadConfig) ttl() time.Duration {
	if c.TTL > 0 {
		return c.TTL
	}
	return DefaultUploadTTL
}

// FileInfo is the resolved state of one path: content identity (Blob doubles
// as the ETag), plus provenance where the source knows it.
type FileInfo struct {
	Blob string
	Size int64
	Time time.Time
	// Link is the target of a symbolic link, verbatim. When set the entry has
	// no Blob and no content: the viewer shows the link and its target and
	// never resolves it, so a link pointing outside the project serves nothing.
	Link string
	// User/UserName are the signed-in account behind the change; Author is
	// the git/OS identity an offline device falls back to. History renders
	// the account and falls back to Author, so the viewer needs all three
	// to give the same answer — see whoChanged() in the frontend.
	User     string
	UserName string
	Author   string
	Device   string
	// The rest of the replay-order key of the op that produced this state
	// (journal.Less), beside Time, Blob and Size above. A derived index keys
	// its rows on it (dataindex.go) so that a fold older than the one a row
	// came from can never write over it. Set by foldFiles; zero elsewhere.
	Lamport  int64
	Seq      int64
	DeviceID string
	Mode     uint32
}

// winOp is the op that produced fi at path, as far as journal.Less reads it.
func (fi FileInfo) winOp(path string) journal.Op {
	return journal.Op{
		Lamport: fi.Lamport, Time: fi.Time, Device: fi.DeviceID, Seq: fi.Seq,
		Kind: journal.KindPut, Path: path, Blob: fi.Blob, Size: fi.Size, Mode: fi.Mode,
	}
}

// volume is one browsable/syncable file set: a source plus its snapshot
// cache. File listings are cached for refresh between fetches; if the source
// becomes unreachable, the last good snapshot keeps being served.
type volume struct {
	source  Source
	refresh time.Duration

	mu   sync.Mutex
	snap *snapshot
	at   time.Time
	// gen numbers every rebuild as it starts, and snapGen is the one that
	// produced snap: a rebuild that finishes after a newer one has landed is
	// dropped rather than put back over it. staleThrough is the last gen
	// that started before the latest invalidate: its listing may predate that
	// write, so it is installed without counting as fresh.
	gen, snapGen, staleThrough uint64
	// covers is how many device pushes (accepted) had been counted when the
	// listing in snap started loading: snap includes all of them.
	covers    uint64
	snapSeq   int64
	snapRev   int64
	treeMu    sync.Mutex
	treeCache map[treeCacheKey]*treeCacheEntry
	treeTick  uint64

	// unseen is the negative cache for causal receipts (see snapshotWithReceipts): a
	// receipt a fresh fold still did not contain is not refolded for again
	// until receiptMissCooldown passes, so a forged one cannot turn every
	// request into a storage List.
	unseenMu sync.Mutex
	unseen   map[string]time.Time
	// shareMiss is the same negative cache for share links (guarded by
	// unseenMu): a /s/<token> whose file a fresh fold still lacks is not
	// refolded for again until receiptMissCooldown passes, so a link to a
	// deleted file cannot buy a storage List per anonymous hit.
	shareMiss map[string]time.Time

	// Background rebuilds requested by refreshThen. bgDone holds the callbacks
	// waiting for a rebuild that starts after they were queued.
	bgMu      sync.Mutex
	bgRunning bool
	bgDone    []func()
	// accepted counts device pushes, from the moment each is stored.
	accepted uint64
}

type treeCacheKey struct {
	gen  uint64
	tag  string
	slim bool
}

type treeCacheEntry struct {
	enc  *encodedJSON
	used uint64
}

type snapshot struct {
	gen         uint64
	seq, rev    int64
	hasOpsState bool
	files       map[string]FileInfo
	// moves is the derived rename index (see moves.go), cached with the
	// listing it was replayed alongside, or loaded lazily via movesLoader on
	// S2 hubs so cold /tree reads never scan project_move_halves unless needed.
	moves       moveIndex
	movesMu     sync.Mutex
	movesLoaded bool
	movesLoader func(context.Context) (moveIndex, error)
	// cov reports which journal ops this listing folded in, per device, so a
	// causal receipt (see snapshotWithReceipts) can be checked without storage. Nil for a
	// source with no journals: every receipt then counts as covered.
	cov *seqCoverage

	// tree holds the encoded /tree answer for callers who may see every file,
	// keyed by the slim flag. A snapshot never changes once built, so neither
	// does its tree, and building, hashing and compressing several MB of JSON
	// was nearly all of what the endpoint cost a large project per request.
	treeMu sync.Mutex
	tree   map[bool]*encodedJSON
}

func (s *snapshot) moveIndex(ctx context.Context) (moveIndex, error) {
	if s.movesLoader == nil {
		return s.moves, nil
	}
	s.movesMu.Lock()
	defer s.movesMu.Unlock()
	if s.movesLoaded {
		return s.moves, nil
	}
	m, err := s.movesLoader(ctx)
	if err != nil {
		return nil, err
	}
	s.moves = m
	s.movesLoaded = true
	return m, nil
}

// encodedJSON is a response body encoded once: plain, gzipped, and its ETag.
type encodedJSON struct {
	body, gz []byte
	etag     string
}

func encodeJSON(v any) (*encodedJSON, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var gz bytes.Buffer
	zw, err := gzip.NewWriterLevel(&gz, gzip.BestSpeed)
	if err != nil {
		zw = gzip.NewWriter(&gz)
	}
	if _, err := zw.Write(body); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(body)
	return &encodedJSON{body: body, gz: gz.Bytes(), etag: `"` + hex.EncodeToString(sum[:16]) + `"`}, nil
}

// fullTree is the tree of every file in the snapshot, encoded once.
func (s *snapshot) fullTree(slim bool) (*encodedJSON, error) {
	s.treeMu.Lock()
	defer s.treeMu.Unlock()
	if enc := s.tree[slim]; enc != nil {
		return enc, nil
	}
	tree := buildTree(s.files, slim)
	enc, err := encodeJSON(tree)
	if err != nil {
		return nil, err
	}
	if s.tree == nil {
		s.tree = map[bool]*encodedJSON{}
	}
	s.tree[slim] = enc
	return enc, nil
}

// MoveSource is a Source that can also report where its files came from.
// Optional, like Uploader: implementing it keeps the replay ONE pass, so the
// move index costs no extra journal read.
type MoveSource interface {
	FilesWithMoves(context.Context) (map[string]FileInfo, moveIndex, error)
}

func (v *volume) snapshot(ctx context.Context) (*snapshot, error) {
	return v.snapshotCovering(ctx, 0)
}

// snapshotCovering is snapshot that also rebuilds when the cached one does not
// include the first want device pushes. Concurrent callers wait on mu, so one
// rebuild answers all of those that asked before it started.
func (v *volume) snapshotCovering(ctx context.Context, want uint64) (*snapshot, error) {
	snap, _, err := v.snapshotCoveringFresh(ctx, want)
	return snap, err
}

// snapshotCoveringFresh reports a stale fallback separately so derived state
// cannot mistake a storage outage for a successful refresh.
func (v *volume) snapshotCoveringFresh(ctx context.Context, want uint64) (*snapshot, bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var opsSeq, opsRev int64
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(ctx, rs.project, rs.Backend); err != nil {
			if v.snap != nil {
				return v.snap, true, nil
			}
			return nil, false, err
		}
		var err error
		opsSeq, opsRev, err = rs.ops.ProjectState(ctx, rs.project)
		if err == nil && v.snap != nil && v.snapSeq == opsSeq && v.snapRev == opsRev && v.covers >= want {
			return v.snap, false, nil
		}
	} else if v.snap != nil && time.Since(v.at) < v.refresh && v.covers >= want {
		return v.snap, false, nil
	}
	v.gen++
	gen, acc := v.gen, v.acceptedNow()
	files, moves, cov, loadedSeq, loadedRev, loadedOK, err := v.loadState(ctx)
	if err != nil {
		if v.snap != nil {
			return v.snap, true, nil // readers may serve stale; indexes must stay behind
		}
		return nil, false, err
	}
	if loadedOK {
		v.installState(files, moves, cov, gen, acc, loadedSeq, loadedRev, true)
		v.snapSeq, v.snapRev = loadedSeq, loadedRev
	} else if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		v.installState(files, moves, cov, gen, acc, opsSeq, opsRev, true)
		v.snapSeq, v.snapRev = opsSeq, opsRev
	} else {
		v.installState(files, moves, cov, gen, acc, 0, 0, false)
	}
	return v.snap, false, nil
}

func (v *volume) acceptedNow() uint64 {
	v.bgMu.Lock()
	defer v.bgMu.Unlock()
	return v.accepted
}

func (v *volume) load(ctx context.Context) (map[string]FileInfo, moveIndex, *seqCoverage, error) {
	files, moves, cov, _, _, _, err := v.loadState(ctx)
	return files, moves, cov, err
}

func (v *volume) newMoveLoader() func(context.Context) (moveIndex, error) {
	rs, ok := v.source.(*RemoteSource)
	if !ok || rs.ops == nil {
		return nil
	}
	return func(ctx context.Context) (moveIndex, error) {
		return rs.ops.MoveIndex(ctx, rs.project)
	}
}

func (v *volume) loadState(ctx context.Context) (map[string]FileInfo, moveIndex, *seqCoverage, int64, int64, bool, error) {
	if rs, ok := v.source.(*RemoteSource); ok {
		return rs.filesMovesCoverageState(ctx, false)
	}
	if ms, ok := v.source.(MoveSource); ok {
		files, moves, err := ms.FilesWithMoves(ctx)
		return files, moves, nil, 0, 0, false, err
	}
	files, err := v.source.Files(ctx)
	return files, nil, nil, 0, 0, false, err
}

// install makes a rebuild the current snapshot unless a newer one already is.
// Callers hold mu.
func (v *volume) install(files map[string]FileInfo, moves moveIndex, cov *seqCoverage, gen, acc uint64) {
	v.installState(files, moves, cov, gen, acc, 0, 0, false)
}

// installState is install carrying optional S2 (opsSeq, opsRev) state metadata.
// Callers hold mu; existing *snapshot structs are never mutated in place.
func (v *volume) installState(files map[string]FileInfo, moves moveIndex, cov *seqCoverage, gen, acc uint64, opsSeq, opsRev int64, hasOps bool) {
	if gen < v.snapGen {
		return
	}
	v.snapGen, v.covers = gen, acc
	at := time.Now()
	if gen <= v.staleThrough {
		at = time.Time{}
	}
	var loader func(context.Context) (moveIndex, error)
	if moves == nil {
		loader = v.newMoveLoader()
	}
	// The same fold as last time (see FilesWithMoves) keeps the same snapshot,
	// and with it everything already encoded from it.
	if v.snap != nil && sameMap(v.snap.files, files) {
		v.at = at
		nextCov := v.snap.cov
		if cov != nil && cov != v.snap.cov {
			nextCov = cov
		}
		if nextCov != v.snap.cov || v.snap.hasOpsState != hasOps || v.snap.seq != opsSeq || v.snap.rev != opsRev {
			// Same listing, updated coverage or S2 seq/rev: clone container so
			// previously published *snapshot pointers stay immutable for readers.
			// Never copy old.moves: ops that leave the live file map intact
			// (historical delete+recreate or move chains) still alter moveIndex.
			old := v.snap
			old.treeMu.Lock()
			tree := maps.Clone(old.tree)
			old.treeMu.Unlock()
			v.snap = &snapshot{
				gen: old.gen, seq: opsSeq, rev: opsRev, hasOpsState: hasOps,
				files: old.files, moves: moves, movesLoaded: moves != nil, movesLoader: loader,
				cov: nextCov, tree: tree,
			}
		}
		return
	}
	v.snap, v.at = &snapshot{
		gen: gen, seq: opsSeq, rev: opsRev, hasOpsState: hasOps,
		files: files, moves: moves, movesLoaded: moves != nil, movesLoader: loader,
		cov: cov,
	}, at
}

// backgroundRebuildTimeout bounds one rebuild that no request is waiting on.
const backgroundRebuildTimeout = 2 * time.Minute

// A failed background rebuild is retried after rebuildRetryMin, doubling up to
// rebuildRetryMax while storage keeps failing.
var rebuildRetryMin = time.Second

const rebuildRetryMax = 30 * time.Second

// refreshThen brings the snapshot up to date in the background and calls done
// once a snapshot that includes every write accepted before the call is in
// place. Readers keep getting the previous snapshot meanwhile instead of
// waiting for the rebuild — which on a large project is a fold of every op in
// it — and done is how watchers are told there is something new, so they are
// told only once fetching will find it. Writes arriving during a rebuild are
// gathered into the next one.
func (v *volume) refreshThen(done func()) {
	if v.refresh <= 0 {
		// Every read rebuilds anyway; there is nothing to do in the background.
		done()
		return
	}
	v.bgMu.Lock()
	v.accepted++
	v.bgDone = append(v.bgDone, done)
	if v.bgRunning {
		v.bgMu.Unlock()
		return
	}
	v.bgRunning = true
	v.bgMu.Unlock()
	go v.rebuildLoop()
}

// beginRefresh marks the volume behind a write that has just been stored, for
// a caller with more work to do before it can hand refreshThen its callback:
// current() folds the write in from this moment. The returned function is
// refreshThen, and only its first call counts — so a caller can defer it with
// a no-op as well as calling it on the success path.
func (v *volume) beginRefresh() func(done func()) {
	v.bgMu.Lock()
	v.accepted++
	v.bgMu.Unlock()
	var once sync.Once
	return func(done func()) {
		once.Do(func() { v.refreshThen(done) })
	}
}

func (v *volume) rebuildLoop() {
	var batch []func()
	first := rebuildRetryMin
	retry := first
	for {
		v.bgMu.Lock()
		batch = append(batch, v.bgDone...)
		v.bgDone = nil
		if len(batch) == 0 {
			v.bgRunning = false
			v.bgMu.Unlock()
			return
		}
		v.bgMu.Unlock()

		v.mu.Lock()
		v.gen++
		gen, acc := v.gen, v.acceptedNow()
		v.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), backgroundRebuildTimeout)
		files, moves, cov, loadedSeq, loadedRev, loadedOK, err := v.loadState(ctx)
		cancel()
		if err != nil {
			// The batch is kept for a retry: telling watchers now would send
			// them to refetch a snapshot without the change. Meanwhile the
			// next read tries in the foreground.
			v.mu.Lock()
			v.at = time.Time{}
			v.mu.Unlock()
			time.Sleep(retry)
			retry = min(retry*2, rebuildRetryMax)
			continue
		}
		v.mu.Lock()
		if gen >= v.snapGen {
			v.installState(files, moves, cov, gen, acc, loadedSeq, loadedRev, loadedOK)
			if loadedOK {
				v.snapSeq, v.snapRev = loadedSeq, loadedRev
			}
		}
		v.mu.Unlock()
		for _, f := range batch {
			f()
		}
		batch, retry = nil, first
	}
}

// current is snapshot for a caller that must see every write already accepted
// — seeding a co-editing room, resolving a path a client has just pushed —
// rather than whatever a background rebuild has caught up to. It rebuilds only
// when the cached snapshot is missing a push, so the requests that ask while
// one rebuild runs share it.
func (v *volume) current(ctx context.Context) (*snapshot, error) {
	return v.snapshotCovering(ctx, v.acceptedNow())
}

// snapshotHaving is snapshot for a caller about to look up p: a path missing
// from it is looked for again in current, since a client may have just pushed
// it and be addressing it before the background rebuild has caught up.
func (v *volume) snapshotHaving(ctx context.Context, p string) (*snapshot, error) {
	snap, err := v.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	if _, ok := snap.files[p]; !ok {
		if cur, err := v.current(ctx); err == nil {
			return cur, nil
		}
	}
	return snap, nil
}

func sameMap(a, b map[string]FileInfo) bool {
	return reflect.ValueOf(a).UnsafePointer() == reflect.ValueOf(b).UnsafePointer()
}

// invalidate forces the next snapshot to refetch, so an upload shows up in
// the tree immediately instead of after refresh.
func (v *volume) invalidate() {
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		// S2 invalidation keys off OpStore (snapSeq, snapRev), never v.at/v.staleThrough.
		return
	}
	v.mu.Lock()
	v.at = time.Time{}
	v.staleThrough = v.gen
	v.mu.Unlock()
}

func (v *volume) uploader() Uploader {
	u, _ := v.source.(Uploader)
	return u
}

// single returns the single-volume mode volume.
func (s *Server) single() *volume {
	s.volOnce.Do(func() {
		s.vol = &volume{source: s.Source, refresh: s.Refresh}
	})
	return s.vol
}

// projectVolume resolves a project id to its record and its volume, creating
// the (cached) source over the project's storage prefix on first use. It
// returns the Project so the permission check does not have to resolve the id
// a second time — see projectPermOf.
func (s *Server) projectVolume(id string) (Project, *volume, error) {
	if s.Root == nil || s.Projects == nil {
		return Project{}, nil, fmt.Errorf("this server does not host projects")
	}
	if !projectIDRe.MatchString(id) {
		return Project{}, nil, fmt.Errorf("invalid project id %q", id)
	}
	p, ok := s.Projects.Get(id)
	if !ok {
		return Project{}, nil, fmt.Errorf("no such project %q", id)
	}
	s.volsMu.Lock()
	defer s.volsMu.Unlock()
	if s.vols == nil {
		s.vols = make(map[string]*volume)
	}
	v, ok := s.vols[id]
	if !ok {
		v = &volume{
			source: &RemoteSource{
				Backend: remote.Prefixed(s.Root, id), Device: s.Device,
				ops: s.opStore(), project: id,
				// The real TTL the presign doors hand out, so verify seals a
				// blob no earlier than the last URL for it can expire.
				PresignTTL: s.Upload.ttl(),
			},
			refresh: s.Refresh,
		}
		s.vols[id] = v
	}
	return p, v, nil
}

// RemoteSource reads a beardrive remote: it fetches every journal and folds the
// ops into the current volume state (same total order as journal.Replay,
// but keeping author/device/time of the winning op per path). With Device set
// it also accepts uploads, journaled under that identity.
// RemoteSource reads and verifies a project stored in a remote.Backend.
// Hub mode always attaches an *OpStore (via Server.opStore) for S2 SQL-authoritative
// reads/writes; Desktop mode (Server.Desktop == true) leaves ops nil so the local
// read-only volume browser can inspect local sync-store journals/files via
// FilesWithMoves and historyIndex without maintaining a local SQL copy.
type RemoteSource struct {
	Backend remote.Backend
	ops     *OpStore
	project string
	// Device identifies this server in ops it journals for uploads. Required
	// for uploads; irrelevant for reading.
	Device Identity
	// PresignTTL is the lifetime the hub gives a presigned upload URL. It is
	// how long a blob stays writable by anyone but the hub, and therefore when
	// verify may stop re-hashing it. Zero means DefaultUploadTTL — set it to
	// the server's real UploadConfig.ttl(), or a longer configured TTL would
	// seal an object that can still change.
	PresignTTL time.Duration

	upmu sync.Mutex // serializes read-modify-write of our own journal
	// sealed holds the blobs this process has verified AND proved immutable.
	// See verify.
	sealed      sync.Map // sha (string) → struct{}
	verifiedGen sync.Map // sha (string) → remote.Version
	// blobMod is the first Modified seen for a blob not yet sealed. See maybeSeal.
	blobMod sync.Map // sha (string) → time.Time

	jmu     sync.Mutex               // guards jcache and jbytes
	jcache  map[string]cachedJournal // "journal/<dev>.jsonl" → parsed ops
	jbytes  int64                    // raw journal bytes currently cached
	jflight singleflight.Group       // one fetch/parse per journal key

	vshaMu      sync.Mutex
	vshaFP      string
	vshaCache   map[string]vshaEntry
	vshaEntries int
	vshaSeq     uint64

	rmu          sync.Mutex
	reassembling map[string]*reassembledBlob

	foldMu         sync.Mutex // guards the last fold, reused while the journals are unchanged
	foldFP         string
	foldSeq        int64
	foldRev        int64
	foldFiles      map[string]FileInfo
	foldTombstones map[string]winOp
	foldMoves      moveIndex
	// foldCov is the receipt coverage of foldFiles (see snapshotWithReceipts).
	foldCov *seqCoverage

	// flight joins requests for the same derived state of the same journal
	// listing (a fold) into one computation.
	flight singleflight.Group
}

// ApplyMemoryLimit sets the Go runtime soft memory limit when GOMEMLIMIT is not
// already configured in the environment.
func ApplyMemoryLimit(defaultBytes int64) {
	lim := debug.SetMemoryLimit(-1)
	if lim <= 0 || lim == math.MaxInt64 {
		if defaultBytes > 0 {
			debug.SetMemoryLimit(defaultBytes)
		}
	}
}

type winOp struct {
	Lamport int64
	Time    time.Time
	Device  string
	Seq     int64
}

func winOpOf(op journal.Op) winOp {
	return winOp{Lamport: op.Lamport, Time: op.Time, Device: op.Device, Seq: op.Seq}
}

func (w winOp) op(path, kind string) journal.Op {
	return journal.Op{Lamport: w.Lamport, Time: w.Time, Device: w.Device, Seq: w.Seq, Path: path, Kind: kind}
}

func (w winOp) less(op journal.Op) bool {
	return journal.Less(w.op(op.Path, op.Kind), op)
}

func fileInfoFromOp(op journal.Op) FileInfo {
	return FileInfo{
		Blob: op.Blob, Size: op.Size, Time: op.Time, Link: op.Link,
		User: op.User, UserName: op.UserName, Author: op.Author,
		Device: op.DeviceName, Lamport: op.Lamport, Seq: op.Seq,
		DeviceID: op.Device, Mode: op.Mode,
	}
}

func foldFilesAndTombstones(ops []journal.Op) (map[string]FileInfo, map[string]winOp) {
	files := make(map[string]FileInfo)
	tombs := make(map[string]winOp)
	for _, op := range ops {
		switch op.Kind {
		case journal.KindPut:
			if op.Link == "" && !isBlobSHA(op.Blob) {
				continue
			}
			if tomb, ok := tombs[op.Path]; ok && !tomb.less(op) {
				continue
			}
			files[op.Path] = fileInfoFromOp(op)
		case journal.KindDelete:
			w := winOpOf(op)
			if tomb, ok := tombs[op.Path]; !ok || tomb.less(op) {
				tombs[op.Path] = w
			}
			if cur, ok := files[op.Path]; ok && journal.Less(cur.winOp(op.Path), op) {
				delete(files, op.Path)
			}
		}
	}
	return files, tombs
}

type versionedBlobBackend interface {
	GetVersioned(context.Context, string) (io.ReadCloser, remote.Version, error)
}

// cachedJournal is one journal's parsed ops plus the (size, modified) that
// proves the parse is still current. See loadSourcedJournals.
type cachedJournal struct {
	size          int64
	version       remote.Version
	mod           time.Time
	bytes         int64 // raw bytes this entry stands for, for the ceiling
	ops           []journal.Op
	rawPrefixHash [32]byte
	hashState     []byte
	endsInNewline bool // a torn final line must be reparsed when more bytes arrive
}

// journalFetchConcurrency bounds the parallel journal fetches on a cold load.
// A cache can never help a first request, and that loop is one serial round
// trip to S3 per device that has ever synced the project.
const journalFetchConcurrency = 8

// OpenBlob is the one way a blob's bytes leave the hub, and on a hub whose
// storage can presign it is also the only place left that can tell a content
// address the truth. handleStorePut hashes what it relays — but a presigned
// PUT writes straight into the object store, so those bytes were never
// examined by anything: any device with write permission could store arbitrary
// content under a sha256 it chose, and the viewer, share links, history and
// every peer would then serve it.
//
// Skipped entirely on a backend that cannot presign, where the write path
// already checked. It used to be once per blob per process, on the premise
// that blobs are immutable — which is false on the hub that needs the check:
// SignPut hands out a URL that stays valid for its whole TTL and an object
// store accepts every PUT to it, not the first. So uploading the honest bytes,
// letting one reader populate the cache, and then replaying the same URL with
// hostile bytes served them under the reviewed sha to the viewer, history,
// share links and every syncing device.
//
// Verifying on EVERY read closed that, and cost every S3/GCS hub 2x object-
// store egress and a serialized full-object hash before the reader's first
// byte — on every viewer open, render, download and /s/* hit. The cache is
// back, keyed on the one thing that makes the premise TRUE rather than assumed:
// see verify.
func (r *RemoteSource) OpenBlob(ctx context.Context, sha string) (io.ReadCloser, error) {
	if !blobRe.MatchString(sha) {
		return nil, fmt.Errorf("invalid content reference")
	}
	if body, err := r.verify(ctx, sha); err == nil {
		// The bytes verify hashed, when it kept them, are what is served:
		// one storage read instead of two, and nothing can change between
		// the check and the read.
		if body != nil {
			return body, nil
		}
		if rc, err := r.Backend.Get(ctx, "blobs/"+sha); err == nil {
			return rc, nil
		}
	} else if errors.Is(err, errUnverifiable) {
		return nil, err
	}
	// No whole blob (or one that fails verification): the content may exist
	// only as chunks + a manifest (delta sync, docs/delta-sync-prd.md).
	// Reassembly is hash-verified against the sha requested, so this arm is
	// exactly as strong as verify, including when blobs/<sha> holds bytes that
	// do NOT hash to sha. Reading never writes a duplicate whole-file blob.
	return r.reassemble(ctx, sha)
}

// maxReassembleBytes bounds one verified legacy read. Concurrent readers of
// the same sha share a spool, which is released when its last reader closes.
const maxReassembleBytes = 256 << 20

const (
	maxManifestChunks       = 65536
	maxReassembleChunkBytes = 4 << 20
)

// reassembledBlob owns one in-flight or actively-read spool. refs counts both
// callers awaiting ready and returned readers, all guarded by RemoteSource.rmu.
type reassembledBlob struct {
	ready  chan struct{}
	cancel context.CancelFunc
	keep   *verifiedSpool
	err    error
	refs   int
}

type reassembledReader struct {
	io.Reader
	once    sync.Once
	release func()
}

func (r *reassembledReader) Close() error {
	r.once.Do(r.release)
	return nil
}

// reassemble verifies before returning: the HTTP door must still answer 404,
// rather than start a successful response, for missing or corrupt chunks.
func (r *RemoteSource) reassemble(ctx context.Context, sha string) (io.ReadCloser, error) {
	r.rmu.Lock()
	if r.reassembling == nil {
		r.reassembling = make(map[string]*reassembledBlob)
	}
	b, exists := r.reassembling[sha]
	if !exists {
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		b = &reassembledBlob{ready: make(chan struct{}), cancel: cancel}
		r.reassembling[sha] = b
		go func() {
			defer cancel()
			keep, err := r.assembleBlob(pctx, sha)
			r.rmu.Lock()
			if b.refs == 0 {
				if r.reassembling[sha] == b {
					delete(r.reassembling, sha)
				}
				r.rmu.Unlock()
				if keep != nil {
					keep.discard()
				}
				close(b.ready)
				return
			}
			if err != nil && r.reassembling[sha] == b {
				delete(r.reassembling, sha)
			}
			b.keep, b.err = keep, err
			close(b.ready)
			r.rmu.Unlock()
		}()
	}
	b.refs++
	r.rmu.Unlock()
	release := func() {
		r.rmu.Lock()
		defer r.rmu.Unlock()
		b.refs--
		if b.refs == 0 {
			if r.reassembling[sha] == b {
				delete(r.reassembling, sha)
			}
			if b.cancel != nil {
				b.cancel()
			}
			if b.keep != nil {
				b.keep.discard()
			}
		}
	}
	select {
	case <-b.ready:
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
	if b.err != nil {
		release()
		return nil, b.err
	}
	var reader io.Reader = bytes.NewReader(b.keep.mem.Bytes())
	if b.keep.file != nil {
		reader = io.NewSectionReader(b.keep.file, 0, b.keep.n)
	}
	return &reassembledReader{Reader: reader, release: release}, nil
}

// assembleBlob reads each chunk once, checking both its own content address
// and the file's address. Small files stay in memory; large ones use one
// unlinked spool, never a new blobs/<sha> object.
func (r *RemoteSource) assembleBlob(ctx context.Context, sha string) (*verifiedSpool, error) {
	mrc, err := r.Backend.Get(ctx, "manifests/"+sha)
	if err != nil {
		return nil, err // no manifest either: the object genuinely is not there
	}
	var man struct {
		Size   int64 `json:"size"`
		Chunks []struct {
			H string `json:"h"`
			N int64  `json:"n"`
		} `json:"chunks"`
	}
	dec := json.NewDecoder(io.LimitReader(mrc, 8<<20))
	derr := dec.Decode(&man)
	if derr == nil {
		var trailing json.RawMessage
		if err := dec.Decode(&trailing); err != io.EOF {
			derr = fmt.Errorf("manifest contains trailing or invalid JSON")
		}
	}
	mrc.Close()
	if derr != nil {
		return nil, fmt.Errorf("unreadable manifest for %s: %w", sha, derr)
	}
	if man.Size < 0 || man.Size > maxReassembleBytes || len(man.Chunks) > maxManifestChunks {
		return nil, fmt.Errorf("manifest for %s exceeds reassembly limits", sha)
	}
	var declared int64
	for _, c := range man.Chunks {
		if c.N < 0 || c.N > maxReassembleChunkBytes || declared > maxReassembleBytes-c.N {
			return nil, fmt.Errorf("manifest for %s declares more than %d bytes", sha, int64(maxReassembleBytes))
		}
		if !blobKeyRe.MatchString("blobs/" + c.H) {
			return nil, fmt.Errorf("manifest for %s names an invalid chunk", sha)
		}
		declared += c.N
	}
	if declared != man.Size {
		return nil, fmt.Errorf("manifest for %s has inconsistent total size", sha)
	}
	keep := &verifiedSpool{}
	ok := false
	defer func() {
		if !ok {
			keep.discard()
		}
	}()
	h := sha256.New()
	for _, c := range man.Chunks {
		ch := sha256.New()
		crc, err := r.Backend.Get(ctx, "chunks/"+c.H)
		if err != nil {
			return nil, err
		}
		// Bounded by the DECLARED size, which the cap above already summed —
		// a stored object longer than its manifest entry (a replayed presign)
		// must not turn the cap into fiction. Short or long, the mismatch
		// fails here; equal-but-wrong bytes fail the whole-file hash below.
		n, cerr := io.Copy(io.MultiWriter(keep, h, ch), io.LimitReader(crc, c.N+1))
		crc.Close()
		if cerr != nil {
			return nil, cerr
		}
		if n != c.N {
			return nil, fmt.Errorf("chunk %s of %s is not its declared size", c.H[:12], sha)
		}
		if hex.EncodeToString(ch.Sum(nil)) != c.H {
			return nil, fmt.Errorf("chunk %s of %s does not hash to its key", c.H[:12], sha)
		}
		if keep.err != nil {
			return nil, keep.err
		}
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		return nil, fmt.Errorf("manifest for %s does not reassemble to its key", sha)
	}
	ok = true
	return keep, nil
}

// verify re-hashes a stored blob, unless this process has already proved that
// nobody but the hub can write it any more.
//
// The proof is the presign TTL and the fact that BOTH presign doors —
// handleStoreSign and handleUploadInit — refuse to sign a key that already
// exists. So every presigned URL a blob ever gets was minted BEFORE its first
// PUT, and expires at mint+TTL, which is earlier than firstPUT+TTL. Once the
// stored object is older than the TTL, no live URL for it can exist and none
// will ever be minted again: the hub is the only writer left, and the hub
// hashes what it relays. That is when the object really is immutable, and only
// then is the verification cached — for the life of the process, keyed on the
// sha, no expiry needed.
//
// The age is read AFTER the hash on purpose. A replay lands a NEW object with
// a new modification time, so an object that was rewritten mid-check reads as
// seconds old and is not sealed.
//
// Two premises this rests on, both true today and both worth breaking loudly:
// blobs are never deleted (remote.Backend has no delete at all — history keeps
// every version forever), and PresignTTL is the real TTL the doors use. A
// backend that does not report Modified never seals, which is the safe answer.
//
// ponytail: per-process, so the first read of each blob after a restart still
// pays the full hash. Persisting it needs somewhere to record "the hub has
// seen these bytes", which is a metadata-store change for a cost paid once.
//
// It returns the bytes it hashed, so the caller serves exactly what was
// checked instead of reading the object again (a replayed PUT could land
// between two reads): from memory up to maxVerifiedBody, from an unlinked temp
// file up to maxSpooledBody. A blob larger than that cannot be served as
// checked while it is still unsealed, so it is refused (errUnverifiable) until
// it seals, at most sealAfter after it was written. nil with no error means no
// check was needed.
func (r *RemoteSource) verify(ctx context.Context, sha string) (io.ReadCloser, error) {
	if _, canSign := r.Backend.(remote.PutSigner); !canSign {
		return nil, nil
	}
	if _, ok := r.sealed.Load(sha); ok {
		return nil, nil
	}
	var (
		rc      io.ReadCloser
		err     error
		version remote.Version
		mod     time.Time
	)
	if vm, ok := r.Backend.(remote.VersionedModGetter); ok {
		rc, version, mod, err = vm.GetVersionedWithMod(ctx, "blobs/"+sha)
		if err == nil && version != remote.VersionAbsent {
			if v, verified := r.verifiedGen.Load(sha); verified && v.(remote.Version) == version {
				r.seedBlobMod(sha, mod)
				r.maybeSeal(ctx, sha)
				return rc, nil
			}
		}
	} else if vb, ok := r.Backend.(versionedBlobBackend); ok {
		rc, version, err = vb.GetVersioned(ctx, "blobs/"+sha)
		if err == nil && version != remote.VersionAbsent {
			if v, verified := r.verifiedGen.Load(sha); verified && v.(remote.Version) == version {
				r.maybeSeal(ctx, sha)
				return rc, nil
			}
		}
	} else {
		rc, err = r.Backend.Get(ctx, "blobs/"+sha)
	}
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	keep := &verifiedSpool{}
	_, err = io.Copy(io.MultiWriter(h, keep), rc)
	rc.Close()
	if err == nil {
		err = keep.err
	}
	if err != nil {
		keep.discard()
		return nil, err
	}
	if hex.EncodeToString(h.Sum(nil)) != sha {
		keep.discard()
		return nil, fmt.Errorf("stored content does not hash to its key")
	}
	if version != remote.VersionAbsent {
		r.verifiedGen.Store(sha, version)
	}
	r.seedBlobMod(sha, mod)
	r.maybeSeal(ctx, sha)
	if keep.over {
		if _, sealed := r.sealed.Load(sha); !sealed {
			return nil, errUnverifiable
		}
	}
	return keep.reader()
}

// errUnverifiable: the blob is too large to keep while it is checked, and
// still young enough that a replayed presigned PUT could change it.
var errUnverifiable = errors.New("this file was just uploaded and is too large to serve until it can be verified; try again later")

// maxVerifiedBody is the largest blob verify keeps in memory; maxSpooledBody
// the largest it keeps at all, in a temp file — the same bound reassembly
// spools to, since the temp dir is RAM on a tmpfs deployment.
const (
	maxVerifiedBody = 8 << 20
	maxSpooledBody  = maxReassembleBytes
)

// verifiedSpool keeps what is written: in memory, then in an unlinked temp file once
// past maxVerifiedBody, then nothing once past maxSpooledBody.
type verifiedSpool struct {
	mem  bytes.Buffer
	file *os.File
	n    int64
	over bool
	err  error
}

func (s *verifiedSpool) Write(p []byte) (int, error) {
	if s.over || s.err != nil {
		return len(p), nil
	}
	s.n += int64(len(p))
	switch {
	case s.n > maxSpooledBody:
		s.discard()
		s.over = true
	case s.file != nil:
		_, s.err = s.file.Write(p)
	case s.n > maxVerifiedBody:
		f, err := os.CreateTemp("", ".bdrive-verified-*")
		if err != nil {
			s.err = err
			break
		}
		os.Remove(f.Name()) // served from the fd; nothing to clean up on any path
		s.file = f
		if _, s.err = f.Write(s.mem.Bytes()); s.err == nil {
			_, s.err = f.Write(p)
		}
		s.mem = bytes.Buffer{}
	default:
		s.mem.Write(p)
	}
	return len(p), nil
}

func (s *verifiedSpool) discard() {
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	s.mem = bytes.Buffer{}
}

// reader returns what was kept, or nil when it was too large to keep.
func (s *verifiedSpool) reader() (io.ReadCloser, error) {
	switch {
	case s.over:
		return nil, nil
	case s.file != nil:
		if _, err := s.file.Seek(0, io.SeekStart); err != nil {
			s.discard()
			return nil, err
		}
		return s.file, nil
	default:
		return io.NopCloser(bytes.NewReader(s.mem.Bytes())), nil
	}
}

// copyOrAbort streams stored bytes into a response. A read that fails once the
// response has started — storage going away mid-stream — aborts the
// connection rather than ending the response normally, so no client can take
// a short body for a complete one. Handler goroutines only: net/http
// recovers http.ErrAbortHandler there and nowhere else.
func copyOrAbort(dst io.Writer, src io.Reader) {
	if _, err := io.Copy(dst, src); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// seedBlobMod records the first non-zero modification time observed for an
// unsealed blob (e.g., from VersionedModGetter) so maybeSeal does not need an
// extra Stat/List RPC.
func (r *RemoteSource) seedBlobMod(sha string, mod time.Time) {
	if mod.IsZero() {
		return
	}
	if _, sealed := r.sealed.Load(sha); sealed {
		return
	}
	r.blobMod.LoadOrStore(sha, mod)
}

// maybeSeal stops re-hashing a blob once no presigned URL for it can still be
// live.
//
// The age comes from the first Modified this process saw for the blob, kept so
// that a blob is stat'ed once rather than on every read. That anchor is safe:
// both presign doors refuse a key that already exists, so every URL for the
// blob was minted before its first PUT and is dead by that PUT plus the TTL —
// and any Modified the store reports is at or after that first PUT, an
// overwrite only moving it later.
//
// sealAfter, not presignTTL: Modified is the STORAGE service's clock and
// time.Since is the hub's. A hub whose clock runs ahead of storage would
// otherwise overstate the object's age and seal it while a minted URL is
// still live — after which a replay is served from cache for the life of the
// process.
func (r *RemoteSource) maybeSeal(ctx context.Context, sha string) {
	if _, sealed := r.sealed.Load(sha); sealed {
		r.blobMod.Delete(sha)
		r.verifiedGen.Delete(sha)
		return
	}
	var mod time.Time
	if v, ok := r.blobMod.Load(sha); ok {
		mod = v.(time.Time)
	} else if o, ok, err := r.blobStat(ctx, sha); err == nil && ok && !o.Modified.IsZero() {
		mod = o.Modified
		r.blobMod.Store(sha, mod)
	}
	if !mod.IsZero() && time.Since(mod) > r.sealAfter() {
		r.sealed.Store(sha, struct{}{})
		r.blobMod.Delete(sha)
		r.verifiedGen.Delete(sha)
	}
}

// putBlob writes hub-verified bytes under blobs/<sha> and records the written
// object generation in verifiedGen (never r.sealed) so reads avoid re-hashing
// the exact stored generation while remaining protected against any future
// presigned-PUT overwrite assigning a newer generation.
func (r *RemoteSource) putBlob(ctx context.Context, sha string, body io.Reader, size int64) error {
	if vp, ok := r.Backend.(remote.VersionedPutter); ok {
		ver, err := vp.PutVersioned(ctx, "blobs/"+sha, body, size)
		if err != nil {
			return err
		}
		if ver != remote.VersionAbsent {
			r.verifiedGen.Store(sha, ver)
		}
		return nil
	}
	return r.Backend.Put(ctx, "blobs/"+sha, body, size)
}

// putBlobCreateFirst writes hub-verified bytes under blobs/<sha>, attempting a
// conditional create (PutIf VersionAbsent) first when supported so callers know
// whether the object already existed in storage without a separate Exists probe.
// On ErrVersionMismatch, it unconditionally overwrites the object with the
// hub-verified bytes so an unverified presigned-PUT payload can never survive.
func (r *RemoteSource) putBlobCreateFirst(ctx context.Context, sha string, body io.ReadSeeker, size int64) (existed bool, err error) {
	if cp, ok := r.Backend.(remote.ConditionalPutter); ok {
		if _, err := body.Seek(0, io.SeekStart); err != nil {
			return false, err
		}
		ver, err := cp.PutIf(ctx, "blobs/"+sha, body, size, remote.VersionAbsent)
		if err == nil {
			if ver != remote.VersionAbsent {
				r.verifiedGen.Store(sha, ver)
			}
			return false, nil
		}
		if !errors.Is(err, remote.ErrVersionMismatch) {
			return false, err
		}
		if _, serr := body.Seek(0, io.SeekStart); serr != nil {
			return true, serr
		}
		return true, r.putBlob(ctx, sha, body, size)
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	return false, r.putBlob(ctx, sha, body, size)
}

// sealAfter is how old a stored blob must be before its verification may be
// cached: the presign TTL plus an allowance for clock skew between the hub and
// the object store. The allowance is the whole point — the correctness
// argument is "no live URL can exist any more", and that is a claim about time
// measured on two machines the hub cannot reconcile.
//
// Waiting longer costs only a few extra hashes on a blob younger than this,
// which is the behavior the check had for every blob anyway.
//
// ponytail: a fixed allowance, so it is a bound and not a proof — a hub whose
// clock runs more than an hour ahead of its object store can still seal early.
// Closing it properly means measuring the age on ONE clock (record the hub time
// of the first verification, seal on a later one that finds Modified
// unchanged), which costs a second map and never seals on a first read.
func (r *RemoteSource) sealAfter() time.Duration {
	const skewAllowance = time.Hour
	return r.presignTTL() + skewAllowance
}

// Identity is the device identity uploads are journaled under.
type Identity struct {
	ID, Name, Author string
}

// sourcedOp is an op plus the device whose journal it was actually read from.
// Everything inside an op — including its Device field — is JSON the pusher
// chose; the journal KEY is the one part the hub binds to the pushing device
// (store.go's ownJournal), so From is the only trustworthy attribution.
type sourcedOp struct {
	Op   journal.Op
	From string
}

// sourcedJournal is a read-only view of one journal's cached ops paired with
// its storage key and the device derived from that key. Callers borrow Ops in
// place and must never mutate or append to it.
type sourcedJournal struct {
	Key  string
	From string
	Ops  []journal.Op
}

// opRef addresses an operation inside a slice of journals without copying
// the 272-byte journal.Op value.
type opRef struct {
	j int32
	i int32
}

func journalDevice(key string) string {
	return strings.TrimSuffix(strings.TrimPrefix(key, "journal/"), ".jsonl")
}

// loadSourcedJournals fetches and caches every journal on the remote as
// read-only views without copying ops into a combined slice.
//
// Journals only ever GROW: a device appends only to its own (the one-writer
// invariant) and the hub's appendOp rewrites its key with strictly more bytes.
// Nothing shrinks or rewrites one in place, so the (Size, Modified) that List
// already reports proves a parse we still hold is current — no staleness
// window, no time-based expiry, and no new Backend method. The List is the one
// round trip every request still pays.
//
// Concurrent cache misses share one fetch and parse for each journal key.
func (r *RemoteSource) loadSourcedJournals(ctx context.Context) ([]sourcedJournal, error) {
	keep, err := r.listJournals(ctx)
	if err != nil {
		return nil, err
	}
	return r.sourcedJournalsOf(ctx, keep)
}

// listJournals is the one storage round trip every read of the project pays.
func (r *RemoteSource) listJournals(ctx context.Context) ([]remote.Object, error) {
	objs, err := r.Backend.List(ctx, "journal/")
	if err != nil {
		return nil, fmt.Errorf("list journals: %w", err)
	}
	keep := make([]remote.Object, 0, len(objs))
	for _, o := range objs {
		if strings.HasSuffix(o.Key, ".jsonl") {
			keep = append(keep, o)
		}
	}
	return keep, nil
}

// sourcedJournalsOf returns read-only views of the listed journals, each with
// the device whose journal it was read from.
func (r *RemoteSource) sourcedJournalsOf(ctx context.Context, keep []remote.Object) ([]sourcedJournal, error) {
	out, _, _, err := r.sourcedJournalsOfGen(ctx, keep)
	return out, err
}

func (r *RemoteSource) sourcedJournalsOfGen(ctx context.Context, keep []remote.Object) ([]sourcedJournal, uint64, bool, error) {
	parsed, gen, allCached, err := r.parsedJournalsGen(ctx, keep)
	if err != nil {
		return nil, 0, false, err
	}
	out := make([]sourcedJournal, len(keep))
	for i, o := range keep {
		out[i] = sourcedJournal{
			Key:  o.Key,
			From: journalDevice(o.Key),
			Ops:  parsed[i],
		}
	}
	return out, gen, allCached, nil
}

// parsedJournals returns each listed journal's ops, fetching only the ones
// whose cached parse is not current. The slices are the cache's own: read
// them, never write or reorder them.
func (r *RemoteSource) parsedJournals(ctx context.Context, keep []remote.Object) ([][]journal.Op, error) {
	parsed, _, _, err := r.parsedJournalsGen(ctx, keep)
	return parsed, err
}

func (r *RemoteSource) parsedJournalsGen(ctx context.Context, keep []remote.Object) ([][]journal.Op, uint64, bool, error) {
	parsed := make([][]journal.Op, len(keep))
	var misses []int
	r.jmu.Lock()
	// Pruning here rather than after the fetch: a journal that VANISHED is a
	// pass with no misses at all, so a prune on the store path would never see
	// it and the entry would stay resident for the life of the process.
	live := make(map[string]bool, len(keep))
	for i, o := range keep {
		live[o.Key] = true
		if c, ok := r.jcache[o.Key]; ok && c.size == o.Size && c.mod.Equal(o.Modified) && c.version == o.Version {
			parsed[i] = c.ops[:len(c.ops):len(c.ops)]
			continue
		}
		misses = append(misses, i)
	}
	for k, c := range r.jcache {
		if !live[k] {
			r.jbytes -= c.bytes
			delete(r.jcache, k)
		}
	}
	r.jmu.Unlock()

	if len(misses) > 0 {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(journalFetchConcurrency)
		for _, i := range misses {
			g.Go(func() error {
				o := keep[i]
				for {
					ch := r.jflight.DoChan(o.Key, func() (any, error) {
						fctx, cancel := context.WithTimeout(context.WithoutCancel(gctx), 2*time.Minute)
						defer cancel()
						return r.fetchJournal(fctx, o)
					})
					var res singleflight.Result
					select {
					case res = <-ch:
					case <-gctx.Done():
						return gctx.Err()
					}
					if res.Err != nil {
						return res.Err
					}
					c := res.Val.(cachedJournal)
					if c.size != o.Size || !c.mod.Equal(o.Modified) || c.version != o.Version {
						// The shared fetch belonged to a different listing.
						// Retry under this request's metadata, not its old parse.
						if err := gctx.Err(); err != nil {
							return err
						}
						continue
					}
					parsed[i] = c.ops[:len(c.ops):len(c.ops)]
					break
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil {
			return nil, 0, false, err
		}
	}
	r.jmu.Lock()
	allCached := true
	for i, o := range keep {
		c, ok := r.jcache[o.Key]
		if !ok || c.size != o.Size || !c.mod.Equal(o.Modified) || c.version != o.Version ||
			len(c.ops) != len(parsed[i]) || (len(c.ops) > 0 && &c.ops[0] != &parsed[i][0]) {
			allCached = false
			break
		}
	}
	r.jmu.Unlock()
	return parsed, 0, allCached, nil
}

// fetchJournal runs under the key's singleflight. Recheck after joining: the
// request that filled the entry may have finished after our initial lookup.
func (r *RemoteSource) fetchJournal(ctx context.Context, o remote.Object) (cachedJournal, error) {
	r.jmu.Lock()
	prev, hadPrev := r.jcache[o.Key]
	r.jmu.Unlock()
	if hadPrev && prev.size == o.Size && prev.mod.Equal(o.Modified) && prev.version == o.Version {
		prev.ops = prev.ops[:len(prev.ops):len(prev.ops)]
		return prev, nil
	}
	rc, err := r.Backend.Get(ctx, o.Key)
	if err != nil {
		return cachedJournal{}, fmt.Errorf("fetch %s: %w", o.Key, err)
	}
	var sz int64
	var lastByte byte
	pr := &struct {
		io.Reader
	}{Reader: io.TeeReader(rc, byteLastWriter{n: &sz, last: &lastByte})}
	ops, err := journal.ParseReaderSized(pr, o.Size)
	rc.Close()
	if err != nil {
		return cachedJournal{}, err
	}
	c := cachedJournal{
		size:          o.Size,
		version:       o.Version,
		mod:           o.Modified,
		bytes:         sz,
		ops:           ops,
		endsInNewline: sz > 0 && lastByte == '\n',
	}
	c.ops = c.ops[:len(c.ops):len(c.ops)]
	if sz != o.Size {
		ret := c
		ret.ops = c.ops[:len(c.ops):len(c.ops)]
		return ret, nil
	}
	r.jmu.Lock()
	if r.jcache == nil {
		r.jcache = make(map[string]cachedJournal)
	}
	if old, ok := r.jcache[o.Key]; ok {
		r.jbytes -= old.bytes
	}
	r.jcache[o.Key] = c
	r.jbytes += c.bytes
	r.jmu.Unlock()
	ret := c
	ret.ops = c.ops[:len(c.ops):len(c.ops)]
	return ret, nil
}

type byteLastWriter struct {
	n    *int64
	last *byte
}

func (w byteLastWriter) Write(p []byte) (int, error) {
	if len(p) > 0 {
		*w.n += int64(len(p))
		*w.last = p[len(p)-1]
	}
	return len(p), nil
}

func (r *RemoteSource) Files(ctx context.Context) (map[string]FileInfo, error) {
	files, _, err := r.FilesWithMoves(ctx)
	return files, err
}

// FilesWithMoves is the replay, plus the rename index derived from the same
// ops — one pass, so the index rides in the cached snapshot.
//
// When the journal listing is exactly what the last fold saw, the last fold is
// the answer: journals only grow, so an unchanged (key, size, modified) set
// is an unchanged input, and replay is deterministic. That turns the periodic
// refresh of an idle project into one List. The maps are shared with every
// snapshot built from them, which is safe because nothing writes to a
// snapshot after it is built.
func (r *RemoteSource) FilesWithMoves(ctx context.Context) (map[string]FileInfo, moveIndex, error) {
	files, moves, _, err := r.filesMovesCoverage(ctx)
	return files, moves, err
}

// filesMovesCoverage is FilesWithMoves plus the receipt coverage of the same
// fold (see snapshotWithReceipts), so a snapshot always carries the coverage of the very
// listing it was built from.
func (r *RemoteSource) filesMovesCoverage(ctx context.Context) (map[string]FileInfo, moveIndex, *seqCoverage, error) {
	files, moves, cov, _, _, _, err := r.filesMovesCoverageState(ctx, true)
	return files, moves, cov, err
}

func (r *RemoteSource) filesMovesCoverageState(ctx context.Context, includeMoves bool) (map[string]FileInfo, moveIndex, *seqCoverage, int64, int64, bool, error) {
	if r.ops != nil {
		if err := r.ops.EnsureBackfilled(ctx, r.project, r.Backend); err != nil {
			return nil, nil, nil, 0, 0, false, err
		}
		seq, rev, err := r.ops.ProjectState(ctx, r.project)
		if err != nil {
			return nil, nil, nil, 0, 0, false, err
		}
		fp := fmt.Sprintf("ops:%d:%d", seq, rev)
		if files, moves, cov, ok := r.cachedFold(fp); ok && (!includeMoves || moves != nil) {
			return files, moves, cov, seq, rev, true, nil
		}
		type opFold struct {
			files map[string]FileInfo
			moves moveIndex
			cov   *seqCoverage
			seq   int64
			rev   int64
		}
		flightKey := "fold\x00" + fp
		if includeMoves {
			flightKey = "foldm\x00" + fp
		}
		res, err, _ := r.flight.Do(flightKey, func() (any, error) {
			if files, moves, cov, ok := r.cachedFold(fp); ok && (!includeMoves || moves != nil) {
				return opFold{files, moves, cov, seq, rev}, nil
			}
			r.foldMu.Lock()
			prevSeq, prevRev := r.foldSeq, r.foldRev
			prevFiles, prevMoves, prevCov := r.foldFiles, r.foldMoves, r.foldCov
			r.foldMu.Unlock()

			delta, err := r.ops.LoadSnapshotDeltaWithMoves(ctx, r.project, prevSeq, prevRev, prevFiles, prevMoves, prevCov, includeMoves)
			if err != nil {
				return nil, err
			}
			r.foldMu.Lock()
			if r.foldFiles == nil || delta.Seq > r.foldSeq || (delta.Seq == r.foldSeq && delta.Rev > r.foldRev) || (includeMoves && r.foldMoves == nil && delta.Seq == r.foldSeq && delta.Rev == r.foldRev) {
				sameState := delta.Seq == r.foldSeq && delta.Rev == r.foldRev
				r.foldSeq, r.foldRev = delta.Seq, delta.Rev
				r.foldFP = fmt.Sprintf("ops:%d:%d", delta.Seq, delta.Rev)
				nextMoves := delta.Moves
				if !includeMoves {
					if sameState && r.foldMoves != nil {
						nextMoves = r.foldMoves
					} else {
						nextMoves = nil
					}
				}
				r.foldFiles, r.foldTombstones, r.foldMoves, r.foldCov = delta.Files, nil, nextMoves, delta.Cov
			}
			r.foldMu.Unlock()
			return opFold{delta.Files, delta.Moves, delta.Cov, delta.Seq, delta.Rev}, nil
		})
		if err != nil {
			return nil, nil, nil, 0, 0, false, err
		}
		f := res.(opFold)
		return f.files, f.moves, f.cov, f.seq, f.rev, true, nil
	}
	keep, err := r.listJournals(ctx)
	if err != nil {
		return nil, nil, nil, 0, 0, false, err
	}
	files, moves, cov, err := r.filesMovesCoverageFor(ctx, keep)
	return files, moves, cov, 0, 0, false, err
}

func (r *RemoteSource) filesMovesCoverageFor(ctx context.Context, keep []remote.Object) (map[string]FileInfo, moveIndex, *seqCoverage, error) {
	fp := journalFingerprint(keep)
	if files, moves, cov, ok := r.cachedFold(fp); ok {
		return files, moves, cov, nil
	}

	type fold struct {
		files map[string]FileInfo
		tombs map[string]winOp
		moves moveIndex
		cov   *seqCoverage
	}
	res, err, _ := r.flight.Do("fold\x00"+fp, func() (any, error) {
		if files, moves, cov, ok := r.cachedFold(fp); ok {
			return fold{files: files, moves: moves, cov: cov}, nil
		}
		parsed, err := r.parsedJournals(context.WithoutCancel(ctx), keep)
		if err != nil {
			return nil, err
		}
		files, tombs, moves := foldParsedJournals(parsed)
		cov := exactCoverage(keep, parsed)
		r.foldMu.Lock()
		r.foldFP, r.foldFiles, r.foldTombstones, r.foldMoves = fp, files, tombs, moves
		r.foldCov = cov
		r.foldMu.Unlock()
		return fold{files: files, tombs: tombs, moves: moves, cov: cov}, nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	f := res.(fold)
	return f.files, f.moves, f.cov, nil
}

// cachedFold answers the last fold when it was built from listing fp: files,
// moves and coverage read together under one foldMu section, so they always
// describe the same fold.
func (r *RemoteSource) cachedFold(fp string) (map[string]FileInfo, moveIndex, *seqCoverage, bool) {
	r.foldMu.Lock()
	defer r.foldMu.Unlock()
	if r.foldFP != fp || r.foldFiles == nil {
		return nil, nil, nil, false
	}
	if r.foldCov == nil {
		// Only a fold installed by something that predates coverage: derive
		// it from the files it sits beside, in this same section.
		r.foldCov = lazyCoverage(r.foldFiles, r.foldTombstones)
	}
	return r.foldFiles, r.foldMoves, r.foldCov, true
}

// journalFingerprint names a journal listing: two equal fingerprints are the
// same bytes in every journal, because journals only grow.
func journalFingerprint(objs []remote.Object) string {
	var b strings.Builder
	for _, o := range objs {
		fmt.Fprintf(&b, "%s\x00%d\x00%d\x00%s\n", o.Key, o.Size, o.Modified.UnixNano(), o.Version)
	}
	return b.String()
}

// foldParsedJournals replays parsed journals into the live file map, delete
// tombstones, and move index without copying the project's ops into a merged
// slice. Within each path, ops are reversed back to forward (journal, index)
// order and stably sorted by journal.Less so tie-breaking matches a global
// journal.Sort identically.
func foldParsedJournals(parsed [][]journal.Op) (map[string]FileInfo, map[string]winOp, moveIndex) {
	type pathLink struct {
		j, i, prev int32
	}
	n := 0
	for _, ops := range parsed {
		n += len(ops)
	}
	if n == 0 {
		return map[string]FileInfo{}, map[string]winOp{}, moveIndex{}
	}
	links := make([]pathLink, 0, n)
	last := make(map[string]int32, n/4)
	paths := make([]string, 0, n/4)
	for j, ops := range parsed {
		for i := range ops {
			p := ops[i].Path
			prev, ok := last[p]
			if !ok {
				prev = -1
				paths = append(paths, p)
			}
			last[p] = int32(len(links))
			links = append(links, pathLink{j: int32(j), i: int32(i), prev: prev})
		}
	}
	files := make(map[string]FileInfo, len(paths))
	tombs := make(map[string]winOp, len(paths)/8)
	var creates, deletes []moveHalf
	var buf []opRef
	for _, p := range paths {
		buf = buf[:0]
		for idx := last[p]; idx >= 0; idx = links[idx].prev {
			l := links[idx]
			buf = append(buf, opRef{j: l.j, i: l.i})
		}
		if len(buf) > 1 {
			slices.Reverse(buf)
			slices.SortStableFunc(buf, func(a, b opRef) int {
				oa, ob := &parsed[a.j][a.i], &parsed[b.j][b.i]
				switch {
				case journal.Less(*oa, *ob):
					return -1
				case journal.Less(*ob, *oa):
					return 1
				}
				return 0
			})
		}
		var (
			fi       FileInfo
			hasFile  bool
			tomb     winOp
			hasTomb  bool
			liveBlob string
			hasLive  bool
			ever     bool
		)
		for _, ref := range buf {
			op := &parsed[ref.j][ref.i]
			switch op.Kind {
			case journal.KindPut:
				if op.Link != "" || isBlobSHA(op.Blob) {
					if !hasTomb || tomb.less(*op) {
						fi = fileInfoFromOp(*op)
						hasFile = true
					}
				}
				if isBlobSHA(op.Blob) {
					if !ever {
						ever = true
						creates = append(creates, moveHalf{path: op.Path, blob: op.Blob, dev: op.Device, at: op.Time})
					}
					liveBlob = op.Blob
					hasLive = true
				}
			case journal.KindDelete:
				w := winOpOf(*op)
				if !hasTomb || tomb.less(*op) {
					tomb = w
					hasTomb = true
				}
				if hasFile && journal.Less(fi.winOp(p), *op) {
					hasFile = false
				}
				if hasLive {
					hasLive = false
					deletes = append(deletes, moveHalf{path: op.Path, blob: liveBlob, dev: op.Device, at: op.Time})
				}
			}
		}
		if hasFile {
			files[p] = fi
		}
		if hasTomb {
			tombs[p] = tomb
		}
	}
	return files, tombs, pairMoves(creates, deletes)
}

// foldFiles replays ops (in journal.Less order within each path) into the
// listing: last writer wins per path.
func foldFiles(ops []journal.Op) map[string]FileInfo {
	files, _ := foldFilesAndTombstones(ops)
	return files
}

func (r *RemoteSource) Open(ctx context.Context, _ string, fi FileInfo) (io.ReadCloser, error) {
	if fi.Link != "" {
		return nil, errLinkHasNoContent // a link has a target, never a blob (dir.go)
	}
	// Files already drops ops with a bogus Blob; re-checked in OpenBlob because
	// that is where the key is built, and a FileInfo can reach it from anywhere.
	return r.OpenBlob(ctx, fi.Blob)
}

// recordingMux is an http.ServeMux that remembers what was registered on it.
//
// It exists for one caller: the desktop sidecar (cmd/bdrive/desktop.go) must
// classify every per-project route this hub serves, because a route it does
// not know about falls through to local state and answers plausibly and
// WRONGLY — an empty grants list, a project with no folder rules. That has
// shipped twice. The classification is only enforceable against a list of
// what the hub actually registers, and http.ServeMux exposes no way to ask.
//
// Recording beats parsing this file: the per-project block below builds eight
// patterns at runtime by concatenating a prefix, so a source scanner would
// silently miss exactly the routes it is meant to police.
type recordingMux struct {
	*http.ServeMux
	pats []string
}

func (m *recordingMux) HandleFunc(pat string, h func(http.ResponseWriter, *http.Request)) {
	m.pats = append(m.pats, pat)
	m.ServeMux.HandleFunc(pat, h)
}

func (m *recordingMux) Handle(pat string, h http.Handler) {
	m.pats = append(m.pats, pat)
	m.ServeMux.Handle(pat, h)
}

// APIRoutes returns every pattern Handler registers, in registration order.
// A zero Server is enough: registration builds closures and never calls a
// handler, and every provider-dependent block is nil-guarded.
func APIRoutes() []string {
	var s Server
	s.Handler()
	return s.routes
}

// Handler returns the HTTP handler: /api/* plus the embedded frontend.
func (s *Server) Handler() http.Handler {
	s.requirePostgresOpStore()
	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		panic(err) // embedded FS; cannot fail at runtime
	}
	mux := &recordingMux{ServeMux: http.NewServeMux()}

	// One account-removal path, one cleanup. Everything downstream of it is
	// keyed by email, so removal has to take the org role, the project grants
	// and (through membership) the share links with it.
	if a, ok := s.Auth.(*BuiltinAuth); ok && a.Offboard == nil {
		a.Offboard = s.offboard
	}
	// A device identity is bound to an account when its token is minted, and
	// nowhere else. Wired here rather than at startup because the fixtures (and
	// a hub rebuilt from its repos) assemble Auth and Devices independently.
	//
	// EVERY provider, not `if a, ok := s.Auth.(*BuiltinAuth); ok`. ownJournal
	// refuses a journal write for any provider, and the type assertion meant a
	// hub running a managed provider enforced a gate nothing could ever satisfy:
	// no device bound, every push 403 forever, while login and permissions read
	// perfectly healthy. See AuthProvider.UseDeviceBinder.
	if s.Auth != nil {
		s.Auth.UseDeviceBinder(s.bindDevice)
	}

	// Volume resolution per route family: fixed single volume, or by
	// project id in hub mode. One handler implementation serves both.
	// Single-volume mode has no per-project permissions, so it ignores the
	// declared level; hub mode enforces it.
	single := func(_ string, h func(*volume, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if s.Source == nil {
				http.Error(w, "this server hosts projects; use /api/p/<project-id>/...", http.StatusNotFound)
				return
			}
			h(s.single(), w, r)
		}
	}
	proj := func(level string, h func(*volume, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			id := r.PathValue("project")
			p, v, err := s.projectVolume(id)
			if err != nil {
				http.Error(w, err.Error(), http.StatusNotFound)
				return
			}
			// p, not id: the resolver has already read the registry once for
			// this request and re-reading it is the hub's per-request cost.
			basePerm := s.projectPermOf(r, p)
			if !s.permit(w, basePerm, level) {
				return
			}
			// Read recording (and anything else downstream) finds the project
			// id in the context; permission has already passed at this point.
			// The resolved Project and basePerm ride along too, so downstream
			// folder gates do not re-read the org/project registries again.
			h(v, w, withBasePerm(withProject(withProjectID(r, id), p), basePerm))
		}
	}

	mux.HandleFunc("GET /api/config", s.handleConfig)
	mux.HandleFunc("GET /api/projects", s.handleProjectList)
	mux.HandleFunc("POST /api/projects", s.handleProjectCreate)
	mux.HandleFunc("GET /api/projects/{project}", s.handleProjectGet)

	for prefix, resolve := range map[string]func(string, func(*volume, http.ResponseWriter, *http.Request)) http.HandlerFunc{
		"/api/":             single,
		"/api/p/{project}/": proj,
	} {
		mux.HandleFunc("GET "+prefix+"tree", resolve(PermRead, s.handleTree))
		mux.HandleFunc("GET "+prefix+"dir", resolve(PermRead, s.handleDir))
		mux.HandleFunc("GET "+prefix+"search", resolve(PermRead, s.handleSearch))
		mux.HandleFunc("GET "+prefix+"summary", resolve(PermRead, s.handleSummary))
		mux.HandleFunc("GET "+prefix+"resolve", resolve(PermRead, s.handleResolve))
		mux.HandleFunc("GET "+prefix+"file", resolve(PermRead, s.handleFile))
		mux.HandleFunc("GET "+prefix+"download", resolve(PermRead, s.handleDownload))
		mux.HandleFunc("GET "+prefix+"render", resolve(PermRead, s.handleRender))
		mux.HandleFunc("GET "+prefix+"frame", resolve(PermRead, s.handleFrame))
		mux.HandleFunc("GET "+prefix+"raw/{token}/{path...}", resolve(PermRead, s.handleRaw))
		// Reading the change stream is reading the project: it names paths,
		// so it sits behind the same permission the tree does.
		mux.HandleFunc("GET "+prefix+"events", resolve(PermRead, s.handleEvents))
		// Saying "I am reading this" is not a write — a read-only member is
		// exactly who a teammate most wants to see on a file.
		mux.HandleFunc("POST "+prefix+"presence", resolve(PermRead, s.handlePresence))
		// Co-editing is a write channel: a read-only member has nothing to
		// send on it, so both halves need write rather than read.
		// The co-editing document (ycollab.go). PermRead, because a read-only
		// member may OPEN a file and watch it being edited — the connection
		// itself is marked read-only and their writes are dropped
		// server-side. The relay this replaced asked for PermWrite, which was
		// the older and coarser answer to the same question.
		mux.HandleFunc("GET "+prefix+"ycollab", resolve(PermRead, s.handleYCollab))
		// y-websocket appends its room argument to the URL, so the request
		// arrives one segment deeper. The segment is DECORATION — handleYCollab
		// overwrites it with the name the hub derives — but the route has to
		// match for the request to reach the place that overwrites it.
		mux.HandleFunc("GET "+prefix+"ycollab/{room...}", resolve(PermRead, s.handleYCollab))
		// A client's state merged into the live room over plain HTTP (no
		// socket, or a shrink to confirm). It writes, so it needs write.
		mux.HandleFunc("POST "+prefix+"ycollab/sync", resolve(PermWrite, s.handleYCollabSync))
		mux.HandleFunc("POST "+prefix+"upload/init", resolve(PermWrite, s.handleUploadInit))
		mux.HandleFunc("PUT "+prefix+"upload/content", resolve(PermWrite, s.handleUploadContent))
		mux.HandleFunc("POST "+prefix+"upload/commit", resolve(PermWrite, s.handleUploadCommit))
	}

	mux.HandleFunc("GET /api/orgs", s.handleOrgList)
	mux.HandleFunc("PATCH /api/orgs/{org}", s.handleOrgRename)
	mux.HandleFunc("POST /api/orgs/{org}/invites", s.handleInviteCreate)
	mux.HandleFunc("GET /api/orgs/{org}/invites", s.handleInviteList)
	mux.HandleFunc("DELETE /api/orgs/{org}/invites/{token}", s.handleInviteRevoke)
	mux.HandleFunc("PATCH /api/orgs/{org}/members/{email}", s.handleMemberUpdate)
	mux.HandleFunc("DELETE /api/orgs/{org}/members/{email}", s.handleMemberRemove)
	mux.HandleFunc("GET /api/orgs/{org}/shares", s.handleOrgShares)
	mux.HandleFunc("GET /api/orgs/{org}/apps", s.handleAppList)
	mux.HandleFunc("POST /api/orgs/{org}/apps", s.handleAppCreate)
	mux.HandleFunc("DELETE /api/orgs/{org}/apps/{app}", s.handleAppDelete)
	mux.HandleFunc("POST /api/orgs/{org}/apps/{app}/keys", s.handleAppKeyCreate)
	mux.HandleFunc("DELETE /api/orgs/{org}/apps/{app}/keys/{key}", s.handleAppKeyRevoke)
	mux.HandleFunc("POST /api/invites/{token}", s.handleInviteAccept)

	mux.HandleFunc("PATCH /api/projects/{project}", s.handleProjectUpdate)
	mux.HandleFunc("DELETE /api/projects/{project}", s.handleProjectDelete)

	mux.HandleFunc("GET /api/admin/policy", s.handleAdminPolicy)
	mux.HandleFunc("POST /api/admin/policy", s.handleAdminPolicy)
	mux.HandleFunc("GET /api/admin/pending", s.handleAdminPending)
	mux.HandleFunc("POST /api/admin/pending/{id}/approve", s.handleAdminApprove)
	mux.HandleFunc("POST /api/admin/pending/{id}/deny", s.handleAdminDeny)

	mux.HandleFunc("GET /api/p/{project}/history", proj(PermRead, s.handleHistory))
	mux.HandleFunc("GET /api/p/{project}/history/summary", proj(PermRead, s.handleHistorySummary))
	mux.HandleFunc("GET /api/p/{project}/history/emptied", proj(PermRead, s.handleHistoryEmptied))
	mux.HandleFunc("GET /api/p/{project}/blob", proj(PermRead, s.handleBlob))
	mux.HandleFunc("POST /api/p/{project}/grep", proj(PermRead, s.handleGrep))
	// Restore needs a journal to look the version up in, so it exists only
	// per project — never on the single-volume (DirSource) prefix. Remove
	// writes to that same journal, so it lives here too.
	mux.HandleFunc("POST /api/p/{project}/restore", proj(PermWrite, s.handleRestore))
	mux.HandleFunc("POST /api/p/{project}/remove", proj(PermWrite, s.handleRemove))
	// The run-wide form of the two above: one journal write that puts every
	// path an agent run touched back where it was.
	mux.HandleFunc("POST /api/p/{project}/undo-run", proj(PermWrite, s.handleUndoRun))
	// Read is enough to comment: see handleCommentCreate.
	mux.HandleFunc("GET /api/p/{project}/comments", proj(PermRead, s.handleCommentList))
	mux.HandleFunc("POST /api/p/{project}/comments", proj(PermRead, s.handleCommentCreate))
	mux.HandleFunc("POST /api/p/{project}/comments/{thread}", proj(PermRead, s.handleCommentUpdate))
	mux.HandleFunc("DELETE /api/p/{project}/comments/{thread}", proj(PermRead, s.handleCommentDelete))
	mux.HandleFunc("GET /api/p/{project}/heat", proj(PermRead, s.handleHeat))
	mux.HandleFunc("GET /api/p/{project}/insights", proj(PermRead, s.handleInsights))
	// Data queries read the index, never the files (dataapply.go). POST
	// because a query is a JSON body, not a URL.
	mux.HandleFunc("POST /api/p/{project}/data/query", proj(PermRead, s.handleDataQuery))
	mux.HandleFunc("POST /api/p/{project}/data/describe", proj(PermRead, s.handleDataDescribe))
	mux.HandleFunc("POST /api/p/{project}/reads", proj(PermRead, s.handleReadReport))
	mux.HandleFunc("POST /api/p/{project}/shares", proj(PermWrite, s.handleShareCreate))
	mux.HandleFunc("GET /api/p/{project}/shares", proj(PermRead, s.handleShareList))
	mux.HandleFunc("PATCH /api/shares/{token}", s.handleShareExpiry)
	mux.HandleFunc("DELETE /api/shares/{token}", s.handleShareRevoke)
	mux.HandleFunc("GET /s/{token}", s.handleShared)

	mux.HandleFunc("GET /api/p/{project}/permissions", s.handleProjectPerms)
	mux.HandleFunc("PUT /api/p/{project}/permissions", s.handleProjectPermDefault)
	mux.HandleFunc("PUT /api/p/{project}/permissions/{email}", s.handleProjectPermSet)
	mux.HandleFunc("DELETE /api/p/{project}/permissions/{email}", s.handleProjectPermClear)

	// Folder rules (folders.go). Same shape as the permission routes above and
	// the same self-checked pattern — they resolve the project and the level
	// themselves because the level they need is not the same for read and
	// write. Nothing enforces a rule on a content route yet; see
	// docs/folder-permissions-prd.md.
	mux.HandleFunc("GET /api/p/{project}/scope", s.handleProjectScope)
	mux.HandleFunc("GET /api/p/{project}/folders", s.handleProjectFolders)
	mux.HandleFunc("PUT /api/p/{project}/folders", s.handleProjectFolderSet)
	mux.HandleFunc("DELETE /api/p/{project}/folders", s.handleProjectFolderClear)
	// The Data setting is the folders' shape: self-checked, admin only.
	mux.HandleFunc("PUT /api/p/{project}/data", s.handleProjectData)

	// The sync (store) API only exists per project: hub mode is what
	// storage-blind devices sync through. Reading the store is how a
	// pull-only (read) device stays current; writing needs write.
	mux.HandleFunc("GET /api/p/{project}/store/list", proj(PermRead, s.handleStoreList))
	mux.HandleFunc("GET /api/p/{project}/store/object", proj(PermRead, s.handleStoreGet))
	mux.HandleFunc("GET /api/p/{project}/store/exists", proj(PermRead, s.handleStoreExists))
	mux.HandleFunc("POST /api/p/{project}/store/sign", proj(PermWrite, s.handleStoreSign))
	mux.HandleFunc("PUT /api/p/{project}/store/object", proj(PermWrite, s.handleStorePut))
	mux.HandleFunc("POST /api/p/{project}/store/append", proj(PermWrite, s.handleStoreAppend))
	if !s.Desktop {
		mux.HandleFunc("POST /api/p/{project}/sync/push", proj(PermWrite, s.handleSyncPush))
		mux.HandleFunc("GET /api/p/{project}/sync/pull", proj(PermRead, s.handleSyncPull))
	}

	// The MCP door and its OAuth endpoints. Registered before the SPA catch-all
	// for the same reason every other route is, and only when configured: a hub
	// with no MCP block has no /mcp at all rather than an unauthenticated one.
	if s.MCP != nil {
		s.MCP.Register(mux.ServeMux)
		mcpHandler := s.MCPHandler()
		mux.Handle("POST /mcp", mcpHandler)
		mux.Handle("GET /mcp", mcpHandler)
		mux.Handle("DELETE /mcp", mcpHandler)
	}

	mux.Handle("GET /", s.frontend(static))
	if s.Auth != nil {
		// Wire clientIP before Register so CLIAuth device-flow IP resolution
		// honors TrustProxy and local/link-local proxies.
		if ci, ok := s.Auth.(interface {
			UseClientIP(func(*http.Request) string)
		}); ok {
			ci.UseClientIP(s.clientIP)
		}
		// The provider registers /auth/* on the concrete mux: those routes are
		// not per-project, so recording them would only add noise to the one
		// consumer of the list.
		s.Auth.Register(mux.ServeMux)
	}
	s.routes = mux.pats
	// Outermost, so every response below it is compressed on the way out —
	// including the ones authGate and the rate limiter write themselves.
	// See compress.go for why streaming survives this.
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.Desktop {
			w.Header().Set("X-Bdrive-Sync", "2")
		}
		gzipResponses(s.rateLimitAuth(s.authGate(s.trackRolloutTraffic(mux)))).ServeHTTP(w, r)
	})
	// Kept so MCP tools can re-enter the API as internal clients (mcp.go).
	// The bare mux, NOT the wrapped handler: a tool call has already passed
	// the OAuth check and carries its identity on the context, so sending it
	// back through authGate would ask a cookie-shaped gate about a request
	// that has no cookie.
	s.apiMux = mux
	s.dataBootOnce.Do(s.dataBoot)
	return h
}

// frontend serves the embedded single-page app. Real asset files (app.js,
// style.css) are served directly; every other GET that isn't an API, auth,
// or share route — or, on a hub, a root-level path shaped like a file —
// returns index.html, so client-side routes like /<project-id>/<path> and
// /join/<token> survive a deep link or refresh.
func (s *Server) frontend(static fs.FS) http.HandlerFunc {
	files := http.FileServerFS(static)
	index, _ := fs.ReadFile(static, "index.html")
	// Split the shell around its hardcoded title once, so a per-URL <title>
	// and og:* block can be spliced into the head without editing (or
	// rebuilding) frontend/. If the marker is ever gone, `marked` is false
	// and every request degrades to today's untouched bytes rather than to a
	// mangled page.
	pre, post, marked := strings.Cut(string(index), "<title>BearDrive</title>")
	return func(w http.ResponseWriter, r *http.Request) {
		upath := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		// This document carries the session cookie and drives share creation,
		// permission edits and project deletion, so it must not be framed by
		// another origin or MIME-sniffed. /s/* sets its own sandbox CSP and
		// never reaches here.
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		// Vite emits content-hashed filenames under assets/, safe to cache
		// forever. Everything else (index.html above all) must revalidate:
		// embedded files carry no modtime, so without no-cache browsers
		// cache heuristically and users see a stale frontend after upgrades.
		// Set on the real asset only, below: deciding on the URL prefix meant
		// a MISS under assets/ answered the app shell marked immutable for a
		// year, so a shared cache pinned index.html at an asset URL forever.
		w.Header().Set("Cache-Control", "no-cache")
		// Reserved prefixes that fell through to the catch-all are genuine
		// 404s — don't mask a mistyped API/auth/share URL with the app shell.
		if strings.HasPrefix(upath, "api/") || strings.HasPrefix(upath, "auth/") || strings.HasPrefix(upath, "s/") {
			http.NotFound(w, r)
			return
		}
		// A hub whose organizations live elsewhere has no org page to show:
		// send the browser where they are actually administered rather than
		// painting a console whose every control would 409. The account menu
		// already links to the same place; this covers bookmarks, history, and
		// hand-typed URLs, which are the paths a link cannot reach.
		if id, ok := strings.CutPrefix(upath, "orgs/"); ok && s.Dir != nil {
			if u := s.Dir.ManageURL(id); !strings.HasPrefix(u, "/") {
				http.Redirect(w, r, u, http.StatusFound)
				return
			}
		}
		if upath != "" && upath != "index.html" {
			if f, err := static.Open(upath); err == nil {
				fi, statErr := f.Stat()
				f.Close()
				if statErr == nil && !fi.IsDir() {
					if strings.HasPrefix(upath, "assets/") {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
					}
					// The /s/ share page runs under `sandbox allow-scripts`, so
					// its origin is opaque: a module script and every import()
					// it makes are fetched with `Origin: null` and blocked
					// without this. That is how share-mermaid.js and mermaid's
					// chunks reach a share page at all.
					//
					// On the real asset ONLY, never on the index.html fallback
					// below: these files are already public, unauthenticated
					// and cookie-less, and `*` forbids credentialed requests by
					// definition, so this grants a cross-origin reader nothing
					// it could not already fetch in no-cors mode.
					w.Header().Set("Access-Control-Allow-Origin", "*")
					files.ServeHTTP(w, r) // a real asset
					return
				}
			}
		}
		// No embedded asset matched, so a root-level dotted path is a request
		// for a file that does not exist, not a client route: in hub mode the
		// first segment is a project id (projectIDRe: UUID or p-xxxxxxxx) or a
		// reserved word (orgs/, billing/, join/), none of which contain a dot.
		// Answering the shell made /llms.txt, /robots.txt and every mistyped
		// root file look like they exist — a soft 200 of login HTML to any
		// crawler probing a conventional path. Deeper dots (/<id>/notes/a.md)
		// are real client routes and untouched. index.html is excluded because
		// the asset block above skips it deliberately and it must keep
		// answering the shell.
		if s.Root != nil && upath != "index.html" &&
			!strings.Contains(upath, "/") && strings.Contains(upath, ".") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// Name the page for unfurlers and crawlers, which never run the JS
		// that would otherwise set it. Name-derived only: this document is
		// served with no session, so nothing from inside a file goes in it.
		// Cache-Control is no-cache here (set above), so varying the head per
		// URL cannot be cached across URLs; assets/* returned long ago.
		title := ""
		if marked {
			title = s.shellTitle(upath)
		}
		if title == "" {
			w.Write(index)
			return
		}
		io.WriteString(w, pre+titleTag(title)+
			ogMeta(title, "", "", "website", requestBaseURL(r)+r.URL.EscapedPath())+post)
	}
}

// handleConfig tells the client how this server is configured. Deliberately
// nothing about the storage backend.
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	mode := "volume"
	if s.Root != nil {
		mode = "hub"
	}
	auth := map[string]any{"enabled": s.Auth != nil}
	if s.Auth != nil {
		auth["cli_login"] = s.Auth.CLILoginPath()
	}
	// Tell the frontend whether self-signup is offered and whether the
	// signed-in user is a hub admin, so it can hide the "Sign up" link and
	// show the admin surfaces. Never leak more than these booleans.
	me := s.requestUser(r)
	brand := ""
	if a, ok := s.Auth.(AccountApprover); ok {
		// Only a hub that owns its accounts can offer self-signup or an admin
		// queue; one whose identities come from elsewhere offers neither.
		auth["allow_signup"] = a.Policy().AllowSignup
		auth["admin"] = me.Admin
	}
	if b, ok := s.Auth.(Brander); ok {
		brand = b.Branding()
	}
	// No fallback: the volume is a storage basename, not a brand. An
	// unconfigured brand stays empty and each app picks its own default
	// (hub: "BearDrive", volume mode: the folder name).
	out := map[string]any{
		"mode":   mode,
		"volume": s.Volume,
		"brand":  brand,
		"upload": map[string]any{
			"enabled": s.Upload.Enabled,
		},
		"auth":  auth,
		"reads": map[string]any{"enabled": s.Reads != nil || s.Desktop},
		// The starting structures the create dialog offers. Served rather
		// than hardcoded in the frontend so a hub that ships another one
		// needs no frontend change.
		"templates": templates.List(),
	}
	if s.Desktop {
		out["desktop"] = true
		if s.DesktopMe != nil {
			if email, name := s.DesktopMe(); email != "" {
				out["me"] = map[string]string{"email": email, "name": name}
			}
		}
	}
	// Outside a managed deployment this block is absent and the frontend
	// never loads a tracker. Outside the `me` check on purpose: a hub with
	// auth off has no signed-in user and should still be measurable.
	// Note the funnel gap this leaves — /auth/* is server-rendered HTML
	// (authlocal.go authPage) with no analytics, so a visitor is counted on
	// the marketing page and again once the app boots, but the signup page
	// itself reports nothing. Same origin means the anonymous id survives
	// the round trip, so attribution holds; only signup-page drop-off is
	// invisible. Wire authPage up if that becomes the question.
	if s.Analytics.Key != "" {
		out["analytics"] = map[string]string{"key": s.Analytics.Key, "host": s.Analytics.Endpoint()}
	}
	// The MCP door, so the account menu can offer connection management only
	// on a hub that has one. A boolean, not the endpoint: the client already
	// knows the origin, and an absent key means the feature is off rather
	// than merely unconfigured.
	if s.MCP != nil {
		out["mcp"] = true
	}
	if s.commentsAvailable() {
		out["comments"] = true
	}
	if me.Email != "" {
		out["me"] = map[string]string{"email": me.Email, "name": me.Name}
		if s.Billing != nil {
			if plan, url, ok := s.Billing(me.Email); ok {
				out["billing"] = map[string]string{"plan": plan, "url": url}
			}
		}
	}
	writeJSON(w, out)
}

func (s *Server) handleProjectList(w http.ResponseWriter, r *http.Request) {
	if s.Projects == nil {
		http.Error(w, "this server does not host projects", http.StatusNotFound)
		return
	}
	// Each row carries the caller's own level, so the frontend can hide write
	// affordances without a second fetch per project on every render.
	visible := []projectView{}
	// Every project on the hub is checked, so the caller's memberships are
	// read once for the whole list rather than once per project.
	var roleOf func(string) string
	email := normEmail(s.requestUser(r).Email)
	if !s.Desktop && s.Dir != nil && s.Auth != nil {
		roleOf = s.orgRoles(email)
	}
	for _, p := range s.Projects.List() {
		var perm string
		if roleOf != nil && p.Org != "" {
			perm = capByGrant(r, p.ID, projectPermWithRole(p, email, roleOf(p.Org)))
		} else {
			perm = s.projectPermOf(r, p)
		}
		if !atLeast(perm, PermRead) {
			continue
		}
		visible = append(visible, projectJSON(p, perm))
	}
	writeJSON(w, map[string]any{"projects": visible})
}

// projectJSON renders a project for the API with the caller's effective level.
// projectView is a Project plus the caller's own effective level on it.
// It embeds rather than re-listing fields on purpose: hand-listing them means
// every new Project field silently fails to reach the client until someone
// remembers to add it here.
type projectView struct {
	Project
	Perm string `json:"perm"`
}

func projectJSON(p Project, perm string) projectView {
	// The grant list and the default belong to /api/p/{id}/permissions, which
	// has its own gate; they'd be noise on every row of every project list.
	//
	// Folders is not noise, it is a LEAK: a folder rule can name a subtree the
	// caller may not know exists, and /api/p/{id}/folders filters its own
	// output (visibleFolders) for exactly that reason. Embedding Project is
	// what makes this line necessary and is still the right shape — a
	// hand-listed struct fails silently in the other direction, by dropping a
	// field nobody remembered to add.
	//
	// GrantedBy and AppFolders leak the same way: an app's folder grant names
	// a path (possibly inside a folder the caller is denied), the app, and the
	// member who gave it. /api/p/{id}/permissions answers for them, filtered.
	p.Perms, p.Default, p.Folders, p.GrantedBy, p.AppFolders = nil, "", nil, nil, nil
	return projectView{p, perm}
}

func (s *Server) handleProjectGet(w http.ResponseWriter, r *http.Request) {
	if s.Projects == nil {
		http.Error(w, "this server does not host projects", http.StatusNotFound)
		return
	}
	p, ok := s.Projects.Get(r.PathValue("project"))
	perm := s.projectPermOf(r, p)
	if !ok || !atLeast(perm, PermRead) {
		http.Error(w, "no such project", http.StatusNotFound)
		return
	}
	writeJSON(w, projectJSON(p, perm))
}

// handleProjectCreate creates a project by name, or returns the existing one
// with that name (create-or-join). Creating is a write, so it follows the
// upload setting.
func (s *Server) handleProjectCreate(w http.ResponseWriter, r *http.Request) {
	if s.Projects == nil {
		http.Error(w, "this server does not host projects", http.StatusNotFound)
		return
	}
	if !s.Upload.Enabled {
		http.Error(w, "this server is read-only; projects cannot be created", http.StatusForbidden)
		return
	}
	var req struct {
		Name string `json:"name"`
		Org  string `json:"org,omitempty"`
		// Template is the starting structure to seed, "" for an empty
		// project (the historical behavior).
		Template string `json:"template,omitempty"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		http.Error(w, "bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	// Resolve the template before anything is created, so an unknown name
	// leaves no project behind.
	var tpl templates.Template
	if req.Template != "" {
		var err error
		if tpl, err = templates.Get(req.Template); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	org, err := s.orgForCreate(r, req.Org)
	if err != nil {
		if errors.Is(err, ErrManagedElsewhere) {
			// A user with no organization on a hub that cannot create one:
			// send them where organizations actually come from, rather than a
			// 403 naming an org that does not exist.
			s.writeDirErr(w, "", err)
			return
		}
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	p, created, err := s.Projects.GetOrCreate(req.Name, org)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if created {
		// The creator is the project's first admin. Both writes are
		// best-effort in the sense that a failure leaves a usable project
		// governed by org owners — but report it rather than lie.
		me := normEmail(s.requestUser(r).Email)
		if me != "" {
			if err := s.Projects.SetCreator(p.ID, me); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			// An org owner is already implicitly admin; an explicit grant on
			// one is refused elsewhere, so don't write one here either.
			if s.Dir == nil || org == "" || s.Dir.Role(org, me) != RoleOwner {
				if err := s.Projects.SetPerm(p.ID, me, PermAdmin); err != nil {
					http.Error(w, err.Error(), http.StatusInternalServerError)
					return
				}
			}
			p, _ = s.Projects.Get(p.ID)
		}
		if tpl.Name != "" {
			// Seeding failure leaves a real, usable project holding part of a
			// template. Say so rather than reporting success; there is no
			// rollback, and deleting a project over a storage hiccup is worse
			// than an honest error.
			if err := s.seedTemplate(r.Context(), p.ID, tpl, s.requestUser(r)); err != nil {
				http.Error(w, fmt.Sprintf("project %s was created, but seeding the %s template failed: %v",
					p.Name, tpl.Name, err), http.StatusBadGateway)
				return
			}
			if err := s.Projects.SetTemplate(p.ID, tpl.Name); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			p, _ = s.Projects.Get(p.ID)
		}
	} else if !atLeast(s.projectPermOf(r, p), PermRead) {
		// GetOrCreate is create-or-join by name: without this, POSTing the
		// name of a project you've been cut off from would hand back its id.
		http.Error(w, permDenied(PermRead), http.StatusForbidden)
		return
	}
	writeJSON(w, map[string]any{"project": projectJSON(p, s.projectPermOf(r, p)), "created": created})
}

// orgForCreate resolves which org a new project lands in: the explicitly
// requested one (must be a membership), else the caller's only org, else —
// for an account in no org yet — a fresh org named after the account, so
// nobody is ever blocked from starting to sync. Orgs disabled → "".
func (s *Server) orgForCreate(r *http.Request, requested string) (string, error) {
	if s.Dir == nil || s.Auth == nil {
		return "", nil
	}
	me := s.requestUser(r)
	if requested != "" {
		if s.Dir.Role(requested, me.Email) == "" {
			return "", fmt.Errorf("you are not a member of organization %q", requested)
		}
		return requested, nil
	}
	mine := s.Dir.OrgsFor(me.Email)
	if len(mine) > 0 {
		return mine[0].ID, nil
	}
	name := me.Name
	if name == "" {
		name = strings.SplitN(me.Email, "@", 2)[0]
	}
	var o Org
	var err error
	if personal, ok := s.Dir.(interface {
		CreatePersonal(name, email string) (Org, error)
	}); ok {
		o, err = personal.CreatePersonal(name, me.Email)
	} else {
		o, err = s.Dir.Create(name, me.Email)
	}
	if err != nil {
		return "", err
	}
	return o.ID, nil
}

// Node is one entry of the file tree returned by the tree endpoint.
type Node struct {
	Name string    `json:"name"`
	Path string    `json:"path,omitempty"`
	Dir  bool      `json:"dir"`
	Size int64     `json:"size,omitempty"`
	Time time.Time `json:"time,omitzero"`
	// Same three-field "who" shape as HistoryEntry (history.go), so the
	// frontend has one attribution helper for every surface.
	User     string `json:"user,omitempty"`
	UserName string `json:"user_name,omitempty"`
	Author   string `json:"author,omitempty"`
	Device   string `json:"device,omitempty"`
	// Link is the symlink target, verbatim. Set only on symlink entries; the
	// viewer shows it and never follows it.
	Link     string  `json:"link,omitempty"`
	Children []*Node `json:"children,omitempty"`
}

func treeStateETag(seq, rev int64, scopeTag string, slim bool) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("s2-tree:%d:%d:%t:%s", seq, rev, slim, scopeTag)))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func (s *Server) handleTree(v *volume, w http.ResponseWriter, r *http.Request) {
	w.Header().Add("Vary", receiptHeader)
	vis := s.visibility(r)
	slim := r.URL.Query().Get("slim") == "1"
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil && r.Header.Get("If-None-Match") != "" {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err == nil {
			rcs := parseReceipts(r)
			if seq, rev, covered, err := rs.ops.ProjectStateAndCoversReceipts(r.Context(), rs.project, rcs); err == nil && covered {
				etag := treeStateETag(seq, rev, vis.tag, slim)
				if etagMatches(r.Header.Get("If-None-Match"), etag) {
					h := w.Header()
					h.Set("ETag", etag)
					h.Set("Cache-Control", "no-cache")
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}
	snap, err := v.snapshotForRequest(r)
	if err != nil {
		if errors.Is(err, errReceiptUnavailable) {
			snapshotErr(w, err)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	var enc *encodedJSON
	if !vis.hides() {
		enc, err = snap.fullTree(slim)
	} else {
		enc, err = v.filteredTree(snap, vis, slim)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	etag := enc.etag
	if snap.hasOpsState {
		etag = treeStateETag(snap.seq, snap.rev, vis.tag, slim)
	}
	writeEncodedJSONWithETag(w, r, enc, etag)
}

func (v *volume) filteredTree(snap *snapshot, vis pathFilter, slim bool) (*encodedJSON, error) {
	key := treeCacheKey{gen: snap.gen, tag: vis.tag, slim: slim}
	v.treeMu.Lock()
	if e := v.treeCache[key]; e != nil {
		v.treeTick++
		e.used = v.treeTick
		enc := e.enc
		v.treeMu.Unlock()
		return enc, nil
	}
	v.treeMu.Unlock()
	tree := buildTree(visibleFiles(snap.files, vis), slim)
	enc, err := encodeJSON(tree)
	if err != nil {
		return nil, err
	}
	v.treeMu.Lock()
	if v.treeCache == nil {
		v.treeCache = make(map[treeCacheKey]*treeCacheEntry)
	}
	v.treeTick++
	v.treeCache[key] = &treeCacheEntry{enc: enc, used: v.treeTick}
	for len(v.treeCache) > 16 {
		var victim treeCacheKey
		var oldest uint64
		for k, e := range v.treeCache {
			if k == key {
				continue
			}
			if oldest == 0 || e.used < oldest {
				victim, oldest = k, e.used
			}
		}
		delete(v.treeCache, victim)
	}
	v.treeMu.Unlock()
	return enc, nil
}

// visibleFiles drops the entries this account may not read. It returns the
// original map untouched when the filter hides nothing, which is every project
// on a hub that has never used a folder rule — so the tree of a project with
// no rules costs exactly what it did before.
func visibleFiles(files map[string]FileInfo, f pathFilter) map[string]FileInfo {
	if !f.hides() {
		return files
	}
	out := make(map[string]FileInfo, len(files))
	for p, fi := range files {
		if f.canRead(p) {
			out[p] = fi
		}
	}
	return out
}

func buildTree(files map[string]FileInfo, slim bool) *Node {
	root := &Node{Name: "/", Dir: true}
	dirs := map[string]*Node{"": root}
	for p, fi := range files {
		parent := root
		off := 0
		for {
			slash := strings.IndexByte(p[off:], '/')
			if slash < 0 {
				break
			}
			dp := p[:off+slash]
			n, ok := dirs[dp]
			if !ok {
				var nodePath string
				if !slim {
					nodePath = dp
				}
				n = &Node{Name: p[off : off+slash], Path: nodePath, Dir: true}
				dirs[dp] = n
				parent.Children = append(parent.Children, n)
			}
			parent = n
			off += slash + 1
		}
		var nodePath string
		if !slim {
			nodePath = p
		}
		parent.Children = append(parent.Children, &Node{
			Name: p[off:], Path: nodePath,
			Size: fi.Size, Time: fi.Time, Link: fi.Link,
			User: fi.User, UserName: fi.UserName, Author: fi.Author, Device: fi.Device,
		})
	}
	sortTree(root)
	return root
}

func asciiLowerCmp(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= 0x80 || cb >= 0x80 {
			la, lb := strings.ToLower(a), strings.ToLower(b)
			if la != lb {
				if la < lb {
					return -1
				}
				return 1
			}
			if a < b {
				return -1
			}
			if a > b {
				return 1
			}
			return 0
		}
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			if ca < cb {
				return -1
			}
			return 1
		}
	}
	if len(a) != len(b) {
		if len(a) < len(b) {
			return -1
		}
		return 1
	}
	if a < b {
		return -1
	}
	if a > b {
		return 1
	}
	return 0
}

func sortTree(n *Node) {
	if len(n.Children) > 1 {
		slices.SortFunc(n.Children, func(a, b *Node) int {
			if a.Dir != b.Dir {
				if a.Dir {
					return -1 // folders first, like Obsidian
				}
				return 1
			}
			return asciiLowerCmp(a.Name, b.Name)
		})
	}
	for _, c := range n.Children {
		if c.Dir {
			sortTree(c)
		}
	}
}

// lookup resolves ?path= against the volume's current snapshot.
func (s *Server) lookup(v *volume, r *http.Request) (string, FileInfo, int, error) {
	p := r.URL.Query().Get("path")
	if p == "" {
		return "", FileInfo{}, http.StatusBadRequest, fmt.Errorf("missing ?path=")
	}
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		if err := rs.ops.EnsureBackfilled(r.Context(), rs.project, rs.Backend); err != nil {
			log.Printf("beardrive: backfill project %s: %v", rs.project, err)
			return "", FileInfo{}, http.StatusBadGateway, fmt.Errorf("content temporarily unavailable")
		}
		// S2 reads directly from the linearizable SQL primary table, so any
		// committed write is already visible regardless of X-Bdrive-Receipt
		// (matching S1's contract where unknown/external receipts still serve 200).
		fi, found, err := rs.ops.LiveFile(r.Context(), rs.project, p)
		if err != nil {
			log.Printf("beardrive: read project file %s: %v", p, err)
			return "", FileInfo{}, http.StatusBadGateway, fmt.Errorf("content temporarily unavailable")
		}
		if !found {
			to, moved, err := rs.ops.ResolveForward(r.Context(), rs.project, p)
			if err != nil {
				log.Printf("beardrive: resolve forward %s: %v", p, err)
				return "", FileInfo{}, http.StatusBadGateway, fmt.Errorf("content temporarily unavailable")
			}
			if !moved {
				return "", FileInfo{}, http.StatusNotFound, fmt.Errorf("no such file: %s", p)
			}
			tfi, tFound, err := rs.ops.LiveFile(r.Context(), rs.project, to)
			if err != nil {
				log.Printf("beardrive: read project file %s: %v", to, err)
				return "", FileInfo{}, http.StatusBadGateway, fmt.Errorf("content temporarily unavailable")
			}
			if !tFound {
				return "", FileInfo{}, http.StatusNotFound, fmt.Errorf("no such file: %s", p)
			}
			p, fi = to, tfi
		}
		if !s.visibility(r).canRead(p) {
			return "", FileInfo{}, http.StatusNotFound, fmt.Errorf("no such file: %s", p)
		}
		return p, fi, 0, nil
	}
	// Receipt-checked: a read that follows a write through another hub
	// process must find it — and must find it BEFORE any conditional request
	// is answered, or a 304 for the version the write replaced comes back.
	snap, err := v.snapshotForRequest(r)
	if errors.Is(err, errReceiptUnavailable) {
		return "", FileInfo{}, http.StatusServiceUnavailable, err
	}
	if err != nil {
		log.Printf("beardrive: read project snapshot: %v", err)
		return "", FileInfo{}, http.StatusBadGateway, fmt.Errorf("content temporarily unavailable")
	}
	fi, ok := snap.files[p]
	if !ok {
		// A path a client has just pushed may not be in the snapshot yet while
		// a background rebuild catches up (refreshThen).
		if cur, err := v.current(r.Context()); err == nil && cur != snap {
			snap = cur
			fi, ok = snap.files[p]
		}
	}
	if !ok {
		// The address is empty — but the file may have moved out of it. A
		// LIVE path always wins, which falls out of the ordering: the
		// snapshot hit above returns first, so nothing redirects while
		// something still answers at the old address.
		moves, err := snap.moveIndex(r.Context())
		if err != nil {
			log.Printf("beardrive: read move index: %v", err)
			return "", FileInfo{}, http.StatusBadGateway, fmt.Errorf("content temporarily unavailable")
		}
		to, moved := resolveForward(moves, snap.files, p)
		if !moved {
			return "", FileInfo{}, http.StatusNotFound, fmt.Errorf("no such file: %s", p)
		}
		// The canonical path is what gets returned, so the read is recorded
		// against it (heat doesn't split across old and new) and the render
		// payload names it.
		p, fi = to, snap.files[to]
	}
	// A path inside a folder this account may not read answers exactly as a
	// path that does not exist — 404, same words. 403 would confirm the file
	// is there, which is most of what a hidden folder is hiding. Same rule the
	// project level already applies (perms.go's project()).
	if !s.visibility(r).canRead(p) {
		return "", FileInfo{}, http.StatusNotFound, fmt.Errorf("no such file: %s", p)
	}
	return p, fi, 0, nil
}

func (s *Server) serveBlob(v *volume, w http.ResponseWriter, r *http.Request, attach bool) {
	// The answer depends on the receipts: a cache must not hand the bytes it
	// stored for a request without them to one that carries them.
	w.Header().Add("Vary", receiptHeader)
	p, fi, code, err := s.lookup(v, r)
	if err != nil {
		lookupErr(w, code, err)
		return
	}
	setCanonical(w, r, p)
	// Count the read before the ETag check: a 304 render is still a person
	// reading the file, and skipping it would undercount the hottest pages.
	s.recordRead(r, p)
	ct := contentType(p)
	// The editable view is a different body off the same blob, so it needs a
	// different validator — and it needs it HERE, before the conditional. Left
	// sharing the plain render's tag, a browser holding the plain bytes gets a
	// 304 for ?edit=1 and shows a page with nothing to click, which looks
	// exactly like the feature being broken.
	edit := !attach && editView(r, ct, true) && s.mayWritePath(r, p)
	pvWanted := !attach && !edit && isPrintView(r, ct, true)
	comment := !attach && !edit && !pvWanted && commentView(r, ct) && s.commentsAvailable()
	etag := `"` + fi.Blob + `"`
	if edit {
		etag = `"` + fi.Blob + `-edit"`
	} else if pvWanted {
		etag = `"` + fi.Blob + `-print"`
	} else if comment {
		etag = `"` + fi.Blob + `-comment"`
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		setConditionalCacheHeaders(w, etag, "private, no-cache")
		w.WriteHeader(http.StatusNotModified)
		return
	}
	rc, err := v.source.Open(r.Context(), p, fi)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
		return
	}
	defer rc.Close()
	// body is what actually gets streamed. It is rc until something needs to
	// read ahead — only the editable view does — after which it is rc with the
	// read-ahead spliced back on the front.
	var body io.Reader = rc
	setConditionalCacheHeaders(w, etag, "private, no-cache")
	w.Header().Set("Content-Type", ct)
	// nosniff on both branches, the sandbox CSP only on the inline one: an
	// attachment is not rendered, and TestInlineHTMLIsSandboxed pins that
	// /download answers with a disposition INSTEAD of a CSP.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	pv := false
	if attach {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", path.Base(p)))
	} else {
		w.Header().Set("Content-Type", inlineType(ct))
		sandboxInline(w, ct)
		// The editable view is served INSTEAD of the stored bytes, so it gets
		// its say before the print view and before anything is streamed.
		// Declining is always safe: the reader falls through to the ordinary
		// render and sees the file, just not a clickable one.
		if edit {
			done, rest := s.serveEditable(w, rc)
			if done {
				return
			}
			body = rest // whatever stamping consumed, put back in front
		}
		pv = printView(w, r, ct, true)
	}
	// A print view appends printSuffix after the stored bytes, and the comment
	// view its bootstrap, so the source's own length stops being the body's
	// length — promising it would truncate the script right back off again.
	if !pv && !comment {
		setContentLength(w, body)
	}
	copyOrAbort(w, body)
	if pv {
		io.WriteString(w, printSuffix)
	} else if comment {
		io.WriteString(w, commentSuffix)
	}
}

// serveEditable answers with the stamped variant of an HTML file, reporting
// whether it did and, when it did not, handing back a reader positioned where
// the caller left off. Stamping has to read ahead — an element is only known to
// be innermost once its end tag arrives — so declining after a partial read
// must put those bytes back, or the fallback render serves a truncated file.
//
// The caller has already set the -edit ETag: that decision has to be made
// before the conditional request is answered, which is upstream of here.
func (s *Server) serveEditable(w http.ResponseWriter, rc io.Reader) (bool, io.Reader) {
	src, err := readCapped(rc, maxEditableHTML)
	if err != nil {
		if errors.Is(err, errEditTooLarge) {
			// Past the buffering ceiling: serve it plainly, whole.
			return false, io.MultiReader(bytes.NewReader(src), rc)
		}
		storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
		return true, nil
	}
	out := stampEditable(src, editScriptURL)
	w.Header().Set("Content-Length", fmt.Sprint(len(out)))
	w.Write(out)
	return true, nil
}

// setContentLength promises a body length only when the thing about to be
// streamed can be measured. FileInfo.Size comes off a journal op — JSON a
// client pushed — so echoing it made the hub promise a length it had no way
// to keep: a padded or truncated response for every download of that file,
// declared by anyone who can push a journal. When the source cannot measure
// (an object store's response body), no header goes out and net/http streams
// chunked, which is a slightly worse progress bar and a true one.
func setContentLength(w http.ResponseWriter, rc io.Reader) {
	switch v := rc.(type) {
	case interface{ Stat() (fs.FileInfo, error) }: // *os.File: file:// backend, DirSource
		if fi, err := v.Stat(); err == nil && fi.Mode().IsRegular() {
			w.Header().Set("Content-Length", fmt.Sprint(fi.Size()))
		}
	case interface{ Size() int64 }: // GCS *storage.Reader, bytes.Reader
		w.Header().Set("Content-Length", fmt.Sprint(v.Size()))
	}
}

func (s *Server) handleFile(v *volume, w http.ResponseWriter, r *http.Request) {
	s.serveBlob(v, w, r, false)
}

func (s *Server) handleDownload(v *volume, w http.ResponseWriter, r *http.Request) {
	s.serveBlob(v, w, r, true)
}

const renderVersion = "v1"

func renderETag(path string, fi FileInfo, wikiSuffix string) string {
	if wikiSuffix == "" {
		wikiSuffix = "w0"
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s",
		renderVersion, path, fi.Blob, fi.Size, fi.Time.UTC().UnixNano(),
		fi.Author, fi.User, fi.UserName, fi.Device, wikiSuffix)
	sum := h.Sum(nil)
	return fmt.Sprintf(`"r-%x"`, sum[:12])
}

func renderWikiSuffixFromState(vis pathFilter, hasWiki bool, seq, rev int64) string {
	if !hasWiki {
		return "w0"
	}
	return fmt.Sprintf("w1-%s-%d-%d", vis.tag, seq, rev)
}

func (s *Server) renderWikiSuffix(ctx context.Context, v *volume, vis pathFilter, hasWiki bool) (string, bool) {
	if !hasWiki {
		return "w0", true
	}
	seq, rev, ok := s.renderStateToken(ctx, v, true)
	if !ok {
		return "", false
	}
	return renderWikiSuffixFromState(vis, true, seq, rev), true
}

const maxRenderBytes = 2 << 20

var errRenderTooLarge = errors.New("file too large to render")

func writeRenderTooLarge(w http.ResponseWriter, size int64) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusRequestEntityTooLarge)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": errRenderTooLarge.Error(),
		"size":  size,
		"limit": maxRenderBytes,
	})
}

func readLimitedRender(rc io.ReadCloser) ([]byte, bool, error) {
	defer rc.Close()
	src, err := io.ReadAll(io.LimitReader(rc, maxRenderBytes+1))
	if err != nil {
		return nil, false, err
	}
	if len(src) > maxRenderBytes {
		return nil, true, nil
	}
	return src, false, nil
}

// buildRenderDoc builds the rendered Markdown JSON payload shared by
// handleRender and inline POST /ycollab/sync?render=1 responses.
func buildRenderDoc(p string, fi FileInfo, src []byte) (map[string]any, error) {
	if len(src) > maxRenderBytes {
		return nil, errRenderTooLarge
	}
	pairs, html, err := RenderMarkdownPairs(src)
	if err != nil {
		return nil, err
	}
	doc := map[string]any{
		"path": p, "html": html,
		"size": fi.Size, "time": fi.Time, "author": fi.Author, "device": fi.Device,
	}
	if fi.Blob != "" {
		doc["sha"] = fi.Blob
	}
	// Frontmatter travels as data, not as a table baked into html — the
	// viewer lays it out in a side panel. Omitted when the document has
	// none, so the client shows no panel rather than an empty one.
	if len(pairs) > 0 {
		doc["frontmatter"] = pairs
	}
	// Omitted rather than sent empty, so a journal from before accounts
	// existed still renders its Author instead of a blank attribution.
	if fi.User != "" {
		doc["user"] = fi.User
	}
	if fi.UserName != "" {
		doc["user_name"] = fi.UserName
	}
	if f := renderFindings(src); len(f) > 0 {
		doc["findings"] = f
	}
	return doc, nil
}

func (s *Server) handleRender(v *volume, w http.ResponseWriter, r *http.Request) {
	if sha := r.URL.Query().Get("sha"); sha != "" {
		s.renderVersion(v, w, r, sha)
		return
	}
	w.Header().Add("Vary", receiptHeader)
	p, fi, code, err := s.lookup(v, r)
	if err != nil {
		lookupErr(w, code, err)
		return
	}
	setCanonical(w, r, p)
	s.recordRead(r, p)
	if fi.Size > maxRenderBytes {
		writeRenderTooLarge(w, fi.Size)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	vis := s.visibility(r)
	if inm := r.Header.Get("If-None-Match"); inm != "" && fi.Blob != "" {
		if raw, cached := s.wikiLinkCache.Load(fi.Blob); cached {
			hasWiki, _ := raw.(bool)
			if suffix, ok := s.renderWikiSuffix(r.Context(), v, vis, hasWiki); ok {
				etag := renderETag(p, fi, suffix)
				if etagMatches(inm, etag) {
					w.Header().Set("ETag", etag)
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}
	rc, err := v.source.Open(r.Context(), p, fi)
	if err != nil {
		storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
		return
	}
	src, tooLarge, err := readLimitedRender(rc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if tooLarge {
		writeRenderTooLarge(w, fi.Size)
		return
	}
	doc, err := buildRenderDoc(p, fi, src)
	if err != nil {
		if errors.Is(err, errRenderTooLarge) {
			writeRenderTooLarge(w, fi.Size)
			return
		}
		http.Error(w, fmt.Sprintf("render: %v", err), http.StatusInternalServerError)
		return
	}
	hasWiki, seq, rev, resolvedOK := s.attachWikilinks(r.Context(), v, vis, fi.Blob, doc)
	if hasWiki && !resolvedOK {
		w.Header().Del("ETag")
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, doc)
		return
	}
	etag := renderETag(p, fi, renderWikiSuffixFromState(vis, hasWiki, seq, rev))
	w.Header().Set("ETag", etag)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, doc)
}

// renderFindings is the share gate's credential scan on the path every file
// takes. The gate could name the rule and the line well enough to refuse to
// publish a file while the viewer rendered the same key as ordinary prose
// (BEA-147), so the render response carries the finding too — advisory only,
// nothing is blocked and nothing is redacted, since a member who can open the
// file could already read the key.
//
// Rule ids and line numbers only. The matched text must never reach a
// response body; see the doc comment on secrets.Scan.
//
// The cap is a slice rather than the LimitReader the two streaming callers
// use: the render path already holds the whole file, because that is what
// RenderMarkdown needs. Same ScanLimit either way, so the badge and the share
// dialog can never disagree about the same file.
func renderFindings(src []byte) []secrets.Finding {
	if len(src) > secrets.ScanLimit {
		src = src[:secrets.ScanLimit]
	}
	return secrets.Scan(src)
}

// renderVersion renders one exact past version by content hash — the
// markdown counterpart of /blob?sha=, so opening an old .md from history
// shows a rendered page instead of raw source. Provenance is not returned:
// the caller already has the history entry it clicked. Viewing history is
// never a read (see the read-heat invariant), so nothing is recorded.
func (s *Server) renderVersion(v *volume, w http.ResponseWriter, r *http.Request, sha string) {
	if !blobRe.MatchString(sha) {
		http.Error(w, "invalid sha", http.StatusBadRequest)
		return
	}
	rs := storeSource(v, w)
	if rs == nil {
		return
	}
	// Same gate as /blob: this door serves a past version by content address,
	// so it must answer the same question about the same bytes.
	vis := s.visibility(r)
	if !vis.visibleSHA(r.Context(), rs, sha) {
		http.Error(w, "no such version", http.StatusNotFound)
		return
	}
	reqPath := r.URL.Query().Get("path")
	psum := sha256.Sum256([]byte(reqPath))
	baseTag := sha + `-render-` + hex.EncodeToString(psum[:6])
	if inm := r.Header.Get("If-None-Match"); inm != "" {
		if raw, cached := s.wikiLinkCache.Load(sha); cached {
			hasWiki, _ := raw.(bool)
			if suffix, ok := s.renderWikiSuffix(r.Context(), v, vis, hasWiki); ok {
				etag := `"` + baseTag + `-` + suffix + `"`
				if etagMatches(inm, etag) && (vis.hides() || vis.shaExists(r.Context(), rs, sha)) {
					setConditionalCacheHeaders(w, etag, "private, no-cache")
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}
	rc, err := rs.OpenBlob(r.Context(), sha)
	if err != nil {
		http.Error(w, "no such version", http.StatusNotFound)
		return
	}
	src, tooLarge, err := readLimitedRender(rc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if tooLarge {
		sz, ok, _ := rs.BlobSize(r.Context(), sha)
		if !ok || sz <= maxRenderBytes {
			sz = maxRenderBytes + 1
		}
		writeRenderTooLarge(w, sz)
		return
	}
	pairs, html, err := RenderMarkdownPairs(src)
	if err != nil {
		http.Error(w, fmt.Sprintf("render: %v", err), http.StatusInternalServerError)
		return
	}
	doc := map[string]any{
		"path": reqPath, "html": html, "size": len(src), "sha": sha,
	}
	if len(pairs) > 0 {
		doc["frontmatter"] = pairs
	}
	// The history view goes through this same endpoint, so scanning here too
	// is what stops the badge vanishing the moment you click into history on
	// the very file it was warning about.
	if f := renderFindings(src); len(f) > 0 {
		doc["findings"] = f
	}
	hasWiki, seq, rev, resolvedOK := s.attachWikilinks(r.Context(), v, vis, sha, doc)
	if hasWiki && !resolvedOK {
		w.Header().Del("ETag")
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, doc)
		return
	}
	etag := `"` + baseTag + `-` + renderWikiSuffixFromState(vis, hasWiki, seq, rev) + `"`
	setConditionalCacheHeaders(w, etag, "private, no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), etag) && (vis.hides() || vis.shaExists(r.Context(), rs, sha)) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, doc)
}

// inlineMarkup reports whether a Content-Type names something the browser
// parses as a DOCUMENT in a top-level navigation, which is what makes it a
// script-execution vehicle on whatever origin served it.
//
// It is deliberately a property and not a list of extensions. The list was the
// bug: it named text/html, image/svg and *xhtml*, and the whole XML family sat
// outside it while having exactly the property — an XML document carries its
// own `<?xml-stylesheet type="text/xsl"?>`, the browser applies the XSLT (the
// stylesheet is same-origin, the attacker uploads it to the same project) and
// renders the result, which is HTML, in the hub's origin with the reader's
// session. Anything that parses as markup belongs here; when in doubt, add it.
func inlineMarkup(ct string) bool {
	ct = strings.ToLower(ct)
	for _, m := range []string{"text/html", "xhtml", "svg", "/xml", "+xml"} {
		if strings.Contains(ct, m) {
			return true
		}
	}
	return false
}

// inlineType is the Content-Type the hub is willing to have a browser PARSE
// when it serves stored bytes inline.
//
// The XML family is declared inert. The sandbox CSP below already removes its
// capability — but it removes it by making the document render as nothing at
// all (the stylesheet an XML document names is sandboxed too, so the XSLT
// never runs and there is no document), and "you see nothing" is a poor answer
// for a reader who clicked a .xml. Declaring it text is both the stronger
// answer — it needs no CSP support in the browser, and nothing parses a
// document — and the more useful one: the reader sees the source.
//
// HTML, XHTML and SVG keep their real type. The app has always served them,
// and for them the sandbox is a complete wall rather than a blank page.
func inlineType(ct string) string {
	l := strings.ToLower(ct)
	if inlineMarkup(l) && !strings.Contains(l, "html") && !strings.Contains(l, "svg") {
		return "text/plain; charset=utf-8"
	}
	return ct
}

// sandboxInline walls off markup the hub serves from its own origin: synced
// HTML (any flavour), scriptable SVG and the XML family run in an opaque
// sandboxed origin — same posture as /s/* share pages — so they can never
// touch the API or the reader's session cookie. Every route that streams
// stored bytes inline calls this: the live file (serveBlob) and any past
// version (history's handleBlob), which serve identical content and must not
// differ in their wall.
// It also stamps nosniff on every response it sees. The wall above keys off
// the Content-Type the hub declared; without nosniff a browser is free to
// sniff attacker-written bytes into a document type the hub never named, which
// is the same capability arriving through a door the CSP never opened.
func sandboxInline(w http.ResponseWriter, ct string) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if inlineMarkup(ct) {
		w.Header().Set("Content-Security-Policy", inlineSandbox)
	}
}

// inlineSandbox is the CSP on every inline render of stored markup. Without
// allow-downloads a sandboxed document can save nothing — not a data: link,
// not a blob a "Download CSV" button builds, not even a link to an
// attachment — so every export button in a synced report did nothing at all.
// What it grants is the disk, not the hub: the origin stays opaque (no
// allow-same-origin, ever), so the page still cannot reach the API or the
// session, and it cannot read back what it saved. The cost is that a page
// can start a download without a click — anyone who could author that page
// can already put the same file in the project for the reader to download.
// The app's iframe (FileView.tsx's HtmlView) carries the same flags; a
// browser applies the intersection, so dropping it from either side would
// block downloads again.
const inlineSandbox = "sandbox allow-scripts allow-downloads"

// printSuffix is appended to an HTML print view so the document opens the
// browser's print dialog itself. Nothing else can open it: the app shell
// renders synced HTML in a cross-origin frame, and a cross-origin frame
// prints CLIPPED to its box — the parent cannot measure the content to size
// it, and an over-tall guess prints the difference as blank pages. So the
// print button opens the document as a top-level page, where the browser
// paginates it natively, and this is what presses Print.
const printSuffix = "<script>addEventListener('load',function(){print()})</script>"

// printView reports whether this request asked for the self-printing variant
// of an inline render, and if so relaxes the sandbox by exactly one flag.
// allow-modals is what a sandboxed document needs to call print() at all (the
// same flag that gates alert/confirm). allow-same-origin stays OFF, so the
// document is still opaque: it can no more reach the API or the reader's
// session cookie than the iframe render it replaces.
//
// text/html only. The suffix is appended AFTER the stored bytes, which HTML's
// parser accepts and application/xhtml+xml — parsed as XML, where trailing
// content after the root element is fatal — does not. Every other type the
// hub serves inline is either not a document or not one a script belongs in.
// Callers pass false for `inline` on the download doors: an attachment is
// saved, not rendered, and appending to it would corrupt the file on disk.
func isPrintView(r *http.Request, ct string, inline bool) bool {
	if !inline || r.URL.Query().Get("print") != "1" {
		return false
	}
	return strings.HasPrefix(strings.ToLower(ct), "text/html")
}

func printView(w http.ResponseWriter, r *http.Request, ct string, inline bool) bool {
	if !isPrintView(r, ct, inline) {
		return false
	}
	w.Header().Set("Content-Security-Policy", inlineSandbox+" allow-modals")
	return true
}

func contentType(p string) string {
	switch strings.ToLower(path.Ext(p)) {
	case ".md", ".markdown":
		return "text/markdown; charset=utf-8"
	case ".txt", ".log", ".go", ".py", ".js", ".ts", ".sh", ".yaml", ".yml", ".toml", ".csv":
		return "text/plain; charset=utf-8"
	case ".json":
		return "application/json"
	}
	if t := mime.TypeByExtension(path.Ext(p)); t != "" {
		return t
	}
	return "application/octet-stream"
}

// storageErr answers a failed storage operation. The detail goes to the log,
// never to the client: an object-store error names the hub's absolute path
// (or, on S3, its bucket and key), which no project member has any business
// learning from a missing file.
func storageErr(w http.ResponseWriter, code int, msg string, err error) {
	log.Printf("beardrive: %s: %v", msg, err)
	http.Error(w, msg, code)
}

func writeJSON(w http.ResponseWriter, v any) {
	writeJSONStatus(w, http.StatusOK, v)
}

/*
writeJSONCached is writeJSON for a response worth revalidating instead of

	re-sending: the whole file tree, the whole heat map.

	The ETag is over the encoded bytes, which means encoding them even for a
	304 — the saving is the transfer, not the work, and the work was already
	being done (buildTree walks a snapshot that is itself cached). For a
	5,700-node project that is ~150 KB compressed versus 30 bytes.

	Cache-Control: no-cache is REVALIDATE, not "do not store": the browser
	keeps the body and asks whether it still holds, which is the entire point.
	Without it a heuristic cache would serve a tree from an hour ago with no
	way for anyone to notice.
*/
func writeJSONCached(w http.ResponseWriter, r *http.Request, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		// No Content-Type and no body: a 304 carries neither, and gzipWriter
		// leaves this status alone for the same reason.
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	w.Write(body)
}

// writeEncodedJSON is writeJSONCached for a body encoded ahead of time. The
// gzip middleware passes a body that already carries Content-Encoding through
// untouched, so the compressed bytes are served as they are.
func writeEncodedJSON(w http.ResponseWriter, r *http.Request, enc *encodedJSON) {
	writeEncodedJSONWithETag(w, r, enc, enc.etag)
}

func writeEncodedJSONWithETag(w http.ResponseWriter, r *http.Request, enc *encodedJSON, etag string) {
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", "no-cache")
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	h.Set("Content-Type", "application/json")
	if acceptsGzip(r.Header.Get("Accept-Encoding")) {
		h.Set("Content-Encoding", "gzip")
		w.Write(enc.gz)
		return
	}
	w.Write(enc.body)
}

func setConditionalCacheHeaders(w http.ResponseWriter, etag, cacheControl string) {
	h := w.Header()
	h.Set("ETag", etag)
	h.Set("Cache-Control", cacheControl)
	addVary(h, "Accept-Encoding")
}

// etagMatches handles the header as sent: a comma-separated list, entries
// possibly weak-prefixed, and `*` meaning any current representation.
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		candidate := strings.TrimSpace(part)
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

// writeJSONStatus is writeJSON for the answers a client has to read the body
// of — a 409 whose findings the CLI and the browser both decode.
func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// lookupErr answers a failed lookup; a receipt refold that could not reach
// storage says when to come back.
func lookupErr(w http.ResponseWriter, code int, err error) {
	if code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, err.Error(), code)
}

/* Causal receipts: read-your-own-writes across hub processes.

   A hub is more than one process, and each one caches its fold for refresh.
   A write answered by process A is in storage the moment A answers, but
   process B can keep serving its cached fold for up to refresh — so the
   writer's next read, routed to B, 404s the file it just created or shows the
   version it just restored over.

   Every synchronous write door therefore answers with the (device, seq) of the
   journal op it appended — X-Bdrive-Receipt: <device>:<seq> — and a client
   echoes the receipts of its recent writes on its reads. A process whose fold
   does not cover one refolds ONCE (bypassing refresh) before answering. A
   receipt costs nothing when the cached fold already covers it, which is
   every request but the first after a write, and a receipt a fresh fold still
   lacks (forged, or from another project) is remembered for
   receiptMissCooldown so it cannot buy a storage List per request. */

const (
	receiptHeader = "X-Bdrive-Receipt"
	// maxReceipts bounds the tokens one request may carry: a client echoes
	// only its last few writes.
	maxReceipts         = 4
	receiptMissCooldown = 5 * time.Second
	// maxUnseenReceipts caps each negative receipt cache (per volume, and per
	// project for comments): a client minting fresh forged receipts must not
	// grow hub memory without bound.
	maxUnseenReceipts = 256
)

var errReceiptUnavailable = errors.New("the change this request follows is not readable yet")

// journalReceipt names one journal op: the device whose journal holds it and
// its seq there.
type journalReceipt struct {
	dev string
	seq int64
}

func (rc journalReceipt) String() string { return rc.dev + ":" + strconv.FormatInt(rc.seq, 10) }

// receiptOf is the receipt of an appended op, "" when it carries none.
func receiptOf(op journal.Op) string {
	if op.Device == "" || op.Seq <= 0 {
		return ""
	}
	return journalReceipt{dev: op.Device, seq: op.Seq}.String()
}

// fileReceipt is the receipt of the op that produced fi, "" for a source that
// does not record one (DirSource).
func fileReceipt(fi FileInfo) string {
	return receiptOf(journal.Op{Device: fi.DeviceID, Seq: fi.Seq})
}

// parseReceipts reads the first maxReceipts tokens a request carries, from
// X-Bdrive-Receipt and then from ?r= — an iframe's document request cannot
// set a header, so a frame URL carries its receipt as a query parameter. Both
// sources share the one cap, so a request cannot buy more refolds by
// splitting its tokens. Malformed tokens are dropped without a word: a
// receipt is a hint, and a bad one must cost nothing, least of all a storage
// call. A receipt is never authority: it only decides whether to refold.
func parseReceipts(r *http.Request) []journalReceipt {
	lines := r.Header.Values(receiptHeader)
	if r.URL != nil {
		lines = append(lines[:len(lines):len(lines)], r.URL.Query()["r"]...)
	}
	return parseReceiptLines(lines)
}

// parseHeaderReceipts is parseReceipts for a caller holding only headers.
func parseHeaderReceipts(h http.Header) []journalReceipt {
	return parseReceiptLines(h.Values(receiptHeader))
}

func parseReceiptLines(lines []string) []journalReceipt {
	var out []journalReceipt
	n := 0
	for _, line := range lines {
		for _, tok := range strings.Split(line, ",") {
			if n == maxReceipts {
				return out
			}
			n++
			tok = strings.TrimSpace(tok)
			i := strings.LastIndexByte(tok, ':')
			if i <= 0 {
				continue
			}
			seq, err := strconv.ParseInt(tok[i+1:], 10, 64)
			if err != nil || seq <= 0 || !deviceIDRe.MatchString(tok[:i]) {
				continue
			}
			out = append(out, journalReceipt{dev: tok[:i], seq: seq})
		}
	}
	return out
}

// seqCoverage is the highest seq a fold read from each device's journal.
// Devices append to their own journal only, in seq order, so a fold that read
// seq n of a device read every op of it up to n.
//
// A full fold knows it exactly (exactCoverage). A checkpoint or incremental
// fold never sees the ops it skipped, so its coverage is derived — lazily, on
// the first receipt that asks — from the winning op of every path and
// tombstone it holds: a lower bound, which can only cost a refold, never claim
// an op the fold lacks.
type seqCoverage struct {
	once  sync.Once
	build func() map[string]int64
	seqs  map[string]int64
}

func exactCoverage(keep []remote.Object, parsed [][]journal.Op) *seqCoverage {
	seqs := make(map[string]int64, len(keep))
	for i, o := range keep {
		dev := strings.TrimSuffix(strings.TrimPrefix(o.Key, "journal/"), ".jsonl")
		var hi int64
		for j := range parsed[i] {
			hi = max(hi, parsed[i][j].Seq)
		}
		seqs[dev] = hi
	}
	return &seqCoverage{seqs: seqs}
}

// lazyCoverage holds files and tombs until coverage is first asked for. Both
// are never written after the fold that built them.
func lazyCoverage(files map[string]FileInfo, tombs map[string]winOp) *seqCoverage {
	return &seqCoverage{build: func() map[string]int64 {
		seqs := make(map[string]int64)
		for _, fi := range files {
			if fi.DeviceID != "" && fi.Seq > seqs[fi.DeviceID] {
				seqs[fi.DeviceID] = fi.Seq
			}
		}
		for _, t := range tombs {
			if t.Device != "" && t.Seq > seqs[t.Device] {
				seqs[t.Device] = t.Seq
			}
		}
		return seqs
	}}
}

func (c *seqCoverage) covers(rc journalReceipt) bool {
	c.once.Do(func() {
		if c.build != nil {
			c.seqs, c.build = c.build(), nil
		}
	})
	return c.seqs[rc.dev] >= rc.seq
}

// coversReceipt reports whether the snapshot's fold read rc. A source with no
// journals has nothing to wait for.
func (s *snapshot) coversReceipt(rc journalReceipt) bool {
	return s.cov == nil || s.cov.covers(rc)
}

// uncovered is the receipts snap lacks that are not cooling down after a
// fresh fold already failed to find them.
func (v *volume) uncovered(snap *snapshot, rcs []journalReceipt) []journalReceipt {
	var out []journalReceipt
	now := time.Now()
	for _, rc := range rcs {
		if snap.coversReceipt(rc) || v.cooling(rc.String(), now) {
			continue
		}
		out = append(out, rc)
	}
	return out
}

func (v *volume) cooling(key string, now time.Time) bool {
	v.unseenMu.Lock()
	defer v.unseenMu.Unlock()
	t, ok := v.unseen[key]
	if !ok {
		return false
	}
	if now.Sub(t) < receiptMissCooldown {
		return true
	}
	delete(v.unseen, key)
	return false
}

func (v *volume) markUnseen(key string, now time.Time) {
	v.unseenMu.Lock()
	defer v.unseenMu.Unlock()
	v.unseen = insertUnseen(v.unseen, key, now, receiptMissCooldown)
}

// insertUnseen records key as missed at now in a negative cache, pruning
// every entry past cooldown on each insert and, when the cache is still at
// maxUnseenReceipts, evicting the oldest entries until the new one fits.
// Callers hold whatever lock guards m.
func insertUnseen(m map[string]time.Time, key string, now time.Time, cooldown time.Duration) map[string]time.Time {
	if m == nil {
		m = make(map[string]time.Time)
	}
	for k, t := range m {
		if now.Sub(t) >= cooldown {
			delete(m, k)
		}
	}
	delete(m, key)
	for len(m) >= maxUnseenReceipts {
		oldest, first := "", true
		var at time.Time
		for k, t := range m {
			if first || t.Before(at) {
				oldest, at, first = k, t, false
			}
		}
		delete(m, oldest)
	}
	m[key] = now
	return m
}

// snapshotWithReceipts is snapshot for a read that may follow a write made
// through another hub process: when the request's receipts name ops the
// cached fold has not read, it refolds from storage once, ignoring refresh.
//
// The refold runs under mu, so concurrent requests waiting on the same write
// share it — each rechecks coverage (and the cooldown) once it holds the lock.
// A refold that fails answers errReceiptUnavailable rather than the cached
// fold: serving the stale snapshot as if it held the write is exactly the bug
// this exists to remove.
func (v *volume) snapshotWithReceipts(ctx context.Context, h http.Header) (*snapshot, error) {
	return v.snapshotForReceipts(ctx, parseHeaderReceipts(h))
}

// snapshotForShareMiss answers a share link whose file seen lacks. seen may
// predate a write another hub process accepted — a link minted the moment a
// file was created, opened through a sibling process — so ONE fresh fold is
// taken before the link 404s. Concurrent misses coalesce on the fold (one
// that landed after seen counts), and a token a fresh fold still could not
// resolve (found false) cools down for receiptMissCooldown — marked under mu,
// so the requests queued behind the fold see it — which caps a link to a
// deleted file at one storage List per cooldown however hard it is hammered.
// ok is false when no refold was taken (cooling down, or storage failed).
func (v *volume) snapshotForShareMiss(ctx context.Context, token string, seen *snapshot, found func(*snapshot) bool) (*snapshot, bool) {
	if v.shareCooling(token) {
		return nil, false
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.snap != nil && v.snap != seen && v.snap.gen > seen.gen {
		return v.snap, true // a fold that began after ours already landed
	}
	if v.shareCooling(token) {
		return nil, false // the fold we queued behind already missed it
	}
	v.gen++
	gen, acc := v.gen, v.acceptedNow()
	files, moves, cov, loadedSeq, loadedRev, loadedOK, err := v.loadState(ctx)
	if err != nil {
		log.Printf("beardrive: refold for a share link: %v", err)
		return nil, false
	}
	v.installState(files, moves, cov, gen, acc, loadedSeq, loadedRev, loadedOK)
	if loadedOK {
		v.snapSeq, v.snapRev = loadedSeq, loadedRev
	}
	if !found(v.snap) {
		v.unseenMu.Lock()
		v.shareMiss = insertUnseen(v.shareMiss, token, time.Now(), receiptMissCooldown)
		v.unseenMu.Unlock()
	}
	return v.snap, true
}

func (v *volume) shareCooling(token string) bool {
	now := time.Now()
	v.unseenMu.Lock()
	defer v.unseenMu.Unlock()
	t, ok := v.shareMiss[token]
	if !ok {
		return false
	}
	if now.Sub(t) < receiptMissCooldown {
		return true
	}
	delete(v.shareMiss, token)
	return false
}

// snapshotForRequest is snapshotWithReceipts over every receipt r carries,
// header and ?r= alike (parseReceipts).
func (v *volume) snapshotForRequest(r *http.Request) (*snapshot, error) {
	return v.snapshotForReceipts(r.Context(), parseReceipts(r))
}

func (v *volume) snapshotForReceipts(ctx context.Context, rcs []journalReceipt) (*snapshot, error) {
	snap, err := v.snapshot(ctx)
	if err != nil || len(rcs) == 0 || snap.cov == nil {
		return snap, err
	}
	need := v.uncovered(snap, rcs)
	if len(need) == 0 {
		return snap, nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.snap != nil {
		if need = v.uncovered(v.snap, need); len(need) == 0 {
			return v.snap, nil
		}
	}
	v.gen++
	gen, acc := v.gen, v.acceptedNow()
	files, moves, cov, loadedSeq, loadedRev, loadedOK, err := v.loadState(ctx)
	if err != nil {
		log.Printf("beardrive: refold for a receipt: %v", err)
		return nil, errReceiptUnavailable
	}
	v.installState(files, moves, cov, gen, acc, loadedSeq, loadedRev, loadedOK)
	if loadedOK {
		v.snapSeq, v.snapRev = loadedSeq, loadedRev
	}
	now := time.Now()
	for _, rc := range need {
		if !v.snap.coversReceipt(rc) {
			v.markUnseen(rc.String(), now)
		}
	}
	return v.snap, nil
}

// snapshotErr answers a failed snapshotWithReceipts: 503 with a short retry
// for a refold that could not reach storage, 502 for any other failure.
func snapshotErr(w http.ResponseWriter, err error) {
	if errors.Is(err, errReceiptUnavailable) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	storageErr(w, http.StatusBadGateway, "content temporarily unavailable", err)
}

// receiptSink collects the receipt of the journal append a request made, for
// write doors whose append sits several calls down (appendOpsIf).
type receiptSink struct {
	mu        sync.Mutex
	receipt   journalReceipt
	cursorSeq int64
	cursorRev int64
}

type receiptSinkKey struct{}

// withReceiptSink returns r carrying a fresh sink, and the sink.
func withReceiptSink(r *http.Request) (*http.Request, *receiptSink) {
	sink := &receiptSink{}
	return r.WithContext(context.WithValue(r.Context(), receiptSinkKey{}, sink)), sink
}

// noteReceipt records ops (just appended, so stamped) on ctx's sink, keeping
// the highest seq: coverage is per device and monotonic, so the last op of
// the last append covers every earlier one of this hub.
func noteReceipt(ctx context.Context, ops []journal.Op) {
	sink, _ := ctx.Value(receiptSinkKey{}).(*receiptSink)
	if sink == nil || len(ops) == 0 {
		return
	}
	last := ops[len(ops)-1]
	if last.Device == "" || last.Seq <= 0 {
		return
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if last.Seq > sink.receipt.seq || sink.receipt.dev != last.Device {
		sink.receipt = journalReceipt{dev: last.Device, seq: last.Seq}
	}
}

// noteEventCursor records the committed opstore (seq, rev) on ctx's sink
// so SSE change frames carry only the cursor of the commit they announce.
func noteEventCursor(ctx context.Context, seq, rev int64) {
	sink, _ := ctx.Value(receiptSinkKey{}).(*receiptSink)
	if sink == nil || (seq <= 0 && rev <= 0) {
		return
	}
	sink.mu.Lock()
	if seq > sink.cursorSeq {
		sink.cursorSeq = seq
	}
	if rev > sink.cursorRev {
		sink.cursorRev = rev
	}
	sink.mu.Unlock()
}

// contextEventCursor returns the opstore (seq, rev) recorded on ctx's sink.
func contextEventCursor(ctx context.Context) (int64, int64) {
	sink, _ := ctx.Value(receiptSinkKey{}).(*receiptSink)
	if sink == nil {
		return 0, 0
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	return sink.cursorSeq, sink.cursorRev
}

// String is the recorded receipt, "" when the request appended nothing.
func (s *receiptSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.receipt.seq <= 0 {
		return ""
	}
	return s.receipt.String()
}

// contextReceipt returns the receipt recorded on ctx's sink, or "".
func contextReceipt(ctx context.Context) string {
	sink, _ := ctx.Value(receiptSinkKey{}).(*receiptSink)
	if sink == nil {
		return ""
	}
	return sink.String()
}

// newOpsReceipt returns the receipt of the highest newly added op above storedMax.
func newOpsReceipt(ops []journal.Op, storedMax int64) string {
	var best journalReceipt
	for _, op := range ops {
		if op.Seq > storedMax && op.Device != "" && op.Seq > best.seq {
			best = journalReceipt{dev: op.Device, seq: op.Seq}
		}
	}
	if best.seq <= 0 {
		return ""
	}
	return best.String()
}

// stampReceipt puts receipt on the response header and, when body is given,
// in its "receipt" field. Either way nothing happens for "".
func stampReceipt(w http.ResponseWriter, body map[string]any, receipt string) {
	if receipt == "" {
		return
	}
	w.Header().Set(receiptHeader, receipt)
	if body != nil {
		body["receipt"] = receipt
	}
}
