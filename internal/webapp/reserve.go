package webapp

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/runbear-io/beardrive/internal/remote"
)

// Storage grants and what they cost.
//
// A presigned upload never passes through the hub, so the hub has exactly two
// moments to account for it: when it hands out the URL, and when it next looks
// at storage. Doing only the first over-charges (20 JSON posts booked 20 GiB
// that never arrived, with no refund path); doing only the second under-checks
// (a caller mints unlimited concurrent grants and blows past the plan's cap
// before any of them commits). So a grant is a RESERVATION:
//
//   - it counts against the cap the moment it is granted — reservedBytes is
//     added to every CheckWrite, so the allowance cannot be oversubscribed;
//   - it is CHARGED only when the bytes are actually in storage, which the hub
//     confirms the next time it talks to that project (reconcileGrants);
//   - it is RELEASED for free when it expires with nothing there, which is
//     what "charged for bytes that arrive" means.
//
// ponytail: reservations live in this process, so a restart forgets the
// outstanding ones — the bytes are still charged the first time anything reads
// or writes the project, because the confirmation is a storage lookup, not a
// memory of the grant. Persisting them buys only the cap check during the
// minutes after a restart.
type grant struct {
	project  string
	org      string
	key      string
	size     int64
	expires  time.Time
	settling bool
}

// reserve records a presigned grant unconditionally. Every request path goes
// through reserveIfFits instead, which is the same thing plus the cap check in
// the same critical section.
func (s *Server) reserve(project, org, key string, size int64, ttl time.Duration) {
	s.ensureGrantSweeper()
	s.resMu.Lock()
	defer s.resMu.Unlock()
	s.dropStaleLocked()
	s.resGen++
	s.grants = append(s.grants, grant{project: project, org: org, key: key, size: size, expires: time.Now().Add(ttl)})
}

func (s *Server) noteQuotaChange() {
	s.resMu.Lock()
	s.resGen++
	s.resMu.Unlock()
}

func (s *Server) reserveIfFits(project, org, key string, size int64, ttl time.Duration) error {
	s.ensureGrantSweeper()
	for {
		s.resMu.Lock()
		s.dropStaleLocked()
		gen := s.resGen
		outstanding := s.outstandingLocked(org)
		s.resMu.Unlock()

		if err := s.quota().CheckWrite(org, size+outstanding); err != nil {
			return err
		}

		s.resMu.Lock()
		s.dropStaleLocked()
		if s.resGen != gen || s.outstandingLocked(org) > outstanding {
			// Usage/grants changed while CheckWrite ran (including full A reserve+commit+claim
			// cycles); re-evaluate against the new state before admitting this reservation.
			s.resMu.Unlock()
			continue
		}
		s.resGen++
		s.grants = append(s.grants, grant{project: project, org: org, key: key, size: size, expires: time.Now().Add(ttl)})
		s.resMu.Unlock()
		return nil
	}
}

// reservedBytes is what this org has outstanding but unconfirmed. An expired
// grant no longer holds capacity (its URL cannot be used) even though the
// ledger still remembers it until storage has been asked.
func (s *Server) reservedBytes(org string) int64 {
	s.resMu.Lock()
	defer s.resMu.Unlock()
	s.dropStaleLocked()
	return s.outstandingLocked(org)
}

func (s *Server) outstandingLocked(org string) int64 {
	now := time.Now()
	var n int64
	for _, g := range s.grants {
		if g.org == org && (!now.After(g.expires) || g.settling) {
			n += g.size
		}
	}
	return n
}

// claimGrant takes over a grant's accounting, reporting whether there was one
// left to take. The caller charges those bytes itself (a commit that read the
// stored size) or has already charged them (a relayed put) — either way the
// reconciler must not charge them a second time. It is also how a grant that
// was reserved but never actually handed out is given back.
func (s *Server) claimGrant(project, key string) bool {
	s.resMu.Lock()
	defer s.resMu.Unlock()
	before := len(s.grants)
	s.dropLocked(func(g grant) bool { return !g.settling && g.project == project && g.key == key })
	if len(s.grants) != before {
		s.resGen++
		return true
	}
	return false
}

// reconcileGrants charges the grants of one project whose bytes have arrived
// and retires the ones that expired without arriving. It is called wherever
// the hub already has this project's storage in hand; with nothing
// outstanding — the ordinary case — it costs nothing at all.
func (s *Server) reconcileGrants(ctx context.Context, project string, be remote.Backend) {
	s.reconcileGrantsMatching(ctx, project, be, nil)
}

// reconcileGrantsForKeys reconciles outstanding grants matching wantKeys (plus
// any chunked upload grants when non-empty) while leaving unrelated in-flight
// grants for background sweepers or quota-pressure reconciliation.
func (s *Server) reconcileGrantsForKeys(ctx context.Context, project string, be remote.Backend, wantKeys map[string]struct{}) {
	if len(wantKeys) == 0 {
		return
	}
	s.reconcileGrantsMatching(ctx, project, be, func(g grant) bool {
		if _, ok := wantKeys[g.key]; ok {
			return true
		}
		return strings.HasPrefix(g.key, "chunks/")
	})
}

func (s *Server) reconcileGrantsMatching(ctx context.Context, project string, be remote.Backend, pred func(grant) bool) {
	s.resMu.Lock()
	s.dropStaleLocked()
	now := time.Now()
	var mine []grant
	for _, g := range s.grants {
		if !g.settling && g.project == project && (!strings.HasPrefix(g.key, "sync-push/") || now.After(g.expires)) {
			if pred == nil || pred(g) {
				mine = append(mine, g)
			}
		}
	}
	s.resMu.Unlock()
	if len(mine) == 0 {
		return
	}
	// Bounded concurrency + per-(project, key) singleflight deduplication so
	// concurrent requests never stampede duplicate Exists() RPCs for the same grant.
	const maxWorkers = 8
	sem := make(chan struct{}, min(maxWorkers, len(mine)))
	var wg sync.WaitGroup
	for _, g := range mine {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(g grant) {
			defer wg.Done()
			defer func() { <-sem }()
			s.reconcileOneGrant(ctx, project, be, g)
		}(g)
	}
	wg.Wait()
}

func (s *Server) reconcileOneGrant(ctx context.Context, project string, be remote.Backend, g grant) {
	flightKey := project + "\x00" + g.key
	_, _, _ = s.resFlight.Do(flightKey, func() (any, error) {
		probeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		exists, err := be.Exists(probeCtx, g.key)
		if err != nil {
			return nil, nil // storage is unhappy: ask again later
		}
		if !exists && !time.Now().After(g.expires) {
			return nil, nil // still in flight
		}
		if !exists {
			s.resMu.Lock()
			before := len(s.grants)
			s.dropLocked(func(o grant) bool { return !o.settling && o.project == g.project && o.key == g.key })
			if len(s.grants) != before {
				s.resGen++
			}
			s.resMu.Unlock()
			return nil, nil
		}
		// Keep the grant in s.grants (marked settling=true) while RecordUsage
		// executes outside resMu, so concurrent reserveIfFits calls continue
		// seeing these bytes in outstandingLocked(org) until usage lands.
		claimed := false
		s.resMu.Lock()
		for i := range s.grants {
			o := &s.grants[i]
			if !o.settling && o.project == g.project && o.key == g.key {
				o.settling = true
				claimed = true
			}
		}
		s.resMu.Unlock()
		if claimed {
			s.quota().RecordUsage(g.org, g.size)
			s.resMu.Lock()
			before := len(s.grants)
			s.dropLocked(func(o grant) bool { return o.settling && o.project == g.project && o.key == g.key })
			if len(s.grants) != before {
				s.resGen++
			}
			s.resMu.Unlock()
		}
		return nil, nil
	})
}

// dropStaleLocked forgets grants nothing will ever reconcile. Expiry alone is
// NOT the trigger: an uploader that pushes through its presigned URL and then
// goes quiet leaves bytes in storage that only the grant remembers, so
// dropping on expiry made them free forever. A grant is retired by
// reconcileGrants, which asks storage first; this is only the backstop for a
// project nothing touches again, so the ledger cannot grow without bound.
const grantReconcileGrace = 24 * time.Hour

func (s *Server) dropStaleLocked() {
	cutoff := time.Now().Add(-grantReconcileGrace)
	s.dropLocked(func(g grant) bool { return !g.settling && g.expires.Before(cutoff) })
}

func (s *Server) dropLocked(match func(grant) bool) {
	kept := s.grants[:0]
	for _, g := range s.grants {
		if !match(g) {
			kept = append(kept, g)
		}
	}
	s.grants = kept
}

var grantSweepInterval = time.Minute

func (s *Server) ensureGrantSweeper() {
	s.grantSweepOnce.Do(func() {
		ctx := s.collabContext()
		if ctx.Err() != nil {
			return
		}
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			ticker := time.NewTicker(grantSweepInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					s.sweepGrants(ctx)
				}
			}
		}()
	})
}

func (s *Server) sweepGrants(ctx context.Context) {
	s.resMu.Lock()
	s.dropStaleLocked()
	if len(s.grants) == 0 {
		s.resMu.Unlock()
		return
	}
	now := time.Now()
	seen := make(map[string]struct{}, len(s.grants))
	var projects []string
	for _, g := range s.grants {
		if g.settling || (strings.HasPrefix(g.key, "sync-push/") && !now.After(g.expires)) {
			continue
		}
		if _, ok := seen[g.project]; !ok {
			seen[g.project] = struct{}{}
			projects = append(projects, g.project)
		}
	}
	s.resMu.Unlock()
	for _, project := range projects {
		if ctx.Err() != nil {
			return
		}
		_, v, err := s.projectVolume(project)
		if err != nil {
			continue
		}
		if rs, ok := v.source.(*RemoteSource); ok {
			s.reconcileGrants(ctx, project, rs.Backend)
		}
	}
}
