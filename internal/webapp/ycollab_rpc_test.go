package webapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/reearth/ygo/crdt"
	"github.com/runbear-io/beardrive/internal/remote"
)

func connectTestRedisPair(t *testing.T) (*miniredis.Miniredis, *Server, *Server, Project) {
	t.Helper()
	mr := miniredis.RunT(t)
	a, b, p := newHubPair(t)
	for _, s := range []*Server{a, b} {
		s.Collab.Redis = mr.Addr()
		if err := s.ConnectCollab(context.Background()); err != nil {
			t.Fatalf("ConnectCollab: %v", err)
		}
	}
	return mr, a, b, p
}

func openHolderRoomWithLease(t *testing.T, a *Server, p Project, path, body string) (string, string) {
	t.Helper()
	if body != "" {
		rec := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+path, body, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("putContent: %d %s", rec.Code, rec.Body)
		}
	}
	room := p.ID + "/" + path
	if err := openVia(a, room); err != nil {
		t.Fatalf("openVia: %v", err)
	}
	a.rooms().writer(room, coEditor)
	if !a.holdLease(context.Background(), room) {
		t.Fatal("expected A to acquire room lease")
	}
	var out struct {
		SHA string `json:"sha"`
	}
	rec := syncAs(t, a.Handler(), p.ID, path, map[string]any{"peek": true})
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("initial peek: %d %s", rec.Code, rec.Body)
	}
	return room, out.SHA
}

func TestYCollabColdBRPCRoutesSyncPeekConfirmShrinkAndRenderWithoutOpeningRoom(t *testing.T) {
	_, a, b, p := connectTestRedisPair(t)
	var err error
	b.Reads, err = OpenReadLedger(filepath.Join(t.TempDir(), "reads.json"), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Reads.Close() })
	bh := b.Handler()

	const mdPath = "notes/rpc.md"
	bigBody := "---\ntitle: Spec\n---\n" + strings.Repeat("alpha beta gamma delta line\n", 40)
	room, origSHA := openHolderRoomWithLease(t, a, p, mdPath, bigBody)
	leaveA := a.rooms().enter(room)
	defer leaveA()

	// 1. Cold-B peek must answer from A without opening/seeding a local room on B.
	peekReq := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath+"&render=1", bytes.NewReader([]byte(`{"peek":true}`)))
	peekReq = withUser(peekReq, coEditor)
	peekRec := httptest.NewRecorder()
	bh.ServeHTTP(peekRec, peekReq)
	if peekRec.Code != http.StatusOK {
		t.Fatalf("cold-B peek: %d %s", peekRec.Code, peekRec.Body)
	}
	var peekResp struct {
		OK     bool           `json:"ok"`
		SHA    string         `json:"sha"`
		Text   string         `json:"text"`
		Update string         `json:"update"`
		Render map[string]any `json:"render"`
	}
	if err := json.Unmarshal(peekRec.Body.Bytes(), &peekResp); err != nil {
		t.Fatal(err)
	}
	if !peekResp.OK || peekResp.Text != bigBody || peekResp.SHA != origSHA || peekResp.Update == "" {
		t.Fatalf("unexpected peekResp: %+v", peekResp)
	}
	if peekResp.Render != nil {
		t.Fatalf("peek must not emit inline render or record reads, got %+v", peekResp.Render)
	}
	if _, _, heldB := b.rooms().get(room); heldB {
		t.Fatal("cold-B peek unexpectedly opened local room on B")
	}
	if heat := b.Reads.Heat(p.ID, "", time.Time{}); heat[mdPath].Human != 0 {
		t.Fatalf("peek must not record human read, got %+v", heat[mdPath])
	}

	// 2. Cross-instance sharp shrink without confirm_shrink returns 422; B still never opens room.
	const finalMD = "---\ntitle: Done\n---\n# Tiny\nhi\n"
	shrinkPayload, _ := json.Marshal(map[string]any{
		"base":      origSHA,
		"base_text": bigBody,
		"text":      finalMD,
	})
	rec422 := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath+"&render=1", bytes.NewReader(shrinkPayload))
		r = withUser(r, coEditor)
		w := httptest.NewRecorder()
		bh.ServeHTTP(w, r)
		return w
	}()
	if rec422.Code != http.StatusUnprocessableEntity {
		t.Fatalf("cold-B unconfirmed shrink = %d %s, want 422", rec422.Code, rec422.Body)
	}
	if _, _, heldB := b.rooms().get(room); heldB {
		t.Fatal("cold-B 422 unexpectedly opened local room on B")
	}

	// 3. Cold-B Done with confirm_shrink: true + ?render=1 writes durably via A,
	//    returns inline render matching GET /render (with sha), and records read once on B.
	donePayload, _ := json.Marshal(map[string]any{
		"base":           origSHA,
		"base_text":      bigBody,
		"text":           finalMD,
		"confirm_shrink": true,
	})
	doneReq := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath+"&render=1", bytes.NewReader(donePayload))
	doneReq = withUser(doneReq, coEditor)
	doneRec := httptest.NewRecorder()
	bh.ServeHTTP(doneRec, doneReq)
	if doneRec.Code != http.StatusOK {
		t.Fatalf("cold-B Done+render: %d %s", doneRec.Code, doneRec.Body)
	}
	var doneResp struct {
		OK      bool           `json:"ok"`
		SHA     string         `json:"sha"`
		Text    string         `json:"text"`
		Receipt string         `json:"receipt"`
		Render  map[string]any `json:"render"`
	}
	if err := json.Unmarshal(doneRec.Body.Bytes(), &doneResp); err != nil {
		t.Fatal(err)
	}
	wantSum := sha256.Sum256([]byte(finalMD))
	wantSHA := hex.EncodeToString(wantSum[:])
	if !doneResp.OK || doneResp.Text != finalMD || doneResp.SHA != wantSHA || doneResp.Receipt == "" {
		t.Fatalf("unexpected cold-B Done response: %+v (wantSHA=%s)", doneResp, wantSHA)
	}
	if _, _, heldB := b.rooms().get(room); heldB {
		t.Fatal("cold-B Done unexpectedly opened local room on B")
	}
	if doneResp.Render == nil || doneResp.Render["sha"] != wantSHA || doneResp.Render["path"] != mdPath {
		t.Fatalf("missing or mismatched inline render: %+v", doneResp.Render)
	}
	if heat := b.Reads.Heat(p.ID, "", time.Time{}); heat[mdPath].Human != 1 {
		t.Fatalf("inline ?render=1 should record 1 human read, got %+v", heat[mdPath])
	}

	// Verify GET /render returns the exact same sha & html structure.
	getRenderReq := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/render?path="+mdPath, nil)
	getRenderReq = withUser(getRenderReq, coEditor)
	getRenderRec := httptest.NewRecorder()
	bh.ServeHTTP(getRenderRec, getRenderReq)
	if getRenderRec.Code != http.StatusOK {
		t.Fatalf("GET /render: %d %s", getRenderRec.Code, getRenderRec.Body)
	}
	var gotRender map[string]any
	if err := json.Unmarshal(getRenderRec.Body.Bytes(), &gotRender); err != nil {
		t.Fatal(err)
	}
	if gotRender["sha"] != wantSHA || gotRender["html"] != doneResp.Render["html"] {
		t.Fatalf("GET /render mismatch vs inline render: got=%v inline=%v", gotRender, doneResp.Render)
	}
}

func TestYCollabColdRoomZeroSubscribersFallsBackImmediately(t *testing.T) {
	prevWait := ycollabSyncDurableWait
	ycollabSyncDurableWait = 5 * time.Second
	t.Cleanup(func() { ycollabSyncDurableWait = prevWait })

	_, _, b, p := connectTestRedisPair(t)
	start := time.Now()
	const path = "cold/new.md"
	rec := syncAs(t, b.Handler(), p.ID, path, map[string]any{
		"base": "", "base_text": "", "text": "hello cold fallback\n",
	})
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("cold fallback sync: %d %s", rec.Code, rec.Body)
	}
	// Publish n==0 must fall back immediately in well under 500ms, never waiting for ack/durable timeouts.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("cold room Publish n==0 fallback took %v, expected immediate local fallback", elapsed)
	}
}

func TestYCollabWarmBFlushRPC(t *testing.T) {
	prevIdle, prevMax := snapshotIdle, snapshotMax
	snapshotIdle, snapshotMax = 5*time.Second, 20*time.Second
	t.Cleanup(func() { snapshotIdle, snapshotMax = prevIdle, prevMax })

	_, a, b, p := connectTestRedisPair(t)
	const path = "notes/warm.md"
	room, origSHA := openHolderRoomWithLease(t, a, p, path, "v0\n")
	leaveA := a.rooms().enter(room)
	defer leaveA()

	// Warm B: open the room on B as well (simulating WS peer on B).
	if err := openVia(b, room); err != nil {
		t.Fatalf("warm openVia B: %v", err)
	}
	b.rooms().writer(room, coEditor)

	// Warm-B sync should flush via Redis Flush RPC quickly without waiting 5s snapshotIdle.
	start := time.Now()
	rec := syncAs(t, b.Handler(), p.ID, path, map[string]any{
		"base": origSHA, "base_text": "v0\n", "text": "T1\n",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("warm-B sync: %d %s", rec.Code, rec.Body)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("warm-B flush RPC took %v, expected fast completion despite 5s snapshotIdle", elapsed)
	}
}

func TestYCollabT1SHAConcurrencyIsolation(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	t.Cleanup(func() { _ = srv.Close(context.Background()) })
	const path = "notes/t1sha.md"
	if rec := putContent(t, srv.Handler(), "/api/p/"+p.ID+"/upload/content?path="+path, "v0\n", ""); rec.Code != http.StatusOK {
		t.Fatalf("putContent: %d %s", rec.Code, rec.Body)
	}
	room := p.ID + "/" + path
	if err := openVia(srv, room); err != nil {
		t.Fatalf("openVia: %v", err)
	}
	srv.rooms().writer(room, coEditor)
	leave := srv.rooms().enter(room)
	defer leave()

	// T1/SHA invariant: inject T2 on doc while snapshotSeam fires for T1 on single-hub srv.
	snapshotSeam = func(r string) {
		if r == room {
			if doc, _, ok := srv.rooms().get(room); ok {
				typeInto(doc, " + T2")
			}
			snapshotSeam = nil
		}
	}
	t.Cleanup(func() { snapshotSeam = nil })

	tmp := crdt.New()
	if curDoc, _, ok := srv.rooms().get(room); ok {
		_ = tmp.ApplyUpdate(curDoc.EncodeStateAsUpdate())
	}
	typeInto(tmp, " [synced-T1]")
	u1 := crdt.EncodeStateAsUpdateV1(tmp, nil)
	recT1 := syncAs(t, srv.Handler(), p.ID, path, map[string]any{
		"update": base64.StdEncoding.EncodeToString(u1),
	})
	if recT1.Code != http.StatusOK {
		t.Fatalf("T1/SHA test sync: %d %s", recT1.Code, recT1.Body)
	}
	var outT1 struct {
		SHA  string `json:"sha"`
		Text string `json:"text"`
	}
	if err := json.Unmarshal(recT1.Body.Bytes(), &outT1); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256([]byte(outT1.Text))
	gotHash := hex.EncodeToString(h[:])
	if gotHash != outT1.SHA {
		t.Fatalf("T1/SHA mismatch! sha256(resp.text)=%s != resp.sha=%s (text=%q)", gotHash, outT1.SHA, outT1.Text)
	}
}

func TestYCollabWatchRoomSuppressesNoOpEchoes(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	room := p.ID + "/echo.md"
	doc := crdt.New()
	srv.rooms().load(room, doc)
	typeInto(doc, "initial")
	state := doc.EncodeStateAsUpdate()
	srv.watchRoom(room, doc)

	// Re-applying already-known full state fires doc.OnUpdate in ygo but must NOT arm pending snapshot timer.
	if err := crdt.ApplyUpdateV1(doc, state, nil); err != nil {
		t.Fatal(err)
	}
	r := srv.rooms()
	r.mu.Lock()
	_, armedNoOp := r.pending[room]
	r.mu.Unlock()
	if armedNoOp {
		t.Fatal("watchRoom armed snapshot timer on no-op CRDT echo")
	}

	// Genuine insert must arm pending snapshot timer.
	typeInto(doc, "!")
	r.mu.Lock()
	_, armedInsert := r.pending[room]
	if p := r.pending[room]; p != nil {
		p.timer.Stop()
		delete(r.pending, room)
	}
	r.mu.Unlock()
	if !armedInsert {
		t.Fatal("watchRoom did not arm snapshot timer on genuine insert")
	}

	// Genuine delete (which does not advance StateVector, only body text) must also arm timer.
	txt := doc.GetText("body")
	doc.Transact(func(tx *crdt.Transaction) {
		txt.Delete(tx, 0, 1)
	}, nil)
	r.mu.Lock()
	_, armedDelete := r.pending[room]
	if p := r.pending[room]; p != nil {
		p.timer.Stop()
		delete(r.pending, room)
	}
	r.mu.Unlock()
	if !armedDelete {
		t.Fatal("watchRoom did not arm snapshot timer on pure deletion")
	}
}

func TestYCollabColdBRPCAckThenTimeoutReturns503WithoutPanic(t *testing.T) {
	_, _, b, p := connectTestRedisPair(t)
	bh := b.Handler()

	const mdPath = "notes/rpc-timeout.md"
	room := p.ID + "/" + mdPath

	// Simulate a remote holder subscribed to the room flush channel that sends ACK
	// immediately and then drops the result until the caller's deadline expires.
	sub := b.collabRedis.Subscribe(context.Background(), flushReqChannelPrefix+room)
	defer sub.Close()
	if _, err := sub.Receive(context.Background()); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	go func() {
		for msg := range sub.Channel() {
			var req collabRPCReq
			if json.Unmarshal([]byte(msg.Payload), &req) == nil && req.ReqID != "" {
				b.publishCollabRPCResp(context.Background(), req.ReqID, collabRPCResp{Kind: "ack"})
				return
			}
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	payload, _ := json.Marshal(map[string]any{
		"base":      "",
		"base_text": "",
		"text":      "timeout test\n",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath, bytes.NewReader(payload)).WithContext(ctx)
	req = withUser(req, coEditor)
	rec := httptest.NewRecorder()
	bh.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("ACK-then-timeout HTTP status = %d %s, want 503", rec.Code, rec.Body)
	}
	var errOut struct {
		Retry bool   `json:"retry"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &errOut); err != nil {
		t.Fatalf("decode 503 body %q: %v", rec.Body.String(), err)
	}
	if !errOut.Retry {
		t.Fatalf("expected retry=true in 503 response, got %+v", errOut)
	}
}

func TestYCollabColdBRPCAckTimeoutFencesDelayedHolder(t *testing.T) {
	origAck := collabRPCAckTimeout
	collabRPCAckTimeout = 20 * time.Millisecond
	t.Cleanup(func() { collabRPCAckTimeout = origAck })

	_, a, b, p := connectTestRedisPair(t)
	bh := b.Handler()

	// Part 1: ACK delayed past timeout -> Cold-B wins "local" claim and runs local fallback,
	// then delayed holder runs handleCollabRPC and is fenced cleanly (no duplicate edit).
	const path1 = "notes/ack-fence-1.md"
	room1, sha1 := openHolderRoomWithLease(t, a, p, path1, "seed\n")
	leaveA := a.rooms().enter(room1)
	defer leaveA()

	// Replace A's flush subscription with a delayed spy forwarding into a.handleCollabRPC
	// so the RPC message arrives >20ms after Cold-B timed out waiting for ACK.
	a.setFlushSub(room1, false)
	sub1 := a.collabRedis.Subscribe(context.Background(), flushReqChannelPrefix+room1)
	defer sub1.Close()
	if _, err := sub1.Receive(context.Background()); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	capturedCh := make(chan collabRPCReq, 1)
	go func() {
		for msg := range sub1.Channel() {
			var req collabRPCReq
			if json.Unmarshal([]byte(msg.Payload), &req) == nil && req.ReqID != "" {
				capturedCh <- req
				return
			}
		}
	}()

	const targetText = "seed\nonce\n"
	p1Body, _ := json.Marshal(map[string]any{
		"base":      sha1,
		"base_text": "seed\n",
		"text":      targetText,
	})
	req1 := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+path1, bytes.NewReader(p1Body))
	req1 = withUser(req1, coEditor)
	rec1 := httptest.NewRecorder()
	bh.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("Cold-B local fallback after ACK timeout failed: %d %s", rec1.Code, rec1.Body)
	}

	// Now replay the delayed delivery on A: claim "local" already exists, so A must NOT apply.
	delayedReq := <-capturedCh
	a.handleCollabRPC(context.Background(), room1, delayedReq)

	// Drain any pending snapshot on A just in case, then inspect stored content on A and doc text.
	if err := a.ydocs().CloseRoom(room1, false); err != nil {
		t.Fatalf("close room: %v", err)
	}
	stored, _, found, err := a.roomBytes(context.Background(), room1)
	if err != nil || !found {
		t.Fatalf("roomBytes: found=%v err=%v", found, err)
	}
	if string(stored) != targetText {
		t.Fatalf("duplicate or corrupted edit after ACK timeout + delayed remote: got %q, want %q", string(stored), targetText)
	}

	// Part 2: Holder already claimed "remote" just before ACK timeout (ACK lost/delayed >20ms) ->
	// Cold-B fails "local" claim and must return retryable 503 instead of executing locally.
	const path2 = "notes/ack-fence-2.md"
	room2 := p.ID + "/" + path2
	recPut := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+path2, "seed2\n", "")
	if recPut.Code != http.StatusOK {
		t.Fatalf("putContent2: %d %s", recPut.Code, recPut.Body)
	}
	sub2 := a.collabRedis.Subscribe(context.Background(), flushReqChannelPrefix+room2)
	defer sub2.Close()
	if _, err := sub2.Receive(context.Background()); err != nil {
		t.Fatalf("subscribe2: %v", err)
	}
	go func() {
		for msg := range sub2.Channel() {
			var req collabRPCReq
			if json.Unmarshal([]byte(msg.Payload), &req) == nil && req.ReqID != "" {
				// Simulate holder claiming execution right before ACK timeout without delivering ACK in time.
				_, _ = a.claimCollabRPC(context.Background(), req.ReqID, "remote")
				return
			}
		}
	}()

	p2Body, _ := json.Marshal(map[string]any{
		"base":      "",
		"base_text": "seed2\n",
		"text":      "seed2\ntwice?\n",
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+path2, bytes.NewReader(p2Body))
	req2 = withUser(req2, coEditor)
	rec2 := httptest.NewRecorder()
	bh.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("claimed-by-remote ACK timeout status = %d %s, want 503", rec2.Code, rec2.Body)
	}
}

type publishErrHook struct{}

func (publishErrHook) DialHook(next goredis.DialHook) goredis.DialHook { return next }
func (publishErrHook) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		err := next(ctx, cmd)
		if cmd.Name() == "publish" && len(cmd.Args()) > 1 {
			if ch, ok := cmd.Args()[1].(string); ok && strings.HasPrefix(ch, flushReqChannelPrefix) {
				return errors.New("simulated reply read failure after PUBLISH")
			}
		}
		return err
	}
}
func (publishErrHook) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}

func TestYCollabColdBRPCPublishErrorFencesAgainstRemoteExecution(t *testing.T) {
	mr, a, b, p := connectTestRedisPair(t)
	bh := b.Handler()

	// Use a dedicated Redis client for b.collabRedis with the hook installed before
	// first use so AddHook never races with Relay.runSubscriber's PubSub init.
	oldRedis := b.collabRedis
	hookClient := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	hookClient.AddHook(publishErrHook{})
	b.collabRedis = hookClient
	t.Cleanup(func() {
		b.collabRedis = oldRedis
		_ = hookClient.Close()
	})

	const mdPath = "notes/pub-err-fence.md"
	room, origSHA := openHolderRoomWithLease(t, a, p, mdPath, "seed\n")
	leaveA := a.rooms().enter(room)
	defer leaveA()

	// Part A: deliver normally to A (which wins "remote" before B calls tryClaimLocal, or vice versa).
	// Either way, B must NEVER duplicate the edit, and if A won "remote", B returns 503 retry=true.
	const targetText = "seed\nonce\n"
	body, _ := json.Marshal(map[string]any{
		"base":      origSHA,
		"base_text": "seed\n",
		"text":      targetText,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath, bytes.NewReader(body))
	req = withUser(req, coEditor)
	rec := httptest.NewRecorder()
	bh.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("PUBLISH-error fenced sync status = %d %s, want 200 or 503", rec.Code, rec.Body)
	}

	// Deterministic delayed-delivery check: pause A's sub so B gets Publish err FIRST,
	// wins "local" fallback, and THEN delayed A invokes handleCollabRPC -> must be fenced out.
	const mdPath2 = "notes/pub-err-fence-2.md"
	room2, origSHA2 := openHolderRoomWithLease(t, a, p, mdPath2, "seed2\n")
	leaveA2 := a.rooms().enter(room2)
	defer leaveA2()
	a.setFlushSub(room2, false)
	sub2 := a.collabRedis.Subscribe(context.Background(), flushReqChannelPrefix+room2)
	defer sub2.Close()
	if _, err := sub2.Receive(context.Background()); err != nil {
		t.Fatalf("subscribe2: %v", err)
	}
	captured := make(chan collabRPCReq, 1)
	go func() {
		for msg := range sub2.Channel() {
			var r collabRPCReq
			if json.Unmarshal([]byte(msg.Payload), &r) == nil && r.ReqID != "" {
				captured <- r
				return
			}
		}
	}()

	const target2 = "seed2\nonce\n"
	body2, _ := json.Marshal(map[string]any{
		"base":      origSHA2,
		"base_text": "seed2\n",
		"text":      target2,
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath2, bytes.NewReader(body2))
	req2 = withUser(req2, coEditor)
	rec2 := httptest.NewRecorder()
	bh.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("Publish-err local claim fallback status = %d %s, want 200", rec2.Code, rec2.Body)
	}
	a.handleCollabRPC(context.Background(), room2, <-captured)
	if err := a.ydocs().CloseRoom(room2, false); err != nil {
		t.Fatalf("CloseRoom2: %v", err)
	}
	stored, _, found, err := a.roomBytes(context.Background(), room2)
	if err != nil || !found {
		t.Fatalf("roomBytes2: found=%v err=%v", found, err)
	}
	if string(stored) != target2 {
		t.Fatalf("duplicate edit on PUBLISH error + delayed holder: got %q, want %q", string(stored), target2)
	}
}

func TestYCollabColdBRPCTwoSubscribersMissThenDelayedHolderExecution(t *testing.T) {
	_, a, b, p := connectTestRedisPair(t)
	bh := b.Handler()

	// Case 1: Old holder emits "miss" before delayed new holder runs -> Cold-B wins "local"
	// fallback, so delayed new holder is fenced out and edit applies once.
	const path1 = "notes/two-sub-1.md"
	room1, sha1 := openHolderRoomWithLease(t, a, p, path1, "start1\n")
	leaveA1 := a.rooms().enter(room1)
	defer leaveA1()
	a.setFlushSub(room1, false)

	subOld1 := a.collabRedis.Subscribe(context.Background(), flushReqChannelPrefix+room1)
	defer subOld1.Close()
	if _, err := subOld1.Receive(context.Background()); err != nil {
		t.Fatalf("subOld1: %v", err)
	}
	delayed1 := make(chan collabRPCReq, 1)
	go func() {
		for msg := range subOld1.Channel() {
			var r collabRPCReq
			if json.Unmarshal([]byte(msg.Payload), &r) == nil && r.ReqID != "" {
				// Stale holder immediately responds "miss".
				a.publishCollabRPCResp(context.Background(), r.ReqID, collabRPCResp{Kind: "miss"})
				delayed1 <- r
				return
			}
		}
	}()

	const target1 = "start1\nend1\n"
	body1, _ := json.Marshal(map[string]any{
		"base":      sha1,
		"base_text": "start1\n",
		"text":      target1,
	})
	req1 := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+path1, bytes.NewReader(body1))
	req1 = withUser(req1, coEditor)
	rec1 := httptest.NewRecorder()
	bh.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("two-sub local fallback status = %d %s, want 200", rec1.Code, rec1.Body)
	}
	a.handleCollabRPC(context.Background(), room1, <-delayed1)
	if err := a.ydocs().CloseRoom(room1, false); err != nil {
		t.Fatalf("CloseRoom1: %v", err)
	}
	stored1, _, found1, err := a.roomBytes(context.Background(), room1)
	if err != nil || !found1 || string(stored1) != target1 {
		t.Fatalf("two-sub miss+delayed holder: got %q (found=%v err=%v), want %q", string(stored1), found1, err, target1)
	}

	// Case 2: Two subscribers — stale holder emits "miss" first while new holder claims
	// "remote" and completes slightly later -> Cold-B ignores stale "miss", awaits new
	// holder's result, returns 200 OK, and applies once.
	const path2 = "notes/two-sub-2.md"
	room2, sha2 := openHolderRoomWithLease(t, a, p, path2, "start2\n")
	leaveA2 := a.rooms().enter(room2)
	defer leaveA2()
	a.setFlushSub(room2, false)

	subOld2 := a.collabRedis.Subscribe(context.Background(), flushReqChannelPrefix+room2)
	defer subOld2.Close()
	if _, err := subOld2.Receive(context.Background()); err != nil {
		t.Fatalf("subOld2: %v", err)
	}
	go func() {
		for msg := range subOld2.Channel() {
			var r collabRPCReq
			if json.Unmarshal([]byte(msg.Payload), &r) == nil && r.ReqID != "" {
				// New holder wins "remote" claim BEFORE stale holder emits "miss".
				won, cerr := a.claimCollabRPC(context.Background(), r.ReqID, "remote")
				if cerr != nil || !won {
					return
				}
				a.publishCollabRPCResp(context.Background(), r.ReqID, collabRPCResp{Kind: "miss"})
				time.Sleep(15 * time.Millisecond)
				// Simulate new holder finishing remote sync and publishing result (without needing separate Ack arrival first).
				out := a.applyYCollabSyncToDoc(context.Background(), room2, p.ID, path2, coEditor, nil, r.Base, *r.BaseText, r.Text, nil, false, false)
				wroteSha, dText, _, _ := a.syncDurableWithMeta(context.Background(), room2, out.text, out.synced, false, coEditor)
				a.publishCollabRPCResp(context.Background(), r.ReqID, collabRPCResp{
					Kind:   "result",
					Status: http.StatusOK,
					SHA:    wroteSha,
					Text:   dText,
				})
				return
			}
		}
	}()

	const target2 = "start2\nend2\n"
	body2, _ := json.Marshal(map[string]any{
		"base":      sha2,
		"base_text": "start2\n",
		"text":      target2,
	})
	req2 := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+path2, bytes.NewReader(body2))
	req2 = withUser(req2, coEditor)
	rec2 := httptest.NewRecorder()
	bh.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("two-sub miss-before-remote-result status = %d %s, want 200", rec2.Code, rec2.Body)
	}
	if _, _, heldB := b.rooms().get(room2); heldB {
		t.Fatal("B opened local room despite remote subscriber claiming RPC")
	}
}

func TestYCollabEmptyDocumentDurableTextMatchesSHAOnConcurrentRoomEdit(t *testing.T) {
	_, a, b, p := connectTestRedisPair(t)
	ah := a.Handler()
	bh := b.Handler()

	// Case 1: Holder sync clears file to "" (confirm_shrink: true) and room is mutated
	// right after durable proof before assembling the HTTP response.
	const pathLocal = "notes/empty-local.md"
	roomLocal, shaLocal := openHolderRoomWithLease(t, a, p, pathLocal, "non-empty content before clear\n")
	leaveLocal := a.rooms().enter(roomLocal)
	defer leaveLocal()

	// Case 2: Cold-B Redis RPC sync clears file on remote holder A to "" with concurrent room mutation.
	const pathRPC = "notes/empty-rpc.md"
	roomRPC, shaRPC := openHolderRoomWithLease(t, a, p, pathRPC, "non-empty content before rpc clear\n")
	leaveRPC := a.rooms().enter(roomRPC)
	defer leaveRPC()

	origHook := testAfterSyncDurableHook
	t.Cleanup(func() { testAfterSyncDurableHook = origHook })
	testAfterSyncDurableHook = func(r string) {
		doc, _, ok := a.rooms().get(r)
		if ok {
			typeInto(doc, "concurrent-unflushed-edit\n")
		}
	}

	assertEmptyMatchesSHA := func(label string, h http.Handler, path, baseSHA, baseText string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"base":           baseSHA,
			"base_text":      baseText,
			"text":           "",
			"confirm_shrink": true,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+path, bytes.NewReader(payload))
		req = withUser(req, coEditor)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status = %d %s", label, rec.Code, rec.Body)
		}
		var out struct {
			SHA  string `json:"sha"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s: decode: %v", label, err)
		}
		sum := sha256.Sum256([]byte(out.Text))
		gotHash := hex.EncodeToString(sum[:])
		if gotHash != out.SHA || out.Text != "" {
			t.Fatalf("%s: empty durable text/SHA mismatch! text=%q sha256(text)=%s resp.sha=%s", label, out.Text, gotHash, out.SHA)
		}
	}

	assertEmptyMatchesSHA("local-holder", ah, pathLocal, shaLocal, "non-empty content before clear\n")
	assertEmptyMatchesSHA("cold-b-rpc", bh, pathRPC, shaRPC, "non-empty content before rpc clear\n")
}

type ycollabCountBackend struct {
	remote.Backend
	blobPuts     atomic.Int64
	ydocBodyPuts atomic.Int64
	ydocHeadPuts atomic.Int64
	ydocHeadGets atomic.Int64
}

func (b *ycollabCountBackend) countPut(key string) {
	switch {
	case strings.Contains(key, "/blobs/"):
		b.blobPuts.Add(1)
	case strings.Contains(key, "/ydoc/head/"):
		b.ydocHeadPuts.Add(1)
	case strings.Contains(key, "/ydoc/"):
		b.ydocBodyPuts.Add(1)
	}
}

func (b *ycollabCountBackend) Put(ctx context.Context, key string, r io.Reader, size int64) error {
	b.countPut(key)
	return b.Backend.Put(ctx, key, r, size)
}

func (b *ycollabCountBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if strings.Contains(key, "/ydoc/head/") {
		b.ydocHeadGets.Add(1)
	}
	return b.Backend.Get(ctx, key)
}

func (b *ycollabCountBackend) GetVersioned(ctx context.Context, key string) (io.ReadCloser, remote.Version, error) {
	if strings.Contains(key, "/ydoc/head/") {
		b.ydocHeadGets.Add(1)
	}
	if cp, ok := b.Backend.(remote.ConditionalPutter); ok {
		return cp.GetVersioned(ctx, key)
	}
	rc, err := b.Backend.Get(ctx, key)
	return rc, "1", err
}

func (b *ycollabCountBackend) PutIf(ctx context.Context, key string, r io.Reader, size int64, expect remote.Version) (remote.Version, error) {
	b.countPut(key)
	if cp, ok := b.Backend.(remote.ConditionalPutter); ok {
		return cp.PutIf(ctx, key, r, size, expect)
	}
	return "1", b.Backend.Put(ctx, key, r, size)
}

func TestYCollabSnapshotWritesHistoryOnceInParallelAndUsesSQLHead(t *testing.T) {
	_, a, b, p := connectTestRedisPair(t)
	cb := &ycollabCountBackend{Backend: a.Root}
	a.Root = cb
	// Reset project volumes so projectVolume picks up the counting wrapper.
	a.volsMu.Lock()
	delete(a.vols, p.ID)
	a.volsMu.Unlock()

	const mdPath = "notes/single-history.md"
	room, sha0 := openHolderRoomWithLease(t, a, p, mdPath, "seed\n")
	leaveA := a.rooms().enter(room)
	defer leaveA()

	cb.blobPuts.Store(0)
	cb.ydocBodyPuts.Store(0)
	cb.ydocHeadPuts.Store(0)
	cb.ydocHeadGets.Store(0)

	bh := b.Handler()
	payload, _ := json.Marshal(map[string]any{
		"base":      sha0,
		"base_text": "seed\n",
		"text":      "seed\nsingle write\n",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath+"&render=1", bytes.NewReader(payload))
	req = withUser(req, coEditor)
	rec := httptest.NewRecorder()
	bh.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync status = %d %s", rec.Code, rec.Body)
	}
	if got := cb.ydocBodyPuts.Load(); got != 1 {
		t.Fatalf("ydoc/<sha> PUT count = %d, want 1 (no duplicate storeRoomHistory)", got)
	}
	if got := cb.ydocHeadPuts.Load(); got != 0 {
		t.Fatalf("ydoc/head/ PUT count = %d, want 0 (stored in SQL ydoc_heads)", got)
	}
	if got := cb.ydocHeadGets.Load(); got != 0 {
		t.Fatalf("ydoc/head/ GET count = %d, want 0 (curSha == base skipped + SQL ydoc_heads)", got)
	}
}

func TestYCollabKeepLeaseEagerAcquireEnablesImmediateColdBRPC(t *testing.T) {
	_, a, b, p := connectTestRedisPair(t)
	prevTTL := leaseTTL
	leaseTTL = 30 * time.Second // ticker interval = 10s; only eager acquire can succeed within 1s
	t.Cleanup(func() { leaseTTL = prevTTL })

	const mdPath = "notes/eager-lease.md"
	rec := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+mdPath, "initial\n", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("seed putContent: %d %s", rec.Code, rec.Body)
	}
	var seedOut struct {
		Sha string `json:"sha"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &seedOut)

	room := p.ID + "/" + mdPath
	a.rooms().writer(room, coEditor)
	if err := openVia(a, room); err != nil {
		t.Fatalf("openVia: %v", err)
	}
	leaveA := a.rooms().enter(room)
	defer leaveA()

	deadline := time.Now().Add(2 * time.Second)
	for !a.holdsLease(room) && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if !a.holdsLease(room) {
		t.Fatal("keepLease did not eagerly acquire room lease before first 10s ticker")
	}

	// Cold-B must now succeed immediately via Redis RPC against A.
	payload, _ := json.Marshal(map[string]any{
		"base":      seedOut.Sha,
		"base_text": "initial\n",
		"text":      "initial\neager\n",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/ycollab/sync?path="+mdPath, bytes.NewReader(payload))
	req = withUser(req, coEditor)
	rec2 := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("Cold-B sync after eager lease = %d %s", rec2.Code, rec2.Body)
	}
	if _, _, heldB := b.rooms().get(room); heldB {
		t.Fatal("Cold-B opened local room instead of forwarding via Redis RPC")
	}
}

func TestYCollabColdBRestoreRemoteFoldAndInlineText(t *testing.T) {
	_, a, b, p := connectTestRedisPair(t)
	const mdPath = "notes/restore-rpc.md"

	// Commit v1, then open holder room on A and overwrite with v2 so A holds live room at v2.
	rec1 := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+mdPath, "v1 text\n", "")
	if rec1.Code != http.StatusOK {
		t.Fatalf("put v1: %d %s", rec1.Code, rec1.Body)
	}
	var out1 struct {
		Sha string `json:"sha"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &out1)

	_, sha2 := openHolderRoomWithLease(t, a, p, mdPath, "v2 text\n")
	if sha2 == out1.Sha {
		t.Fatalf("expected distinct shas for v1 and v2")
	}

	// Restore to v1 via Cold-B with ?text=1: Cold-B must fold A's live room remotely and return inline text.
	reqBody, _ := json.Marshal(map[string]string{"path": mdPath, "sha": out1.Sha})
	req := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/restore?text=1", bytes.NewReader(reqBody))
	req = withUser(req, coEditor)
	rec := httptest.NewRecorder()
	b.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Cold-B restore?text=1 = %d %s", rec.Code, rec.Body)
	}
	var res map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res["folded"] != true {
		t.Fatalf("expected folded=true via remote fold RPC, got %+v", res)
	}
	if res["blob"] != out1.Sha {
		t.Fatalf("expected blob=%q, got %+v", out1.Sha, res)
	}
	if res["head_blob"] != out1.Sha {
		t.Fatalf("expected head_blob=%q, got %+v", out1.Sha, res)
	}
	if res["text"] != "v1 text\n" {
		t.Fatalf("expected inline restored text, got %+v", res)
	}

	// Binary file restored with ?text=1 must omit text field.
	const binPath = "assets/bin.dat"
	bin1 := []byte{0x00, 0x01, 0x02, 0xff}
	recB1 := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+binPath, string(bin1), "")
	if recB1.Code != http.StatusOK {
		t.Fatalf("put bin1: %d %s", recB1.Code, recB1.Body)
	}
	var outB1 struct {
		Sha string `json:"sha"`
	}
	_ = json.Unmarshal(recB1.Body.Bytes(), &outB1)
	recB2 := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+binPath, "non-binary overwrite\n", "")
	if recB2.Code != http.StatusOK {
		t.Fatalf("put bin2: %d %s", recB2.Code, recB2.Body)
	}
	reqBinBody, _ := json.Marshal(map[string]string{"path": binPath, "sha": outB1.Sha})
	reqBin := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/restore?text=1", bytes.NewReader(reqBinBody))
	reqBin = withUser(reqBin, coEditor)
	recBin := httptest.NewRecorder()
	b.Handler().ServeHTTP(recBin, reqBin)
	if recBin.Code != http.StatusOK {
		t.Fatalf("binary restore?text=1 = %d %s", recBin.Code, recBin.Body)
	}
	var resBin map[string]any
	_ = json.Unmarshal(recBin.Body.Bytes(), &resBin)
	if _, hasText := resBin["text"]; hasText {
		t.Fatalf("expected binary restore?text=1 to omit text field, got %+v", resBin)
	}
}

func TestYCollabStaleConflictDoesNotOverwriteExistingHistory(t *testing.T) {
	_, a, _, p := connectTestRedisPair(t)
	cb := &ycollabCountBackend{Backend: a.Root}
	a.Root = cb
	a.volsMu.Lock()
	delete(a.vols, p.ID)
	a.volsMu.Unlock()

	const mdPath = "notes/cas-history.md"
	rec1 := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+mdPath, "v1\n", "")
	if rec1.Code != http.StatusOK {
		t.Fatalf("put v1: %d %s", rec1.Code, rec1.Body)
	}
	var out1 struct {
		Sha string `json:"sha"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &out1)

	// Open room at v1, then advance head externally to v2 (totally different line so 3-way merge won't resolve silently or just overwrite line 1 differently).
	rec2 := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+mdPath, "conflicting-v2\n", out1.Sha)
	if rec2.Code != http.StatusOK {
		t.Fatalf("put v2: %d %s", rec2.Code, rec2.Body)
	}

	// Pre-populate ydoc/<shaTarget> with existing authoritative history for the target text.
	targetText := "conflicting-v1-branch\n"
	targetSum := sha256.Sum256([]byte(targetText))
	targetSha := hex.EncodeToString(targetSum[:])
	sentinel := []byte("authoritative-ydoc-history-sentinel")
	be, ok := a.projectBackend(p.ID)
	if !ok {
		t.Fatal("missing project backend")
	}
	if err := be.Put(context.Background(), historyKey(targetSha), bytes.NewReader(sentinel), int64(len(sentinel))); err != nil {
		t.Fatalf("seed history sentinel: %v", err)
	}

	cb.ydocBodyPuts.Store(0)
	// Stale snapshot write anchored on out1.Sha while current head is conflicting-v2: CAS fails and parks copy instead.
	w := a.putAsWithState(context.Background(), coEditor, p.ID, mdPath, targetText, out1.Sha, &snapshotPutState{})
	if w.code == http.StatusOK {
		t.Fatalf("expected CAS conflict on stale snapshot, got 200")
	}
	if got := cb.ydocBodyPuts.Load(); got != 0 {
		t.Fatalf("stale CAS-rejected upload performed %d ydoc/<blob> PUTs, want 0", got)
	}
	rc, err := be.Get(context.Background(), historyKey(targetSha))
	if err != nil {
		t.Fatalf("get ydoc/<blob>: %v", err)
	}
	defer rc.Close()
	gotSentinel, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotSentinel, sentinel) {
		t.Fatalf("existing ydoc/%s was modified: got %q, want %q", targetSha, gotSentinel, sentinel)
	}
}

func TestYCollabKeepLeaseWakesImmediatelyOnWriterUpgrade(t *testing.T) {
	_, a, b, p := connectTestRedisPair(t)
	prevTTL := leaseTTL
	leaseTTL = 30 * time.Second
	t.Cleanup(func() { leaseTTL = prevTTL })

	const mdPath = "notes/ro-to-rw.md"
	rec := putContent(t, a.Handler(), "/api/p/"+p.ID+"/upload/content?path="+mdPath, "initial\n", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("seed putContent: %d %s", rec.Code, rec.Body)
	}
	room := p.ID + "/" + mdPath
	// Open the room with a read-only viewer (no writer Email).
	a.rooms().writer(room, User{})
	if err := openVia(a, room); err != nil {
		t.Fatalf("openVia: %v", err)
	}
	leaveA := a.rooms().enter(room)
	defer leaveA()

	time.Sleep(80 * time.Millisecond)
	if a.holdsLease(room) {
		t.Fatal("read-only viewer must not claim lease")
	}

	// Upgrading the room to a writable editor must wake keepLease immediately (far below 10s ticker).
	a.rooms().writer(room, coEditor)
	deadline := time.Now().Add(2 * time.Second)
	for !a.holdsLease(room) && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if !a.holdsLease(room) {
		t.Fatal("keepLease did not wake immediately when writable editor joined")
	}

	// Simulate dangling lease after doc unload, then Close() must still release it so B can acquire immediately.
	a.rooms().drop(room)
	if !a.holdsLease(room) {
		t.Fatal("expected dangling lease before Close")
	}
	if err := a.Close(context.Background()); err != nil {
		t.Fatalf("Server.Close: %v", err)
	}
	if a.holdsLease(room) {
		t.Fatal("Server.Close left dangling lease behind")
	}
	b.rooms().writer(room, coEditor)
	if !b.holdLease(context.Background(), room) {
		t.Fatal("server B could not acquire lease released by server A Close")
	}
}
