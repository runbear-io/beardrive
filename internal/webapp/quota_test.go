package webapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustJSON(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		t.Fatal(err)
	}
}

// recQuota records every hook call and can be told to say no.
type recQuota struct {
	// Embedded so the read-side hooks (CheckRead/RecordEgress) come for
	// free: this fake exercises the write path, and a widened interface
	// should not need a no-op added here every time.
	UnlimitedQuota

	mu     sync.Mutex
	denyW  bool
	denyS  bool
	writes []struct {
		org   string
		bytes int64
	}
	usage []struct {
		org   string
		bytes int64
	}
	seats []struct {
		org     string
		members int
	}
}

func (q *recQuota) CheckWrite(org string, b int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.writes = append(q.writes, struct {
		org   string
		bytes int64
	}{org, b})
	if q.denyW {
		return fmt.Errorf("storage quota exceeded")
	}
	return nil
}

func (q *recQuota) CheckSeat(org string, members int) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.seats = append(q.seats, struct {
		org     string
		members int
	}{org, members})
	if q.denyS {
		return fmt.Errorf("seat limit reached")
	}
	return nil
}

func (q *recQuota) RecordUsage(org string, b int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.usage = append(q.usage, struct {
		org   string
		bytes int64
	}{org, b})
}

// Every write path must consult the quota with the project's org and the
// byte count, record usage on success, and turn a denial into a 403 —
// while the OSS default (nil provider) stays unlimited.
func TestQuotaHooks(t *testing.T) {
	h, srv, alice, bob, pa := orgHubSrv(t)
	q := &recQuota{}
	srv.Quota = q

	// browser upload through the server: CheckWrite then RecordUsage
	content := []byte("hello quota")
	rec := doAs(t, h, "PUT", "/api/p/"+pa.ID+"/upload/content?path=q.md", content, alice)
	if rec.Code != 200 {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body)
	}
	if len(q.writes) != 1 || q.writes[0].org != pa.Org || q.writes[0].bytes != int64(len(content)) {
		t.Fatalf("CheckWrite calls = %+v, want one for org %s with %d bytes", q.writes, pa.Org, len(content))
	}
	if len(q.usage) != 1 || q.usage[0].org != pa.Org || q.usage[0].bytes != int64(len(content)) {
		t.Fatalf("RecordUsage calls = %+v", q.usage)
	}

	// device sync store put: same discipline. A journal write has to name the
	// device writing it (one journal, one writer), so this goes through a
	// request carrying the header a real sync client sends.
	jl := jsonlToSyncPushBody(`{"seq":1,"lamport":1,"time":"2026-01-01T00:00:00Z","kind":"put","path":"notes.md","blob":"` + strings.Repeat("a", 64) + `","size":1}` + "\n")
	jreq := httptest.NewRequest("POST", "/api/p/"+pa.ID+"/sync/push", strings.NewReader(string(jl)))
	jreq.Header.Set("Content-Type", "application/json")
	jreq.AddCookie(alice)
	jreq.Header.Set("X-Bdrive-Device", "dev1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, jreq)
	if rec.Code != 200 {
		t.Fatalf("sync push: %d %s", rec.Code, rec.Body)
	}
	if len(q.writes) != 2 || q.writes[1].org != pa.Org || q.writes[1].bytes <= 0 {
		t.Fatalf("sync push CheckWrite = %+v", q.writes)
	}
	if len(q.usage) != 2 || q.usage[1].bytes != q.writes[1].bytes {
		t.Fatalf("sync push RecordUsage mismatch: writes=%+v usage=%+v", q.writes, q.usage)
	}

	// store sign checks before any bytes move
	rec = doAs(t, h, "POST", "/api/p/"+pa.ID+"/store/sign",
		map[string]any{"key": "blobs/" + strings.Repeat("b", 64), "size": 512}, alice)
	if rec.Code != 200 {
		t.Fatalf("store sign: %d %s", rec.Code, rec.Body)
	}
	if last := q.writes[len(q.writes)-1]; last.org != pa.Org || last.bytes != 512 {
		t.Fatalf("sign CheckWrite = %+v", last)
	}

	// denial → 403, and no usage recorded
	q.denyW = true
	usageBefore := len(q.usage)
	rec = doAs(t, h, "PUT", "/api/p/"+pa.ID+"/upload/content?path=q2.md", content, alice)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "quota") {
		t.Fatalf("denied upload: %d %s", rec.Code, rec.Body)
	}
	if len(q.usage) != usageBefore {
		t.Fatal("denied write still recorded usage")
	}
	q.denyW = false

	// invite redemption consults CheckSeat with the current member count
	rec = doAs(t, h, "POST", "/api/orgs/"+pa.Org+"/invites", nil, alice)
	var inv struct {
		Token string `json:"token"`
	}
	mustJSON(t, rec, &inv)
	q.denyS = true
	if rec := doAs(t, h, "POST", "/api/invites/"+inv.Token, nil, bob); rec.Code != http.StatusForbidden {
		t.Fatalf("seat-denied join: %d %s", rec.Code, rec.Body)
	}
	if len(q.seats) != 1 || q.seats[0].org != pa.Org || q.seats[0].members != 1 {
		t.Fatalf("CheckSeat calls = %+v, want one for org %s with 1 member", q.seats, pa.Org)
	}
	q.denyS = false
	if rec := doAs(t, h, "POST", "/api/invites/"+inv.Token, nil, bob); rec.Code != 200 {
		t.Fatalf("join after seat freed: %d %s", rec.Code, rec.Body)
	}
	// a member re-accepting the same link doesn't re-check seats
	seatCalls := len(q.seats)
	doAs(t, h, "POST", "/api/invites/"+inv.Token, nil, bob)
	if len(q.seats) != seatCalls {
		t.Fatal("re-join of an existing member consulted CheckSeat")
	}
}

// Seven people co-editing one file must not be billed seven times for it.
//
// sharedfile.ts restarts EVERY peer's idle timer on any change by anyone, so
// when typing stops all N editors save the same converged text at once. That
// is deliberate — the content is identical, so every writer after the first
// is a no-op put of a blob the store already has. Storage grows once. The
// bill used to grow N times, and because the cloud usage counter only ever
// climbs, a busy room walked an org into "storage limit reached" without
// storing anything.
func TestQuotaCoEditingChargesOneBlobOnce(t *testing.T) {
	h, srv, alice, _, pa := orgHubSrv(t)
	q := &recQuota{}
	srv.Quota = q

	const editors = 7
	doc := []byte("# notes\n\nthe converged document every peer saves\n")
	for i := 0; i < editors; i++ {
		rec := doAs(t, h, "PUT", "/api/p/"+pa.ID+"/upload/content?path=notes.md", doc, alice)
		if rec.Code != 200 {
			t.Fatalf("editor %d save: %d %s", i, rec.Code, rec.Body)
		}
	}

	var charged int64
	for _, u := range q.usage {
		charged += u.bytes
	}
	if charged != int64(len(doc)) {
		t.Errorf("charged %d bytes for %d editors saving one %d-byte file, want %d — "+
			"a blob the store already holds costs nothing to write again",
			charged, editors, len(doc), len(doc))
	}
	// The later saves must still be ADMITTED, and admitted as free: an org at
	// its ceiling has to be able to re-save text that adds no bytes.
	if len(q.writes) != editors {
		t.Fatalf("CheckWrite calls = %d, want one per save (%d)", len(q.writes), editors)
	}
	for i, w := range q.writes[1:] {
		if w.bytes != 0 {
			t.Errorf("save %d asked CheckWrite for %d bytes, want 0 — the blob "+
				"was already stored by the first writer", i+2, w.bytes)
		}
	}
}

// The same rule on the device door: a second device pushing a blob this hub
// already holds is not new storage.
func TestQuotaRepeatedBlobPushChargesOnce(t *testing.T) {
	h, srv, alice, _, pa := orgHubSrv(t)
	q := &recQuota{}
	srv.Quota = q

	body := []byte("shared content two devices both have")
	sum := sha256.Sum256(body)
	key := "blobs/" + hex.EncodeToString(sum[:])
	for i := 0; i < 3; i++ {
		rec := doAs(t, h, "PUT", "/api/p/"+pa.ID+"/store/object?key="+key, body, alice)
		if rec.Code != 200 {
			t.Fatalf("push %d: %d %s", i, rec.Code, rec.Body)
		}
	}
	var charged int64
	for _, u := range q.usage {
		charged += u.bytes
	}
	if charged != int64(len(body)) {
		t.Errorf("charged %d for three pushes of one %d-byte blob, want %d",
			charged, len(body), len(body))
	}
}

// capQuota is the managed provider in miniature: a share-link counter fed by
// RecordEgress and enforced by CheckRead, and a sync counter nothing checks.
type capQuota struct {
	UnlimitedQuota
	mu         sync.Mutex
	cap        int64
	egress     int64
	syncEgress int64
}

func (q *capQuota) CheckRead(_ string, b int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.egress+b > q.cap {
		return fmt.Errorf("share link transfer limit reached for this month")
	}
	return nil
}

func (q *capQuota) RecordEgress(_ string, b int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.egress += b
}

func (q *capQuota) RecordSyncEgress(_ string, b int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.syncEgress += b
}

// The share-link transfer cap is a cap on the PUBLIC. A teammate's device
// pulling the project through /store/* is not an audience — but the sync
// proxy used to report its bytes to RecordEgress too, into the counter
// CheckRead enforces, so a team's own syncing spent the monthly allowance
// and every share link in the org answered "This link has exceeded its
// transfer limit" to people who had downloaded nothing. Sync is still
// measured, on its own meter.
func TestQuotaSyncPullSpendsNoShareEgress(t *testing.T) {
	h, srv, alice, _, pa := orgHubSrv(t)
	q := &capQuota{cap: 64 << 10}
	srv.Quota = q

	note := []byte("# shared\n\nthe one file the public reads\n")
	if rec := doAs(t, h, "PUT", "/api/p/"+pa.ID+"/upload/content?path=note.md", note, alice); rec.Code != 200 {
		t.Fatalf("upload note: %d %s", rec.Code, rec.Body)
	}
	rec := doAs(t, h, "POST", "/api/p/"+pa.ID+"/shares", map[string]string{"path": "note.md"}, alice)
	var sh struct {
		Token string `json:"token"`
	}
	mustJSON(t, rec, &sh)

	// Far past the cap, and incompressible so no Accept-Encoding can shrink
	// it under: what the devices pull here dwarfs anything a share serves.
	big := incompressible(256 << 10)
	if rec := doAs(t, h, "PUT", "/api/p/"+pa.ID+"/upload/content?path=assets/big.bin", big, alice); rec.Code != 200 {
		t.Fatalf("upload big: %d %s", rec.Code, rec.Body)
	}
	sum := sha256.Sum256(big)
	for dev := 0; dev < 3; dev++ {
		rec := doAs(t, h, "GET", "/api/p/"+pa.ID+"/store/object?key=blobs/"+hex.EncodeToString(sum[:]), nil, alice)
		if rec.Code != 200 || rec.Body.Len() != len(big) {
			t.Fatalf("device %d pull: %d, %d bytes", dev, rec.Code, rec.Body.Len())
		}
	}

	rec = do(t, h, "GET", "/s/"+sh.Token, nil)
	if rec.Code != 200 {
		t.Fatalf("share link after teammates synced: %d %s, want 200", rec.Code, rec.Body)
	}
	// The share itself is still metered, and it is the only thing that was.
	if q.egress != int64(rec.Body.Len()) {
		t.Fatalf("RecordEgress total = %d, want exactly the %d bytes the share served", q.egress, rec.Body.Len())
	}
	if want := int64(3 * len(big)); q.syncEgress != want {
		t.Fatalf("RecordSyncEgress total = %d, want the %d bytes three devices pulled", q.syncEgress, want)
	}
}

type blockingUsageQuota struct {
	UnlimitedQuota
	mu        sync.Mutex
	cap       int64
	used      int64
	entered   chan struct{}
	enterOnce sync.Once
	release   chan struct{}
}

func (q *blockingUsageQuota) CheckWrite(_ string, b int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.used+b > q.cap {
		return fmt.Errorf("storage quota exceeded")
	}
	return nil
}

func (q *blockingUsageQuota) RecordUsage(_ string, b int64) {
	q.enterOnce.Do(func() { close(q.entered) })
	<-q.release
	q.mu.Lock()
	q.used += b
	q.mu.Unlock()
}

func TestReconcileGrantsKeepsReservationUntilRecordUsageCompletes(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	defer srv.Close(context.Background())

	_, v, err := srv.projectVolume(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	rs, ok := v.source.(*RemoteSource)
	if !ok {
		t.Fatalf("source = %T, want *RemoteSource", v.source)
	}
	key := "blobs/" + strings.Repeat("c", 64)
	if err := rs.Backend.Put(context.Background(), key, strings.NewReader("payload"), 7); err != nil {
		t.Fatal(err)
	}

	q := &blockingUsageQuota{cap: 100, entered: make(chan struct{}), release: make(chan struct{})}
	srv.Quota = q
	org := srv.orgOf(p.ID)
	if err := srv.reserveIfFits(p.ID, org, key, 80, time.Minute); err != nil {
		t.Fatalf("initial reserveIfFits: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.reconcileGrants(context.Background(), p.ID, rs.Backend)
	}()

	select {
	case <-q.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for reconcileGrants to enter RecordUsage")
	}

	if got := srv.reservedBytes(org); got != 80 {
		close(q.release)
		<-done
		t.Fatalf("reservedBytes while settling = %d, want 80", got)
	}
	if err := srv.reserveIfFits(p.ID, org, "sync-push/concurrent", 30, time.Minute); err == nil {
		close(q.release)
		<-done
		t.Fatal("concurrent reserveIfFits(30) succeeded while 80 bytes were settling under 100-byte cap")
	}
	if srv.claimGrant(p.ID, key) {
		close(q.release)
		<-done
		t.Fatal("claimGrant succeeded on a grant already settling in reconcileGrants")
	}

	srv.resMu.Lock()
	genWhileSettling := srv.resGen
	srv.resMu.Unlock()

	close(q.release)
	<-done

	srv.resMu.Lock()
	genAfter := srv.resGen
	srv.resMu.Unlock()
	if genAfter <= genWhileSettling {
		t.Fatalf("resGen did not advance on grant retirement: before=%d after=%d", genWhileSettling, genAfter)
	}
	if got := srv.reservedBytes(org); got != 0 {
		t.Fatalf("reservedBytes after RecordUsage = %d, want 0", got)
	}
	if err := srv.reserveIfFits(p.ID, org, "sync-push/over", 30, time.Minute); err == nil {
		t.Fatal("reserveIfFits(30) succeeded after 80 bytes billed against 100-byte cap")
	}
	if err := srv.reserveIfFits(p.ID, org, "sync-push/fits", 20, time.Minute); err != nil {
		t.Fatalf("reserveIfFits(20) failed under remaining headroom: %v", err)
	}
}
