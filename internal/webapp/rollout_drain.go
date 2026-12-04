package webapp

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

const (
	defaultDrainPollInterval = 15 * time.Second
	defaultDrainConfirmDelay = 45 * time.Second
	defaultDrainQuietWindow  = 60 * time.Second
	defaultDrainActiveTTL    = 90 * time.Second
	defaultDrainGrace        = 30 * time.Second

	revActiveHashKey = "bdrive:hub:rev_active"
)

func (s *Server) drainPollInterval() time.Duration {
	if s != nil && s.DrainPollInterval > 0 {
		return s.DrainPollInterval
	}
	return defaultDrainPollInterval
}

func (s *Server) drainConfirmDelay() time.Duration {
	if s != nil && s.DrainConfirmDelay > 0 {
		return s.DrainConfirmDelay
	}
	return defaultDrainConfirmDelay
}

func (s *Server) drainQuietWindow() time.Duration {
	if s != nil && s.DrainQuietWindow > 0 {
		return s.DrainQuietWindow
	}
	return defaultDrainQuietWindow
}

func (s *Server) drainActiveTTL() time.Duration {
	if s != nil && s.DrainActiveTTL > 0 {
		return s.DrainActiveTTL
	}
	return defaultDrainActiveTTL
}

func (s *Server) drainGrace() time.Duration {
	if s != nil && s.DrainGrace > 0 {
		return s.DrainGrace
	}
	return defaultDrainGrace
}

func drainJitter(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(max)))
}

// drainState returns the current generational drain notification channel and
// whether the server is presently draining long-lived connections.
func (s *Server) drainState() (<-chan struct{}, bool) {
	if s == nil {
		return nil, false
	}
	s.rolloutMu.Lock()
	defer s.rolloutMu.Unlock()
	if s.rolloutDrainCh == nil {
		s.rolloutDrainCh = make(chan struct{})
	}
	return s.rolloutDrainCh, s.rolloutDraining
}

// setDraining transitions rollout drain state symmetrically:
//   - false -> true: closes the current drain channel so waiting streams wake.
//   - true -> false (rollback): opens a fresh drain channel for future rollouts.
func (s *Server) setDraining(on bool) {
	if s == nil {
		return
	}
	s.rolloutMu.Lock()
	defer s.rolloutMu.Unlock()
	if s.rolloutDrainCh == nil {
		s.rolloutDrainCh = make(chan struct{})
	}
	if on == s.rolloutDraining {
		return
	}
	if on {
		s.rolloutDraining = true
		close(s.rolloutDrainCh)
		return
	}
	s.rolloutDraining = false
	s.rolloutDrainCh = make(chan struct{})
}

func isRealRolloutTraffic(r *http.Request, requireAuth bool) bool {
	if r == nil || r.URL == nil {
		return false
	}
	ua := r.UserAgent()
	if strings.Contains(ua, "GoogleHC/") || strings.Contains(ua, "kube-probe/") {
		return false
	}
	p := r.URL.Path
	// Only count real authenticated API operations; exclude static frontend assets,
	// login/auth pages, unauthenticated share pages, public /api/config, and
	// long-lived /events or /ycollab streams.
	if !strings.HasPrefix(p, "/api/") {
		return false
	}
	if p == "/api/config" || strings.HasPrefix(p, "/api/auth/") {
		return false
	}
	if strings.HasSuffix(p, "/events") || strings.HasSuffix(p, "/ycollab") ||
		(strings.Contains(p, "/ycollab/") && !strings.HasSuffix(p, "/ycollab/sync")) {
		return false
	}
	if requireAuth {
		if _, ok := userFrom(r.Context()); !ok {
			return false
		}
	}
	return true
}

func (s *Server) trackRolloutTraffic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Revision != "" && isRealRolloutTraffic(r, s.Auth != nil) {
			s.recordRolloutTraffic()
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recordRolloutTraffic() {
	now := time.Now()
	s.rolloutLastTraffic.Store(now.UnixNano())
	// Rollback recovery: if real non-stream traffic lands on this revision
	// while it was draining, resume normal serving immediately.
	_, draining := s.drainState()
	if draining {
		s.setDraining(false)
	}
	s.rolloutBeatOnce.Do(func() {
		s.rolloutBeatCh = make(chan struct{}, 1)
	})
	s.rolloutBeatPending.Store(true)
	minInt := min(5*time.Second, max(10*time.Millisecond, s.drainPollInterval()/2))
	last := s.rolloutBeatLastNS.Load()
	if last == 0 || now.UnixNano()-last >= minInt.Nanoseconds() {
		select {
		case s.rolloutBeatCh <- struct{}{}:
		default:
		}
	}
}

// StartRolloutWatcher starts a background goroutine that heartbeats real
// traffic for s.Revision (to Redis when configured, else OpStore) and marks
// the server as draining once a newer active revision sustains traffic while
// this revision stays quiet.
func (s *Server) StartRolloutWatcher(ctx context.Context) {
	if s == nil || s.Revision == "" {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.rolloutBeatOnce.Do(func() {
		s.rolloutBeatCh = make(chan struct{}, 1)
	})

	s.rolloutMu.Lock()
	if s.rolloutStopped || s.rolloutStarted {
		s.rolloutMu.Unlock()
		return
	}
	watchCtx, cancel := context.WithCancel(ctx)
	s.rolloutStarted = true
	s.rolloutCancel = cancel
	s.rolloutWG.Add(1)
	s.rolloutMu.Unlock()

	go s.runRolloutWatcher(watchCtx)
}

func (s *Server) stopRolloutWatcher() {
	if s == nil {
		return
	}
	s.rolloutMu.Lock()
	s.rolloutStopped = true
	cancel := s.rolloutCancel
	s.rolloutCancel = nil
	s.rolloutMu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.rolloutWG.Wait()
}

func (s *Server) runRolloutWatcher(watchCtx context.Context) {
	defer s.rolloutWG.Done()
	poll := s.drainPollInterval()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()

	bootAt := time.Now()
	var lastObservedSelfMS int64
	var seenOtherRev string
	var seenOtherFirstMS int64
	var lastValidOtherAt time.Time

	step := func() {
		record := s.rolloutBeatPending.Swap(false)
		if record {
			s.rolloutBeatLastNS.Store(time.Now().UnixNano())
		}

		recentWindow := min(s.drainActiveTTL(), max(s.drainConfirmDelay(), 2*s.drainPollInterval()))
		queryTimeout := min(5*time.Second, max(250*time.Millisecond, recentWindow))
		qCtx, cancel := context.WithTimeout(watchCtx, queryTimeout)
		selfMS, otherRev, otherMS, nowMS, err := s.heartbeatRolloutState(qCtx, record)
		cancel()
		if err != nil {
			if record {
				s.rolloutBeatPending.Store(true)
			}
			// Fail open when the state store is unreachable past the recency window
			// so a stalled canary + store outage cannot trap a recovered revision in drain.
			if lastValidOtherAt.IsZero() || time.Since(lastValidOtherAt) > recentWindow {
				seenOtherRev = ""
				seenOtherFirstMS = 0
				lastValidOtherAt = time.Time{}
				s.setDraining(false)
			}
			return
		}

		if selfMS > lastObservedSelfMS {
			// Fresh real traffic arrived for this revision (either here or on a sibling pod).
			lastObservedSelfMS = selfMS
			seenOtherRev = ""
			seenOtherFirstMS = 0
			lastValidOtherAt = time.Time{}
			s.setDraining(false)
		}

		everActive := selfMS > 0 || lastObservedSelfMS > 0 || s.rolloutLastTraffic.Load() > 0
		otherFresh := otherRev != "" && (nowMS-otherMS) <= recentWindow.Milliseconds()
		newerActive := otherFresh && otherMS > selfMS
		if !newerActive {
			seenOtherRev = ""
			seenOtherFirstMS = 0
			lastValidOtherAt = time.Time{}
			s.setDraining(false)
			return
		}
		age := time.Duration(max(int64(0), nowMS-otherMS)) * time.Millisecond
		lastValidOtherAt = time.Now().Add(-age)
		if otherRev != seenOtherRev {
			seenOtherRev = otherRev
			seenOtherFirstMS = otherMS
		}
		sustainedOther := otherMS-seenOtherFirstMS >= s.drainConfirmDelay().Milliseconds()

		now := time.Now()
		lastLocalNS := s.rolloutLastTraffic.Load()
		lastLocal := bootAt
		if lastLocalNS > 0 {
			if t := time.Unix(0, lastLocalNS); t.After(lastLocal) {
				lastLocal = t
			}
		}
		localQuiet := now.Sub(lastLocal) >= s.drainQuietWindow()
		clusterQuiet := selfMS == 0 || (nowMS-selfMS) >= s.drainQuietWindow().Milliseconds()

		if everActive && sustainedOther && localQuiet && clusterQuiet {
			s.setDraining(true)
		}
	}

	for {
		select {
		case <-watchCtx.Done():
			return
		case <-s.rolloutBeatCh:
			step()
		case <-ticker.C:
			step()
		}
	}
}

var revHeartbeatLua = goredis.NewScript(`
local t = redis.call('TIME')
local now_ms = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local key = KEYS[1]
local self_rev = ARGV[1]
local record = ARGV[2]
local cutoff = now_ms - tonumber(ARGV[3])
local ttl_s = tonumber(ARGV[4])
if record == '1' then
  redis.call('HSET', key, self_rev, tostring(now_ms))
  redis.call('EXPIRE', key, ttl_s)
end
local all = redis.call('HGETALL', key)
local self_ms = 0
local other_rev = ''
local other_ms = 0
for i = 1, #all, 2 do
  local rev = all[i]
  local ts = tonumber(all[i+1]) or 0
  if ts < cutoff then
    redis.call('HDEL', key, rev)
  elseif rev == self_rev then
    self_ms = ts
  elseif ts > other_ms then
    other_rev = rev
    other_ms = ts
  end
end
return {tostring(self_ms), other_rev, tostring(other_ms), tostring(now_ms)}
`)

func (s *Server) heartbeatRolloutState(ctx context.Context, record bool) (selfMS int64, otherRev string, otherMS int64, serverNowMS int64, err error) {
	ttl := s.drainActiveTTL()
	if s.collabRedis != nil {
		recFlag := "0"
		if record {
			recFlag = "1"
		}
		expireSec := int64(max(time.Second, ttl*2) / time.Second)
		res, err := revHeartbeatLua.Run(ctx, s.collabRedis, []string{revActiveHashKey},
			s.Revision, recFlag, ttl.Milliseconds(), expireSec).StringSlice()
		if err == nil && len(res) == 4 {
			selfMS, _ = strconv.ParseInt(res[0], 10, 64)
			otherRev = res[1]
			otherMS, _ = strconv.ParseInt(res[2], 10, 64)
			serverNowMS, _ = strconv.ParseInt(res[3], 10, 64)
			return selfMS, otherRev, otherMS, serverNowMS, nil
		}
		if err != nil {
			return 0, "", 0, 0, err
		}
	}
	ops := s.opStore()
	if ops == nil {
		return 0, "", 0, time.Now().UnixMilli(), nil
	}
	return ops.HeartbeatRevision(ctx, s.Revision, record, time.Now().UnixMilli(), ttl)
}
