package webapp

import (
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Share links are the one unauthenticated surface of a hub, so /s/* gets a
// per-IP token bucket — generous enough that no human reader ever sees it,
// tight enough that a scraper can't turn the server into a free CDN.

// DefaultShareRPM is the per-IP sustained rate on /s/* when the config
// doesn't say otherwise.
const DefaultShareRPM = 120

type rateLimiter struct {
	rate  float64 // tokens per second
	burst float64
	now   func() time.Time // injectable for tests

	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// newRateLimiter allows rpm sustained requests per key with a burst of
// rpm/4 (min 10) on top.
func newRateLimiter(rpm int) *rateLimiter {
	if rpm <= 0 {
		rpm = DefaultShareRPM
	}
	return &rateLimiter{
		rate:    float64(rpm) / 60,
		burst:   max(float64(rpm)/4, 10),
		now:     time.Now,
		buckets: make(map[string]*tokenBucket),
	}
}

func (l *rateLimiter) allow(key string) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	// Keep the map bounded: when it grows past 10k keys, drop buckets idle
	// long enough to be full again anyway.
	if len(l.buckets) > 10000 {
		idle := time.Duration(l.burst/l.rate) * time.Second
		for k, b := range l.buckets {
			if now.Sub(b.last) > idle {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// clientIP is the rate-limit key: the connection's address, or the hop the
// operator's own proxy added.
//
// The header is attacker-controlled on a directly-reachable hub, and this key
// is what throttles both /s/* and the login endpoint — so trusting it from
// anyone hands every client an unlimited-rate bucket per request and turns off
// the password brute-force limiter.
//
// So it is trusted by PEER, not by configuration. A reverse proxy that fronts
// a hub reaches it over loopback or a private network — a sidecar, a container
// network, a Fly/Cloud Run internal address — so an X-Forwarded-For arriving
// from such a peer is the operator's own infrastructure and is honored with no
// config at all. Requiring opt-in instead was a day-one outage for every
// proxied hub: the peer is the proxy, so ALL its users shared one 10/min login
// bucket and correct passwords started answering "too many attempts".
// A peer on a PUBLIC address is a client, and its header is a lie — that hub
// keeps ignoring it, and logs once so the case is not silent. TrustProxy stays
// as the override for the remaining shape: a proxy on a public address.
//
// The LAST element is the trusted one. X-Forwarded-For grows left to right —
// each proxy APPENDS what it saw — so a client that sends its own header keeps
// its forged value at the head, and the entry our proxy added is at the tail.
// Reading the first entry meant turning TrustProxy on disabled the limiter it
// was added to fix: every request got a fresh bucket of the client's choosing.
//
// And the last entry has to be read from the last FIELD LINE. Header.Get
// returns only the first line, but a request may carry several X-Forwarded-For
// lines — RFC 9110 says they are the comma-joined list, in order — and a proxy
// that ADDS its own line rather than rewriting the client's puts the trusted
// hop in the last one. With Get, a client that sends its own line was the
// entire key again.
func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	hops := forwardedForHops(r)
	if len(hops) == 0 {
		return host
	}
	if s.TrustProxy || s.trustedPeer(host) {
		if len(s.TrustedProxies) > 0 {
			for i := len(hops) - 1; i >= 0; i-- {
				addr, err := netip.ParseAddr(hops[i])
				if err == nil && s.matchesTrustedProxy(addr.Unmap()) {
					continue
				}
				return hops[i]
			}
			return hops[0]
		}
		return hops[len(hops)-1]
	}
	s.xffWarnOnce.Do(func() {
		log.Printf("beardrive: ignoring X-Forwarded-For from %s — that is a public address, "+
			"so the header is client-supplied; set trust_proxy if a proxy you control fronts this hub", host)
	})
	return host
}

// ParseTrustedProxies parses a comma-separated list of CIDR prefixes or single
// proxy IP addresses into normalized netip.Prefix entries.
func ParseTrustedProxies(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []netip.Prefix
	for _, item := range strings.Split(raw, ",") {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if p, err := netip.ParsePrefix(s); err == nil {
			addr := p.Addr()
			if addr.Is4In6() {
				if p.Bits() < 96 {
					return nil, fmt.Errorf("invalid IPv4-mapped trusted proxy prefix %q (prefix length must be >= 96)", s)
				}
				p = netip.PrefixFrom(addr.Unmap(), p.Bits()-96)
			}
			out = append(out, p.Masked())
			continue
		}
		if a, err := netip.ParseAddr(s); err == nil {
			u := a.Unmap()
			out = append(out, netip.PrefixFrom(u, u.BitLen()))
			continue
		}
		return nil, fmt.Errorf("invalid trusted proxy entry %q", s)
	}
	return out, nil
}

// forwardedForHops collects every non-empty hop in order across all
// X-Forwarded-For header lines.
func forwardedForHops(r *http.Request) []string {
	lines := r.Header.Values("X-Forwarded-For")
	if len(lines) == 0 {
		return nil
	}
	var hops []string
	for _, line := range lines {
		for _, part := range strings.Split(line, ",") {
			if h := strings.TrimSpace(part); h != "" {
				hops = append(hops, h)
			}
		}
	}
	return hops
}

func (s *Server) matchesTrustedProxy(addr netip.Addr) bool {
	for _, p := range s.TrustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (s *Server) trustedPeer(host string) bool {
	if localPeer(host) {
		return true
	}
	if len(s.TrustedProxies) == 0 {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return s.matchesTrustedProxy(addr.Unmap())
}

// localPeer reports whether the connection came from an address only the
// operator's own network can hold: loopback, RFC 1918 / IPv6 ULA private, or
// link-local unicast (169.254.0.0/16, fe80::/10, e.g. Cloud Run GFE hops).
func localPeer(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		a := addr.Unmap()
		return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast())
}

// shareLimiter lazily builds the /s/* limiter from ShareRPM.
func (s *Server) shareLimiter() *rateLimiter {
	s.shareLimOnce.Do(func() {
		s.shareLim = newRateLimiter(s.ShareRPM)
	})
	return s.shareLim
}

// authLimiter throttles credential endpoints (login, signup) per IP to blunt
// password brute-force and signup floods. Deliberately tight (10/min).
func (s *Server) authLimiter() *rateLimiter {
	s.authLimOnce.Do(func() {
		s.authLim = newRateLimiter(10)
	})
	return s.authLim
}

// rateLimitAuth wraps the auth mux so POSTs to the credential endpoints are
// throttled per IP; GETs (rendering the forms) pass freely. /auth/reset is in
// the set because it both sends mail and answers differently for a known
// address — unmetered, it is an account-enumeration and mail-flood endpoint.
func (s *Server) rateLimitAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.Method == http.MethodPost && (p == "/auth/login" || p == "/auth/signup" || p == "/auth/reset") {
			if !s.authLimiter().allow(s.clientIP(r)) {
				http.Error(w, "too many attempts — wait a minute and try again", http.StatusTooManyRequests)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}
