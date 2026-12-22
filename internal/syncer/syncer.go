// Package syncer drives a volume's sync cycle:
//
//	re-derive the clock → scan → pull peer journals & own_max_seq → commit local ops →
//	preserve conflicts → materialize merged state → push blobs + own journal
//
// The cycle opens by folding every op already in the volume's journal dir
// through absorbLamport. Nothing else re-derives the clock — a pull absorbs
// only the new tail it fetched, and a fully-downloaded peer journal yields
// none — so a device whose stored clock fell below the journals beside it
// would stay there forever, and every op it wrote would lose replay.
//
// Scanning always happens before pulling, so local edits have their blobs
// captured before any remote state can overwrite the working folder. For remote
// cycles commitLocal holds scanned ops across the pull so own_max_seq can
// renumber them before appending to the local journal, then commits before
// conflict checks and materialize run. Concurrent edits resolve
// deterministically last-writer-wins; the losing local version is preserved
// as a "<stem>.bdrive-conflict-<device>-<time><ext>" file that syncs like any other.
//
// The exception is a device's FIRST cycle on a volume, which is a join rather
// than an edit: a local file at a path the project already holds is adopted —
// the project's version wins everywhere and no conflict copy is made — while
// the local content is still journaled (below every clock the project can hold)
// so history keeps it. See step 1b in Cycle.
package syncer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/secrets"
	"github.com/runbear-io/beardrive/internal/store"
)

// pushConcurrency bounds how many blobs upload at once. The initial import of
// many files is latency-bound on serial round-trips, so uploading in parallel
// is the main speedup.
const pushConcurrency = 16

// pullConcurrency is pushConcurrency's mirror for fetchBlobs: a peer's large
// batch of real changes is just as latency-bound on the download side.
const pullConcurrency = 16

// Progress reports upload progress during a cycle's push phase, so the CLI can
// draw a bar. Total/TotalBytes are set once when the push starts; Done/Bytes
// climb as blobs finish. Nil OnProgress means no reporting (the daemon).
type Progress struct {
	Done, Total    int
	Bytes, ToBytes int64
}

// Session ties a working folder to its volume store and (optionally) remote.
type Session struct {
	// partial is a targeted cycle's path set (reconcile.go); nil on a full
	// cycle and between cycles.
	partial map[string]bool
	// scopeUnknown records that this cycle's scope request failed and the
	// last answer was kept.
	scopeUnknown   bool
	Folder         string
	MountID        string // the stable project mount id from .bdrive/config.json
	ExpectedRemote string
	Store          *store.Store
	Device         config.Device
	// Account is the signed-in user (from `bdrive login`); ops carry it so
	// history shows who changed what. Zero on offline/no-auth setups —
	// Device.Author remains the fallback identity.
	Account config.Settings
	// Note, when set, is stamped into every op this session commits — session
	// context like "claude-code session <id>". Empty means fall back to the
	// store's persisted mount note (store.LoadNoteForMount), which lets a one-shot
	// `bdrive sync --note` leave context that the daemon's later scans also
	// stamp. Conflict-copy ops keep their own explanatory note.
	Note string
	// SessionID is the agent session every op this cycle commits is stamped
	// with (journal.Op.Session). Set only by `bdrive sync --hook`, and
	// deliberately NOT persisted the way Note is (store.SaveNote): the note
	// is context that outlives the hook turn, the session id is an identity
	// that must not be attached to changes the daemon commits on its own
	// later. So a daemon scan after the hook turn carries the note and no
	// session — the asymmetry is intended.
	SessionID string
	// Prune makes this cycle reconcile the hub against the shared ignore
	// rules: every path the remote still holds that .bdriveignore (or a
	// builtin never-sync rule) now excludes is journaled as a delete, so it
	// leaves the hub while staying on disk on every device. Off by default —
	// plain `bdrive sync` and the daemon never set it, because pruning must
	// be a deliberate act, never a side effect of editing .bdriveignore.
	Prune bool
	// ConfirmDeletes releases deletes the scan is holding: a scan that finds
	// more than the mount's delete limit (config.Project.DeleteLimit) journals
	// none of them until a cycle runs with this set (`bdrive sync
	// --confirm-deletes`). The hold sits at scan, not push, because a
	// committed delete is in an append-only journal and cannot be withdrawn.
	ConfirmDeletes bool
	Backend        remote.Backend // nil = work offline
	// OnProgress, when set, is called during push with upload progress. It may
	// be invoked concurrently from upload workers, so it must be safe to call
	// from multiple goroutines.
	OnProgress func(Progress)
	// AllowLarge lifts the 100 MiB download ceiling (maxPullBytes) for the
	// files this session fetches on request (EnsureContent, Hydrate): the
	// user named the file and saw its size. A sync cycle never sets it.
	AllowLarge bool

	// readOnly are the folder prefixes the hub says this account may sync down
	// but never journal a change to (docs/folder-permissions-prd.md). Loaded
	// from the hub each cycle and persisted in SyncState, so an offline cycle
	// keeps honouring the last answer. Empty for a raw object-store remote,
	// for a hub with no folder rules, and for a hub too old to have them.
	readOnly []string
	// denied are prefixes this account may not read at all. Nothing
	// materializes there (the hub sends no ops), so this exists only to stop
	// the SCAN journaling a local file that happens to sit at such a path —
	// which the hub refuses, wedging this device's whole journal.
	denied []string
	// reverted names the read-only paths this cycle put back, for Result.
	reverted []string
	// deleteLimit is the mount's large-delete threshold for this cycle (0 =
	// no hold); held is how many deletes the last scan withheld.
	deleteLimit, held int

	// inbound accumulates this cycle's materialized peer paths, for
	// Result.Inbound. Reset at the top of every cycle — a Session is reused
	// across cycles by the daemon and by the tests.
	inbound []store.InboundEvent

	// fetched holds the blobs this cycle has already asked the remote for, so
	// the backfill never downloads one twice in a cycle. Reset with inbound.
	fetched    map[string]bool
	cacheDirty bool

	// lazy is the mount's on-demand policy, re-read from .bdrive/config.json
	// at the top of every cycle. See lazyUnmaterialized.
	lazy config.Lazy
	// quarantine is the mount's store.Quarantine, loaded per cycle: local
	// contents the scan must never journal (see scan).
	quarantine      map[string][]string
	quarantineDirty bool

	// ownMaxSeq tracks the highest dev_seq the hub reported for this device.
	ownMaxSeq int64

	// opSyncActive is true only when this cycle observed a real OpSyncer pull/push
	// without falling back to ErrOpSyncUnsupported or object-store listing.
	opSyncActive bool
	// reclaimCandidates accumulates blob SHAs materialized or pushed this cycle
	// to be evaluated for removal strictly after finish() commits.
	reclaimCandidates map[string]bool
	// noInbound is set while Hydrate writes: a file this user opened is not
	// "changed by a teammate since your last turn".
	noInbound bool
	// largeLogged is the blobs a cycle skipped as too large and already
	// logged, so the daemon says it once per session.
	largeLogged map[string]bool
}

type cacheOverlay struct {
	base    map[string]store.CachedFile
	puts    map[string]store.CachedFile
	deletes map[string]bool
}

func newCacheOverlay(base map[string]store.CachedFile) *cacheOverlay {
	return &cacheOverlay{base: base}
}

func (o *cacheOverlay) get(rel string) (store.CachedFile, bool) {
	if o == nil || o.deletes[rel] {
		return store.CachedFile{}, false
	}
	if cf, ok := o.puts[rel]; ok {
		return cf, true
	}
	cf, ok := o.base[rel]
	return cf, ok
}

func (o *cacheOverlay) set(rel string, cf store.CachedFile) {
	if o.puts == nil {
		o.puts = make(map[string]store.CachedFile)
	}
	o.puts[rel] = cf
	delete(o.deletes, rel)
}

func (o *cacheOverlay) del(rel string) {
	if o.puts != nil {
		delete(o.puts, rel)
	}
	if _, inBase := o.base[rel]; inBase {
		if o.deletes == nil {
			o.deletes = make(map[string]bool)
		}
		o.deletes[rel] = true
	}
}

func (o *cacheOverlay) dirty() bool {
	return o != nil && (len(o.puts) > 0 || len(o.deletes) > 0)
}

func (o *cacheOverlay) len() int {
	if o == nil {
		return 0
	}
	return len(o.base) + len(o.puts)
}

func (o *cacheOverlay) deleteList() []string {
	if o == nil || len(o.deletes) == 0 {
		return nil
	}
	out := make([]string, 0, len(o.deletes))
	for rel := range o.deletes {
		out = append(out, rel)
	}
	return out
}

func (o *cacheOverlay) forEach(fn func(rel string, cf store.CachedFile)) {
	if o == nil {
		return
	}
	for rel, cf := range o.base {
		if o.deletes[rel] {
			continue
		}
		if _, overridden := o.puts[rel]; overridden {
			continue
		}
		fn(rel, cf)
	}
	for rel, cf := range o.puts {
		if o.deletes[rel] {
			continue
		}
		fn(rel, cf)
	}
}

func (o *cacheOverlay) applyToMap(m map[string]store.CachedFile) {
	if o == nil || m == nil {
		return
	}
	for rel := range o.deletes {
		delete(m, rel)
	}
	for rel, cf := range o.puts {
		m[rel] = cf
	}
}

func (s *Session) addReclaimCandidate(sha string) {
	if sha == "" || !hexSha(sha) {
		return
	}
	if s.reclaimCandidates == nil {
		s.reclaimCandidates = make(map[string]bool)
	}
	s.reclaimCandidates[sha] = true
}

func (s *Session) activeMountRoots() map[string]string {
	roots := make(map[string]string)
	if s.Folder != "" {
		roots[s.mountID()] = s.Folder
	}
	if s.MountID != "" && s.Store != nil {
		volID := filepath.Base(s.Store.Dir())
		if mounts, err := config.LoadMounts(); err == nil {
			for id, m := range mounts {
				resolvedVol := m.VolumeID
				if resolvedVol == "" {
					resolvedVol = id
				}
				if resolvedVol == volID && m.Path != "" && !store.PausedMount(s.Store.Dir(), id) {
					roots[id] = m.Path
				}
			}
		}
	}
	return roots
}

func (s *Session) volumeMountPolicies(proj config.Project, filter *Filter, denied []string) []store.MountPolicy {
	byID := make(map[string]store.MountPolicy)
	volID := filepath.Base(s.Store.Dir())
	if mounts, err := config.LoadMounts(); err == nil {
		for id, m := range mounts {
			resolvedVol := m.VolumeID
			if resolvedVol == "" {
				resolvedVol = id
			}
			if resolvedVol != volID {
				continue
			}
			if store.PausedMount(s.Store.Dir(), id) {
				byID[id] = store.MountPolicy{MountID: id, Paused: true}
				continue
			}
			p, ok, perr := config.LoadProject(m.Path)
			if perr != nil || !ok {
				byID[id] = store.MountPolicy{MountID: id}
				continue
			}
			mp := store.MountPolicy{
				MountID:       id,
				LazyEnabled:   p.Lazy.Enabled,
				LazyThreshold: p.Lazy.Threshold,
				LazyPinned:    p.Lazy.Pinned,
			}
			if flt, ferr := loadFilter(m.Path, p.Include); ferr == nil {
				lazy := p.Lazy
				mp.WantsPath = func(rel string, size int64) bool {
					if neverSync(rel) || underAny(rel, denied) || flt.Skip(rel) {
						return false
					}
					return !lazy.Applies(rel, size)
				}
			}
			byID[id] = mp
		}
	}
	curID := s.mountID()
	if _, exists := byID[curID]; !exists {
		mp := store.MountPolicy{
			MountID:       curID,
			LazyEnabled:   proj.Lazy.Enabled,
			LazyThreshold: proj.Lazy.Threshold,
			LazyPinned:    proj.Lazy.Pinned,
		}
		if filter != nil {
			lazy := proj.Lazy
			flt := filter
			mp.WantsPath = func(rel string, size int64) bool {
				if neverSync(rel) || underAny(rel, denied) || flt.Skip(rel) {
					return false
				}
				return !lazy.Applies(rel, size)
			}
		}
		byID[curID] = mp
	}
	out := make([]store.MountPolicy, 0, len(byID))
	for _, mp := range byID {
		out = append(out, mp)
	}
	return out
}

func (s *Session) effectivePushedSeq(st store.SyncState) int64 {
	if st.PushedSeq > 0 {
		return st.PushedSeq
	}
	if st.PushedOps <= 0 || s.Device.ID == "" || s.Store == nil {
		return 0
	}
	ops, err := s.Store.DeviceOps(s.Device.ID)
	if err != nil || len(ops) == 0 {
		return 0
	}
	idx := min(int(st.PushedOps), len(ops)) - 1
	return ops[idx].Seq
}

func readOnlyKeepBlobs(target map[string]journal.FileState, readOnly, denied []string) map[string]bool {
	if len(readOnly) == 0 || len(target) == 0 {
		return nil
	}
	var keep map[string]bool
	for rel, fs := range target {
		if fs.Blob == "" || !underAny(rel, readOnly) || underAny(rel, denied) {
			continue
		}
		if keep == nil {
			keep = make(map[string]bool)
		}
		keep[fs.Blob] = true
	}
	return keep
}

func (s *Session) reclaimBlobs(candidates map[string]bool, proj config.Project, filter *Filter, st store.SyncState, pushedSeq int64, extraKeep map[string]bool) {
	if len(candidates) == 0 {
		return
	}
	shas := make([]string, 0, len(candidates))
	for sha := range candidates {
		if !extraKeep[sha] {
			shas = append(shas, sha)
		}
	}
	if len(shas) == 0 {
		return
	}
	policies := s.volumeMountPolicies(proj, filter, st.Denied)
	_, _, _ = s.Store.RemoveUnreferencedBlobs(shas, policies, extraKeep, s.Device.ID, pushedSeq)
}

// scanFetchTimeout bounds every blob fetch one scan makes, together: the scan
// runs under the volume flock, so a hung hub must not hold it. A fetch that
// runs out is retried next cycle. A var so tests can shorten it.
var scanFetchTimeout = 10 * time.Second

func (s *Session) ensureBlobStaged(ctx context.Context, op journal.Op) bool {
	if op.Blob == "" || !hexSha(op.Blob) {
		return false
	}
	if s.Store.HasBlob(op.Blob) {
		return true
	}
	if f, err := s.Store.FindMaterializedBlob(s.activeMountRoots(), op.Blob); err == nil {
		got, _, perr := s.Store.PutBlobReader(f)
		_ = f.Close()
		if perr == nil && got == op.Blob {
			return true
		}
	}
	if s.Backend != nil {
		_, _ = s.fetchBlobsOverlay(ctx, []journal.Op{op}, nil)
	}
	return s.Store.HasBlob(op.Blob)
}

// conflictMarker is in the name of every conflict copy (conflictName).
const conflictMarker = journal.ConflictMarker

// lazyUnmaterialized reports whether rel is a lazy file this mount does not
// hold: lazy mode is on, the file is over the size limit and outside every
// pinned folder, and the mount's state cache has no entry for it. Such a path
// is neither downloaded nor written.
//
// This is the whole safety argument for lazy mode. The scan mints a delete
// ONLY for a path that is in the state cache and missing from disk, and a
// lazy path is never put in the cache — so a lazy file that is not on disk
// can never become a delete, on any scan path (full, watcher hint, restart).
// A path that IS in the cache is an ordinary file on this disk and keeps
// syncing like one, including updates; lazy mode never takes a file off disk.
func (s *Session) lazyUnmaterialized(rel string, want journal.FileState, cache map[string]store.CachedFile) bool {
	return s.lazyUnmaterializedOverlay(rel, want, newCacheOverlay(cache))
}

func (s *Session) lazyUnmaterializedOverlay(rel string, want journal.FileState, ov *cacheOverlay) bool {
	if want.Link != "" || want.Blob == "" || rel == IgnoreFile || !s.lazy.Applies(rel, want.Size) {
		return false
	}
	if _, tracked := ov.get(rel); tracked {
		return false
	}
	// A conflict copy holds a losing edit, often this device's own: it is
	// always written, or the user sees their edit vanish from disk.
	if strings.Contains(path.Base(rel), conflictMarker) {
		return false
	}
	// Something already on disk under a read-only folder is never journaled
	// by the scan, so only materialize can put the project's version back
	// (keeping the local bytes aside). Leaving it would serve stale bytes.
	if s.readOnlyPath(rel) {
		if _, err := os.Lstat(filepath.Join(s.Folder, filepath.FromSlash(rel))); err == nil {
			return false
		}
	}
	return true
}

// ScanEventKind describes one local filesystem observation. These types are
// intentionally internal to the daemon/syncer boundary: ordinary callers do
// not need to know about watcher events and continue to use Cycle's full-scan
// default.
type ScanEventKind uint8

const (
	ScanWrite ScanEventKind = iota
	ScanCreate
	ScanRemove
	ScanRename
	ScanChmod
)

// ScanEvent is a mount-relative filesystem event captured by a daemon watcher.
// Directory is retained separately from Kind because remove/rename events may
// name an entry that no longer exists when the scan runs.
type ScanEvent struct {
	Path      string
	Kind      ScanEventKind
	Directory bool
}

// ScanHint bounds local discovery to the paths observed before a worker's
// batch fence. Full requests deliberately carry no events: they invalidate
// every cached path and use the ordinary walk.
type ScanHint struct {
	Full     bool
	SkipPush bool
	Events   []ScanEvent
}

// logInbound records one materialized peer path both ways: on this cycle's
// Result (for the post_sync hook, which fires from the cycle that did the
// work) and on the store's spool (for `bdrive sync --hook`, which runs in a
// later process). Both consumers want the same event; neither may consume the
// other's copy.
func (s *Session) logInbound(rel string, deleted bool) {
	if s.noInbound {
		return
	}
	s.inbound = append(s.inbound, store.InboundEvent{Path: rel, Deleted: deleted, Time: time.Now().UTC()})
	_ = s.Store.LogInboundForMount(s.MountID, rel, deleted) // best-effort: never fails a cycle
}

// readOnlyPath reports whether rel must not be journaled: either read-only or
// denied. It does not imply read access; materializers also check deniedPath.
// Slash-terminated prefixes distinguish "locked/x.md" from "lockedout.md".
func (s *Session) readOnlyPath(rel string) bool {
	return underAny(rel, s.readOnly) || underAny(rel, s.denied)
}

// deniedPath reports whether rel sits under a folder this account cannot read.
// Such a path is never materialized (no ops arrive for it) and never
// journaled; a local file there is this machine's own and stays that way.
func (s *Session) deniedPath(rel string) bool { return underAny(rel, s.denied) }

func underAny(rel string, prefixes []string) bool {
	for _, pre := range prefixes {
		if strings.HasPrefix(rel, pre) {
			return true
		}
	}
	return false
}

// loadScope refreshes this account's write scope from the hub, falling back to
// the last answer on disk. A hub that cannot be reached, or that is too old to
// answer, must not widen what this device will journal: the persisted list
// stands until the hub itself says otherwise.
//
// It runs before the scan, which is what keeps the scan from ever minting an
// op the hub would refuse — the refusal is a 403 on the whole journal PUT, and
// a journal is append-only, so one such op wedges this device's sync until
// somebody edits its journal by hand.
func (s *Session) loadScope(ctx context.Context, st *store.SyncState) (scopeMoved bool) {
	s.readOnly, s.denied, s.reverted = st.ReadOnly, st.Denied, nil
	sc, ok := s.Backend.(remote.Scoper)
	if !ok {
		return false
	}
	got, err := sc.Scope(ctx)
	switch {
	case errors.Is(err, remote.ErrNoScope):
		// The hub has no opinion: it predates folder permissions, so nothing
		// is restricted and any stale list on disk is from another hub.
		s.readOnly, s.denied = nil, nil
		moved := st.ScopeTag != ""
		st.ReadOnly, st.Denied, st.ScopeTag = nil, nil, ""
		return moved
	case err != nil:
		s.scopeUnknown = true
		return false // unreachable: keep the last answer
	}
	ro, dn := sanePrefixes(got.ReadOnly), sanePrefixes(got.Deny)
	moved := st.ScopeTag != got.Tag
	s.readOnly, s.denied = ro, dn
	st.ReadOnly, st.Denied, st.ScopeTag = ro, dn, got.Tag
	return moved
}

// forgetPeerJournals drops this device's cached copies of every peer's journal
// so the next pull re-fetches them from zero.
//
// It is what a scope change requires and why the hub sends a tag at all. The
// hub serves each peer journal FILTERED to what this account may read, and the
// client resumes from a byte offset into the copy it already holds. Both
// directions of a rule change break that: a revocation makes the filtered
// journal shorter, and pull skips any journal whose listed size did not grow —
// so that peer's ops would never be read again, silently and forever. A new
// grant interleaves previously-hidden ops into the middle of a prefix the
// client already trusts, so the offset lands mid-stream.
//
// Rule changes are rare and a re-pull is cheap next to reasoning about a moved
// byte offset. Own journal is never touched: this device is its only writer.
func (s *Session) forgetPeerJournals() {
	s.Store.EvictPeerJournals(s.Device.ID)
}

// sanePrefixes drops read-only prefixes this device will not act on. The
// remote may be a hostile hub — the same premise pull applies to its journal
// listing — and this list decides what this device will never journal again:
// an empty prefix matches every path, so one would stop the device syncing its
// own work at all, silently and with no error anywhere. A prefix that is not
// slash-terminated is the subtler version, matching "logs.md" for a rule about
// "log/".
//
// Refusing the entry rather than the whole answer is deliberate: a hub that
// sends one bad prefix among good ones should still restrict the good ones.
func sanePrefixes(in []string) []string {
	var out []string
	for _, p := range in {
		if p == "" || p == "/" || !strings.HasSuffix(p, "/") || !journal.SafePath(strings.TrimSuffix(p, "/")) {
			log.Printf("beardrive: ignoring an unusable read-only folder %q from the hub", p)
			continue
		}
		out = append(out, p)
	}
	return out
}

func (s *Session) mountID() string {
	if s.MountID != "" {
		return s.MountID
	}
	// Fallback for sessions built without a project (tests): key the state
	// cache by the folder path.
	sum := sha256.Sum256([]byte(s.Folder))
	return hex.EncodeToString(sum[:])[:12]
}
func computeIgnoreFingerprint(raw string, include []string, accepted, pulled string) [32]byte {
	h := sha256.New()
	h.Write([]byte(raw))
	h.Write([]byte{0})
	for _, item := range include {
		h.Write([]byte(item))
		h.Write([]byte{0})
	}
	h.Write([]byte(accepted))
	h.Write([]byte{0})
	h.Write([]byte(pulled))
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

// Result summarizes one sync cycle.
//
// Offline, ReadOnly, and NoAccess are three different answers and must not be
// conflated: offline means the hub could not be reached and everything should
// be retried; ReadOnly means it refused our push (we keep pulling, local ops
// stay journaled and unpushed); NoAccess means it refused our pull too, so the
// cycle does nothing at all and leaves the working folder alone. Regaining
// access self-heals on a later cycle with no manual step.
type Result struct {
	LocalOps  int // local changes committed to the journal
	PulledOps int // ops received from other devices
	Conflicts int // conflict copies created
	// Merged counts concurrent edits this cycle resolved by a three-way merge
	// instead of forking a conflict copy. Kept apart from Conflicts because
	// they mean opposite things to the person reading the line: a merge is
	// work the machine finished, a conflict is work it handed back.
	Merged int
	// Adopted counts paths where this folder's own content gave way to the
	// project's on join (step 1b). Not a conflict and not an error — the
	// superseded content stays in history — but the user asked for none of it,
	// so it is worth a line.
	Adopted      int
	Pruned       int  // paths removed from the hub by --prune (kept on disk)
	HeldDeletes  int  // deletes withheld this cycle (over the limit; see Session.ConfirmDeletes)
	Materialized int  // files written/removed in the working folder
	Pushed       bool // own journal/blobs uploaded
	ScanDuration time.Duration
	ScanFull     bool
	// Backfilling reports that this cycle's backfill landed content and left
	// more waiting for a later batch, so the next remote pass should come
	// soon. It stays false while the backfill lands nothing, which is what
	// keeps blobs the hub cannot serve from holding a daemon at full cadence.
	Backfilling bool
	// Inbound names the paths this cycle materialized on a peer's behalf —
	// the same events the inbound spool queues, carried out of the cycle that
	// did the work so the post_sync hook can hand them to a local command. It
	// does NOT replace the spool: see the comment in internal/store/inbound.go
	// for why the two coexist.
	Inbound []store.InboundEvent
	// Offline reports that the remote leg of this cycle had a problem worth
	// telling the user about — usually "unreachable", but also "the hub served
	// bytes that are not their content address", which is the only signal that
	// case ever produces. It is a REPORT, not a gate: a content-level problem
	// with one object still lets this device push its own work (Pushed may be
	// true alongside it), because otherwise one peer's journal line decides
	// whether anyone else's edits ever leave their machine.
	Offline    bool
	OfflineErr error
	// Reverted names paths under a read-only folder whose local edit this
	// cycle put back from the hub's version, keeping the user's own copy
	// beside it. Distinct from Conflicts: no op was written and no peer will
	// ever see the change, so it is not a conflict, it is a refusal.
	Reverted []string
	// RetryPaths names relative paths that a bounded ScanHint walk visited
	// but could not stat, readlink, or hash this cycle. The daemon re-queues
	// them into nextHints so a consumed watcher event is retried on the next
	// tick instead of waiting for the safety full scan.
	RetryPaths          []string
	ReadOnly            bool // the hub refused our push: pull-only from here
	NoAccess            bool // the hub refused our pull: sync paused, nothing touched
	AccessErr           error
	PushConflict        bool // the hub rejected our push with 409 Conflict: keep pulling, park pushes
	PushConflictErr     error
	PushRetryAfter      time.Duration
	RateLimited         bool // the hub returned 429 Too Many Requests: keep stream, back off remote sync
	RateLimitErr        error
	RateLimitRetryAfter time.Duration
	UpgradeRequired     bool // hub returned 426 Upgrade Required (brew upgrade beardrive)
	UpgradeErr          error
}

// accessReason renders a hub refusal as the sentence a person can act on. The
// hub answers a device-registration 403 with what to DO about it, and every
// caller used to collapse that into "read-only (pull only)" — the one refusal
// that is not about project permissions at all, reported as if it were, so the
// user re-checked their access, saw `write`, and had nowhere left to look.
//
// The wrapper chain the CLI itself added ("forbidden: server: 403 Forbidden: ")
// is dropped; it tells a reader nothing the line does not already say.
//
// The remainder is the HUB's text landing in a log file, a terminal and an
// agent's context, so it passes journal.SafeText — the rule this repo already
// applies to every other peer-written string it renders — or it does not travel
// at all. Bounded for the same reason: this is persisted in sync.json and
// printed on one status line.
func accessReason(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if _, rest, ok := strings.Cut(msg, "Forbidden: "); ok && rest != "" {
		msg = rest
	} else if _, rest, ok := strings.Cut(msg, "Conflict: "); ok && rest != "" {
		msg = rest
	}
	if len([]rune(msg)) > 300 || !journal.SafeText(msg) {
		return ""
	}
	return msg
}

func conflictAccessReason(err error) string {
	const guidance = "push paused (409 conflict); pulling continues — run 'bdrive sync' to retry"
	msg := accessReason(err)
	if msg == "" {
		return guidance
	}
	combined := msg + " — push paused; pulling continues — run 'bdrive sync' to retry"
	if len([]rune(combined)) <= 300 && journal.SafeText(combined) {
		return combined
	}
	return msg
}

// Reason is the hub's own words for a ReadOnly or NoAccess answer, empty when
// the hub gave none. It is what the CLI prints under the summary line.
func (r *Result) Reason() string {
	if r.AccessErr != nil {
		return accessReason(r.AccessErr)
	}
	if r.PushConflictErr != nil {
		return accessReason(r.PushConflictErr)
	}
	return ""
}

func (r *Result) Activity() bool {
	return r.LocalOps > 0 || r.PulledOps > 0 || r.Conflicts > 0 || r.Merged > 0 ||
		r.Adopted > 0 || r.Pruned > 0 || r.Materialized > 0 || len(r.Reverted) > 0
}

// The builtin exclusions (.bdrive — the mount's local identity, syncing it
// would let one device silently repoint another — and .git) are defined once
// in config, because the hub enforces the same set on the paths clients
// upload. Local aliases so the walk and the path checks below read plainly.
func ignoredDir(name string) bool { return config.ReservedDir(name) }

// maxLamport caps what this device's clock will absorb from a peer. Cycle
// raises st.Lamport to any value it pulls and scan increments it per local op,
// so one op carrying math.MaxInt64 wraps the clock negative and every op this
// device ever writes again sorts before everything it has already seen — a
// silent, permanent write lock installed by one line of JSON. A value this
// large is not a clock reading, so it is ignored rather than absorbed. Pulled
// ops are never rewritten: replay must agree between a device and its remote
// copy.
const maxLamport = journal.MaxValidLamport

// absorbLamport advances the local clock to a peer's reading, ignoring absurd
// ones. tickLamport is the local increment, which stops at the ceiling rather
// than wrapping.
func absorbLamport(cur, peer int64) int64 {
	if peer > cur && peer <= maxLamport {
		return peer
	}
	return cur
}

// tickLamport is the local increment. The cap is on what this device ABSORBS,
// not on what it writes: a device that legitimately absorbed the ceiling must
// still be able to write an op that sorts after it, or the clock is frozen
// there forever and every later local edit falls through to Time — which the
// peer that sent the ceiling also chose. That is the same silent write lock
// the cap exists to prevent, reachable with the one value the cap accepts.
// Ticking past the ceiling is safe: it only ever climbs by one per local op,
// so only the wrap itself is refused.
func tickLamport(cur int64) int64 {
	if cur == math.MaxInt64 {
		return cur
	}
	return cur + 1
}

// Cycle runs one full scan/sync/materialize pass under the volume lock, then
// fires the folder's post_sync hook. A nil hint is the compatibility path:
// every direct, CLI, hook, and desktop caller still performs a full discovery.
func (s *Session) Cycle(ctx context.Context) (*Result, error) {
	return s.cycle(ctx, nil)
}

// CycleWithScanHint is the daemon-only accelerator. Its hint never changes
// pull, replay, materialization, or push ordering; it only narrows local
// discovery when the watcher has a bounded, healthy batch.
func (s *Session) CycleWithScanHint(ctx context.Context, hint *ScanHint) (*Result, error) {
	return s.cycle(ctx, hint)
}

func (s *Session) cycle(ctx context.Context, hint *ScanHint) (*Result, error) {
	res, err := s.cycleLocked(ctx, hint)
	if err == nil && res != nil {
		s.firePostSync(res)
	}
	return res, err
}

func (s *Session) cycleLocked(ctx context.Context, hint *ScanHint) (*Result, error) {
	unlock, err := s.Store.Lock()
	if err != nil {
		return nil, fmt.Errorf("lock volume: %w", err)
	}
	defer unlock()

	s.inbound = nil
	s.fetched = map[string]bool{}
	s.cacheDirty = false
	s.opSyncActive = false
	s.reclaimCandidates = nil
	s.partial, s.scopeUnknown = nil, false
	defer func() { s.partial = nil }()
	res := &Result{}
	st, err := s.Store.LoadSync()
	if err != nil {
		return nil, fmt.Errorf("load sync state: %w", err)
	}
	loadedSync := store.CloneSyncState(st)
	// Advisory telemetry about files this cycle will journal and push anyway,
	// so an unreadable record starts the cycle empty rather than failing it.
	sec := &secretLog{found: map[string][]secrets.Finding{}}
	if found, err := s.Store.LoadSecrets(s.mountID()); err == nil {
		sec.found = found
	}
	myOpCount, err := s.Store.OwnOpCount(s.Device.ID)
	if err != nil {
		return nil, fmt.Errorf("read own journal: %w", err)
	}
	ownMaxLocalSeq, err := s.Store.OwnMaxSeq(s.Device.ID)
	if err != nil {
		return nil, fmt.Errorf("read own journal: %w", err)
	}
	pushedSeq := s.effectivePushedSeq(st)
	unpushedCount, err := s.Store.OwnUnpushedCount(s.Device.ID, pushedSeq)
	if err != nil {
		return nil, fmt.Errorf("read own journal: %w", err)
	}
	if st.OwnMaxSeq > s.ownMaxSeq {
		s.ownMaxSeq = st.OwnMaxSeq
	} else if s.ownMaxSeq > st.OwnMaxSeq {
		st.OwnMaxSeq = s.ownMaxSeq
	}
	seqBase := max(s.ownMaxSeq, ownMaxLocalSeq, pushedSeq, int64(myOpCount))
	preScanSeqBase := seqBase
	foldMeta, foldErr := s.Store.FoldMeta()
	var existingState map[string]journal.FileState
	existingIgnoreLive := false
	if foldErr != nil {
		log.Printf("beardrive: could not re-derive the sync clock: %v", foldErr)
	}
	proj, ok, err := config.LoadProject(s.Folder)
	if err != nil {
		return nil, err
	}
	if s.MountID != "" {
		registered := false
		if mounts, merr := config.LoadMounts(); merr == nil {
			_, registered = mounts[s.MountID]
		}
		if registered && (!ok || proj.ID == "" || proj.ID != s.MountID) {
			return nil, fmt.Errorf("project config gone at %s", s.Folder)
		}
		if ok && proj.ID != "" && proj.ID != s.MountID {
			return nil, fmt.Errorf("project config gone at %s", s.Folder)
		}
	}
	s.lazy = proj.Lazy
	s.deleteLimit, s.held = proj.DeleteHoldLimit(), 0
	// Fail CLOSED: an unreadable quarantine is not an empty one, and a
	// scan without it could journal bytes a writer refused to commit.
	q, qerr := s.Store.LoadQuarantine(s.mountID())
	if qerr != nil {
		return nil, fmt.Errorf("read quarantine: %w", qerr)
	}
	s.quarantine, s.quarantineDirty = q, false
	if s.ExpectedRemote != "" && !config.SameRemote(proj.Remote, s.ExpectedRemote) {
		return nil, fmt.Errorf("project remote changed (%q -> %q)", s.ExpectedRemote, proj.Remote)
	}
	if st.Remote != "" && !config.SameRemote(proj.Remote, st.Remote) {
		return nil, fmt.Errorf("volume remote mismatch (%q -> %q)", st.Remote, proj.Remote)
	}
	// Signed out of this folder's hub (or signed in to a different one): commit
	// nothing. An op committed now names no account (or the wrong one), the
	// hub refuses any journal holding it (opsNameTheirAuthor), and a journal
	// is pushed whole — so one such op would refuse every later push forever.
	// The edits stay in the working folder, unjournaled; the first cycle after
	// sign-in scans them and stamps them with the account. A hub that needs
	// no sign-in never has a token either, which is why this keys on
	// SignedOut/Email rather than on the missing credential alone. SignedOut
	// is decided from the Account snapshot alone: the ops would carry that
	// snapshot, so a login landing on disk after it was read waits a tick.
	if proj.Remote != "" && (s.Account.SignedOut || (s.Account.Email != "" && !remote.HasCredential(proj.Remote))) {
		res.Offline, res.OfflineErr = true, ErrSignedOut
		return res, nil
	}
	hadCache := s.Store.HasCache(s.mountID())
	if proj.Remote != "" {
		st.Remote = proj.Remote
	}
	if s.Device.ID != "" {
		st.Device = s.Device.ID
	}
	deviceJoining := st.Lamport == 0 && st.PushedOps == 0 && st.PushedSeq == 0 && !st.SnapshotSeeded
	mountJoining := !hadCache && s.MountID != "" && (st.Lamport > 0 || st.PushedOps > 0 || st.PushedSeq > 0 || st.SnapshotSeeded)
	joining := deviceJoining || mountJoining
	// Re-derive the clock from the journals this device ALREADY holds.
	//
	// Nothing else does. st.Lamport is only ever raised from a pull's new tail
	// (absorbLamport, step 2), and pull returns nothing once a peer's journal
	// is fully downloaded — it skips an object no larger than the local copy,
	// and one whose bytes are identical. So a device whose sync state falls
	// below the ops in its own volume store stays there forever, however
	// many times it syncs, and because journal.Less orders on lamport BEFORE
	// wall-clock time, every op it writes then LOSES replay: the cycle really
	// pushes the edit, replay resolves the path to a peer's older op, and
	// materialize writes those bytes back over the file — in the same run that
	// reported "remote: pushed". That is BEA-196, and it is silent.
	//
	// Any desync does it: a crash between AppendOps and SaveSync, a restored
	// backup, a pull that died on a 403 before it absorbed. Re-deriving heals
	// all of them the same way, which is why this is a derivation and not a
	// fix at one of those sites.
	//
	// Folded through absorbLamport rather than taken as a raw max: a journal on
	// disk holds a peer's bytes, and the maxLamport ceiling is what stops a
	// hostile peer installing a permanent write lock.
	//
	// Determine joining before raising the clock. Existing ops also identify
	// a populated store whose sync state was not saved before a crash; a mount
	// without a cache must adopt that state rather than start a fresh import.
	// Before the cache is read and the folder scanned: a Free a crash
	// interrupted puts a cached file back, so its absence is never a delete.
	s.recoverFrees()
	eligible := s.reconcileEligible(proj, st, joining, hadCache, unpushedCount)
	overlay, err := s.openOverlay(s.reconcilePolicy(proj, st), eligible && reconcileHint(hint), hint)
	if err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	_, hadCachedIgnore := overlay.get(IgnoreFile)
	if foldErr == nil {
		if foldMeta.TotalOps > 0 {
			deviceJoining = false
			if !hadCache && s.MountID != "" {
				mountJoining = true
				joining = true
			}
		}
		if mountJoining {
			if rf, rerr := s.Store.ReplayFoldReadOnly(); rerr == nil {
				existingState = rf.Target
				_, existingIgnoreLive = existingState[IgnoreFile]
				if want, ok := existingState[IgnoreFile]; ok {
					wrote, _ := s.materializeFileOverlay(ctx, IgnoreFile, want, overlay, nil)
					if wrote {
						res.Materialized++
					}
				}
			}
		} else if hadCachedIgnore {
			if ignOp, ok, lerr := s.Store.LookupWinner(IgnoreFile); lerr == nil && ok && ignOp.Kind == journal.KindPut {
				existingIgnoreLive = true
				want := journal.FileState{Blob: ignOp.Blob, Size: ignOp.Size, Mode: ignOp.Mode, Link: ignOp.Link}
				wrote, _ := s.materializeFileOverlay(ctx, IgnoreFile, want, overlay, nil)
				if wrote {
					res.Materialized++
				}
			}
		}
		st.Lamport = absorbLamport(st.Lamport, foldMeta.MaxLamport)
	}
	filter, err := loadFilter(s.Folder, proj.Include)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", IgnoreFile, err)
	}
	oldAccepted, oldPulled := st.IgnoreAccepted, st.IgnorePulled
	// Accept the rules on disk as this device's own whenever they are not the
	// copy a peer's version last wrote here — i.e. whenever somebody at this
	// machine authored them (`bdrive init --only`, `bdrive scope`, an editor).
	// Runs before the scan and before the pull, so the floor the scan applies
	// is always the last rules this device agreed to. See Filter.SkipUp.
	if cur, err := readRegularIgnoreFile(s.Folder); err == nil || os.IsNotExist(err) {
		text := string(cur)
		// Both fields are omitempty, so a SyncState written before they existed
		// carries neither — and the accept test below then reads whatever is on
		// disk as locally authored, including a peer's widening that landed one
		// cycle earlier (scan runs before pull, so it always does). A device that
		// has already synced is an upgrade, not a new joiner: seed the pair from
		// what this mount is demonstrably syncing already (vouchedFloor) instead
		// of taking the file's word for it.
		if st.IgnoreAccepted == "" && st.IgnorePulled == "" && !deviceJoining {
			if text != "" || foldMeta.HasIgnorePut {
				// vouchedFloor needs every path this mount syncs.
				if err := s.expandOverlay(overlay); err != nil {
					return nil, fmt.Errorf("load state: %w", err)
				}
			}
			synced := make([]string, 0, overlay.len()+len(existingState))
			overlay.forEach(func(rel string, _ store.CachedFile) {
				synced = append(synced, rel)
			})
			if mountJoining {
				for rel := range existingState {
					synced = append(synced, rel)
				}
			}
			prior, found := foldMeta.LatestIgnorePut, foldMeta.HasIgnorePut
			if (!mountJoining && text != "") || (mountJoining && !found && text != "") {
				st.IgnoreAccepted, st.IgnorePulled = vouchedFloor(text, synced), text
			} else if found {
				st.IgnoreAccepted = vouchedFloor("/*\n", synced)
				if prior.Blob != "" && prior.Link == "" {
					if f, err := s.Store.OpenVersionContent(s.activeMountRoots(), prior.Blob); err == nil {
						data, readErr := io.ReadAll(f)
						_ = f.Close()
						if readErr == nil && len(data) > 0 {
							st.IgnoreAccepted = vouchedFloor(string(data), synced)
							if existingIgnoreLive {
								st.IgnorePulled = string(data)
							}
						}
					}
				}
				if mountJoining && text != "" {
					if _, live := existingState[IgnoreFile]; !live {
						st.IgnorePulled = text
					}
				}
			}
		} else if text != st.IgnorePulled && !(mountJoining && (st.IgnorePulled != "" || st.IgnoreAccepted != "")) {
			st.IgnoreAccepted = text
		}
	}
	filter.AcceptRules(st.IgnoreAccepted)
	// Before the scan, so this device never mints an op the hub would refuse:
	// a refusal is a 403 on the whole journal PUT, and a journal is
	// append-only, so one such op wedges this device until somebody edits its
	// journal by hand.
	scopeMoved := s.loadScope(ctx, &st)
	if scopeMoved {
		// What this account may see has changed. Every peer journal on disk
		// was filtered under the OLD scope, so it is neither a prefix of nor
		// the same length as what the hub will serve now.
		st.AfterSeq = 0
		s.forgetPeerJournals()
	}

	// While deletes are held, every scan is full: a narrow scan sees only
	// part of the held set, so it could neither lower the persisted count
	// when held files come back (leaving `status` and the agent hook a stale
	// count, and the hold sticky with nothing missing) nor tell the rest.
	// ponytail: a full walk per watcher batch during a hold; holds are rare
	// and short, so narrow-scan held tracking waits until that cost shows.
	fullScan := hint == nil || hint.Full || joining || scopeMoved ||
		st.IgnoreAccepted != oldAccepted || st.IgnorePulled != oldPulled ||
		s.Prune || scanHintTouchesIgnore(hint) || st.HeldDeletes[s.mountID()] > 0
	if fullScan || !s.reconcileScopeClean(st) {
		if err := s.expandOverlay(overlay); err != nil {
			return nil, fmt.Errorf("load state: %w", err)
		}
	}
	if fullScan {
		hint = &ScanHint{Full: true, SkipPush: hint != nil && hint.SkipPush}
	}
	preScanIgnoreFP := computeIgnoreFingerprint(filter.RawIgnoreText(), proj.Include, st.IgnoreAccepted, st.IgnorePulled)
	canUseFastScan := !s.Prune && !mountJoining &&
		(filter.RawIgnoreText() == st.IgnoreAccepted || !filter.HasUpGuard()) &&
		s.Store.IgnoreFingerprintMatches(s.mountID(), preScanIgnoreFP)
	res.ScanFull = hint.Full
	// 1. Scan the working folder and journal any local changes.
	scanStart := time.Now()
	localOps, retryPaths, err := s.scanOverlay(ctx, overlay, &st, seqBase, filter, sec, hint, canUseFastScan, joining)
	res.ScanDuration = time.Since(scanStart)
	if err != nil {
		return nil, fmt.Errorf("scan: %w", err)
	}
	if s.partial != nil {
		for _, op := range localOps {
			s.partial[op.Path] = true
		}
	}
	res.RetryPaths = retryPaths
	// Exact: a scan runs narrow only while nothing is held (see fullScan).
	res.HeldDeletes = s.held
	if s.held > st.HeldDeletes[s.mountID()] {
		log.Printf("beardrive: holding %d deletes in %s (over the limit of %d per %s) — run `bdrive sync --confirm-deletes` to sync them",
			s.held, s.Folder, s.deleteLimit, deleteWindow)
	}
	st.SetHeldDeletes(s.mountID(), s.held)
	renumberLocalOps := func() {
		if st.OwnMaxSeq > s.ownMaxSeq {
			s.ownMaxSeq = st.OwnMaxSeq
		}
		afterPullBase := max(seqBase, s.ownMaxSeq, ownMaxLocalSeq, pushedSeq, int64(myOpCount))
		if len(localOps) > 0 && ((joining && mountJoining) || afterPullBase > preScanSeqBase) {
			for i := range localOps {
				localOps[i].Seq = afterPullBase + int64(i) + 1
			}
		}
		seqBase = afterPullBase
	}
	var committedLocal []journal.Op // this cycle's scan ops, for followPinnedRenames
	commitLocal := func() error {
		renumberLocalOps()
		if len(localOps) == 0 {
			return nil
		}
		if ok {
			cur, stillOK, cerr := config.LoadProject(s.Folder)
			if cerr != nil || !stillOK || cur.ID != proj.ID {
				return fmt.Errorf("project config gone at %s", s.Folder)
			}
		}
		if err := s.Store.AppendOps(s.Device.ID, localOps); err != nil {
			return fmt.Errorf("append journal: %w", err)
		}
		myOpCount += len(localOps)
		unpushedCount += int64(len(localOps))
		seqBase += int64(len(localOps))
		if lastSeq := localOps[len(localOps)-1].Seq; lastSeq > ownMaxLocalSeq {
			ownMaxLocalSeq = lastSeq
		}
		seqBase = max(seqBase, s.ownMaxSeq, ownMaxLocalSeq, pushedSeq, int64(myOpCount))
		res.LocalOps = len(localOps)
		committedLocal = append(committedLocal, localOps...)
		localOps = nil
		return nil
	}
	if !joining {
		// Journal local edits before the pull on existing mounts so nothing
		// remote or slow in pull can lose or overtake local work. If pull raises
		// own_max_seq above preScanSeqBase, RebaseUnpushedOpsForSeq renumbers only the
		// still-unpushed tail in s.Store.
		if err := commitLocal(); err != nil {
			return nil, err
		}
	}

	// 2. Pull journals + blobs from other devices.
	//
	// blocked is "the remote leg cannot continue this cycle" and is separate
	// from res.Offline, which is what the user is TOLD. They used to be one
	// flag, so any pull error withheld this device's own push — and one of
	// those errors is "a blob's bytes are not its content address", which one
	// peer produces at will by understating Op.Size on one journal line.
	blocked := false
	var pulled, gone []journal.Op
	if s.Backend != nil {
		pulled, gone, err = s.pullWithStateOverlay(ctx, &st, overlay)
		if st.PushedSeq > pushedSeq {
			pushedSeq = st.PushedSeq
		}
		// Before the switch, not after it: pull persists each peer's ops
		// as it goes, and the ErrForbidden arm returns without ever
		// reaching an absorb that sat below it — so a pull that died partway
		// left this device holding ops its clock was below, and the
		// commitLocal() in that same arm then journalled local edits under
		// them. The derivation above heals that on the next cycle; this keeps
		// the cycle that hit it from minting losing ops in the first place.
		res.PulledOps = len(pulled)
		for _, op := range pulled {
			st.Lamport = absorbLamport(st.Lamport, op.Lamport)
		}
		if st.OwnMaxSeq > s.ownMaxSeq {
			s.ownMaxSeq = st.OwnMaxSeq
		}
		if !joining && s.ownMaxSeq > preScanSeqBase && unpushedCount > 0 {
			newMax, _, rerr := s.Store.RebaseUnpushedOpsForSeq(s.Device.ID, pushedSeq, s.ownMaxSeq)
			if rerr != nil {
				return nil, fmt.Errorf("rebase unpushed ops: %w", rerr)
			}
			if newMax > ownMaxLocalSeq {
				ownMaxLocalSeq = newMax
			}
		}
		seqBase = max(seqBase, s.ownMaxSeq, ownMaxLocalSeq, pushedSeq, int64(myOpCount))
		switch {
		case err == nil:
			if st.Access == store.AccessNone {
				// The pull that was refused now succeeds, so read access is back.
				// Whether writes are back is the push leg's to answer below.
				st.Access, st.AccessReason = store.AccessOK, ""
			}
		case errors.Is(err, remote.ErrForbidden):
			// Access to this project was revoked. Stop here: materializing a
			// replay we can no longer refresh would look like the hub
			// reverting the user's files. Nothing is pushed, nothing is
			// deleted, and the next cycle re-checks.
			res.NoAccess, res.AccessErr = true, err
			st.Access, st.AccessReason = store.AccessNone, accessReason(err)
			// The scan already claimed these files in the state cache, which
			// finish is about to persist — journal them or the next scan sees
			// nothing changed and this folder's content is never captured.
			if cerr := commitLocal(); cerr != nil {
				return nil, cerr
			}
			return res, s.finishOverlay(overlay, st, loadedSync, sec, hadCache)
		case errors.Is(err, remote.ErrRateLimited):
			res.RateLimited, res.RateLimitErr = true, err
			if ra, ok := remote.RateLimitRetryAfter(err); ok {
				res.RateLimitRetryAfter = ra
			} else {
				res.RateLimitRetryAfter = time.Minute
			}
			blocked = true
		case errors.Is(err, remote.ErrUpgradeRequired):
			res.UpgradeRequired, res.UpgradeErr = true, err
			if cerr := commitLocal(); cerr != nil {
				return nil, cerr
			}
			return res, s.finishOverlay(overlay, st, loadedSync, sec, hadCache)
		case errors.Is(err, errBlobContent):
			// Reported — it is the only signal a device ever gets that its hub
			// is serving bytes that are not what they are addressed as — but
			// NOT blocking: one object's content says nothing about whether the
			// hub is reachable, and treating it as such withheld this device's
			// own journal and blobs for one integer in one peer's journal line.
			// The path itself stays unwritten until real content shows up.
			res.Offline = true
			res.OfflineErr = err
		default:
			res.Offline = true
			res.OfflineErr = err
			blocked = true
		}
		if st.OwnMaxSeq > s.ownMaxSeq {
			s.ownMaxSeq = st.OwnMaxSeq
		}
		seqBase = max(seqBase, s.ownMaxSeq, ownMaxLocalSeq, pushedSeq, int64(myOpCount))
	}

	// 1b. Adoption. A device joining a project it has never synced is not
	// editing that project's files: it is bringing a folder that happens to
	// hold some of the same paths — a git checkout of the same docs, an
	// agent-written AGENTS.md, the .bdriveignore `bdrive init` seeds. Treating
	// those as concurrent edits forked every one of them: whichever side's
	// clock sorted higher won, and the other landed beside it as a
	// `.bdrive-conflict-<device>-<time>` file. So connecting a folder littered
	// it with copies of files nobody had edited, and half the time the joiner's
	// stale copy is what won — replacing the team's version for everyone.
	//
	// The project's version wins instead, deterministically: the local op is
	// demoted under every op the project can hold (scan's clock starts at 1, so
	// lamport 0 loses to all of them on every device). It is still journaled and
	// pushed, so nothing is lost — the folder's content at join time is in
	// History and `bdrive restore` brings it back — it just never materializes.
	if joining && len(localOps) > 0 {
		candidateOps := append([]journal.Op(nil), pulled...)
		if (mountJoining || st.SnapshotSeeded) && foldErr == nil {
			localPaths := make([]string, 0, len(localOps))
			for _, op := range localOps {
				if op.Path != "" {
					localPaths = append(localPaths, op.Path)
				}
			}
			existing, err := s.Store.OpsForPaths(localPaths)
			if err != nil {
				return nil, fmt.Errorf("read journals for adoption: %w", err)
			}
			candidateOps = append(candidateOps, existing...)
		}
		if len(candidateOps) > 0 {
			theirs := map[string]journal.Op{}
			for _, op := range candidateOps {
				if prev, ok := theirs[op.Path]; !ok || journal.Less(prev, op) {
					theirs[op.Path] = op
				}
			}
			kept := localOps[:0]
			for _, op := range localOps {
				// Only a path the project actually HOLDS is adopted. Where its
				// last op is a delete there is no version to adopt, so the local
				// file is this device's own and keeps its clock.
				if t, ok := theirs[op.Path]; ok && t.Kind == journal.KindPut {
					if mountJoining && op.Kind == journal.KindPut && sameValue(op.Blob, op.Link, t.Blob, t.Link) {
						continue
					}
					op.Lamport = 0
					op.Note = adoptNote
					res.Adopted++
				}
				kept = append(kept, op)
			}
			localOps = kept
		}
	}
	if err := commitLocal(); err != nil {
		return nil, err
	}
	seqBase = max(seqBase, s.ownMaxSeq, ownMaxLocalSeq, pushedSeq, int64(myOpCount))

	if err := s.admitPulled(overlay, st, loadedSync, pulled, gone, blocked, res.Offline); err != nil {
		return nil, fmt.Errorf("load state: %w", err)
	}
	var unpushedOps []journal.Op
	if len(pulled) > 0 || unpushedCount > 0 {
		unpushedOps, err = s.Store.OwnUnpushedOps(s.Device.ID, pushedSeq)
		if err != nil {
			return nil, fmt.Errorf("read own journal: %w", err)
		}
		if err := s.includePending(overlay, unpushedOps); err != nil {
			return nil, fmt.Errorf("load pending paths: %w", err)
		}
	}
	fold, err := s.cycleFold(overlay)
	if err != nil {
		return nil, fmt.Errorf("read journals: %w", err)
	}
	target := fold.Target

	// 3. Preserve losing local edits as conflict copies.
	candidates := unpushedOps
	if len(pulled) > 0 {
		siblings, err := s.pushedSiblings(pulled, unpushedOps, target)
		if err != nil {
			return nil, fmt.Errorf("read own journal: %w", err)
		}
		// Siblings first: an unpushed op on the same path is the later one
		// and must stay "mine" in conflictCopiesWithState's per-path map.
		candidates = append(siblings, unpushedOps...)
	}
	if len(candidates) > 0 {
		conflictOps, err := s.conflictCopiesWithState(candidates, seqBase, pulled, &st, nil, target)
		if err != nil {
			return nil, err
		}
		if len(conflictOps) > 0 {
			if err := s.Store.AppendOps(s.Device.ID, conflictOps); err != nil {
				return nil, fmt.Errorf("append conflict ops: %w", err)
			}
			myOpCount += len(conflictOps)
			unpushedCount += int64(len(conflictOps))
			seqBase += int64(len(conflictOps))
			if lastSeq := conflictOps[len(conflictOps)-1].Seq; lastSeq > ownMaxLocalSeq {
				ownMaxLocalSeq = lastSeq
			}
			if lastSeq := conflictOps[len(conflictOps)-1].Seq; lastSeq > seqBase {
				seqBase = lastSeq
			}
			if err := s.expandOverlay(overlay); err != nil {
				return nil, fmt.Errorf("load state: %w", err)
			}
			fold, err = s.Store.ReplayFoldReadOnly()
			if err != nil {
				return nil, fmt.Errorf("read journals: %w", err)
			}
			target = fold.Target
			for _, op := range conflictOps {
				if op.Note == mergeNote || op.Note == keptOverEmptyNote {
					res.Merged++
				} else {
					res.Conflicts++
				}
			}
		}
	}

	// 3b. Re-assert what a peer withdrew. An op this device already applied is
	// a file on this disk, and a file only leaves a disk because somebody
	// deleted it — so when a peer republishes its journal without an op we
	// already put on disk, we restate that op in OUR journal, keeping its
	// original clock so a genuinely later change still wins replay. The
	// alternative (refusing the peer's update) leaves this device holding a
	// state a first-time device can never reach, which is the divergence the
	// byte-offset resume exists to prevent.
	//
	// It runs AFTER conflictCopies, not before it. A re-asserted op carries the
	// withdrawn op's original — and therefore usually losing — lamport, so as a
	// member of the unpushed set it was a losing local edit by construction, and
	// step 3 did exactly what it exists to do: preserved it as a conflict copy.
	// Net effect, with no local edit on this side at all: a peer made this
	// device create, sign and push a file at a path that never existed in the
	// project, holding content the peer chose.
	if len(gone) > 0 {
		readopt := make([]journal.Op, 0, len(gone))
		for _, op := range gone {
			if !s.stillHoldOverlay(op, overlay) {
				continue // we cannot stand behind what this folder does not hold
			}
			if filter.Skip(op.Path) || neverSync(op.Path) || unsafeRel(op.Path) || s.readOnlyPath(op.Path) || s.deniedPath(op.Path) {
				// The filter is applied symmetrically in scan and materialize
				// precisely so a path this device refuses to write is also one
				// it never publishes. This is a third publishing site and owes
				// the same rule.
				continue
			}
			if op.Link == "" && op.Blob != "" && !s.Store.HasBlob(op.Blob) {
				abs := filepath.Join(s.Folder, filepath.FromSlash(op.Path))
				if err := s.Store.StageVerifiedWorktreeBlob(s.Folder, abs, op.Blob); err != nil {
					if f, ferr := s.Store.FindMaterializedBlob(s.activeMountRoots(), op.Blob); ferr == nil {
						got, _, perr := s.Store.PutBlobReader(f)
						_ = f.Close()
						if perr != nil || got != op.Blob {
							continue
						}
					} else {
						continue
					}
				}
			}
			op.Device, op.DeviceName, op.Author = s.Device.ID, s.Device.Name, s.Device.Author
			op.Seq = seqBase + int64(len(readopt)) + 1
			op.Note = reassertNote
			readopt = append(readopt, op)
		}
		if len(readopt) > 0 {
			if err := s.Store.AppendOps(s.Device.ID, readopt); err != nil {
				return nil, fmt.Errorf("append re-asserted ops: %w", err)
			}
			myOpCount += len(readopt)
			unpushedCount += int64(len(readopt))
			seqBase += int64(len(readopt))
			if lastSeq := readopt[len(readopt)-1].Seq; lastSeq > ownMaxLocalSeq {
				ownMaxLocalSeq = lastSeq
			}
			if err := s.expandOverlay(overlay); err != nil {
				return nil, fmt.Errorf("load state: %w", err)
			}
			fold, err = s.Store.ReplayFoldReadOnly()
			if err != nil {
				return nil, fmt.Errorf("read journals: %w", err)
			}
			target = fold.Target
			res.LocalOps += len(readopt)
		}
	}

	// A pin follows a rename (a teammate's or this device's), before
	// backfill fetches for it.
	if s.lazy.Enabled && len(s.lazy.Pinned) > 0 {
		renames := make([]journal.Op, 0, len(pulled)+len(committedLocal))
		renames = append(append(renames, pulled...), committedLocal...)
		if before := s.pinnedBlobs(overlay, renames); len(before) > 0 {
			s.followPinnedRenames(before, renames, target)
		}
	}

	// 4. Materialize the merged state into the working folder.
	// 4a. Backfill content the merged state names but this store lacks. pull
	// fetches blobs only for the ops it just downloaded, and a peer journal
	// already on disk is never downloaded again — so a blob lost in that cycle
	// (a dropped connection, a hub that shed load, a killed `bdrive init`)
	// would leave its path unwritten on this device for good.
	if s.Backend != nil && !blocked {
		ops, more := s.backfillOpsOverlay(target, overlay, filter)
		landed, err := s.fetchBlobsOverlay(ctx, ops, overlay)
		res.Backfilling = more && landed > 0
		switch {
		case err == nil:
		case errors.Is(err, errBlobContent):
			// Logged, not reported: the pull that first met these bytes
			// already said so, and repeating it as Offline on every later
			// pass would show a device stuck offline over one peer's line.
			log.Printf("beardrive: backfill: %v", err)
		default:
			res.Offline, res.OfflineErr = true, err
			blocked = true
		}
	}

	// The ignore rules sync like any other file, so a peer can receive the new
	// .bdriveignore and the delete ops it justifies in the same batch. The
	// filter was loaded at the top of the cycle, before the pull, so write the
	// rules first and reload from them — otherwise materialize's delete loop
	// runs against stale rules, its filter guard never fires, and it unlinks
	// files that merely left sync scope.
	ignoreFromPeer := false
	if _, ok := target[IgnoreFile]; ok {
		ignoreFromPeer = fold.HasIgnoreWinner &&
			fold.IgnoreWinner.Kind == journal.KindPut &&
			fold.IgnoreWinner.Device != s.Device.ID
	}
	if want, ok := target[IgnoreFile]; !ok {
		// A peer DELETED the shared rules — the maximal widening there is, and
		// the one shape the bookkeeping below cannot see, since it is written in
		// terms of a file that still exists. materialize's delete loop unlinks
		// the local copy either way; recording the deletion as PULLED is what
		// stops the next cycle reading the now-absent file as locally authored
		// and dropping the accepted floor with it.
		if len(pulled) > 0 || hadCachedIgnore {
			st.IgnorePulled = ""
		}
	} else {
		wrote, err := s.materializeFileOverlay(ctx, IgnoreFile, want, overlay, nil)
		if err != nil {
			log.Printf("beardrive: could not write %s this cycle: %v", IgnoreFile, err)
		}
		if wrote {
			res.Materialized++
			// The reload rebuilds the rules from the new file — and only the
			// rules. Filter.nested is what walkFolder discovered during the
			// scan at the top of this cycle: it marks subfolders that sync
			// through their OWN project, with their own member list, so it is
			// a project boundary rather than an ignore rule. A fresh filter's
			// empty nested list would let this project's ops write into that
			// one, where its daemon picks them up and pushes them on.
			nested := filter.nested
			if filter, err = loadFilter(s.Folder, proj.Include); err != nil {
				return nil, fmt.Errorf("load %s: %w", IgnoreFile, err)
			}
			filter.nested = nested
			// Remember the pulled text as pulled, NOT as accepted: these rules
			// came from a peer, so they may narrow what this device uploads but
			// never widen it until somebody here authors a change. The accepted
			// floor carries over unchanged.
			if len(pulled) > 0 || ignoreFromPeer {
				if cur, err := readRegularIgnoreFile(s.Folder); err == nil {
					st.IgnorePulled = string(cur)
				}
			}
			filter.AcceptRules(st.IgnoreAccepted)
		}
		// If the blob isn't fetched yet materializeFile skips it and the old
		// rules stand: the usual retry-next-cycle posture, and the guard in
		// materialize still protects the files either way.
	}

	// 4b. Prune: remove from the hub what the shared rules now exclude.
	if s.Prune {
		pruneOps, err := s.pruneOps(target, &st, seqBase)
		if err != nil {
			return nil, err
		}
		if len(pruneOps) > 0 {
			if err := s.Store.AppendOps(s.Device.ID, pruneOps); err != nil {
				return nil, fmt.Errorf("append prune ops: %w", err)
			}
			myOpCount += len(pruneOps)
			unpushedCount += int64(len(pruneOps))
			seqBase += int64(len(pruneOps))
			if lastSeq := pruneOps[len(pruneOps)-1].Seq; lastSeq > ownMaxLocalSeq {
				ownMaxLocalSeq = lastSeq
			}
			if err := s.expandOverlay(overlay); err != nil {
				return nil, fmt.Errorf("load state: %w", err)
			}
			fold, err = s.Store.ReplayFoldReadOnly()
			if err != nil {
				return nil, fmt.Errorf("read journals: %w", err)
			}
			target = fold.Target
			res.Pruned = len(pruneOps)
		}
	}

	n, err := s.materializeOverlay(ctx, target, overlay, filter)
	if err != nil {
		return nil, fmt.Errorf("materialize: %w", err)
	}
	res.Materialized += n
	res.Inbound = s.inbound
	res.Reverted = s.reverted

	// 5. Push our blobs and journal.
	unpushedNow, uerr := s.Store.OwnUnpushedCount(s.Device.ID, pushedSeq)
	if uerr != nil {
		return nil, fmt.Errorf("read own journal: %w", uerr)
	}
	if s.Backend != nil && !blocked && (hint == nil || !hint.SkipPush) && unpushedNow > 0 {
		unpushedOps, err := s.Store.OwnUnpushedOps(s.Device.ID, pushedSeq)
		if err != nil {
			return nil, fmt.Errorf("read own journal: %w", err)
		}
		switch err := s.pushOps(ctx, unpushedOps, &st); {
		case err == nil:
			res.Pushed = true
			if st.PushedSeq > pushedSeq {
				pushedSeq = st.PushedSeq
			}
			for _, op := range unpushedOps {
				if op.Seq > st.OwnMaxSeq {
					st.OwnMaxSeq = op.Seq
				}
			}
			if st.OwnMaxSeq > s.ownMaxSeq {
				s.ownMaxSeq = st.OwnMaxSeq
			}
			st.Access, st.AccessReason, st.ConflictOpCount = store.AccessOK, "", 0
		case errors.Is(err, remote.ErrForbidden):
			// Read-only on this project: pull and materialize already ran, so
			// pull-only is the steady state. Our own ops stay in the local
			// journal — never pushed, never dropped. The push is still
			// attempted once per remote interval (no hot loop, and a re-grant
			// self-heals).
			res.ReadOnly, res.AccessErr = true, err
			st.Access, st.AccessReason, st.ConflictOpCount = store.AccessReadOnly, accessReason(err), 0
		case errors.Is(err, remote.ErrConflict):
			// Append-only / journal conflict on push: pull and materialize already
			// ran cleanly, so keep the session online (pulls and SSE keep flowing)
			// and fail closed by parking push retries for this unchanged local head.
			res.PushConflict, res.PushConflictErr = true, err
			if ra, ok := remote.ConflictRetryAfter(err); ok {
				res.PushRetryAfter = ra
			} else {
				res.PushRetryAfter = time.Minute
			}
			st.Access = store.AccessConflict
			st.AccessReason = conflictAccessReason(err)
			st.ConflictOpCount = unpushedNow
		case errors.Is(err, remote.ErrRateLimited):
			res.RateLimited, res.RateLimitErr = true, err
			if ra, ok := remote.RateLimitRetryAfter(err); ok {
				if ra > res.RateLimitRetryAfter {
					res.RateLimitRetryAfter = ra
				}
			} else if res.RateLimitRetryAfter == 0 {
				res.RateLimitRetryAfter = time.Minute
			}
			blocked = true
		case errors.Is(err, remote.ErrUpgradeRequired):
			res.UpgradeRequired, res.UpgradeErr = true, err
			blocked = true
		default:
			res.Offline = true
			res.OfflineErr = err
			blocked = true
		}
		if st.OwnMaxSeq > s.ownMaxSeq {
			s.ownMaxSeq = st.OwnMaxSeq
		}
		seqBase = max(seqBase, s.ownMaxSeq, ownMaxLocalSeq, pushedSeq, int64(myOpCount))
	}

	// 6. Drain the agent read spool to the hub (read heatmap telemetry).
	// Strictly best-effort: a failed report keeps the batch queued for the
	// next cycle and never fails — or even marks offline — this one.
	if rr, ok := s.Backend.(remote.ReadReporter); ok && !blocked {
		if evs, err := s.Store.PendingReads(); err == nil && len(evs) > 0 {
			reads := make([]remote.ReadEvent, len(evs))
			for i, e := range evs {
				reads[i] = remote.ReadEvent{Path: e.Path, Session: e.Session, Time: e.Time}
			}
			// Agent traffic: these are the paths bdrive read-log spooled for a
			// coding agent on this device, so the device is the actor.
			if rr.ReportReads(ctx, remote.ReadKindAgent, reads) == nil {
				s.Store.ClearPendingReads()
			}
		}
	}

	// st.Access is NOT recomputed here. Only the leg that actually asked the hub
	// knows how it answered, so each one records its own verdict above and a
	// cycle that never asked leaves the last one standing. Resetting it to OK on
	// every cycle meant the daemon's cheap local-only ticks — three of them
	// between remote passes — each declared "access restored; syncing normally",
	// so a device the hub was refusing alternated between the two log lines
	// forever and `bdrive status` reported healthy sync moments after the push
	// it had just refused.
	if pushedSeq > st.PushedSeq {
		st.PushedSeq = pushedSeq
	}
	if err := s.finishOverlay(overlay, st, loadedSync, sec, hadCache); err != nil {
		return nil, err
	}
	finalPushedSeq := max(pushedSeq, st.PushedSeq)
	if len(s.reclaimCandidates) > 0 {
		roKeep := readOnlyKeepBlobs(target, st.ReadOnly, st.Denied)
		s.reclaimBlobs(s.reclaimCandidates, proj, filter, st, finalPushedSeq, roKeep)
	}
	if s.opSyncActive {
		if _, perr := s.Store.PruneOldOps(s.Device.ID, finalPushedSeq, 10000, 5000); perr != nil {
			log.Printf("beardrive: could not prune old ops: %v", perr)
		}
	}
	postIgnoreFP := computeIgnoreFingerprint(filter.RawIgnoreText(), proj.Include, st.IgnoreAccepted, st.IgnorePulled)
	if hint.Full && postIgnoreFP == preScanIgnoreFP {
		s.Store.SetIgnoreFingerprint(s.mountID(), postIgnoreFP)
	} else if postIgnoreFP != preScanIgnoreFP {
		s.Store.ClearIgnoreFingerprint(s.mountID())
	}
	// Stamp the store only when every path this cycle could judge ended
	// reconciled, under the policy the next cycle will start from.
	if eligible && !blocked && !res.Offline && len(res.RetryPaths) == 0 &&
		postIgnoreFP == preScanIgnoreFP && st.IgnoreAccepted == oldAccepted && st.IgnorePulled == oldPulled &&
		st.ScopeTag == loadedSync.ScopeTag && s.reconcileScopeClean(st) && reconciled(target, overlay, filter) {
		s.markReconciled(s.reconcilePolicy(proj, st))
	}
	return res, nil
}

// finishOverlay persists the cycle's state cache delta, quarantine, secrets, and
// sync state. Saving the cache matters even on a cut-short cycle: the scan
// already journaled local edits, and dropping the cache would make the next
// scan journal them all again.
func (s *Session) finishOverlay(overlay *cacheOverlay, st store.SyncState, loadedSync store.SyncState, sec *secretLog, hadCache bool) error {
	if s.quarantineDirty {
		if err := s.Store.SaveQuarantine(s.mountID(), s.quarantine); err != nil {
			log.Printf("beardrive: could not update the quarantine: %v", err)
		}
		s.quarantineDirty = false
	}
	if overlay.dirty() || !hadCache {
		if err := s.Store.ApplyCacheDelta(s.mountID(), overlay.puts, overlay.deleteList()); err != nil {
			return err
		}
	}
	// Written only when the cycle changed it, so a quiet daemon tick every 3s
	// still writes nothing — and an error is logged, never returned: this is
	// advisory telemetry about ops that are already journaled and pushed, and
	// giving it a veto over convergence is the one invariant this feature is
	// close enough to break.
	if sec != nil && sec.dirty {
		if err := s.Store.SaveSecrets(s.mountID(), sec.found); err != nil {
			log.Printf("beardrive: could not record credential findings: %v", err)
		}
	}
	if !store.SyncStateEqual(st, loadedSync) {
		return s.Store.SaveSync(st)
	}
	return nil
}

// scan diffs the working folder against the state cache and returns ops for
// every local change, storing new content in the blob store. Filtered paths
// are neither journaled nor deleted: a path that becomes ignored is dropped
// from the cache without a delete op, so opting out locally never removes
// the file from other devices.
func scanHintTouchesIgnore(hint *ScanHint) bool {
	if hint == nil || hint.Full {
		return false
	}
	for _, ev := range hint.Events {
		if ev.Path == IgnoreFile {
			return true
		}
	}
	return false
}

// scan diffs the working folder against the state cache and returns ops for
// every local change, storing new content in the blob store. Filtered paths
// are neither journaled nor deleted: a path that becomes ignored is dropped
// from the cache without a delete op, so opting out locally never removes
// the file from other devices.
func (s *Session) scanOverlay(ctx context.Context, ov *cacheOverlay, st *store.SyncState, seqBase int64, filter *Filter, sec *secretLog, hint *ScanHint, canUseFastScan, joining bool) ([]journal.Op, []string, error) {
	fullDiscovery := hint == nil || hint.Full
	var roots []string
	deleteScopes := map[string]bool{}
	if !fullDiscovery && hint != nil {
		for _, ev := range hint.Events {
			rel := filepath.ToSlash(filepath.Clean(ev.Path))
			if rel == "." || rel == "" || !journal.SafePath(rel) {
				fullDiscovery = true
				break
			}
			roots = append(roots, rel)
			if ev.Directory || ev.Kind == ScanRemove || ev.Kind == ScanRename {
				deleteScopes[rel] = true
			}
		}
	}
	needDeletePass := fullDiscovery || len(deleteScopes) > 0
	fetchCtx, cancelFetch := context.WithTimeout(ctx, scanFetchTimeout)
	defer cancelFetch()
	var seen map[string]bool
	if needDeletePass {
		seen = make(map[string]bool, ov.len())
	}
	retrySeen := map[string]bool{}
	var retryPaths []string
	unreadable := map[string]bool{}
	unreadableRoot := false
	recordRetry := func(rel string) {
		if !fullDiscovery && !retrySeen[rel] {
			retrySeen[rel] = true
			retryPaths = append(retryPaths, rel)
		}
	}
	onWalkErr := func(rel string, _ error) {
		if rel == "" {
			unreadableRoot = true
			for _, r := range roots {
				recordRetry(r)
			}
			return
		}
		unreadable[rel] = true
		recordRetry(rel)
	}
	var ops []journal.Op
	note := s.Note
	if note == "" {
		note = s.Store.LoadNoteForMount(s.MountID)
	}
	// One scan is one commit: every op it produces carries the same Time. Op
	// order inside the batch is already carried by Lamport and Seq, which
	// journal.Less consults first and second — so replay is unaffected — while
	// a shared Time is what lets `bdrive log` recognise a batch and order it by
	// the files' own write times (SortForDisplay). Stamping each op separately
	// made a rename's two halves two different instants, which is the bug.
	committed := time.Now().UTC()
	nextOp := func(kind, rel string) journal.Op {
		st.Lamport = tickLamport(st.Lamport)
		seqBase++
		return journal.Op{
			Seq: seqBase, Lamport: st.Lamport, Time: committed,
			Device: s.Device.ID, DeviceName: s.Device.Name, Author: s.Device.Author,
			User: s.Account.Email, UserName: s.Account.Name,
			Kind: kind, Path: rel, Note: note, Session: s.SessionID,
		}
	}

	var fastUnchanged func(rel string, d fs.DirEntry) bool
	if canUseFastScan {
		fastUnchanged = func(rel string, d fs.DirEntry) bool {
			c, ok := ov.get(rel)
			if !ok || c.Link != "" || s.readOnlyPath(rel) {
				return false
			}
			info, err := d.Info()
			if err != nil || !info.Mode().IsRegular() {
				return false
			}
			if cachedPathMatches("", info, c) {
				if seen != nil {
					seen[rel] = true
				}
				return true
			}
			return false
		}
	}
	var walk func(string, *Filter, func(string, string, fs.DirEntry, verdict) error) error
	if fullDiscovery {
		walk = func(folder string, filter *Filter, fn func(string, string, fs.DirEntry, verdict) error) error {
			return walkFolderPathsFast(folder, filter, nil, fastUnchanged, onWalkErr, fn)
		}
	} else {
		walk = func(folder string, filter *Filter, fn func(string, string, fs.DirEntry, verdict) error) error {
			if len(roots) == 0 {
				return nil
			}
			return walkFolderPathsWithErr(folder, filter, roots, onWalkErr, fn)
		}
	}
	err := walk(s.Folder, filter, func(p, rel string, d fs.DirEntry, v verdict) error {
		if !syncsEntry(v) {
			return nil
		}
		if seen != nil {
			seen[rel] = true
		}
		info, err := d.Info()
		if err != nil {
			recordRetry(rel)
			return nil
		}
		// A read-only folder is materialized like any other and journaled
		// never. Marking it seen first is what stops the delete pass below
		// minting a delete for it. The local edit is not lost and not
		// silently kept either: materialize puts the project's version back
		// and leaves the user's own copy beside it.
		//
		// A DENIED folder takes the same branch for a different reason: the
		// hub sends no ops for it, so nothing here is the project's — it is
		// this machine's own file at a path the project happens to use, and
		// journaling it would have the hub refuse this device's whole journal.
		if s.readOnlyPath(rel) {
			return nil
		}
		size, mt := info.Size(), info.ModTime().UnixNano()
		mode := uint32(info.Mode().Perm())
		c, ok := ov.get(rel)
		if ok && cachedPathMatches(p, info, c) {
			return nil // unchanged (cheap path)
		}
		if v == vSymlink {
			// A symlink is journaled as its target string and nothing else:
			// Readlink, not Open — a link to ~/.ssh/id_rsa ships the eleven
			// characters of the path and not one byte of the key. No blob is
			// put, so no content is ever read, hashed, or secret-scanned.
			target, err := os.Readlink(p)
			if err != nil {
				recordRetry(rel)
				return nil // vanished or unreadable; next cycle
			}
			if ok && c.Link == target {
				c.Size, c.MTimeNS = size, mt // touched, same target
				s.cacheDirty = true
				ov.set(rel, c)
				return nil
			}
			op := nextOp(journal.KindPut, rel)
			op.Link = target
			op.Mtime = info.ModTime().UTC()
			ops = append(ops, op)
			s.cacheDirty = true
			ov.set(rel, store.CachedFile{Link: target, Size: size, MTimeNS: mt})
			return nil
		}
		sum, n, mt, dev, ino, sample, err := store.HashFileVerified(p, secrets.ScanLimit)
		if err != nil {
			recordRetry(rel)
			return nil // file vanished, changed, or unreadable; next cycle
		}
		// Below the cheap size+mtime return above, so only a file that actually
		// changed is ever read for credentials — and covering both branches
		// below means a file touched back to previously-flagged content still
		// reports. Warn only: nothing here stops the op.
		sec.scanBytes(rel, sample)
		// Bytes a local writer refused to commit (store.Quarantine) are never
		// journaled while the file still holds them. Not cached either, so
		// every scan looks again; any other content syncs and ends the entry.
		if refused, held := s.quarantine[rel]; held {
			if slices.Contains(refused, sum) {
				recordRetry(rel)
				return nil
			}
			delete(s.quarantine, rel)
			s.quarantineDirty = true
		}
		if ok && c.Blob == sum {
			// content unchanged, just touched — zero blob writes
			c.Size, c.MTimeNS, c.Mode, c.Dev, c.Ino = n, mt, mode, dev, ino
			s.cacheDirty = true
			ov.set(rel, c)
			return nil
		}
		// An untracked file holding exactly the project's current version
		// (bytes AND mode: a chmod +x is an edit) is re-cached with no op —
		// materialize's identical-file adoption, moved ahead of the decision
		// to journal. A fresh put of the winner's own bytes would only re-state
		// it, and could win LWW over a peer's concurrent edit. A hydrate that
		// lost a race to an identical local copy, or a recovered free aside,
		// lands here.
		var unseen *journal.Op // the hub version this write replaces without ever having fetched it
		if !ok {
			win, found, lerr := s.Store.LookupWinner(rel)
			if lerr == nil && found &&
				win.Kind == journal.KindPut && win.Link == "" && win.Blob == sum && (win.Mode == mode || safeMode(win.Mode) == mode) {
				s.cacheDirty = true
				ov.set(rel, store.CachedFile{Blob: sum, Size: n, Mode: mode, MTimeNS: mt, Dev: dev, Ino: ino})
				return nil
			}
			// A lazy path this device never fetched: the write was made blind
			// to the hub's version, and the fresh put (newer clock) would
			// silently replace it everywhere. Keep that version as a conflict
			// copy in the same commit, so it needs its bytes here first (push
			// sends blobs before the journal); without them, retry next cycle.
			// Joining is left to adoption, which already keeps the project's
			// version at the path.
			if !joining && lerr == nil && found && win.Kind == journal.KindPut && win.Link == "" &&
				!s.Store.HasBlob(win.Blob) &&
				s.lazyUnmaterializedOverlay(rel, journal.FileState{Blob: win.Blob, Size: win.Size, Mode: win.Mode}, ov) {
				if !s.ensureBlobStaged(fetchCtx, win) {
					recordRetry(rel)
					return nil
				}
				unseen = &win
			}
		}
		stagedSHA, sn, smt, sdev, sino, err := s.Store.StageBlobFileVerified(p)
		if err != nil {
			recordRetry(rel)
			return nil
		}
		if stagedSHA != sum {
			s.addReclaimCandidate(stagedSHA)
			recordRetry(rel)
			return nil
		}
		n, mt, dev, ino = sn, smt, sdev, sino
		op := nextOp(journal.KindPut, rel)
		op.Blob, op.Size, op.Mode = sum, n, mode
		if ok && c.Blob != "" {
			op.Base = c.Blob
		}
		op.Mtime = time.Unix(0, mt).UTC()
		ops = append(ops, op)
		if unseen != nil {
			cp := nextOp(journal.KindPut, conflictName(rel, unseen.DeviceName, unseen.Time))
			cp.Blob, cp.Size, cp.Mode = unseen.Blob, unseen.Size, unseen.Mode
			cp.Note = "conflict copy of " + rel
			ops = append(ops, cp)
		}
		s.cacheDirty = true
		ov.set(rel, store.CachedFile{Blob: sum, Size: n, Mode: mode, MTimeNS: mt, Dev: dev, Ino: ino})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	var gone []string
	if !unreadableRoot && needDeletePass {
		var toDelete []string
		ov.forEach(func(rel string, c store.CachedFile) {
			if len(unreadable) > 0 {
				blocked := false
				for u := range unreadable {
					if rel == u || strings.HasPrefix(rel, u+"/") {
						blocked = true
						break
					}
				}
				if blocked {
					return
				}
			}
			if seen[rel] {
				return
			}
			if !fullDiscovery {
				inScope := false
				for scope := range deleteScopes {
					if rel == scope || strings.HasPrefix(rel, scope+"/") {
						inScope = true
						break
					}
				}
				if !inScope {
					return
				}
			}
			// The walk only ever produces clean in-mount paths, but this pass
			// mints an op from every cache key the walk did NOT see — and the
			// cache is persisted in SQLite, not something the walk wrote.
			// Same rule the peer-op side applies, so this device never signs and
			// pushes a path it would refuse from anyone else.
			// Every arm below stops tracking the path, so every arm forgets its
			// findings too: a warning about a file this mount no longer syncs is
			// one nothing can clear.
			sec.drop(rel)
			// Deleting a read-only file locally is a local edit like any other:
			// not journaled, and put back by materialize on this same cycle.
			if s.readOnlyPath(rel) {
				return
			}
			if unsafeRel(rel) || neverSync(rel) {
				toDelete = append(toDelete, rel)
				return
			}
			if filter.Skip(rel) {
				toDelete = append(toDelete, rel) // newly filtered, not deleted: stop tracking silently
				return
			}
			gone = append(gone, rel)
		})
		for _, rel := range toDelete {
			ov.del(rel)
			s.cacheDirty = true
		}
	}
	// Large-delete hold. A delete whose content this same scan put back under
	// another path is half of a move, not a loss, so it always commits (one
	// delete per put: a rename moves one file). The rest are lost deletes,
	// and they count toward the limit together with the lost deletes this
	// device committed in the last deleteWindow — so an agent that deletes in
	// batches of <= limit per scan is held too. Over the limit, this scan's
	// lost deletes are all held — and, once anything is held, every later
	// lost delete is held too, whatever the count, so a narrow watcher scan
	// or a partial restore never lets the remainder slip out under the limit.
	// Held paths keep their cache entries, so materialize treats them as
	// "missing locally, the next scan owns it" and neither restores nor
	// deletes anything; the next scan finds them again.
	if s.deleteLimit > 0 && s.ConfirmDeletes {
		st.ClearRecentDeletes(s.mountID()) // a person confirmed: start a fresh window
	}
	if s.deleteLimit > 0 && !s.ConfirmDeletes && len(gone) > 0 {
		sticky := st.HeldDeletes[s.mountID()] > 0
		now := time.Now()
		recent := st.RecentDeleteCount(s.mountID(), now.Add(-deleteWindow).Unix())
		putBlobs := map[string]int{}
		for _, op := range ops {
			if op.Kind == journal.KindPut && op.Blob != "" {
				putBlobs[op.Blob]++
			}
		}
		var moved, lost []string
		for _, rel := range gone {
			if c, _ := ov.get(rel); c.Blob != "" && putBlobs[c.Blob] > 0 {
				b := c.Blob
				putBlobs[b]--
				moved = append(moved, rel)
			} else {
				lost = append(lost, rel)
			}
		}
		switch {
		case len(lost) == 0:
		case sticky || recent+len(lost) > s.deleteLimit:
			s.held, gone = len(lost), moved
		default:
			st.AddRecentDeletes(s.mountID(), now.Unix(), len(lost))
		}
	}
	for _, rel := range gone {
		// A held path a teammate changed during the hold: their version is
		// newer than the one this device deleted, so it comes back (the path
		// leaves the cache and materialize writes it) instead of losing to a
		// delete minted at confirm time. The winner is read before this
		// cycle's pull, i.e. the replayed state the hold was measured against.
		c, _ := ov.get(rel)
		if s.ConfirmDeletes {
			w, ok, err := lookupWinner(s.Store, rel)
			if err != nil {
				// Unknown winner: a delete minted now could beat a teammate's
				// newer put, so the path stays held (cache entry kept) and the
				// next scan retries.
				s.held++
				continue
			}
			if ok && w.Kind == journal.KindPut && !sameValue(c.Blob, c.Link, w.Blob, w.Link) {
				ov.del(rel)
				s.cacheDirty = true
				continue
			}
		}
		ops = append(ops, nextOp(journal.KindDelete, rel))
		if c.Blob != "" {
			s.addReclaimCandidate(c.Blob)
		}
		ov.del(rel)
		s.cacheDirty = true
	}
	return ops, retryPaths, nil
}

// deleteWindow is how far back the large-delete hold counts this device's
// committed deletes.
// ponytail: a fixed 10 minutes per device — a slower agent, or one spread over
// two devices, still slips under the limit; make it a project setting (or
// count at the hub) if that bites.
const deleteWindow = 10 * time.Minute

// lookupWinner is store.LookupWinner, swappable so a test can fail the read.
var lookupWinner = (*store.Store).LookupWinner

// redefinesApplied reports whether have re-uses the (device, seq) of an op in
// applied for a DIFFERENT op. That slot is an op's identity within a journal —
// the one thing a peer cannot restate without contradicting itself — and
// contradicting it is how an already-applied op gets withdrawn while the op
// count, which is all the guard in pull can otherwise check, stays put.
//
// Sameness is exactly what journal.Less compares (the fields Replay reads), so
// two ops this calls equal fold to the same state; everything else on an Op is
// display only.
//
// A slot that is simply GONE is not a redefinition: a torn or corrupt line is
// the honest version of that, and pull's op-count guard is what covers it.
func redefinesApplied(have, applied []journal.Op) bool {
	if len(applied) == 0 {
		return false
	}
	appliedBySlot := make(map[string]string, len(applied))
	for _, op := range applied {
		slot := opSlot(op)
		id := opID(op)
		if prev, ok := appliedBySlot[slot]; ok && prev != id {
			return true
		}
		appliedBySlot[slot] = id
	}
	seenInHave := make(map[string]string, len(have))
	for _, op := range have {
		slot := opSlot(op)
		id := opID(op)
		if want, ok := appliedBySlot[slot]; ok && want != id {
			return true
		}
		if prev, ok := seenInHave[slot]; ok && prev != id {
			return true
		}
		seenInHave[slot] = id
	}
	return false
}

func opSlot(op journal.Op) string { return fmt.Sprintf("%s\x00%d", op.Device, op.Seq) }

func opID(op journal.Op) string {
	return fmt.Sprintf("%s\x00%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%d\x00%d\x00%s",
		opSlot(op), op.Lamport, op.Time.UTC().Format(time.RFC3339Nano),
		op.Kind, op.Path, op.Blob, op.Base, op.Size, op.Mode, op.Link)
}

// sizeGrowth is the headroom a bound gets over the size an object was
// declared at. Both bodies a device reads off the wire are bounded by what it
// was TOLD they were: the party serving the bytes must not also choose how
// many of them the daemon buffers (a journal body went straight into
// io.ReadAll, and a blob into an unbounded io.Copy in the volume's temp dir,
// with the hash check that would notice running after the copy — on a 3-second
// retry loop, forever). The slack is what makes the bound safe for the honest
// case: a journal legitimately grows between the LIST and the GET, and the
// next cycle picks up whatever did not fit.
const sizeGrowth = 1 << 20

func sizeBound(size int64) int64 {
	if size <= 0 || size > math.MaxInt64-sizeGrowth {
		return sizeGrowth
	}
	return size + sizeGrowth
}

// maxPullBytes is the absolute ceiling under sizeBound. sizeBound alone met its
// stated property only while the party serving the bytes was a PEER, whose
// numbers a separate hub had at least stored; when the peer IS the hub there is
// no second party at all, and one listing entry or one journal line sized the
// device's allocation and its disk. A journal is JSONL text (100 MiB is well
// over a million ops) and a blob this size is already far past what a synced
// project of notes and documents holds.
//
// It is a read CEILING, never an up-front refusal on the declared size: op.Size
// is a peer's integer with no relation to the object it names, so refusing on it
// let one peer line stop honest content from ever landing — the round-4 wedge
// class. An over-declared honest blob still reads to its real length and
// verifies; only bytes past the ceiling are refused.
//
// ponytail: an absolute constant, mirroring `bdrive import`'s maxImportBlob
// (256 << 20, raisable with --max-blob). A file larger than this does not
// materialize on receiving devices — if that becomes a real workload, this
// wants the same kind of knob, not a bigger constant. Raised from 32 MiB with
// delta sync: large files were the reason chunking shipped, and a ceiling
// below the files it was built for made it dead weight.
const maxPullBytes = 100 << 20

func pullBound(size int64) int64 { return min(sizeBound(size), maxPullBytes) }

// MaxDownloadBytes is maxPullBytes for callers outside the package: the
// largest file a device downloads unless the user asks for it by name
// (Session.AllowLarge, `bdrive open --allow-large`).
const MaxDownloadBytes = maxPullBytes

// pullCeiling is this session's absolute read ceiling. AllowLarge lifts it
// to the declared size (sizeBound): the user saw that number and chose to
// download it, so a hub may stream up to it (plus sizeGrowth) — consented,
// and never more than what the journal declared.
func (s *Session) pullCeiling(size int64) int64 {
	if s.AllowLarge {
		return sizeBound(size)
	}
	return pullBound(size)
}

// maxPeerJournals caps how many peer journal files one project's listing may
// mint on this disk. See pull.
const maxPeerJournals = 512

// reassertNote marks an op this device restated on a peer's behalf (step 3b).
// It is the only thing that distinguishes such an op from a local edit once it
// is in this device's journal, and conflictCopies depends on that distinction.
const reassertNote = "re-asserted: the device that published it withdrew it"

// adoptNote marks a local op demoted by the adoption step (1b): content this
// folder already held at a path the project it just joined also holds. Like
// reassertNote it is what tells conflictCopies the op is not a local edit — an
// adopted op is a loser by construction, so preserving it as a conflict copy is
// exactly the litter adoption exists to remove.
const adoptNote = "kept as history: the project's version of this path was adopted on join"

// errBlobContent marks "a blob's bytes are not its content address" — a
// statement about ONE object, never about whether the hub is reachable.
// Conflating the two let one peer integer (an understated Op.Size truncates an
// honest read and fails the sha) put the cycle in Offline, which is the flag
// step 5 checks before pushing anything: the victim's own journal and blobs
// stayed on the victim's disk, for one journal PUT per cycle.
var errBlobContent = errors.New("blob content mismatch")

// ErrSignedOut is a cycle's OfflineErr when the folder's hub has no credential
// on this device: nothing was committed, so nothing can wedge the push.
var ErrSignedOut = errors.New("signed out of this project's hub: run `bdrive login` to resume syncing")

// safeDevice reports whether a device id off a remote listing may become a
// path in this volume's journal dir. journal.SafePath is the repo's rule for a
// path a stranger named; a device id is one segment of one, so it also may not
// contain a separator and is bounded by NAME_MAX.
func safeDevice(dev string) bool {
	return dev != "" && len(dev) <= 200 && !strings.ContainsAny(dev, `/\`) && journal.SafePath(dev)
}

// sameJournalFile reports whether two journal paths name one file. os.SameFile
// is the only answer that survives a filesystem's own normalization (case on
// APFS/NTFS, unicode NFD on APFS) — string comparison is the check that let a
// hub address this device's own journal under another spelling.
func sameJournalFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(fa, fb)
}

// A put's value is either file content or a link target. Blob-only comparisons
// mistake every symlink for every other symlink (and for a missing value).
func opHasValue(op journal.Op) bool {
	return op.Kind == journal.KindPut && (op.Blob != "" || op.Link != "")
}

func sameValue(blob, link, otherBlob, otherLink string) bool {
	return blob == otherBlob && link == otherLink
}

// stillHold reports whether this folder's own materialization currently stands
// behind op — the premise step 2b rests on ("an op this device already applied
// is a file on this disk"). The mount's state cache is the record of what THIS
// device wrote into THIS folder, so it is the only evidence that the op was
// applied here; the replayed state is not, since the withdrawal is exactly what
// changed it.
//
// A withdrawn DELETE is never re-asserted. The cache records what is here, never
// what left, so "this device applied that delete" and "this path never existed
// in the project" are the same observation — and re-asserting on it let a peer
// mint deletes of paths that never existed (round 7's inert-op primitive),
// withdraw them, and grow every teammate's append-only journal by that many ops
// for one journal PUT each. Withdrawing a delete instead resurrects the file,
// which only the op's own author can trigger and which they can reach anyway by
// re-putting the content.
func (s *Session) stillHold(op journal.Op, cache map[string]store.CachedFile) bool {
	return s.stillHoldOverlay(op, newCacheOverlay(cache))
}

func (s *Session) stillHoldOverlay(op journal.Op, ov *cacheOverlay) bool {
	if !opHasValue(op) {
		return false
	}
	c, ok := ov.get(op.Path)
	if !ok || !sameValue(c.Blob, c.Link, op.Blob, op.Link) {
		return false
	}
	if op.Link != "" {
		return true
	}
	if s.Store.HasBlob(op.Blob) {
		return true
	}
	if s.Folder != "" {
		abs := filepath.Join(s.Folder, filepath.FromSlash(op.Path))
		if fi, err := localEntryInfo(s.Folder, abs); err == nil && cachedPathMatches(abs, fi, c) {
			return true
		}
	}
	if f, err := s.Store.FindMaterializedBlob(s.activeMountRoots(), op.Blob); err == nil {
		_ = f.Close()
		return true
	}
	return false
}

// withdrawn reports the ops in applied whose (device, seq) slot is no longer
// present in have at all — an op this device already put on disk that the
// peer's republished journal simply does not carry any more.
//
// It is not a redefinition (redefinesApplied) and not a shrink (the op count
// can grow at the same time), so neither guard sees it; a peer replaces one
// applied line with bytes Parse drops, appends two, and a file leaves every
// teammate's folder with no delete op and nothing in History. Refusing the
// update instead is not available: a device that synced before the rewrite
// would then hold a state a device syncing for the first time can never reach
// (TestSec_Pull_APeerCannotChooseWhichOpsEachDeviceSees), and the peer would
// be choosing the split again. So the receiver RE-ASSERTS what it applied, as
// its own op — the one journal it is allowed to write — which both keeps the
// file and republishes the fact to every other device.
func withdrawn(have, applied []journal.Op) []journal.Op {
	if len(applied) == 0 {
		return nil
	}
	slots := make(map[string]bool, len(have))
	for _, op := range have {
		slots[opSlot(op)] = true
	}
	var out []journal.Op
	for _, op := range applied {
		if !slots[opSlot(op)] {
			out = append(out, op)
		}
	}
	return out
}
func isTransientOrServerTailErr(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "server: ")
}

// pull fetches journals that grew on the remote and any blobs we are missing
// for the new ops. It returns the ops we had not seen before, and any op a
// peer withdrew from a journal we had already applied (see withdrawn).
// cache is the mount's materialization state, read only for the delta basis:
// cache[path].Blob is the version of a file this device currently holds, and
// its chunks source a chunked pull locally (fetchChunked).
func (s *Session) pull(ctx context.Context, cache map[string]store.CachedFile) ([]journal.Op, []journal.Op, error) {
	return s.pullWithStateOverlay(ctx, nil, newCacheOverlay(cache))
}

func (s *Session) pullWithStateOverlay(ctx context.Context, st *store.SyncState, ov *cacheOverlay) ([]journal.Op, []journal.Op, error) {
	if osync, ok := s.Backend.(remote.OpSyncer); ok {
		ops, gone, err := s.pullOpSyncerOverlay(ctx, osync, st, ov)
		if !errors.Is(err, remote.ErrOpSyncUnsupported) {
			return ops, gone, err
		}
	}
	objs, err := s.Backend.List(ctx, "journal/")
	if err != nil {
		return nil, nil, err
	}
	devs, _ := s.Store.Devices()
	knownDevs := make(map[string]bool, len(devs))
	for _, d := range devs {
		knownDevs[d] = true
	}
	newJournals := maxPeerJournals - len(devs)

	updateCursorFromBytes := func(cur *store.PeerCursor, data []byte, mod time.Time) {
		acceptedLen := 0
		if idx := bytes.LastIndexByte(data, '\n'); idx >= 0 {
			acceptedLen = idx + 1
		}
		cur.RemoteSize = int64(len(data))
		if !mod.IsZero() {
			cur.RemoteModNS = mod.UnixNano()
		} else {
			cur.RemoteModNS = 0
		}
		cur.ByteOffset = int64(acceptedLen)
		cur.EndsNewline = acceptedLen > 0
		h := sha256.New()
		if acceptedLen > 0 {
			_, _ = h.Write(data[:acceptedLen])
		}
		if m, ok := h.(encoding.BinaryMarshaler); ok {
			cur.SHAState, _ = m.MarshalBinary()
		}
		cur.PrefixSHA = hex.EncodeToString(h.Sum(nil))
	}
	advanceCursorTail := func(cur *store.PeerCursor, tail []byte, mod time.Time) {
		acceptedTailLen := 0
		if idx := bytes.LastIndexByte(tail, '\n'); idx >= 0 {
			acceptedTailLen = idx + 1
		}
		cur.RemoteSize += int64(len(tail))
		if !mod.IsZero() {
			cur.RemoteModNS = mod.UnixNano()
		} else {
			cur.RemoteModNS = 0
		}
		if acceptedTailLen > 0 {
			h := sha256.New()
			restored := false
			if len(cur.SHAState) > 0 {
				if u, ok := h.(encoding.BinaryUnmarshaler); ok && u.UnmarshalBinary(cur.SHAState) == nil {
					restored = true
				}
			}
			if !restored && cur.ByteOffset > 0 {
				if prevBytes, _, err := s.Store.DeviceJournalBytes(cur.Device); err == nil && int64(len(prevBytes)) >= cur.ByteOffset {
					_, _ = h.Write(prevBytes[:cur.ByteOffset])
				}
			}
			_, _ = h.Write(tail[:acceptedTailLen])
			if m, ok := h.(encoding.BinaryMarshaler); ok {
				cur.SHAState, _ = m.MarshalBinary()
			}
			cur.PrefixSHA = hex.EncodeToString(h.Sum(nil))
			cur.ByteOffset += int64(acceptedTailLen)
			cur.EndsNewline = true
		}
	}

	var newOps, gone []journal.Op
	for _, o := range objs {
		name := strings.TrimPrefix(o.Key, "journal/")
		if !strings.HasSuffix(name, ".jsonl") || strings.Contains(name, "/") {
			continue
		}
		dev := strings.TrimSuffix(name, ".jsonl")
		if !safeDevice(dev) || strings.EqualFold(dev, s.Device.ID) {
			continue
		}
		cur, hasCur, _ := s.Store.LoadPeerCursor(dev)
		if !hasCur {
			cur = store.PeerCursor{Device: dev}
		}
		isNew := !knownDevs[dev] && !hasCur
		if hasCur && cur.RemoteSize > 0 && o.Size == cur.RemoteSize && !o.Modified.IsZero() && cur.RemoteModNS == o.Modified.UnixNano() {
			continue
		}
		if isNew {
			if newJournals <= 0 {
				continue
			}
			newJournals--
		}
		if !hasCur && knownDevs[dev] {
			if localBytes, _, err := s.Store.DeviceJournalBytes(dev); err == nil && len(localBytes) > 0 {
				updateCursorFromBytes(&cur, localBytes, time.Time{})
				hasCur = true
			}
		}
		var data []byte
		haveData := false
		if hasCur && cur.ByteOffset > 0 && cur.PrefixSHA != "" {
			if tg, ok := s.Backend.(remote.JournalTailGetter); ok {
				rc, appended, tailErr := tg.GetJournalTail(ctx, o.Key, cur.ByteOffset, cur.PrefixSHA)
				if tailErr == nil {
					limit := pullBound(o.Size)
					if appended {
						limit = pullBound(max(int64(0), o.Size-cur.ByteOffset))
					}
					fetched, rerr := io.ReadAll(io.LimitReader(rc, limit))
					rc.Close()
					if rerr != nil {
						return newOps, gone, rerr
					}
					if appended {
						if len(fetched) == 0 {
							cur.RemoteSize = cur.ByteOffset
							if !o.Modified.IsZero() {
								cur.RemoteModNS = o.Modified.UnixNano()
							} else {
								cur.RemoteModNS = 0
							}
							_ = s.Store.SavePeerCursor(cur)
							continue
						}
						if cur.EndsNewline {
							fresh, perr := journal.Parse(fetched)
							if perr == nil {
								applied, _ := s.Store.DeviceOps(dev)
								if redefinesApplied(fresh, applied) {
									continue
								}
								if err := s.Store.AppendRemoteOps(dev, fresh); err != nil {
									return newOps, gone, err
								}
								advanceCursorTail(&cur, fetched, o.Modified)
								_ = s.Store.SavePeerCursor(cur)
								knownDevs[dev] = true
								newOps = append(newOps, fresh...)
								continue
							}
						}
					} else {
						data = fetched
						haveData = true
					}
				} else if errors.Is(tailErr, remote.ErrForbidden) || ctx.Err() != nil || isTransientOrServerTailErr(tailErr) {
					return newOps, gone, tailErr
				}
			}
		}
		if !haveData {
			rc, getErr := s.Backend.Get(ctx, o.Key)
			if getErr != nil {
				return newOps, gone, getErr
			}
			data, err = io.ReadAll(io.LimitReader(rc, pullBound(o.Size)))
			rc.Close()
			if err != nil {
				return newOps, gone, err
			}
			haveData = true
		}
		if hasCur && cur.ByteOffset == int64(len(data)) && cur.PrefixSHA != "" {
			sum := sha256.Sum256(data)
			if hex.EncodeToString(sum[:]) == cur.PrefixSHA {
				cur.RemoteSize = int64(len(data))
				if !o.Modified.IsZero() {
					cur.RemoteModNS = o.Modified.UnixNano()
				} else {
					cur.RemoteModNS = 0
				}
				_ = s.Store.SavePeerCursor(cur)
				continue
			}
		}
		var applied []journal.Op
		if hasCur && cur.EndsNewline && cur.ByteOffset > 0 && int64(len(data)) > cur.ByteOffset && cur.PrefixSHA != "" {
			sum := sha256.Sum256(data[:cur.ByteOffset])
			if hex.EncodeToString(sum[:]) == cur.PrefixSHA {
				tail := data[cur.ByteOffset:]
				fresh, err := journal.Parse(tail)
				if err == nil {
					applied, _ = s.Store.DeviceOps(dev)
					if redefinesApplied(fresh, applied) {
						continue
					}
					if err := s.Store.AppendRemoteOps(dev, fresh); err != nil {
						return newOps, gone, err
					}
					updateCursorFromBytes(&cur, data, o.Modified)
					_ = s.Store.SavePeerCursor(cur)
					knownDevs[dev] = true
					newOps = append(newOps, fresh...)
					continue
				}
			}
		}
		if applied == nil {
			applied, _ = s.Store.DeviceOps(dev)
		}
		all, aerr := journal.Parse(data)
		if aerr != nil || redefinesApplied(all, applied) {
			continue
		}
		if len(applied) > 0 && len(all) < len(applied) {
			continue
		}
		appliedSlots := make(map[string]bool, len(applied))
		for _, op := range applied {
			appliedSlots[opSlot(op)] = true
		}
		var fresh []journal.Op
		for _, op := range all {
			if !appliedSlots[opSlot(op)] {
				fresh = append(fresh, op)
			}
		}
		if err := s.Store.AppendRemoteOps(dev, fresh); err != nil {
			return newOps, gone, err
		}
		updateCursorFromBytes(&cur, data, o.Modified)
		_ = s.Store.SavePeerCursor(cur)
		knownDevs[dev] = true
		gone = append(gone, withdrawn(all, applied)...)
		newOps = append(newOps, all...)
	}
	return s.finishPullOverlay(ctx, st, newOps, gone, ov)
}

func (s *Session) snapshotPeerOps() []journal.Op {
	devs, err := s.Store.Devices()
	if err != nil {
		return nil
	}
	var out []journal.Op
	for _, dev := range devs {
		if strings.EqualFold(dev, s.Device.ID) {
			continue
		}
		if ops, err := s.Store.DeviceOps(dev); err == nil {
			out = append(out, ops...)
		}
	}
	return out
}

func (s *Session) pullOpSyncer(ctx context.Context, osync remote.OpSyncer, st *store.SyncState, cache map[string]store.CachedFile) ([]journal.Op, []journal.Op, error) {
	return s.pullOpSyncerOverlay(ctx, osync, st, newCacheOverlay(cache))
}

func (s *Session) pullOpSyncerOverlay(ctx context.Context, osync remote.OpSyncer, st *store.SyncState, ov *cacheOverlay) ([]journal.Op, []journal.Op, error) {
	var localSt store.SyncState
	ownState := false
	if st == nil {
		localSt, _ = s.Store.LoadSync()
		st = &localSt
		ownState = true
	}

	devs, _ := s.Store.Devices()
	existingDevs := make(map[string]bool, len(devs))
	for _, d := range devs {
		existingDevs[d] = true
	}
	remainingBudget := maxPeerJournals - len(existingDevs)
	var newOps, priorPeerOps []journal.Op
	// Slots this pull has already taken, per device: the store holds only
	// what earlier pulls wrote, and this pull appends after its last page.
	added := map[string]map[int64]bool{}
	pendingByDev := map[string][]journal.Op{}
	var pendingOrder []string
	seenDev := map[string]bool{}
	pulledSet := map[string]bool{}
	curSeq := st.AfterSeq
	curTag := st.ScopeTag
	tagInitialized := curSeq > 0 || curTag != ""
	const maxScopeRestarts = 4
	scopeRestarts := 0
	needForget := false

	foldMeta, _ := s.Store.FoldMeta()
	if curSeq == 0 && foldMeta.TotalOps == 0 && !needForget && !st.SnapshotSeeded {
		if snapSyncer, ok := s.Backend.(remote.SnapshotSyncer); ok {
			snapSupported := true
			snapRetries := 0
			for {
				afterPath := ""
				var snapOps []journal.Op
				var anchorSeq, maxLamport, maxOwnSeq int64
				var snapTag string
				scopeChangedMidSnap := false
				firstPage := true
				for {
					spage, serr := snapSyncer.PullSnapshot(ctx, afterPath, 5000)
					if serr != nil {
						if errors.Is(serr, remote.ErrSnapshotUnsupported) {
							snapSupported = false
							break
						}
						if errors.Is(serr, remote.ErrSnapshotCursorInvalid) {
							scopeChangedMidSnap = true
							break
						}
						return nil, nil, serr
					}
					if firstPage {
						anchorSeq = spage.Seq
						maxLamport = spage.MaxLamport
						snapTag = spage.ScopeTag
						maxOwnSeq = spage.OwnMaxSeq
						firstPage = false
					} else {
						if spage.ScopeTag != snapTag {
							scopeChangedMidSnap = true
							break
						}
						if spage.MaxLamport > maxLamport {
							maxLamport = spage.MaxLamport
						}
						if spage.OwnMaxSeq > maxOwnSeq {
							maxOwnSeq = spage.OwnMaxSeq
						}
					}
					for _, op := range spage.Ops {
						if op.Device == "" {
							op.Device = "hub"
						}
						if !safeDevice(op.Device) {
							continue
						}
						snapOps = append(snapOps, op)
					}
					if !spage.HasMore || spage.NextPath == "" {
						break
					}
					afterPath = spage.NextPath
				}
				if !snapSupported {
					break
				}
				if scopeChangedMidSnap {
					snapRetries++
					if snapRetries > maxScopeRestarts {
						return nil, nil, fmt.Errorf("sync: permission scope changed %d times during snapshot", snapRetries)
					}
					continue
				}
				if err := s.Store.ApplySnapshotOps(snapOps, anchorSeq, maxLamport, s.Device.ID, maxOwnSeq, snapTag); err != nil {
					return nil, nil, err
				}
				st.AfterSeq = anchorSeq
				st.ScopeTag = snapTag
				st.SnapshotSeeded = true
				if maxOwnSeq > st.PushedSeq {
					st.PushedSeq = maxOwnSeq
				}
				if maxOwnSeq > st.OwnMaxSeq {
					st.OwnMaxSeq = maxOwnSeq
				}
				if st.OwnMaxSeq > s.ownMaxSeq {
					s.ownMaxSeq = st.OwnMaxSeq
				}
				st.Lamport = absorbLamport(st.Lamport, maxLamport)
				curSeq = anchorSeq
				curTag = snapTag
				tagInitialized = curSeq > 0 || curTag != ""
				for _, op := range snapOps {
					if op.Device != "" {
						if !existingDevs[op.Device] {
							existingDevs[op.Device] = true
							remainingBudget--
						}
						if added[op.Device] == nil {
							added[op.Device] = map[int64]bool{}
						}
						added[op.Device][op.Seq] = true
					}
					newOps = append(newOps, op)
				}
				break
			}
		}
	}

	restartScope := func(nextTag string) error {
		scopeRestarts++
		if scopeRestarts > maxScopeRestarts {
			return fmt.Errorf("sync: permission scope changed %d times during pull", scopeRestarts)
		}
		if !needForget {
			priorPeerOps = s.snapshotPeerOps()
			needForget = true
		}
		curTag = nextTag
		curSeq = 0
		remainingBudget = maxPeerJournals
		if existingDevs[s.Device.ID] {
			remainingBudget--
		}
		clear(added)
		pendingByDev = map[string][]journal.Op{}
		pendingOrder = nil
		seenDev = map[string]bool{}
		newOps = nil
		pulledSet = map[string]bool{}
		return nil
	}

	for {
		page, err := osync.PullOps(ctx, curSeq, 5000)
		if err != nil {
			return nil, nil, err
		}
		if page.OwnMaxSeq > st.OwnMaxSeq {
			st.OwnMaxSeq = page.OwnMaxSeq
		}
		if page.OwnMaxSeq > s.ownMaxSeq {
			s.ownMaxSeq = page.OwnMaxSeq
		}
		if page.ScopeTag != curTag {
			if tagInitialized {
				if err := restartScope(page.ScopeTag); err != nil {
					return nil, nil, err
				}
				continue
			}
			curTag = page.ScopeTag
		}
		tagInitialized = true
		if len(page.Ops) > 0 {
			byDev := map[string][]journal.Op{}
			var devOrder []string
			for _, op := range page.Ops {
				dev := op.Device
				if !safeDevice(dev) {
					continue
				}
				if _, exists := byDev[dev]; !exists {
					devOrder = append(devOrder, dev)
				}
				byDev[dev] = append(byDev[dev], op)
			}
			for _, dev := range devOrder {
				if strings.EqualFold(dev, s.Device.ID) {
					continue
				}
				if !seenDev[dev] {
					isKnown := !needForget && existingDevs[dev]
					if !isKnown {
						if remainingBudget <= 0 {
							continue
						}
						remainingBudget--
					}
					seenDev[dev] = true
				}
				// A slot (device, seq) already held keeps its first op. Once
				// peer journals are to be forgotten, what the store holds no
				// longer counts.
				var stored map[int64]bool
				if !needForget {
					var serr error
					if stored, serr = s.Store.ExistingSlots(dev, byDev[dev]); serr != nil {
						return nil, nil, serr
					}
				}
				taken := added[dev]
				if taken == nil {
					taken = map[int64]bool{}
					added[dev] = taken
				}
				var toAppend []journal.Op
				for _, op := range byDev[dev] {
					pulledSet[opSlot(op)] = true
					if stored[op.Seq] || taken[op.Seq] {
						continue
					}
					taken[op.Seq] = true
					toAppend = append(toAppend, op)
					newOps = append(newOps, op)
				}
				if len(toAppend) > 0 {
					if _, exists := pendingByDev[dev]; !exists {
						pendingOrder = append(pendingOrder, dev)
					}
					pendingByDev[dev] = append(pendingByDev[dev], toAppend...)
				}
			}
		}
		curSeq = page.NextSeq
		if !page.HasMore {
			if needForget || curTag != st.ScopeTag {
				if sc, ok := s.Backend.(remote.Scoper); ok {
					got, serr := sc.Scope(ctx)
					switch {
					case errors.Is(serr, remote.ErrNoScope):
						if needForget && curTag != "" {
							return nil, nil, fmt.Errorf("sync: folder permission scope disappeared during pull")
						}
						s.readOnly, s.denied = nil, nil
						st.ReadOnly, st.Denied = nil, nil
					case serr != nil:
						return nil, nil, serr
					case got.Tag != curTag:
						if err := restartScope(got.Tag); err != nil {
							return nil, nil, err
						}
						continue
					default:
						ro, dn := sanePrefixes(got.ReadOnly), sanePrefixes(got.Deny)
						s.readOnly, s.denied = ro, dn
						st.ReadOnly, st.Denied = ro, dn
					}
				}
			}
			break
		}
	}
	if needForget {
		s.forgetPeerJournals()
	}
	for _, dev := range pendingOrder {
		if err := s.Store.AppendRemoteOps(dev, pendingByDev[dev]); err != nil {
			return nil, nil, err
		}
	}
	st.AfterSeq = curSeq
	st.ScopeTag = curTag
	if ownState {
		_ = s.Store.SaveSync(*st)
	}
	s.opSyncActive = true
	var gone []journal.Op
	if len(priorPeerOps) > 0 {
		for _, op := range priorPeerOps {
			if !pulledSet[opSlot(op)] {
				gone = append(gone, op)
			}
		}
	}
	return s.finishPullOverlay(ctx, st, newOps, gone, ov)
}

func (s *Session) finishPullOverlay(ctx context.Context, st *store.SyncState, newOps, gone []journal.Op, ov *cacheOverlay) ([]journal.Op, []journal.Op, error) {
	touched := map[string]bool{}
	for _, op := range newOps {
		touched[op.Path] = true
	}
	// Only the winners of touched paths are read below, so a targeted cycle
	// reads just those (and loads their cache entries as chunk bases).
	var fold store.FoldResult
	var foldErr error
	if s.partial != nil && len(touched) <= reconcileMaxPulled {
		for p := range touched {
			if unsafeRel(p) || neverSync(p) {
				continue
			}
			if err := s.loadPartial(ov, p, false); err != nil {
				return newOps, gone, err
			}
		}
		fold, foldErr = s.Store.ReplayPaths(touched)
	} else {
		fold, foldErr = s.Store.ReplayFoldReadOnly()
	}
	if foldErr != nil {
		return newOps, gone, foldErr
	}
	fetchList := make([]journal.Op, 0, len(newOps))
	for _, op := range newOps {
		if op.Note == adoptNote && op.Kind == journal.KindPut && op.Blob != "" && !s.Store.HasBlob(op.Blob) {
			fetchList = append(fetchList, op)
		}
	}
	for p := range touched {
		if win, ok := fold.Target[p]; ok && win.Blob != "" && !s.Store.HasBlob(win.Blob) && !s.lazyUnmaterializedOverlay(p, win, ov) {
			fetchList = append(fetchList, journal.Op{Kind: journal.KindPut, Path: p, Blob: win.Blob, Size: win.Size, Mode: win.Mode})
		}
	}
	var syncSt store.SyncState
	if st != nil {
		syncSt = *st
	} else if loaded, stErr := s.Store.LoadSync(); stErr == nil {
		syncSt = loaded
	}
	pushedSeq := s.effectivePushedSeq(syncSt)
	myOps, myErr := s.Store.OwnUnpushedOps(s.Device.ID, pushedSeq)
	if myErr != nil {
		return newOps, gone, myErr
	}
	pending := map[string]journal.Op{}
	for _, op := range myOps {
		pending[op.Path] = op
	}
	if len(pending) > 0 {
		var overlapPaths []string
		seenPath := make(map[string]bool)
		for _, their := range newOps {
			if their.Kind != journal.KindPut {
				continue
			}
			if _, ok := pending[their.Path]; ok && !seenPath[their.Path] {
				seenPath[their.Path] = true
				overlapPaths = append(overlapPaths, their.Path)
			}
		}
		if len(overlapPaths) > 0 {
			pathOps, allErr := s.Store.OpsForPaths(overlapPaths)
			if allErr != nil {
				return newOps, gone, allErr
			}
			for p, mine := range pending {
				if !seenPath[p] {
					continue
				}
				for _, their := range newOps {
					if their.Path != p || their.Kind != journal.KindPut {
						continue
					}
					fetchList = append(fetchList, their)
					if mine.Base != "" && !s.Store.HasBlob(mine.Base) {
						fetchList = append(fetchList, journal.Op{Kind: journal.KindPut, Path: p, Blob: mine.Base})
					}
					if anc, ok := commonAncestor(p, mine, their, pathOps); ok && anc.Blob != "" && !s.Store.HasBlob(anc.Blob) {
						fetchList = append(fetchList, anc)
					}
				}
			}
		}
	}
	_, err := s.fetchBlobsOverlay(ctx, fetchList, ov)
	return newOps, gone, err
}

func (s *Session) fetchBlobsOverlay(ctx context.Context, ops []journal.Op, ov *cacheOverlay) (int, error) {
	var (
		mu     sync.Mutex
		bad    error
		landed atomic.Int64
	)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(pullConcurrency)
	for _, op := range ops {
		if op.Kind != journal.KindPut || op.Blob == "" || s.fetched[op.Blob] || s.Store.HasBlob(op.Blob) {
			continue
		}
		if s.fetched != nil {
			s.fetched[op.Blob] = true
		}
		g.Go(func() error {
			ok, cerr, abort := s.fetchOneBlobOverlay(gctx, op, ov)
			if ok {
				landed.Add(1)
			}
			if tl := (*TooLargeError)(nil); errors.As(cerr, &tl) {
				// Not offline, not corrupt: skipped, and said once per
				// session so the daemon log shows it without repeating it
				// every remote pass. status and open report it too.
				cerr = nil
				mu.Lock()
				if !s.largeLogged[op.Blob] {
					if s.largeLogged == nil {
						s.largeLogged = map[string]bool{}
					}
					s.largeLogged[op.Blob] = true
					log.Printf("beardrive: %v: sync skips it (`bdrive open --allow-large` fetches it)", tl)
				}
				mu.Unlock()
			}
			if cerr != nil {
				mu.Lock()
				if bad == nil {
					bad = cerr
				}
				mu.Unlock()
			}
			return abort
		})
	}
	if err := g.Wait(); err != nil {
		return int(landed.Load()), err
	}
	return int(landed.Load()), bad
}

// fetchOneBlobOverlay fetches the content a single put op names, trying the
// manifest/chunk path first for large files and falling back to the whole
// blob. ok reports whether the blob landed. cerr is a non-fatal problem worth
// surfacing once the rest of the batch has been tried (errBlobContent); it
// never aborts the batch. abort is a genuine local write failure, serious
// enough to cancel the rest of the batch — fetchBlobs returns it directly.
func (s *Session) fetchOneBlobOverlay(ctx context.Context, op journal.Op, ov *cacheOverlay) (ok bool, cerr error, abort error) {
	if op.Size > chunkThreshold {
		var basis string
		if ov != nil {
			if c, has := ov.get(op.Path); has {
				basis = c.Blob
			}
		}
		cerr2 := s.fetchChunked(ctx, op, basis)
		if cerr2 == nil {
			return true, nil, nil
		}
		if existsOK, eerr := s.Backend.Exists(ctx, "blobs/"+op.Blob); eerr != nil || !existsOK {
			if errors.Is(cerr2, errBlobContent) {
				return false, cerr2, nil
			}
			if tl := (*TooLargeError)(nil); errors.As(cerr2, &tl) {
				return false, tl, nil // for EnsureContent; a cycle skips it as before
			}
			return false, nil, nil
		}
	}
	rc, err := s.Backend.Get(ctx, "blobs/"+op.Blob)
	if err != nil {
		return false, nil, nil
	}
	bound := s.pullCeiling(op.Size)
	sum, n, err := s.Store.PutBlobReader(io.LimitReader(rc, bound))
	rc.Close()
	if err != nil {
		return false, nil, err
	}
	if sum != op.Blob && bound == maxPullBytes && n == bound {
		// The real bytes ran into the absolute ceiling: too large, not
		// corrupt. Still errBlobContent for the cycle, which logs it.
		return false, fmt.Errorf("%w: %w", errBlobContent, &TooLargeError{Path: op.Path, Size: op.Size}), nil
	}
	if sum != op.Blob {
		return false, fmt.Errorf("%w: blob %s corrupt on remote (got %s)", errBlobContent, shortSha(op.Blob), shortSha(sum)), nil
	}
	return true, nil, nil
}

// maxBackfill and maxBackfillBytes cap one cycle's retries by count and by the
// bytes their declared sizes allow it to read. The paths and sizes come from
// peers' journals, so a peer naming thousands of blobs it never uploaded, or a
// hub serving wrong bytes under a large declared size, would otherwise cost
// that much on every remote pass. The shuffle keeps such entries from starving
// real content that happens to sort first.
var (
	maxBackfill      = 512
	maxBackfillBytes = int64(2 * maxPullBytes)
)

// SetMaxBackfillForTest overrides the per-cycle backfill batch size for tests
// outside this package and returns a restore function. Callers must not use
// t.Parallel while the override is active.
func SetMaxBackfillForTest(n int) func() {
	prev := maxBackfill
	maxBackfill = n
	return func() { maxBackfill = prev }
}

// backfillOpsOverlay lists put ops for the paths of the merged state this device
// would write but holds no content for, one cycle's worth, and whether any were
// left for a later cycle. A path the state cache already records at the wanted
// blob is on disk, so a converged volume yields nothing.
func (s *Session) backfillOpsOverlay(target map[string]journal.FileState, ov *cacheOverlay, filter *Filter) (picked []journal.Op, more bool) {
	var ops []journal.Op
	for rel, want := range target {
		if want.Blob == "" || neverSync(rel) || unsafeRel(rel) {
			continue
		}
		if c, ok := ov.get(rel); ok && sameValue(c.Blob, c.Link, want.Blob, want.Link) &&
			!s.readOnlyDrifted(rel, filepath.Join(s.Folder, filepath.FromSlash(rel)), c) {
			continue
		}
		if filter.Skip(rel) || s.lazyUnmaterializedOverlay(rel, want, ov) {
			continue
		}
		if s.fetched[want.Blob] || s.Store.HasBlob(want.Blob) {
			continue
		}
		ops = append(ops, journal.Op{Kind: journal.KindPut, Path: rel, Blob: want.Blob, Size: want.Size, Mode: want.Mode})
	}
	rand.Shuffle(len(ops), func(i, j int) { ops[i], ops[j] = ops[j], ops[i] })
	var budget int64
	for _, op := range ops {
		if len(picked) == maxBackfill {
			return picked, true
		}
		b := pullBound(op.Size)
		if len(picked) > 0 && budget+b > maxBackfillBytes {
			more = true
			continue
		}
		picked = append(picked, op)
		budget += b
	}
	return picked, more
}

func (s *Session) backfillOps(target map[string]journal.FileState, cache map[string]store.CachedFile, filter *Filter) (picked []journal.Op, more bool) {
	return s.backfillOpsOverlay(target, newCacheOverlay(cache), filter)
}

// shortSha trims a blob string for a message. Op.Blob is arbitrary JSON off a
// peer's journal, not necessarily 64 hex characters, so slicing it directly
// panicked the daemon on every device that pulled the line.
func shortSha(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// conflictCopies detects paths edited concurrently — we hold a not-yet-pushed
// op and just pulled a competing op for the same path. Last-writer-wins
// resolves the path itself deterministically; here the device that observed
// the concurrency preserves the losing version (ours or the pulled one) as a
// conflict-copy file so no content is silently dropped.
// It runs BEFORE the re-assertion step on purpose: a re-asserted op is not this
// device's edit — it carries the withdrawn op's original (and therefore usually
// losing) lamport — so having it in myOps here made it a losing local unpushed
// op by construction, and a peer with no collision at all could make a victim
// author, sign and push a conflict copy at a path that never existed, holding
// content the peer chose.
func (s *Session) conflictCopies(myOps []journal.Op, pushed int64, pulled []journal.Op, st *store.SyncState) ([]journal.Op, error) {
	all, err := s.Store.AllOps()
	if err != nil {
		return nil, err
	}
	if pushed < 0 {
		pushed = 0
	}
	if pushed > int64(len(myOps)) {
		pushed = int64(len(myOps))
	}
	unpushed := myOps[pushed:]
	seqBase := max(s.ownMaxSeq, int64(len(myOps)))
	for _, op := range myOps {
		if op.Seq > seqBase {
			seqBase = op.Seq
		}
	}
	return s.conflictCopiesWithState(unpushed, seqBase, pulled, st, all, journal.Replay(all))
}

// pushedSiblings returns this device's latest op on each path where a pulled
// put was edited from the same version that op was — same Base, different
// content — even though ours is already pushed. Neither side saw the other,
// so it is a conflict. conflictCopies used to look only at UNPUSHED ops, which
// misses the race a hub outage makes routine: both daemons retry at the thaw,
// each pulls before the other's push lands, both pushes land, and the loser's
// text was replaced with no copy on either device (UX round 2, finding 4).
// A sibling, never "any older op": an op this device had already seen before
// its own edit was that edit's base, so it can not share its Base. An EMPTY
// Base proves nothing — hub, browser and older-client ops omit it — so two
// creations stay last-writer-wins here as before. And only
// while replay still resolves to one of the two: a third op that won (a merge
// a peer already made of both, a later edit) means the pair was resolved.
func (s *Session) pushedSiblings(pulled, unpushed []journal.Op, state map[string]journal.FileState) ([]journal.Op, error) {
	skip := make(map[string]bool, len(unpushed))
	for _, op := range unpushed {
		skip[op.Path] = true
	}
	theirs := map[string][]journal.Op{}
	var paths []string
	for _, op := range pulled {
		if op.Kind != journal.KindPut || op.Device == s.Device.ID || skip[op.Path] ||
			op.Note == reassertNote || op.Note == adoptNote {
			continue
		}
		if theirs[op.Path] == nil {
			paths = append(paths, op.Path)
		}
		theirs[op.Path] = append(theirs[op.Path], op)
	}
	if len(paths) == 0 {
		return nil, nil
	}
	ops, err := s.Store.OpsForPaths(paths)
	if err != nil {
		return nil, err
	}
	own := map[string][]journal.Op{}
	for _, op := range ops {
		if op.Device == s.Device.ID {
			own[op.Path] = append(own[op.Path], op)
		}
	}
	var out []journal.Op
	for _, p := range paths {
		mineOps := own[p]
		if len(mineOps) == 0 {
			continue
		}
		sort.Slice(mineOps, func(i, j int) bool { return journal.Less(mineOps[i], mineOps[j]) })
		mine := mineOps[len(mineOps)-1]
		if mine.Kind != journal.KindPut || mine.Note == reassertNote || mine.Note == adoptNote {
			continue
		}
		cur, exists := state[p]
		if !exists {
			continue
		}
		for _, t := range theirs[p] {
			if t.Base == "" || sameValue(t.Blob, t.Link, mine.Blob, mine.Link) {
				continue
			}
			// Each side's run of saves since the version both started from:
			// ours walked back from the latest, theirs forward from t.
			if !forkedFrom(mineOps, t.Base) {
				continue
			}
			tip := chainTip(t, theirs[p])
			if !sameValue(cur.Blob, cur.Link, mine.Blob, mine.Link) && !sameValue(cur.Blob, cur.Link, tip.Blob, tip.Link) {
				continue
			}
			resolved, err := s.copyEverKept(p, mine, t, tip, theirs[p])
			if err != nil {
				return nil, err
			}
			// A re-pull re-delivers old siblings too: one whose copy was
			// resolved must not end the walk before a newer one that forked.
			if resolved {
				continue
			}
			out = append(out, mine)
			break
		}
	}
	return out, nil
}

// forkedFrom reports whether this device's run of saves on a path — the
// latest own op, then the own op whose blob it was edited from, and so on —
// left the version base without ever passing back through it. Every daemon
// scan during an outage journals its own op, so the save that forked from
// base is often not the latest. Reaching an op whose blob IS base means the
// peer built on our version (or ours returned to it): not concurrent.
func forkedFrom(own []journal.Op, base string) bool {
	// own is sorted by journal.Less, so the op a save was edited from is the
	// latest own put of that blob before it: one backward scan, O(len(own)).
	want := ""
	for i := len(own) - 1; i >= 0; i-- {
		op := own[i]
		if i < len(own)-1 && (op.Kind != journal.KindPut || op.Blob != want) {
			continue
		}
		if op.Link != "" || op.Blob == base || op.Base == "" || resolves(op) {
			return false
		}
		if op.Base == base {
			return true
		}
		want = op.Base
	}
	return false // edited from a version a peer wrote: the run ends
}

// copyEverKept reports whether a conflict copy of either side of the pair —
// our op, the sibling it forked with (or that sibling's last save), or the
// latest pulled put — has ANY history, a delete included. A peer-journal
// re-pull (a folder-rule scope change) re-delivers every old op as pulled, so
// without this the walk re-decides long-settled pairs against today's disk,
// and conflictCopiesWithState's held check sees only a LIVE copy: every copy
// a user had cleaned up came back on every device. The pair was resolved
// once; a delete at the copy is the answer.
// The sibling by name, not only the latest put: a "Keep this version" puts the
// loser's bytes back as a NEW op, so the latest put is the resolution and the
// copy that was deleted carries the sibling's name (UX round 5 #3).
func (s *Session) copyEverKept(p string, mine, sib, tip journal.Op, theirs []journal.Op) (bool, error) {
	last := theirs[0]
	for _, op := range theirs[1:] {
		if journal.Less(last, op) {
			last = op
		}
	}
	for _, loser := range []journal.Op{mine, sib, tip, last} {
		for _, cp := range []string{conflictName(p, loser.DeviceName, loser.Time), journal.LegacyConflictName(p, loser.DeviceName, loser.Time)} {
			if _, found, err := s.Store.LookupWinner(cp); err != nil || found {
				return found, err
			}
		}
	}
	return false, nil
}

// resolves marks an op that already settled a concurrent pair — a merge of
// both sides, or content put back over an empty winner. It ends a run of
// saves: what follows it is built on the resolution, never a fork.
func resolves(op journal.Op) bool { return op.Note == mergeNote || op.Note == keptOverEmptyNote }

// chainTip follows t's own later saves (same device, each edited from the
// previous one's blob) to the last of them.
// ponytail: O(len(pulled)²) per fork point — fine for an outage's handful of
// saves, but a full re-pull runs it once per historical fork; index pulled by
// (device, Base) if that ever shows up in a profile.
func chainTip(t journal.Op, pulled []journal.Op) journal.Op {
	for range pulled {
		next, ok := journal.Op{}, false
		for _, o := range pulled {
			if o.Device == t.Device && o.Base == t.Blob && !resolves(o) && journal.Less(t, o) {
				next, ok = o, true
				break
			}
		}
		if !ok {
			break
		}
		t = next
	}
	return t
}

func (s *Session) conflictCopiesWithState(unpushedOps []journal.Op, seqBase int64, pulled []journal.Op, st *store.SyncState, all []journal.Op, state map[string]journal.FileState) ([]journal.Op, error) {
	unpushed := map[string]journal.Op{}
	for _, op := range unpushedOps {
		// adoptNote: the same reasoning one step removed — an adopted op was
		// demoted precisely because the project's version wins, so it is a
		// losing unpushed local op by construction and would conflict-copy
		// every path a joining folder shares with the project. That is the
		// litter step 1b exists to remove.
		if op.Note == reassertNote || op.Note == adoptNote {
			// A re-asserted op is not an edit this device made — it restates a
			// peer's op that the peer withdrew, carrying that op's original
			// (and therefore usually losing) clock. Round 9 kept it out of the
			// unpushed set by ORDERING (re-assert after this step), which holds
			// for exactly one cycle: `pushed` only advances on a successful
			// push, and a read-only member is the documented steady state where
			// local ops stay journaled and unpushed forever. So it came back
			// into this set on every later cycle, and two withdrawals made the
			// victim author and journal peer-chosen content at a new path.
			// Marked, not ordered.
			delete(unpushed, op.Path)
			continue
		}
		unpushed[op.Path] = op // latest local op per path
	}
	pulledByPath := map[string][]journal.Op{}
	for _, op := range pulled {
		if op.Kind != journal.KindPut {
			continue
		}
		if _, ok := unpushed[op.Path]; !ok {
			continue
		}
		pulledByPath[op.Path] = append(pulledByPath[op.Path], op)
	}
	for p := range pulledByPath {
		sort.Slice(pulledByPath[p], func(i, j int) bool {
			return journal.Less(pulledByPath[p][i], pulledByPath[p][j])
		})
	}
	if len(unpushed) == 0 {
		return nil, nil
	}
	var out []journal.Op
	// Every unpushed local op, not just the paths a pulled op touched: what
	// makes an edit need preserving is that replay did not resolve to it, and
	// whether the op that beat it arrived THIS cycle or was already on disk
	// makes no difference to the user whose bytes are about to be overwritten.
	for p, mine := range unpushed {
		theirsList := pulledByPath[p]
		collided := len(theirsList) > 0
		var theirs journal.Op
		if collided {
			theirs = theirsList[len(theirsList)-1]
		}
		cur, exists := state[p]
		mineWon := (opHasValue(mine) && exists && sameValue(cur.Blob, cur.Link, mine.Blob, mine.Link)) ||
			(mine.Kind == journal.KindDelete && !exists)
		loser := mine
		if mineWon {
			// Our version is what replay resolved to, so the only thing that
			// could need preserving is the op that lost to it — and with no
			// pull this cycle there is no such op. This is the common case now
			// that the candidate set is every unpushed op: a healthy device's
			// own edits win, and nothing is written.
			if !collided {
				continue
			}
			for _, candidate := range theirsList {
				if candidate.Blob != "" {
					_ = s.ensureBlobStaged(context.Background(), candidate)
				}
			}
			loser = theirs
		}
		if !opHasValue(loser) {
			continue // a lost delete needs no preservation
		}
		// By blob, never by Size: a blob is the hash of its bytes, and Size
		// is only what a peer's journal claims.
		if loser.Link == "" && loser.Blob == emptyBlob {
			continue // an empty version holds nothing to preserve
		}
		if exists && sameValue(cur.Blob, cur.Link, loser.Blob, loser.Link) {
			continue // identical content; nothing actually lost
		}
		if loser.Link == "" && !s.ensureBlobStaged(context.Background(), loser) {
			continue // content unavailable (partial pull); skip rather than fail
		}
		// Already preserved. `pushed` only advances on a successful push, so a
		// losing op stays in the unpushed set and is re-examined on every later
		// cycle — and the copy's name is derived from the loser, so without
		// this the same bytes are re-journaled under the same path forever.
		// Only reachable now that a collision is no longer required.
		// Under either name: a copy kept before the ending moved last (an
		// upgrade between the preserve and the push) holds these bytes too.
		copyPath := conflictName(p, loser.DeviceName, loser.Time)
		held := false
		for _, cp := range []string{copyPath, journal.LegacyConflictName(p, loser.DeviceName, loser.Time)} {
			kept, ok := state[cp]
			if s.partial != nil && !s.partial[cp] {
				winner, found, err := s.Store.LookupWinner(cp)
				if err != nil {
					return nil, err
				}
				ok = found && winner.Kind == journal.KindPut
				kept = journal.FileState{Blob: winner.Blob, Link: winner.Link}
			}
			if ok && sameValue(kept.Blob, kept.Link, loser.Blob, loser.Link) {
				held = true
				break
			}
		}
		if held {
			continue
		}
		// Two people editing DIFFERENT parts of one text file is the common
		// case, and forking it into a conflict copy makes both of them do a
		// merge by hand that the machine could have done. Try the merge; if
		// the edits overlap, fall through to exactly the behaviour below.
		//
		// The merged op is an ordinary put of ordinary content — the same
		// shape the conflict copy is, at the real path instead of a new one —
		// so nothing about replay, ordering or the one-writer rule changes.
		// Only against an op that actually arrived: tryMerge takes THEIR op,
		// and without a collision there is no such op to merge with.
		// An empty file that beat content is almost never an edit anyone
		// meant: it is a truncated save, a failed read written back, a tool
		// that wrote before it had the bytes. The content goes back to the
		// real path; a copy beside an empty file leaves the reader with an
		// empty file to look at and the work under a name nobody opens.
		if loser.Link == "" && exists && cur.Link == "" && cur.Blob == emptyBlob {
			// The size this op states is the blob's own, read here: the loser's
			// Size is a peer's claim, and a puller bounds its read by it.
			fi, err := os.Stat(s.Store.BlobPath(loser.Blob))
			if err != nil {
				continue
			}
			st.Lamport = tickLamport(st.Lamport)
			seqBase++
			out = append(out, journal.Op{
				Seq: seqBase, Lamport: st.Lamport, Time: time.Now().UTC(),
				Device: s.Device.ID, DeviceName: s.Device.Name, Author: s.Device.Author,
				User: s.Account.Email, UserName: s.Account.Name,
				Kind: journal.KindPut, Path: p,
				Blob: loser.Blob, Size: fi.Size(), Mode: loser.Mode,
				Note: keptOverEmptyNote,
			})
			continue
		}
		// What the loser is merged against is the op that WON — the version
		// replay resolved to — so the merge proves by content alone whether
		// that version already holds the loser's edit. Lineage is never
		// guessed from Base links: in X → A → X → B, B built on the second X
		// does not hold A even though a chain of blobs leads back through it.
		merged, canMerge := mergedBlob{}, false
		other, haveOther := theirs, collided
		pathAll := all
		ensurePathOps := func() error {
			if pathAll != nil {
				return nil
			}
			ops, err := s.Store.OpsForPaths([]string{p})
			if err != nil {
				return err
			}
			pathAll = ops
			return nil
		}
		if !mineWon && exists && cur.Link == "" && cur.Blob != "" {
			if err := ensurePathOps(); err != nil {
				return nil, err
			}
			if winner, ok := latestPut(p, cur.Blob, theirsList, unpushedOps, pathAll); ok {
				other, haveOther = winner, true
			}
		}
		if haveOther && mine.Link == "" && other.Link == "" {
			if err := ensurePathOps(); err != nil {
				return nil, err
			}
			if other.Blob != "" {
				_ = s.ensureBlobStaged(context.Background(), other)
			}
			merged, canMerge = s.tryMerge(p, mine, other, pathAll)
		}
		if canMerge && exists && merged.blob == cur.Blob {
			// Content proof: merging the loser into the winner yields the
			// winner's exact bytes, so it already holds both sides — another
			// device (or the hub) computed the merge first. Fast-forward: no
			// second op for it.
			continue
		}
		if canMerge {
			st.Lamport = tickLamport(st.Lamport)
			seqBase++
			op := journal.Op{
				Seq: seqBase, Lamport: st.Lamport, Time: time.Now().UTC(),
				Device: s.Device.ID, DeviceName: s.Device.Name, Author: s.Device.Author,
				User: s.Account.Email, UserName: s.Account.Name,
				Kind: journal.KindPut, Path: p,
				Blob: merged.blob, Size: merged.size, Mode: mine.Mode,
				Note: mergeNote,
			}
			if exists && cur.Link == "" {
				op.Base = cur.Blob // built on the version that won
			}
			out = append(out, op)
			continue
		}
		st.Lamport = tickLamport(st.Lamport)
		seqBase++
		out = append(out, journal.Op{
			Seq: seqBase, Lamport: st.Lamport, Time: time.Now().UTC(),
			Device: s.Device.ID, DeviceName: s.Device.Name, Author: s.Device.Author,
			User: s.Account.Email, UserName: s.Account.Name,
			Kind: journal.KindPut, Path: copyPath,
			Blob: loser.Blob, Link: loser.Link, Size: loser.Size, Mode: loser.Mode,
			Note: "conflict copy of " + p,
		})
	}
	return out, nil
}

// localEntryInfo inspects the entry itself, never a symlink's target. Parent
// containment is shared by reads, replacement checks and local preservation.
func localEntryInfo(root, abs string) (os.FileInfo, error) {
	if !store.UnderRoot(root, filepath.Dir(abs)) {
		return nil, fmt.Errorf("resolves outside the mount root")
	}
	return os.Lstat(abs)
}

// readOnlyDrifted compares the entry with the last materialized fingerprint.
// Denied paths have no project version to restore.
func (s *Session) readOnlyDrifted(rel, abs string, c store.CachedFile) bool {
	if !s.readOnlyPath(rel) || s.deniedPath(rel) {
		return false
	}
	fi, err := localEntryInfo(s.Folder, abs)
	return err != nil || !cachedPathMatches(abs, fi, c)
}

const maxLocalCopyTries = 64

// preserveLocalEntry keeps a displaced read-only entry beside its original,
// under the same prefix and without a journal op. Link targets are copied as
// strings, never opened. Directories and special entries are left untouched.
// Regular copies retain the opened source's permissions; reused copies can
// only lose permissions, never gain them.
// Identical copies are reused. When all bounded slots hold different edits,
// preservation fails so materialization leaves both old copies and new work alone.
func (s *Session) preserveLocalEntry(abs, rel string, fi os.FileInfo) error {
	if !store.UnderRoot(s.Folder, filepath.Dir(abs)) {
		return fmt.Errorf("resolves outside the mount root")
	}
	var link string
	var data []byte
	var mode os.FileMode
	var err error
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		link, err = os.Readlink(abs)
	case fi.Mode().IsRegular():
		f, openFi, openErr := store.OpenRegularUnderRoot(s.Folder, abs)
		if openErr != nil {
			return openErr
		}
		data, err = io.ReadAll(f)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		mode = openFi.Mode().Perm()
		if mode == 0 {
			mode = 0o600
		}
	default:
		return fmt.Errorf("cannot preserve non-file entry %s", rel)
	}
	if err != nil {
		return err
	}
	dir, base := filepath.Split(abs)
	ext := filepath.Ext(base)
	baseCopy := filepath.Join(dir, strings.TrimSuffix(base, ext)+" (local, not synced)"+ext)
	copyAbs := ""
	for n := 1; n <= maxLocalCopyTries; n++ {
		candidate := baseCopy
		if n > 1 {
			candidate = filepath.Join(dir, strings.TrimSuffix(base, ext)+fmt.Sprintf(" (local, not synced %d)", n)+ext)
		}
		existing, err := localEntryInfo(s.Folder, candidate)
		if os.IsNotExist(err) {
			copyAbs = candidate
			break
		}
		if err != nil {
			return err
		}
		if link != "" && existing.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(candidate); err == nil && target == link {
				return nil
			}
		} else if link == "" && existing.Mode().IsRegular() {
			f, existingFi, err := store.OpenRegularUnderRoot(s.Folder, candidate)
			if err != nil {
				continue
			}
			prior, readErr := io.ReadAll(f)
			if readErr != nil || !bytes.Equal(prior, data) {
				f.Close()
				continue
			}
			existingMode := existingFi.Mode().Perm()
			if existingMode&^mode != 0 {
				if err := f.Chmod(existingMode & mode); err != nil {
					f.Close()
					return err
				}
			}
			return f.Close()
		}
	}
	if copyAbs == "" {
		return fmt.Errorf("local copy limit (%d) reached for %s", maxLocalCopyTries, rel)
	}
	if link != "" {
		return s.writeSymlink(copyAbs, link)
	}
	return store.WriteFileAtomic(copyAbs, data, mode)
}

// conflictName builds the copy's name. Both variable parts are bounded: the
// loser's DeviceName is an unvalidated string off a peer's journal, and the
// result has to be a name the filesystem accepts (NAME_MAX is 255 everywhere
// beardrive runs). An unwritable name is worse than an ugly one — the op is
// already in this device's own journal by the time the write is attempted, so
// it would replay and fail on every cycle from then on, triggered by one
// ordinary concurrent edit.
func conflictName(p, deviceName string, t time.Time) string {
	return journal.ConflictName(p, deviceName, t)
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// materialize applies the merged state to the working folder, never
// clobbering files that changed since the scan earlier in this cycle.
// Filtered paths are not written: other devices' files that match the local
// ignore/include rules simply don't appear here.
// A path that cannot be written is skipped, not fatal. Op.Path is a peer's
// string and the working folder is a real filesystem: a NUL byte, a 400-byte
// segment, a put for "docs/child.md" after a put for "docs", or a directory in
// the way are all ordinary refusals from the kernel. Failing the cycle on one
// of them wedged the device permanently — the op stays in the pulled journal,
// so every later cycle replayed it and died at the same line, and Cycle
// returns before finish() so the state cache was never saved either.
func (s *Session) materialize(target map[string]journal.FileState, cache map[string]store.CachedFile, filter *Filter) (int, error) {
	ov := newCacheOverlay(cache)
	n, err := s.materializeOverlay(context.Background(), target, ov, filter)
	ov.applyToMap(cache)
	return n, err
}

func (s *Session) materializeOverlay(ctx context.Context, target map[string]journal.FileState, ov *cacheOverlay, filter *Filter) (int, error) {
	changed, skipped := 0, 0
	var firstErr error
	skip := func(err error) {
		skipped++
		if firstErr == nil {
			firstErr = err
		}
	}
	defer func() {
		if skipped > 0 {
			log.Printf("beardrive: %d path(s) could not be written this cycle (first: %v)", skipped, firstErr)
		}
	}()
	src := &worktreeSources{}
	for rel, want := range target {
		// neverSync as well as the ignore filter: the builtin exclusions are
		// what keep .bdrive/ and .git/ off this device's disk, and an op
		// naming one arrives from a peer's journal — where the scan-side
		// check never ran. Writing it would let one device repoint another's
		// mount (or drop a git hook that runs on the next commit).
		if neverSync(rel) || s.deniedPath(rel) {
			continue
		}
		if want.Link == "" {
			if c, ok := ov.get(rel); ok && c.Link == "" && c.Blob == want.Blob &&
				c.Mode == safeMode(want.Mode) && !s.readOnlyPath(rel) {
				continue
			}
		}
		if filter.Skip(rel) {
			continue
		}
		// Not written even when a read already cached its content: a lazy
		// file is read through bdrive cat / bdrive mcp, never put on disk.
		if s.lazyUnmaterializedOverlay(rel, want, ov) {
			continue
		}
		wrote, err := s.materializeFileOverlay(ctx, rel, want, ov, src)
		if err != nil {
			skip(err)
			continue
		}
		if wrote {
			changed++
		}
	}
	// Paths deferred above: absent locally and missing their content. Their
	// content is looked up in the worktrees in one batch, then they are
	// written like any other path.
	for _, rel := range s.stageDeferred(src, target) {
		wrote, err := s.materializeFileOverlay(ctx, rel, target[rel], ov, src)
		if err != nil {
			skip(err)
			continue
		}
		if wrote {
			changed++
		}
	}

	var toDelete []string
	ov.forEach(func(rel string, c store.CachedFile) {
		if _, ok := target[rel]; ok {
			return
		}
		// The write loop above got unsafeRel, neverSync and UnderRoot in round
		// 4; this loop got none of them, and it ends in os.Remove.
		if unsafeRel(rel) || neverSync(rel) {
			toDelete = append(toDelete, rel)
			return
		}
		if filter.Skip(rel) {
			// The path left sync scope rather than being deleted — someone
			// ignored it, or `--prune` removed it from the hub. Stop tracking
			// it; the file itself is ours to keep. Without this guard a prune
			// (or any delete op for a now-filtered path) unlinks every peer's
			// local copy, which is the data loss the feature exists to avoid.
			toDelete = append(toDelete, rel)
			return
		}
		abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
		if !store.UnderRoot(s.Folder, filepath.Dir(abs)) {
			toDelete = append(toDelete, rel)
			return
		}
		if fi, err := os.Lstat(abs); err == nil {
			if !cachedPathMatches(abs, fi, c) {
				if !s.readOnlyPath(rel) || s.deniedPath(rel) || fi.IsDir() {
					return // keep local work in place; only read-only drift is reverted
				}
				if err := s.preserveLocalEntry(abs, rel, fi); err != nil {
					skip(err)
					return
				}
				s.reverted = append(s.reverted, rel)
			}
			if err := os.Remove(abs); err != nil {
				skip(err)
				return
			}
			pruneEmptyDirs(s.Folder, filepath.Dir(abs))
			// Tell the next agent turn what vanished under it. Best-effort:
			// a spool failure must never fail a cycle. Only the branch that
			// actually unlinked a file logs — the paths below it were already
			// gone locally, so nothing changed under the agent.
			s.logInbound(rel, true)
		}
		toDelete = append(toDelete, rel)
		changed++
	})
	for _, rel := range toDelete {
		ov.del(rel)
		s.cacheDirty = true
	}
	return changed, nil
}

// materializeFile writes one path of the merged state into the working
// folder, reporting whether it wrote. It never clobbers a file that changed
// since the scan earlier in this cycle. Split out of materialize so the cycle
// can land .bdriveignore on its own, before the rules are needed.
func (s *Session) materializeFile(rel string, want journal.FileState, cache map[string]store.CachedFile) (bool, error) {
	ov := newCacheOverlay(cache)
	wrote, err := s.materializeFileOverlay(context.Background(), rel, want, ov, nil)
	ov.applyToMap(cache)
	return wrote, err
}

// worktreeSources is one materialize pass's view of content held in the
// active mounts' worktrees rather than in the blob store. A nil
// *worktreeSources looks every path up on the spot.
type worktreeSources struct {
	roots    map[string]string
	loaded   bool
	staging  bool            // false while the write loop runs: defer instead of looking up
	deferred []string        // paths waiting for the batch lookup
	absent   map[string]bool // SHAs no worktree yielded this pass
}

func (w *worktreeSources) mountRoots(s *Session) map[string]string {
	if w == nil {
		return s.activeMountRoots()
	}
	if !w.loaded {
		w.roots, w.loaded = s.activeMountRoots(), true
	}
	return w.roots
}

// stageDeferred copies into the blob store the content of every deferred
// path that some worktree still holds, and returns the paths that now have
// their content. Candidates come from one batched query; each SHA is looked
// up at most once per pass, so a stale or unreadable source is neither
// rehashed nor requeried for the next path that wants the same content.
// Paths left out stay unwritten and are retried next cycle, as before.
func (s *Session) stageDeferred(src *worktreeSources, target map[string]journal.FileState) []string {
	src.staging = true
	if len(src.deferred) == 0 {
		return nil
	}
	// One path needs no batch: its own lookup is the cheaper query.
	var candidates map[string]bool
	if len(src.deferred) > 1 {
		shas := make([]string, 0, len(src.deferred))
		for _, rel := range src.deferred {
			shas = append(shas, target[rel].Blob)
		}
		sort.Strings(shas)
		// A failed batch only loses the shortcut; every path is still tried.
		if got, err := s.Store.MatchingMaterializedBlobs(slices.Compact(shas)); err == nil {
			candidates = got
		}
	}
	ready := src.deferred[:0]
	for _, rel := range src.deferred {
		sha := target[rel].Blob
		if !s.Store.HasBlob(sha) {
			if candidates != nil && !candidates[sha] {
				continue // no worktree records this content
			}
			if !s.stageFromWorktree(src, sha) {
				continue
			}
		}
		ready = append(ready, rel)
	}
	src.deferred = nil
	return ready
}

// stageFromWorktree copies sha from a verified worktree copy into the blob
// store. With src, a failure is remembered for the rest of the pass.
func (s *Session) stageFromWorktree(src *worktreeSources, sha string) bool {
	if src != nil && src.absent[sha] {
		return false
	}
	if f, err := s.Store.FindMaterializedBlob(src.mountRoots(s), sha); err == nil {
		_, _, _ = s.Store.PutBlobReader(f)
		_ = f.Close()
	}
	if s.Store.HasBlob(sha) {
		return true
	}
	if src != nil {
		if src.absent == nil {
			src.absent = map[string]bool{}
		}
		src.absent[sha] = true
	}
	return false
}

func (s *Session) materializeFileOverlay(ctx context.Context, rel string, want journal.FileState, ov *cacheOverlay, src *worktreeSources) (bool, error) {
	if s.deniedPath(rel) {
		return false, nil // retained own-journal ops do not authorize materialization
	}
	// A peer may publish any path/value pair, but shared sync policy must
	// never become a symlink. This gate covers every materialization phase.
	if rel == IgnoreFile && want.Link != "" {
		return false, nil
	}
	want.Mode = safeMode(want.Mode)
	abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
	c, tracked := ov.get(rel)
	if tracked && sameValue(c.Blob, c.Link, want.Blob, want.Link) &&
		(want.Link != "" || c.Mode == want.Mode) && !s.readOnlyDrifted(rel, abs, c) {
		return false, nil
	}
	// One replacement gate for BOTH entry types: inspect without following,
	// protect writable edits, and preserve displaced read-only local state.
	fi, err := localEntryInfo(s.Folder, abs)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	readOnly := s.readOnlyPath(rel)
	if tracked && !readOnly && (err != nil || !cachedPathMatches(abs, fi, c)) {
		return false, nil // missing or dirty; the next scan owns this change
	}
	if fi != nil {
		if fi.IsDir() {
			return false, nil // never recursively remove a user's directory
		}
		if want.Link != "" && fi.Mode()&os.ModeSymlink != 0 {
			if target, err := os.Readlink(abs); err == nil && target == want.Link {
				s.cacheDirty = true
				ov.set(rel, store.CachedFile{Link: want.Link, Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano()})
				return false, nil
			}
		}
		if !tracked && !readOnly {
			// Adopt only identical untracked regular files or links. A differing
			// entry is local work, even when its symlink target is readable.
			if want.Link != "" || !fi.Mode().IsRegular() {
				return false, nil
			}
			if sum, err := hashFileUnderRoot(s.Folder, abs); err != nil || sum != want.Blob {
				return false, nil
			}
		}
	}
	if want.Link == "" && !s.Store.HasBlob(want.Blob) {
		// Nothing on disk and nothing to preserve: wait for the pass's batched
		// lookup. A read-only path is resolved now, since it may fetch.
		if src != nil && !src.staging && fi == nil && !readOnly {
			src.deferred = append(src.deferred, rel)
			return false, nil
		}
		s.stageFromWorktree(src, want.Blob)
		if readOnly && !s.Store.HasBlob(want.Blob) && s.Backend != nil {
			_, _, _ = s.fetchOneBlobOverlay(ctx, journal.Op{
				Kind: journal.KindPut, Path: rel, Blob: want.Blob, Size: want.Size, Mode: want.Mode,
			}, ov)
		}
		if !s.Store.HasBlob(want.Blob) {
			return false, nil // content not fetched yet; do not preserve or replace
		}
	}
	preserve := fi != nil && readOnly && (!tracked || !cachedPathMatches(abs, fi, c))
	if preserve && want.Link == "" && fi.Mode().IsRegular() {
		// A missing or stale fingerprint does not prove that local bytes
		// differ. Adopt identical content just as we adopt an identical link;
		// a mode-only correction needs no local copy or revert report.
		if sum, err := hashFileUnderRoot(s.Folder, abs); err == nil && sum == want.Blob {
			preserve = false
			if uint32(fi.Mode().Perm()) == want.Mode {
				dev, ino, _ := store.FileIdentity(fi)
				ov.set(rel, store.CachedFile{
					Blob: want.Blob, Mode: want.Mode, Size: fi.Size(),
					MTimeNS: fi.ModTime().UnixNano(), Dev: dev, Ino: ino,
				})
				s.cacheDirty = true
				s.addReclaimCandidate(want.Blob)
				return false, nil
			}
		}
	}
	if preserve {
		if err := s.preserveLocalEntry(abs, rel, fi); err != nil {
			return false, err
		}
		s.reverted = append(s.reverted, rel)
	}
	if want.Link != "" {
		return s.materializeSymlinkOverlay(rel, want, ov)
	}
	// Cache the snapshot we wrote, not a later local writer's fingerprint.
	// Otherwise that writer's bytes could be mistaken for want.Blob forever.
	tmpFi, err := s.writeFileStat(abs, want)
	if err != nil {
		return false, fmt.Errorf("write %s: %w", rel, err)
	}
	postFi, err := os.Lstat(abs)
	if err != nil {
		return true, nil // a local removal belongs to the next scan
	}
	tmpDev, tmpIno, tmpOK := store.FileIdentity(tmpFi)
	postDev, postIno, postOK := store.FileIdentity(postFi)
	if !postFi.Mode().IsRegular() || postFi.Size() != tmpFi.Size() ||
		postFi.ModTime().UnixNano() != tmpFi.ModTime().UnixNano() ||
		(tmpOK && postOK && (tmpDev != postDev || tmpIno != postIno)) {
		return true, nil
	}
	s.cacheDirty = true
	ov.set(rel, store.CachedFile{
		Blob: want.Blob, Size: tmpFi.Size(), Mode: want.Mode,
		MTimeNS: tmpFi.ModTime().UnixNano(), Dev: tmpDev, Ino: tmpIno,
	})
	s.addReclaimCandidate(want.Blob)
	// Spool it for the next agent turn ("changed since your last turn"). Only
	// peer content reaches here — a local edit is journaled by the scan and
	// lands in the cache, so the compare above short-circuits before any
	// write. Best-effort: a spool failure must never fail a cycle.
	//
	// Known trade: the first cycle on a fresh mount materializes the whole
	// project, so that one turn's list is "everything" — bounded by the
	// hook's render cap, and cheaper than special-casing an empty cache.
	s.logInbound(rel, false)
	return true, nil
}

// pruneOps journals a delete for every path the hub still holds that the
// shared rules now exclude, and drops it from target so this cycle does not
// write it back. Peers keep their copies: the delete arrives alongside the
// rules that explain it, and materialize's filter guard turns it into
// "stop tracking" rather than "unlink".
//
// It reconciles against the replayed remote state, not the local cache. A
// path filtered out in some earlier cycle was dropped from the cache back
// then and is invisible locally today — which is exactly the leak --prune
// exists to clean up.
//
// The rules are deliberately ignore-only. .bdriveignore syncs, so every
// device agrees on it; the include list lives in this device's own
// .bdrive/config.json and does not sync. Never reuse the cycle's main filter
// here: a device with a legacy include-list scope would delete files a
// whole-folder teammate legitimately syncs.
func (s *Session) pruneOps(target map[string]journal.FileState, st *store.SyncState, seqBase int64) ([]journal.Op, error) {
	shared, err := loadFilter(s.Folder, nil) // nil include: shared rules only
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", IgnoreFile, err)
	}
	// The `!` refusal has to be made against the rules the prune is about to
	// APPLY. The CLI's pruneSafe reads .bdriveignore before the cycle; the
	// pull then materializes whatever version a peer pushed, and this reads it
	// again — two reads of two different files, so a teammate running `bdrive
	// scope`/`--only` (which writes exactly these rules) turned a cleared
	// prune into a hub-wide delete of everything outside their scope. No
	// malice required. The CLI check stays, as a nicer early error.
	if shared.Negated() {
		return nil, nil
	}
	var paths []string
	for rel := range target {
		if shared.Skip(rel) || neverSync(rel) {
			paths = append(paths, rel)
		}
	}
	sort.Strings(paths) // map order is random; keep the journal reproducible
	ops := make([]journal.Op, 0, len(paths))
	for _, rel := range paths {
		st.Lamport = tickLamport(st.Lamport)
		seqBase++
		ops = append(ops, journal.Op{
			Seq: seqBase, Lamport: st.Lamport, Time: time.Now().UTC(),
			Device: s.Device.ID, DeviceName: s.Device.Name, Author: s.Device.Author,
			User: s.Account.Email, UserName: s.Account.Name,
			Kind: journal.KindDelete, Path: rel,
			Note: "pruned: excluded by " + IgnoreFile,
		})
	}
	return ops, nil
}

// neverSync reports whether a path is one the scan walk never uploads at all
// — the builtin exclusions, which prune treats exactly like ignore rules — or
// one no journal may name at all (see unsafeRel). Every path that reaches the
// working folder routes through here.
//
// One spelling, config.ReservedPath, rather than a per-segment loop of its
// parts: the builtin exclusions grew a whole-PATH rule (an agent's
// project-level hook config, config.AgentHookConfig) that "a reserved dir plus
// a reserved base name" cannot express, and a second copy of the rule is a copy
// that will miss the next one.
func neverSync(rel string) bool {
	return unsafeRel(rel) || config.ReservedPath(rel)
}

// unsafeRel reports whether an op's Path escapes the mount root. scan only
// ever produces clean relative paths, but Op.Path is arbitrary JSON off a
// peer's journal and materialize resolves it with filepath.Join(s.Folder, …),
// which walks above the root without complaint — one pushed line would reach
// ~/.ssh/authorized_keys on every teammate's machine.
//
// The rule itself is journal.SafePath, shared with the hub's two ingest doors:
// this spelling used to be its own copy and was the one MISSING the
// control-character clause, so the /store/* journal door accepted paths
// /upload/commit answers 400 to.
func unsafeRel(rel string) bool { return !journal.SafePath(rel) }

// safeMode is the only mode materialize will apply. scan records
// info.Mode().Perm(), but Op.Mode is a raw uint32 off the wire and
// fs.ModeSetuid/ModeSetgid live in that same word — os.Chmod would turn a
// peer's op into a setuid binary in every teammate's folder. Group/other write
// goes too: a synced file is never a drop box for other users on the machine.
func safeMode(m uint32) uint32 { return m & 0o777 &^ 0o022 }

// cachedPathMatches reports whether the current filesystem entry still has
// the type and fingerprint captured in the materialization cache. Lstat is
// required: a cached dangling link must be compared as a link rather than
// treated as a missing file through Stat.
func cachedPathMatches(abs string, fi os.FileInfo, c store.CachedFile) bool {
	if c.Link != "" {
		if fi.Mode()&os.ModeSymlink == 0 {
			return false
		}
		cur, err := os.Readlink(abs)
		return err == nil && cur == c.Link &&
			fi.Size() == c.Size &&
			fi.ModTime().UnixNano() == c.MTimeNS
	}
	if c.Dev != 0 && c.Ino != 0 {
		if dev, ino, ok := store.FileIdentity(fi); ok && (dev != c.Dev || ino != c.Ino) {
			return false
		}
	}
	return fi.Mode().IsRegular() &&
		fi.Size() == c.Size &&
		fi.ModTime().UnixNano() == c.MTimeNS
}

// materializeSymlink recreates a peer's symbolic link. It writes only the link
// entry: the target string is reproduced verbatim and never resolved, so a link
// pointing outside the mount lands as a dangling or escaping link that this
// device's own filesystem may resolve, but that the sync engine never opens.
func (s *Session) materializeSymlinkOverlay(rel string, want journal.FileState, ov *cacheOverlay) (bool, error) {
	abs := filepath.Join(s.Folder, filepath.FromSlash(rel))
	// materializeFile already ran the shared replacement/preservation gate.
	if err := s.writeSymlink(abs, want.Link); err != nil {
		return false, fmt.Errorf("symlink %s: %w", rel, err)
	}
	fi, err := os.Lstat(abs)
	if err != nil {
		return false, err
	}
	s.cacheDirty = true
	ov.set(rel, store.CachedFile{Link: want.Link, Size: fi.Size(), MTimeNS: fi.ModTime().UnixNano()})
	s.logInbound(rel, false)
	return true, nil
}

// writeSymlink atomically places a link at abs pointing at target. The root
// check is on the PARENT directory, not abs: os.Symlink writes the link entry
// into the parent, and a symlink is deliberately allowed to POINT outside the
// mount — what must stay inside is where the link itself is created. (UnderRoot
// on abs would also reject replacing an existing dangling link, which is us.)
func (s *Session) writeSymlink(abs, target string) error {
	dir := filepath.Dir(abs)
	if !store.UnderRoot(s.Folder, dir) {
		return fmt.Errorf("resolves outside the mount root")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".bdrive-tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	tmp.Close()
	if err := os.Remove(tmpName); err != nil {
		return err
	}
	if err := os.Symlink(target, tmpName); err != nil {
		return err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}

func (s *Session) writeFile(abs string, want journal.FileState) error {
	_, err := s.writeFileStat(abs, want)
	return err
}

func (s *Session) writeFileStat(abs string, want journal.FileState) (os.FileInfo, error) {
	// unsafeRel judged the path's SPELLING; this is the same boundary on disk.
	// MkdirAll, CreateTemp and Rename all follow symlinks, so a directory
	// inside the mount that is a symlink makes "docs/x.md" a perfectly clean
	// relative path landing outside the mount — and walkFolder refuses to
	// descend into one, so such a directory is a one-way door: it takes peer
	// writes and never reports them. Checked before MkdirAll, so a refused op
	// does not even build the parent chain on the far side.
	//
	// The final entry itself may be a dangling symlink from a tracked prior
	// state. Checking its parent permits replacing that entry atomically while
	// still rejecting symlinked ancestor directories.
	if !store.UnderRoot(s.Folder, filepath.Dir(abs)) {
		return nil, fmt.Errorf("resolves outside the mount root")
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return nil, err
	}
	mode := os.FileMode(want.Mode)
	if mode == 0 {
		mode = 0o644
	}
	tmpPath, fi, err := s.Store.MaterializeBlobToTemp(want.Blob, filepath.Dir(abs), mode)
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmpPath)
	if err := os.Rename(tmpPath, abs); err != nil {
		return nil, err
	}
	return fi, nil
}

// push uploads blobs referenced by unpushed ops, then the journal itself.
// Blob-before-journal ordering means peers never see an op whose content is
// missing.
func (s *Session) push(ctx context.Context, myOps []journal.Op, st *store.SyncState) error {
	if st.PushedOps < 0 {
		st.PushedOps = 0
	}
	if st.PushedOps > int64(len(myOps)) {
		st.PushedOps = int64(len(myOps))
	}
	unpushedOps := myOps[st.PushedOps:]
	if len(unpushedOps) == 0 {
		return nil
	}
	return s.pushOps(ctx, unpushedOps, st)
}

func (s *Session) pushOps(ctx context.Context, unpushedOps []journal.Op, st *store.SyncState) error {
	if len(unpushedOps) == 0 {
		return nil
	}
	seen := map[string]bool{}
	type blobJob struct {
		blob string
		size int64
	}
	var jobs []blobJob
	var totalBytes int64
	for _, op := range unpushedOps {
		if op.Kind != journal.KindPut || op.Blob == "" || seen[op.Blob] {
			continue
		}
		seen[op.Blob] = true
		jobs = append(jobs, blobJob{op.Blob, op.Size})
		totalBytes += op.Size
	}

	var done, bytesDone int64
	report := func() {
		if s.OnProgress != nil {
			s.OnProgress(Progress{
				Done: int(atomic.LoadInt64(&done)), Total: len(jobs),
				Bytes: atomic.LoadInt64(&bytesDone), ToBytes: totalBytes,
			})
		}
	}
	report() // announce the total up front (0 / N)

	// Upload blobs in parallel — the initial import is bound on serial
	// round-trips, not bandwidth, so concurrency is the win.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(pushConcurrency)
	for _, j := range jobs {
		g.Go(func() error {
			// Large files move as chunks + a manifest (chunks.go); the whole
			// blob is never uploaded for them. Everything else is unchanged.
			if j.size > chunkThreshold {
				n, err := s.pushChunked(gctx, j.blob)
				if err != nil {
					return err
				}
				atomic.AddInt64(&done, 1)
				atomic.AddInt64(&bytesDone, n)
				report()
				return nil
			}
			key := "blobs/" + j.blob
			if v, ok := s.Backend.(interface{ IsVerified(string) bool }); ok && v.IsVerified(key) {
				atomic.AddInt64(&done, 1)
				atomic.AddInt64(&bytesDone, j.size)
				report()
				return nil
			}
			f, err := s.Store.OpenVersionContent(s.activeMountRoots(), j.blob)
			if err != nil {
				return err
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			err = s.Backend.Put(gctx, "blobs/"+j.blob, f, fi.Size())
			f.Close()
			if err != nil {
				return err
			}
			atomic.AddInt64(&done, 1)
			atomic.AddInt64(&bytesDone, fi.Size())
			report()
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}

	recordReclaim := func(ops []journal.Op) {
		for _, op := range ops {
			if op.Blob != "" {
				s.addReclaimCandidate(op.Blob)
			}
			if op.Base != "" {
				s.addReclaimCandidate(op.Base)
			}
		}
	}

	if osync, ok := s.Backend.(remote.OpSyncer); ok {
		pending := unpushedOps
		unsupported := false
		for len(pending) > 0 {
			n := min(1000, len(pending))
			batch := pending[:n]
			if _, err := osync.PushOps(ctx, s.Device.ID, batch); err != nil {
				if errors.Is(err, remote.ErrOpSyncUnsupported) {
					unsupported = true
					break
				}
				return err
			}
			st.PushedOps += int64(n)
			if lastSeq := batch[len(batch)-1].Seq; lastSeq > st.PushedSeq {
				st.PushedSeq = lastSeq
			}
			recordReclaim(batch)
			pending = pending[n:]
		}
		if !unsupported {
			s.opSyncActive = true
			return nil
		}
	}

	allBytes, _, berr := s.Store.DeviceJournalBytes(s.Device.ID)
	if berr != nil {
		return berr
	}
	if len(allBytes) == 0 && len(unpushedOps) > 0 {
		if m, merr := journal.Marshal(unpushedOps); merr == nil {
			allBytes = m
		}
	}

	if st.PushedSeq > 0 || st.PushedOps > 0 {
		if ap, ok := s.Backend.(remote.JournalAppender); ok {
			tailData, merr := journal.Marshal(unpushedOps)
			if merr != nil {
				return merr
			}
			prefixLen := len(allBytes) - len(tailData)
			if prefixLen > 0 && len(tailData) > 0 && bytes.HasSuffix(allBytes, tailData) {
				sum := sha256.Sum256(allBytes[:prefixLen])
				prevSHA := hex.EncodeToString(sum[:])
				err := ap.AppendJournal(ctx, remote.JournalAppendRequest{
					Device: s.Device.ID, PrevSize: int64(prefixLen), PrevSHA256: prevSHA, Data: tailData,
				})
				if err == nil {
					st.PushedOps += int64(len(unpushedOps))
					if lastSeq := unpushedOps[len(unpushedOps)-1].Seq; lastSeq > st.PushedSeq {
						st.PushedSeq = lastSeq
					}
					recordReclaim(unpushedOps)
					return nil
				}
				if !errors.Is(err, remote.ErrJournalAppendUnsupported) &&
					!errors.Is(err, remote.ErrJournalPrefixMismatch) {
					return err
				}
			}
		}
	}

	if err := s.Backend.Put(ctx, "journal/"+s.Device.ID+".jsonl", bytes.NewReader(allBytes), int64(len(allBytes))); err != nil {
		return err
	}
	st.PushedOps += int64(len(unpushedOps))
	if lastSeq := unpushedOps[len(unpushedOps)-1].Seq; lastSeq > st.PushedSeq {
		st.PushedSeq = lastSeq
	}
	recordReclaim(unpushedOps)
	return nil
}

func hashFileUnderRoot(root, path string) (string, error) {
	f, _, err := store.OpenRegularUnderRoot(root, path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func pruneEmptyDirs(root, dir string) {
	root = filepath.Clean(root)
	for {
		dir = filepath.Clean(dir)
		if dir == root || !strings.HasPrefix(dir, root+string(filepath.Separator)) {
			return
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(dir); err != nil {
			return
		}
		dir = filepath.Dir(dir)
	}
}

// DisplayTime is the timestamp to show a human for an op: when the file was
// written if we know it, otherwise when the op was committed. Ops written
// before Op.Mtime existed, and deletes (no file left to stat), fall back.
func DisplayTime(op journal.Op) time.Time {
	// Clamped to the moment the op was journaled. Mtime comes off the
	// filesystem, so a peer chooses it: an op stamped in the year 9999 sits
	// above every real entry in `bdrive log` forever, and a handful of them
	// pushes the genuine history off a screen that prints 50 rows. Lagging
	// Time is legitimate (an old file, journaled today); leading it is not a
	// write time, it is a sort key someone picked.
	//
	// Op.Time is no more verified than Op.Mtime — same JSON line, same peer —
	// so bounding one by the other only moves the value a field to the left.
	// The one clock a peer does not own is this machine's: a stamp later than
	// now is not a write time at all, and an op we cannot date does not get to
	// outrank the changes we can. It sorts last rather than first, which is
	// the direction that cannot be aimed.
	now := time.Now()
	if !op.Mtime.IsZero() && !op.Mtime.After(op.Time) && !op.Mtime.After(now) {
		return op.Mtime
	}
	if op.Time.After(now) {
		return time.Time{}
	}
	return op.Time
}

// CommitTime is when a change entered the project, which is the question
// `bdrive log` answers. It is not DisplayTime: `mv` preserves mtime, so the put
// half of a rename carries the original file's write time and sorts away from
// the delete half of the same rename — a file that appeared seconds ago lands
// below the fold.
//
// Same clamp as DisplayTime, for the same reason: Op.Time is a peer's JSON, and
// the one clock a peer does not own is this machine's. An op we cannot date
// sorts last rather than first, which is the direction that cannot be aimed.
func CommitTime(op journal.Op) time.Time {
	if op.Time.After(time.Now()) {
		return time.Time{}
	}
	return op.Time
}

// SortForDisplay orders ops newest-first by CommitTime — when the change
// entered the project — so the two halves of a rename sit together and an old
// file added today sorts by when it arrived. DisplayTime breaks ties and is
// load-bearing: everything from one scan shares a commit second, and the files'
// own write times are the only thing that orders it inside that second. Ties
// beyond that fall back to reversed journal.Less to stay deterministic. This is
// deliberately NOT the replay order: LogEntries keeps returning causal order
// because bdrive restore walks it to find a file's previous version.
func SortForDisplay(ops []journal.Op) {
	sort.SliceStable(ops, func(i, j int) bool {
		ti, tj := CommitTime(ops[i]), CommitTime(ops[j])
		if !ti.Equal(tj) {
			return ti.After(tj)
		}
		di, dj := DisplayTime(ops[i]), DisplayTime(ops[j])
		if !di.Equal(dj) {
			return di.After(dj)
		}
		return journal.Less(ops[j], ops[i])
	})
}

// LogEntries returns the volume history, newest first.
func LogEntries(st *store.Store, pathFilter string, limit int) ([]journal.Op, error) {
	all, err := st.AllOps()
	if err != nil {
		return nil, err
	}
	journal.Sort(all)
	// reverse
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	if pathFilter != "" {
		filtered := all[:0]
		for _, op := range all {
			if op.Path == pathFilter || strings.HasPrefix(op.Path, pathFilter+"/") || path.Dir(op.Path) == pathFilter {
				filtered = append(filtered, op)
			}
		}
		all = filtered
	}
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}
