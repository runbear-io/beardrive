package webapp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRateLimiterBucket(t *testing.T) {
	l := newRateLimiter(60) // 1/s sustained, burst 15
	now := time.Unix(0, 0)
	l.now = func() time.Time { return now }

	for i := 0; i < 15; i++ {
		if !l.allow("a") {
			t.Fatalf("burst request %d denied", i)
		}
	}
	if l.allow("a") {
		t.Fatal("request past the burst allowed")
	}
	if !l.allow("b") {
		t.Fatal("another key must have its own bucket")
	}
	now = now.Add(2 * time.Second) // refills 2 tokens
	if !l.allow("a") || !l.allow("a") {
		t.Fatal("refilled tokens denied")
	}
	if l.allow("a") {
		t.Fatal("third request after a 2-token refill allowed")
	}
}

// /s/* answers 429 once an IP exhausts its bucket; other IPs are unaffected.
func TestSharedRouteRateLimited(t *testing.T) {
	srv, p, _, _, h := shareHub(t)
	srv.ShareRPM = 60 // burst 15
	_, shareURL := authedShare(t, srv, h, p.ID, "wiki/notes.md")
	path := shareURL[strings.Index(shareURL, "/s/"):]

	get := func(ip string) int {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = ip + ":1234"
		return doHTTP(h, req).Code
	}
	last := 0
	for i := 0; i < 16; i++ {
		last = get("10.0.0.1")
	}
	if last != 429 {
		t.Fatalf("16th request from one IP: %d, want 429", last)
	}
	if code := get("10.0.0.2"); code != 200 {
		t.Fatalf("fresh IP after another's limit: %d, want 200", code)
	}
}

// clientIP decides the rate-limit key by PEER. The security half (a public
// peer's header is ignored) is pinned by TestSec_RateLimit_*; this is the
// usability half: a hub behind nginx/Caddy/Fly/Cloud Run gets per-user
// buckets out of the box, instead of keying every user in the world on the
// proxy's one address and answering correct passwords with "too many
// attempts" the morning after an upgrade.
func TestClientIPTrustsLocalProxyWithoutConfig(t *testing.T) {
	req := func(remoteAddr string, xff ...string) *http.Request {
		r := httptest.NewRequest("GET", "http://hub.test/", nil)
		r.RemoteAddr = remoteAddr
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return r
	}
	open := &Server{}
	trusting := &Server{TrustProxy: true}

	for _, c := range []struct {
		name string
		srv  *Server
		req  *http.Request
		want string
	}{
		{"loopback proxy is the operator's own", open, req("127.0.0.1:5555", "198.51.100.7"), "198.51.100.7"},
		{"ipv6 loopback too", open, req("[::1]:5555", "198.51.100.7"), "198.51.100.7"},
		{"rfc1918 sidecar", open, req("10.1.2.3:5555", "198.51.100.7"), "198.51.100.7"},
		{"ipv6 unique-local (fly.io)", open, req("[fdaa:0:1::3]:5555", "198.51.100.7"), "198.51.100.7"},
		{"ipv4 link-local (cloud run gfe)", open, req("169.254.1.1:5555", "198.51.100.7"), "198.51.100.7"},
		{"ipv6 link-local", open, req("[fe80::1]:5555", "198.51.100.7"), "198.51.100.7"},
		{"public peer is a client, header ignored", open, req("203.0.113.9:5555", "198.51.100.7"), "203.0.113.9"},
		{"public peer with trust_proxy on", trusting, req("203.0.113.9:5555", "198.51.100.7"), "198.51.100.7"},
		{"no header, unchanged", open, req("127.0.0.1:5555"), "127.0.0.1"},
		// The round-13/14 holes: the trusted hop is the last element of the
		// last field line, whichever peer supplied it.
		{"last element wins", open, req("127.0.0.1:5555", "1.2.3.4, 10.9.9.9"), "10.9.9.9"},
		{"last field line wins", open, req("127.0.0.1:5555", "1.2.3.4", "10.9.9.9"), "10.9.9.9"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := c.srv.clientIP(c.req); got != c.want {
				t.Errorf("clientIP = %q, want %q", got, c.want)
			}
		})
	}
}

// Rendered markdown share pages carry the BearDrive footer; shared raw HTML
// is served byte-for-byte, never injected into.
func TestSharedFooterOnMarkdownOnly(t *testing.T) {
	srv, p, _, _, h := shareHub(t)
	const footer = "Shared with"

	_, mdURL := authedShare(t, srv, h, p.ID, "wiki/notes.md")
	rec := doHTTP(h, httptest.NewRequest("GET", mdURL[strings.Index(mdURL, "/s/"):], nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), footer) ||
		!strings.Contains(rec.Body.String(), "github.com/runbear-io/beardrive") {
		t.Fatalf("markdown share must carry the footer: %d %s", rec.Code, rec.Body)
	}

	_, htmlURL := authedShare(t, srv, h, p.ID, "wiki/report.html")
	rec = doHTTP(h, httptest.NewRequest("GET", htmlURL[strings.Index(htmlURL, "/s/"):], nil))
	if rec.Code != 200 || strings.Contains(rec.Body.String(), footer) {
		t.Fatalf("raw HTML share must be untouched: %d %s", rec.Code, rec.Body)
	}
}

func TestParseTrustedProxiesAndRightToLeftStripping(t *testing.T) {
	prefixes, err := ParseTrustedProxies("173.245.48.0/20, 203.0.113.5, ::ffff:198.51.100.0/120")
	if err != nil {
		t.Fatalf("ParseTrustedProxies valid: %v", err)
	}
	if len(prefixes) != 3 {
		t.Fatalf("len(prefixes) = %d, want 3", len(prefixes))
	}
	if _, err := ParseTrustedProxies("173.245.48.0/20, not-a-cidr"); err == nil {
		t.Fatal("expected error for malformed CIDR")
	}
	if _, err := ParseTrustedProxies("::ffff:198.51.100.0/24"); err == nil {
		t.Fatal("expected error for IPv4-mapped CIDR with prefix < 96")
	}

	req := func(remoteAddr string, xff ...string) *http.Request {
		r := httptest.NewRequest("GET", "http://hub.test/", nil)
		r.RemoteAddr = remoteAddr
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return r
	}
	srv := &Server{TrustedProxies: prefixes}

	// Spoofed leftmost IP + real client IP + Cloudflare edge IP behind Cloud Run GFE.
	if got := srv.clientIP(req("169.254.1.1:5555", "1.2.3.4, 192.0.2.7, 173.245.48.10")); got != "192.0.2.7" {
		t.Fatalf("clientIP with trusted proxy hop = %q, want 192.0.2.7", got)
	}
	// IPv4-in-IPv6 CIDR ::ffff:198.51.100.0/120 unmaps to 198.51.100.0/24 and strips 198.51.100.7.
	if got := srv.clientIP(req("169.254.1.1:5555", "192.0.2.8, 198.51.100.7, 173.245.48.10")); got != "192.0.2.8" {
		t.Fatalf("clientIP unmapped 4in6 proxy hop = %q, want 192.0.2.8", got)
	}
	// Multiple header lines where both trailing hops are trusted proxies.
	if got := srv.clientIP(req("169.254.1.1:5555", "192.0.2.44", "203.0.113.5, 173.245.48.10")); got != "192.0.2.44" {
		t.Fatalf("clientIP multi-line trusted hops = %q, want 192.0.2.44", got)
	}
	// Direct peer matching TrustedProxies is itself accepted as a trusted proxy.
	if got := srv.clientIP(req("203.0.113.5:5555", "192.0.2.99")); got != "192.0.2.99" {
		t.Fatalf("clientIP trusted peer = %q, want 192.0.2.99", got)
	}
	// Fallback when every XFF hop is a trusted proxy.
	if got := srv.clientIP(req("169.254.1.1:5555", "203.0.113.5, 173.245.48.10")); got != "203.0.113.5" {
		t.Fatalf("clientIP all trusted = %q, want 203.0.113.5", got)
	}
	// Untrusted public peer with forged XFF still returns the peer IP.
	if got := srv.clientIP(req("203.0.114.99:5555", "173.245.48.10, 192.0.2.9")); got != "203.0.114.99" {
		t.Fatalf("clientIP untrusted peer = %q, want 203.0.114.99", got)
	}
}

func TestCLIAuthDeviceStartHonorsClientIP(t *testing.T) {
	prefixes, err := ParseTrustedProxies("173.245.48.0/20")
	if err != nil {
		t.Fatalf("ParseTrustedProxies: %v", err)
	}
	h, srv, _, _ := permHub(t)
	srv.TrustedProxies = prefixes
	_ = h // rebuild handler below via srv.Handler() with TrustedProxies set
	handler := srv.Handler()

	startReq := func(remoteAddr, xff string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/auth/device/start", strings.NewReader(`{"device":"laptop","os":"darwin"}`))
		r.Header.Set("Content-Type", "application/json")
		r.RemoteAddr = remoteAddr
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, r)
		return rec
	}

	// Exhaust per-IP cap for client A through link-local + Cloudflare proxy.
	for i := 0; i < maxPendingPerIP; i++ {
		if rec := startReq("169.254.1.1:5555", "198.51.100.50, 173.245.48.10"); rec.Code != http.StatusOK {
			t.Fatalf("client A request %d: status=%d body=%s", i, rec.Code, rec.Body)
		}
	}
	if rec := startReq("169.254.1.1:5555", "198.51.100.50, 173.245.48.10"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("client A request past per-IP cap: status=%d, want 503", rec.Code)
	}

	// Client B behind the exact same proxy must not collide with client A's bucket.
	if rec := startReq("169.254.1.1:5555", "198.51.100.51, 173.245.48.10"); rec.Code != http.StatusOK {
		t.Fatalf("client B isolated behind proxy: status=%d body=%s", rec.Code, rec.Body)
	}

	// Untrusted public peer cannot bypass the per-IP cap by rotating XFF.
	for i := 0; i < maxPendingPerIP; i++ {
		spoof := "192.0.2." + string(rune('1'+(i%9)))
		if rec := startReq("203.0.113.77:5555", spoof); rec.Code != http.StatusOK {
			t.Fatalf("public peer request %d: status=%d body=%s", i, rec.Code, rec.Body)
		}
	}
	if rec := startReq("203.0.113.77:5555", "192.0.2.99"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("public peer past per-IP cap with rotated XFF: status=%d, want 503", rec.Code)
	}
}
