package syncer

import (
	"crypto/sha256"
	"encoding/binary"
	"log"
	"os"
	"path/filepath"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
	"github.com/runbear-io/beardrive/internal/store"
)

// Targeted reconciliation.
//
// A full cycle loads the whole mount cache and the whole fold, then walks
// both in materialize and backfill: O(files) for every change, however small.
// A targeted cycle loads only the paths this cycle can have changed (the
// watcher events, their cached subtrees, the ops it journals or pulls, and
// the cache entries it rewrites) and reconciles those.
//
// That is equivalent to a full cycle only while every OTHER path is already
// reconciled: its fold winner equals its cache entry. A full (or targeted)
// cycle that ends with that true stamps the store via MarkReconciled under
// the policy that decided it, and the store keys the stamp on the fold and
// cache generations. Any write the next cycle did not make itself (another
// process, a snapshot, an eviction, a rebase) moves a generation and
// BeginReconcile refuses. Within a cycle, anything a targeted cycle cannot
// bound (a pulled .bdriveignore, withdrawn ops, a scope change, conflict
// copies) expands to the full cache before the next fold.
const (
	// reconcileMaxEvents bounds the watcher events a targeted cycle takes;
	// past it, point lookups cost more than the full load they replace.
	reconcileMaxEvents = 500
	// reconcileMaxPulled bounds the pulled ops a targeted cycle takes.
	reconcileMaxPulled = 500
)

// reconcilePolicy names everything outside the fold and cache generations
// that decides what a full cycle would write: the folder, the sync filter
// inputs, folder permissions and the lazy setting. Fields are length-prefixed
// before hashing so no two distinct policies share an encoding.
func (s *Session) reconcilePolicy(proj config.Project, st store.SyncState) string {
	h := sha256.New()
	field := func(v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		h.Write(n[:])
		h.Write([]byte(v))
	}
	list := func(vs []string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(vs)))
		h.Write(n[:])
		for _, v := range vs {
			field(v)
		}
	}
	field(s.Folder)
	field(s.Device.ID)
	list(proj.Include)
	field(st.IgnoreAccepted)
	field(st.IgnorePulled)
	field(st.ScopeTag)
	list(st.ReadOnly)
	list(st.Denied)
	return string(h.Sum(nil))
}

// reconcileEligible reports whether this cycle's configuration admits a
// targeted cycle at all. Everything it rejects is either rare (joining,
// pruning, a legacy backend) or changes what materialize writes for paths
// nobody touched (lazy mode, folder permissions, unaccepted ignore rules).
func (s *Session) reconcileEligible(proj config.Project, st store.SyncState, joining, hadCache bool, unpushed int64) bool {
	if joining || !hadCache || s.Prune || proj.Lazy.Enabled || unpushed > reconcileMaxPulled {
		return false
	}
	if !s.reconcileScopeClean(st) {
		return false
	}
	if s.Backend != nil {
		if _, ok := s.Backend.(remote.OpSyncer); !ok {
			return false
		}
	}
	raw, err := readRegularIgnoreFile(s.Folder)
	if err != nil && !os.IsNotExist(err) {
		return false
	}
	return string(raw) == st.IgnoreAccepted
}

// reconcileScopeClean reports whether the folder-permission state seen so far
// this cycle admits a targeted cycle: a synced op stream, a scope the hub
// answered (or never asked), no read-only or denied folders.
func (s *Session) reconcileScopeClean(st store.SyncState) bool {
	return st.AfterSeq > 0 && !s.scopeUnknown &&
		len(st.ReadOnly)+len(st.Denied)+len(s.readOnly)+len(s.denied) == 0
}

// reconcileHint reports whether hint names a bounded set of file paths.
func reconcileHint(hint *ScanHint) bool {
	if hint == nil || hint.Full || scanHintTouchesIgnore(hint) || len(hint.Events) > reconcileMaxEvents {
		return false
	}
	for _, ev := range hint.Events {
		if ev.Directory || !journal.SafePath(ev.Path) || filepath.ToSlash(filepath.Clean(ev.Path)) != ev.Path {
			return false
		}
	}
	return true
}

// openOverlay consumes the store's reconcile stamp and builds the cycle's
// cache overlay: targeted when the stamp held and allowPartial, full
// otherwise. BeginReconcile runs on every cycle so a stamp never outlives the
// cycle after it.
func (s *Session) openOverlay(policy string, allowPartial bool, hint *ScanHint) (*cacheOverlay, error) {
	if !s.Store.BeginReconcile(s.mountID(), policy, allowPartial) {
		s.partial = nil
		roCache, err := s.Store.LoadCacheReadOnly(s.mountID())
		if err != nil {
			return nil, err
		}
		return newCacheOverlay(roCache), nil
	}
	ov := newCacheOverlay(map[string]store.CachedFile{})
	s.partial = map[string]bool{}
	if err := s.loadPartial(ov, IgnoreFile, false); err != nil {
		return nil, err
	}
	for _, ev := range hint.Events {
		if err := s.loadPartial(ov, ev.Path, true); err != nil {
			return nil, err
		}
	}
	return ov, nil
}

// loadPartial adds rel (and, with subtree, every cached path below it) to a
// targeted cycle's base cache and path set. A no-op on a full cycle and on a
// path already loaded.
func (s *Session) loadPartial(ov *cacheOverlay, rel string, subtree bool) error {
	if s.partial == nil || s.partial[rel] {
		return nil
	}
	s.partial[rel] = true
	cf, ok, err := s.Store.CacheAt(s.mountID(), rel)
	if err != nil {
		return err
	}
	if ok {
		ov.base[rel] = cf
	}
	if !subtree {
		return nil
	}
	sub, err := s.Store.Subtree(s.mountID(), rel)
	if err != nil {
		return err
	}
	for p, cf := range sub {
		if !s.partial[p] {
			s.partial[p] = true
			ov.base[p] = cf
		}
	}
	return nil
}

// expandOverlay turns a targeted cycle into a full one: the overlay's base
// becomes the whole cache. Pending puts and deletes stay as they are; every
// delete was recorded against a loaded base entry, which the full cache
// holds too.
func (s *Session) expandOverlay(ov *cacheOverlay) error {
	if s.partial == nil {
		return nil
	}
	all, err := s.Store.LoadCacheReadOnly(s.mountID())
	if err != nil {
		return err
	}
	ov.base = all
	s.partial = nil
	return nil
}

// admitPulled decides after the pull whether this cycle can stay targeted,
// and if so loads every pulled path. Anything the pull could have changed
// beyond the paths it returned expands.
func (s *Session) admitPulled(ov *cacheOverlay, st, loaded store.SyncState, pulled, gone []journal.Op, blocked, offline bool) error {
	if s.partial == nil {
		return nil
	}
	if blocked || offline || len(gone) > 0 || len(pulled) > reconcileMaxPulled ||
		st.ScopeTag != loaded.ScopeTag || !s.reconcileScopeClean(st) ||
		(s.Backend != nil && !s.opSyncActive) {
		return s.expandOverlay(ov)
	}
	for _, op := range pulled {
		if op.Path == IgnoreFile {
			return s.expandOverlay(ov)
		}
	}
	// A pulled path materialize would refuse (unsafe, never synced) is never
	// written on any cycle, so it needs no lookup. A path below a pulled one
	// keeps its own winner and cache entry, so no subtree either.
	for _, op := range pulled {
		if unsafeRel(op.Path) || neverSync(op.Path) {
			continue
		}
		if err := s.loadPartial(ov, op.Path, false); err != nil {
			return err
		}
	}
	return nil
}

// A watcher-only cycle may leave an edit for the next remote pass. Include
// its path even if no new event arrived. Conflict detection also consults
// previously saved conflict copies; load those only when a collision occurs.
func (s *Session) includePending(ov *cacheOverlay, pending []journal.Op) error {
	if s.partial == nil {
		return nil
	}
	if len(pending) > reconcileMaxPulled {
		return s.expandOverlay(ov)
	}
	for _, op := range pending {
		if err := s.loadPartial(ov, op.Path, false); err != nil {
			return err
		}
	}
	return nil
}

// cycleFold returns the merged state the cycle reconciles against: the full
// fold, or on a targeted cycle the winners of exactly its path set, which
// includes every cache entry the cycle has rewritten so far.
func (s *Session) cycleFold(ov *cacheOverlay) (store.FoldResult, error) {
	if s.partial == nil {
		return s.Store.ReplayFoldReadOnly()
	}
	for rel := range ov.puts {
		s.partial[rel] = true
	}
	for rel := range ov.deletes {
		s.partial[rel] = true
	}
	return s.Store.ReplayPaths(s.partial)
}

// reconciled reports whether every path in target matches the cache overlay
// and the overlay tracks nothing target lacks: what materialize leaves when
// it wrote everything it wanted. Paths materialize never writes on any cycle
// are exempt.
func reconciled(target map[string]journal.FileState, ov *cacheOverlay, filter *Filter) bool {
	for rel, w := range target {
		c, ok := ov.get(rel)
		if ok && sameValue(c.Blob, c.Link, w.Blob, w.Link) && (w.Link != "" || c.Mode == safeMode(w.Mode)) {
			continue
		}
		if !neverSync(rel) && !unsafeRel(rel) && (rel == IgnoreFile || !filter.excludedByRules(rel)) {
			return false
		}
	}
	match := true
	ov.forEach(func(rel string, _ store.CachedFile) {
		if _, ok := target[rel]; !ok {
			match = false
		}
	})
	return match
}

// markReconciled stamps the store when this cycle ended reconciled under an
// unchanged policy. Advisory: a failure only costs the next cycle a full
// load.
func (s *Session) markReconciled(policy string) {
	if err := s.Store.MarkReconciled(s.mountID(), policy); err != nil {
		log.Printf("beardrive: could not record reconciled state: %v", err)
	}
}
