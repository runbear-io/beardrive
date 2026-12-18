package webapp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/runbear-io/beardrive/internal/remote"
)

/* Which process writes a file while it is being co-edited.

   max_instance_count = 1 was never one process: Cloud Run keeps the old
   revision's instance serving its open websockets through every rollout,
   and overshoots the cap under load. Two hubs each holding a document for
   the same file — seeded from storage, each writing it back — is therefore
   the ordinary state, not a failure, and the one writer has to be chosen
   somewhere both can see. That is the project's own storage, with the
   compare-and-swap the journal append already depends on.

   One lease per room, held by the process that writes its snapshots and
   renewed while the room lives. With a relay (CollabConfig) every process
   hosts the room and the lease only picks the writer; without one the
   process that does not hold it refuses the room, and the browser's own
   retry carries it to the one that does. A backend without compare-and-swap
   (file://) is one process by definition and always holds it. */

// leaseTTL is how long a lease outlives a holder that stopped renewing —
// a process SIGKILLed with the room open. A var so a test need not wait it
// out.
var leaseTTL = 30 * time.Second

type leaseRecord struct {
	Holder string    `json:"holder"`
	Until  time.Time `json:"until"`
}

type roomLease struct {
	version remote.Version
	until   time.Time
}

func leaseKey(path string) string { return "lease/" + path }

// nodeID names this process on a lease. Not the device id: every instance
// of the managed hub shares one, derived from the storage root.
func (s *Server) nodeID() string {
	s.nodeOnce.Do(func() {
		var b [8]byte
		_, _ = rand.Read(b[:])
		s.node = hex.EncodeToString(b[:])
	})
	return s.node
}

// holdLease reports whether this process writes the room, taking the lease
// if it is free or expired and renewing it once half its life has passed.
func (s *Server) holdLease(ctx context.Context, room string) bool {
	if ctx.Err() != nil {
		return false
	}
	project, path, ok := strings.Cut(room, "/")
	if !ok {
		return false
	}
	be, ok := s.projectBackend(project)
	if !ok {
		return true
	}
	cond, ok := be.(remote.ConditionalPutter)
	if !ok {
		return true
	}
	r := s.rooms()
	// ponytail: one lock across every room's lease round-trip; per-room locks if hundreds of live rooms contend
	r.leaseMu.Lock()
	defer r.leaseMu.Unlock()
	if ctx.Err() != nil {
		return false
	}
	now := time.Now()
	held := r.leases[room]
	if held != nil && now.Before(held.until.Add(-leaseTTL/2)) {
		return true
	}
	expect := remote.VersionAbsent
	if held != nil {
		expect = held.version
	} else {
		rc, v, err := cond.GetVersioned(ctx, leaseKey(path))
		switch {
		case err == nil:
			var rec leaseRecord
			_ = json.NewDecoder(rc).Decode(&rec) // unreadable reads as expired
			rc.Close()
			if rec.Holder != s.nodeID() && now.Before(rec.Until) {
				return false
			}
			expect = v
		case !remote.IsNotExist(err):
			log.Printf("bdrive: reading lease for %s: %v", room, err)
			return false
		}
	}
	body, _ := json.Marshal(leaseRecord{Holder: s.nodeID(), Until: now.Add(leaseTTL)})
	v, err := cond.PutIf(ctx, leaseKey(path), bytes.NewReader(body), int64(len(body)), expect)
	if err != nil {
		if ctx.Err() == nil {
			delete(r.leases, room)
			s.setFlushSub(room, false)
		}
		if !errors.Is(err, remote.ErrVersionMismatch) {
			log.Printf("bdrive: taking lease for %s: %v", room, err)
		}
		return false
	}
	wasNil := held == nil
	r.leases[room] = &roomLease{version: v, until: now.Add(leaseTTL)}
	if wasNil {
		s.setFlushSub(room, true)
	}
	return true
}

// releaseLease gives a room's lease up as the room ends. If its context is
// already cancelled, it leaves the in-memory record for a later attempt or
// TTL expiry rather than hiding a lease that is still stored remotely.
func (s *Server) releaseLease(ctx context.Context, room string) {
	project, path, _ := strings.Cut(room, "/")
	r := s.rooms()
	r.leaseMu.Lock()
	defer r.leaseMu.Unlock()
	held := r.leases[room]
	if held == nil || ctx.Err() != nil {
		return
	}
	be, ok := s.projectBackend(project)
	if !ok {
		delete(r.leases, room)
		s.setFlushSub(room, false)
		return
	}
	cond, ok := be.(remote.ConditionalPutter)
	if !ok {
		delete(r.leases, room)
		s.setFlushSub(room, false)
		return
	}
	body, _ := json.Marshal(leaseRecord{Holder: s.nodeID()})
	_, err := cond.PutIf(ctx, leaseKey(path), bytes.NewReader(body), int64(len(body)), held.version)
	if err != nil && ctx.Err() != nil {
		return
	}
	delete(r.leases, room)
	s.setFlushSub(room, false)
}

// keepLease renews a room's lease for as long as the room lives — a quiet
// room must not lose its writer to a joiner on another process — and, on a
// process that does not hold it but could write, keeps asking, which is how
// the writer's job passes on when the holder's room ends.
func (s *Server) keepLease(room string) {
	bg := s.collabContext()
	if bg.Err() != nil {
		return
	}
	r := s.rooms()
	r.mu.Lock()
	if r.renewals[room] != nil {
		r.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	wake := make(chan struct{}, 1)
	if r.leaseWake == nil {
		r.leaseWake = map[string]chan struct{}{}
	}
	r.renewals[room] = stop
	r.leaseWake[room] = wake
	every := leaseTTL / 3
	r.renewing++
	r.mu.Unlock()
	go func() {
		defer func() {
			r.mu.Lock()
			r.renewing--
			r.mu.Unlock()
		}()
		tryAcquireOrRenew := func() bool {
			_, who, ok := r.get(room)
			if !ok || (who.Email == "" && !s.holdsLease(room)) {
				return true
			}
			if s.holdLease(bg, room) {
				if _, _, stillOpen := r.get(room); !stillOpen {
					s.releaseLease(s.collabHookContext(), room)
					return false
				}
			}
			return true
		}
		// Eagerly take the lease on connect when a relay is attached so this
		// instance subscribes to bdrive:collab:flush:<room> immediately instead
		// of waiting the first leaseTTL/3 ticker interval (10s). Read-only
		// viewers (who.Email == "") never claim the lease.
		if s.collabRelay != nil && !s.holdsLease(room) {
			if !tryAcquireOrRenew() {
				return
			}
		}
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-bg.Done():
				return
			case <-stop:
				return
			case <-wake:
				if !tryAcquireOrRenew() {
					return
				}
			case <-t.C:
				if !tryAcquireOrRenew() {
					return
				}
			}
		}
	}()
}

// canSeedRoom reserves the writer role only for an editor. A read-only
// opener checks for an active holder without displacing a future writer.
// Absent a holder, competing seeds still converge on the SQL version claim.
func (s *Server) canSeedRoom(ctx context.Context, room string) bool {
	if s.collabRelay == nil {
		return true
	}
	if _, who, _ := s.rooms().get(room); who.Email != "" {
		return s.holdLease(ctx, room)
	}
	project, path, _ := strings.Cut(room, "/")
	be, ok := s.projectBackend(project)
	if !ok {
		return false
	}
	cond, ok := be.(remote.ConditionalPutter)
	if !ok {
		return true
	}
	rc, _, err := cond.GetVersioned(ctx, leaseKey(path))
	if err != nil {
		return remote.IsNotExist(err)
	}
	defer rc.Close()
	var rec leaseRecord
	if json.NewDecoder(rc).Decode(&rec) != nil {
		return false
	}
	return rec.Holder == s.nodeID() || !time.Now().Before(rec.Until)
}

func (s *Server) holdsLease(room string) bool {
	r := s.rooms()
	r.leaseMu.Lock()
	defer r.leaseMu.Unlock()
	return r.leases[room] != nil
}
