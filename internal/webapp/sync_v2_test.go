package webapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

// jsonlToSyncPushBody converts JSONL op lines into a /sync/push JSON payload
// using json.RawMessage so exact field spellings and controls survive intact.
// Non-object / invalid JSON lines are passed through raw so 400 validation
// tests continue exercising the decoder boundary.
func jsonlToSyncPushBody(raw string) []byte {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []byte(`{"ops":[]}`)
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var items []json.RawMessage
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "{") || !json.Valid([]byte(line)) {
			return []byte(raw)
		}
		items = append(items, json.RawMessage(line))
	}
	if len(items) == 0 {
		return []byte(`{"ops":[]}`)
	}
	b, _ := json.Marshal(struct {
		Ops []json.RawMessage `json:"ops"`
	}{Ops: items})
	return b
}

func pushSyncRaw(t *testing.T, h http.Handler, project, dev string, rawBody []byte, c *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/p/"+project+"/sync/push", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	if dev != "" {
		req.Header.Set("X-Bdrive-Device", dev)
		req.Header.Set("X-Bdrive-Device-Name", "machine-"+dev)
		req.Header.Set("X-Bdrive-Os", "darwin/arm64")
	}
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestSyncV2_LegacyJournalEndpointsReturn426AndHidePrefixes(t *testing.T) {
	h, _, c, p, root := permHubAt(t)
	f := newFakeRemoteAt(t, root+"/"+p.ID)
	f.put("dev-alice", "readme.md", "hello")
	secRegisterDevice(t, h, p.ID, c["alice"], "dev-alice", "Alice Laptop", "darwin")

	base := "/api/p/" + p.ID + "/store/"

	// Legacy journal endpoints fail closed with 426 Upgrade Required for authorized callers.
	for _, tc := range []struct {
		method string
		target string
		body   string
	}{
		{http.MethodGet, base + "object?key=journal/dev-alice.jsonl", ""},
		{http.MethodPut, base + "object?key=journal/dev-alice.jsonl", `{"seq":2}`},
		{http.MethodGet, base + "exists?key=journal/dev-alice.jsonl", ""},
		{http.MethodPost, base + "append?key=journal/dev-alice.jsonl&prev_size=0", `{"seq":2}`},
	} {
		rec := secfx4Store(t, h, tc.method, tc.target, tc.body, c["alice"], "dev-alice")
		if rec.Code != http.StatusUpgradeRequired {
			t.Errorf("%s %s: status = %d, want 426 (%s)", tc.method, tc.target, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "brew upgrade beardrive") {
			t.Errorf("%s %s: body missing upgrade guidance: %q", tc.method, tc.target, rec.Body.String())
		}
	}

	// Authorization still runs before 426: anonymous or cross-org callers never see 426.
	if rec := doAs(t, h, http.MethodGet, base+"object?key=journal/dev-alice.jsonl", nil, nil); rec.Code != http.StatusUnauthorized && rec.Code != http.StatusNotFound {
		t.Errorf("unauthenticated journal GET = %d, want 401/404", rec.Code)
	}
	if rec := secfx4Store(t, h, http.MethodGet, base+"object?key=journal/dev-alice.jsonl", "", c["dave"], "dev-dave"); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Errorf("cross-org journal GET = %d, want 403/404 (must never return 426)", rec.Code)
	}

	// /store/list hides journal/ and archive/ prefixes while keeping blobs/.
	if rec := secfx4Store(t, h, http.MethodGet, base+"list", "", c["alice"], "dev-alice"); rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	} else {
		body := rec.Body.String()
		if strings.Contains(body, "journal/") || strings.Contains(body, "archive/") {
			t.Fatalf("/store/list leaked journal/ or archive/: %s", body)
		}
		if !strings.Contains(body, "blobs/") {
			t.Fatalf("/store/list omitted blobs/: %s", body)
		}
	}
	if rec := secfx4Store(t, h, http.MethodGet, base+"list?prefix=journal/", "", c["alice"], "dev-alice"); rec.Code != http.StatusUpgradeRequired {
		t.Fatalf("/store/list?prefix=journal/ = %d %s, want 426 Upgrade Required", rec.Code, rec.Body)
	}
	if rec := secfx4Store(t, h, http.MethodGet, base+"list?prefix=archive/", "", c["alice"], "dev-alice"); rec.Code != http.StatusBadRequest {
		t.Fatalf("/store/list?prefix=archive/ = %d %s, want 400", rec.Code, rec.Body)
	}
}

func TestSyncV2_PushContractsAndPullPagination(t *testing.T) {
	h, srv, c, p := permHub(t)
	aliceDev := "alice-box-v2"
	bobDev := "bob-box-v2"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")
	secRegisterDevice(t, h, p.ID, c["bob"], bobDev, "Bob Box", "linux")

	// Set a folder rule: secret/ is hidden from bob, readonly/ is read-only for bob.
	// Note: in permHub bob is already an org member with project default write.
	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/folders", map[string]any{"prefix": "secret", "default": "none"}, c["alice"]); rec.Code != 200 {
		t.Fatalf("set secret folder rule: %d %s", rec.Code, rec.Body)
	}
	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/folders", map[string]any{"prefix": "readonly", "default": PermRead}, c["alice"]); rec.Code != 200 {
		t.Fatalf("set readonly folder rule: %d %s", rec.Code, rec.Body)
	}
	_ = srv

	shaA := secfx4Sha("alpha")
	shaB := secfx4Sha("beta")
	now := time.Now().UTC()

	// Alice pushes 3 ops including a Lamport==0 adoption op.
	aliceOps := []journal.Op{
		{Seq: 1, Lamport: 0, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: ".bdriveignore", Blob: shaA, Size: 5, Note: "the project's version of this path was adopted on join"},
		{Seq: 2, Lamport: 1, Time: now.Add(time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "public/a.md", Blob: shaA, Size: 5},
		{Seq: 3, Lamport: 2, Time: now.Add(2 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret/s.md", Blob: shaB, Size: 4},
	}
	body, _ := json.Marshal(syncPushRequest{Ops: aliceOps})
	rec := pushSyncRaw(t, h, p.ID, aliceDev, body, c["alice"])
	if rec.Code != http.StatusOK {
		t.Fatalf("alice push: %d %s", rec.Code, rec.Body)
	}
	if rec.Header().Get("X-Bdrive-Sync") != "2" {
		t.Fatalf("missing X-Bdrive-Sync: 2 header: %v", rec.Header())
	}
	var pushOut struct {
		OK        bool   `json:"ok"`
		Committed int    `json:"committed"`
		Skipped   int    `json:"skipped"`
		Seq       int64  `json:"seq"`
		Rev       int64  `json:"rev"`
		Receipt   string `json:"receipt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pushOut); err != nil || !pushOut.OK || pushOut.Committed != 3 || pushOut.Seq != 3 {
		t.Fatalf("unexpected push response: %s (%v)", rec.Body, err)
	}

	// Idempotent re-push skips all 3 cleanly.
	rec = pushSyncRaw(t, h, p.ID, aliceDev, body, c["alice"])
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent re-push: %d %s", rec.Code, rec.Body)
	}
	var retryOut struct {
		Committed int   `json:"committed"`
		Skipped   int   `json:"skipped"`
		Seq       int64 `json:"seq"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &retryOut)
	if retryOut.Committed != 0 || retryOut.Skipped != 3 {
		t.Fatalf("idempotent re-push = %+v, want committed=0 skipped=3", retryOut)
	}

	// Redefining an already committed slot returns 409 Conflict.
	redefBody, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 2, Lamport: 9, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "public/a.md", Blob: shaB, Size: 4},
	}})
	if rec := pushSyncRaw(t, h, p.ID, aliceDev, redefBody, c["alice"]); rec.Code != http.StatusConflict {
		t.Fatalf("redefine committed slot = %d %s, want 409", rec.Code, rec.Body)
	}

	// Bob cannot push to Alice's device.
	if rec := pushSyncRaw(t, h, p.ID, aliceDev, body, c["bob"]); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign device push = %d %s, want 403", rec.Code, rec.Body)
	}

	// Bob cannot forge Alice's User identity in ops pushed on Bob's own device.
	forgedBody, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: bobDev, User: "alice@x.io", Kind: journal.KindPut, Path: "public/b.md", Blob: shaB, Size: 4},
	}})
	if rec := pushSyncRaw(t, h, p.ID, bobDev, forgedBody, c["bob"]); rec.Code != http.StatusForbidden {
		t.Fatalf("author spoof push = %d %s, want 403", rec.Code, rec.Body)
	}

	// Bob cannot write into read-only folder.
	roBody, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: bobDev, User: "bob@x.io", Kind: journal.KindPut, Path: "readonly/r.md", Blob: shaB, Size: 4},
	}})
	if rec := pushSyncRaw(t, h, p.ID, bobDev, roBody, c["bob"]); rec.Code != http.StatusForbidden {
		t.Fatalf("readonly folder push = %d %s, want 403", rec.Code, rec.Body)
	}

	// Paginated /sync/pull for Alice sees all 3 ops across limit=2 pages.
	rec = secfx4Store(t, h, http.MethodGet, fmt.Sprintf("/api/p/%s/sync/pull?after_seq=0&limit=2", p.ID), "", c["alice"], aliceDev)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice pull page 1: %d %s", rec.Code, rec.Body)
	}
	var p1, p2 struct {
		Ops      []journal.Op `json:"ops"`
		NextSeq  int64        `json:"next_seq"`
		HasMore  bool         `json:"has_more"`
		ScopeTag string       `json:"scope_tag"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &p1); err != nil {
		t.Fatal(err)
	}
	if len(p1.Ops) != 2 || !p1.HasMore || p1.NextSeq != 2 || p1.ScopeTag == "" {
		t.Fatalf("alice page 1 = %+v", p1)
	}
	rec = secfx4Store(t, h, http.MethodGet, fmt.Sprintf("/api/p/%s/sync/pull?after_seq=%d&limit=2", p.ID, p1.NextSeq), "", c["alice"], aliceDev)
	if rec.Code != http.StatusOK {
		t.Fatalf("alice pull page 2: %d %s", rec.Code, rec.Body)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &p2)
	if len(p2.Ops) != 1 || p2.HasMore || p2.NextSeq != 3 || p2.Ops[0].Path != "secret/s.md" {
		t.Fatalf("alice page 2 = %+v", p2)
	}

	// Bob's /sync/pull hides secret/s.md while advancing NextSeq past hidden ops and carrying ScopeTag.
	rec = secfx4Store(t, h, http.MethodGet, fmt.Sprintf("/api/p/%s/sync/pull?after_seq=0&limit=10", p.ID), "", c["bob"], bobDev)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob pull: %d %s", rec.Code, rec.Body)
	}
	var bp struct {
		Ops      []journal.Op `json:"ops"`
		NextSeq  int64        `json:"next_seq"`
		HasMore  bool         `json:"has_more"`
		ScopeTag string       `json:"scope_tag"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &bp)
	if len(bp.Ops) != 2 || bp.HasMore || bp.NextSeq != 3 || bp.ScopeTag == "" {
		t.Fatalf("bob pull = %+v", bp)
	}
	for _, op := range bp.Ops {
		if strings.HasPrefix(op.Path, "secret/") {
			t.Fatalf("bob pull leaked hidden path %q", op.Path)
		}
	}
}

type appAuthWrapper struct {
	AuthProvider
}

func (a appAuthWrapper) Authenticate(r *http.Request) (User, bool) {
	if appPrincipal := r.Header.Get("X-Test-App"); appPrincipal != "" {
		return User{ID: appPrincipal, Email: appPrincipal, Name: "sync-bot"}, true
	}
	return a.AuthProvider.Authenticate(r)
}

func TestSyncV2_AppPrincipalHonoredGrantsAndLargePushFrame(t *testing.T) {
	_, srv, c, p, _ := permHubAt(t)
	srv.Auth = appAuthWrapper{AuthProvider: srv.Auth}
	apps, err := OpenAppDB(filepath.Join(t.TempDir(), "apps.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv.Apps = apps
	h := srv.Handler()

	secRegisterDevice(t, h, p.ID, c["alice"], "dev-alice", "Alice", "darwin")
	app, err := apps.Create(p.Org, "sync-bot", "alice@x.io")
	if err != nil {
		t.Fatal(err)
	}
	appPrincipal := "app:" + app.ID
	if err := srv.Projects.SetPermBy(p.ID, appPrincipal, PermWrite, "alice@x.io"); err != nil {
		t.Fatal(err)
	}
	if err := srv.Projects.SetAppFolder(p.ID, AppFolderGrant{
		Prefix: "locked/",
		App:    appPrincipal,
		Level:  PermNone,
		By:     "alice@x.io",
	}); err != nil {
		t.Fatal(err)
	}
	appDev := "app-dev-01"
	if err := srv.Devices.Bind(appPrincipal, DeviceInfo{ID: appDev, Name: "bot", OS: "linux/amd64"}, nil); err != nil {
		t.Fatal(err)
	}

	// Verify p.Folders is empty so ONLY honoredGrants restricts the app principal.
	if gotP, _ := srv.Projects.Get(p.ID); len(gotP.Folders) != 0 {
		t.Fatalf("expected p.Folders empty, got %+v", gotP.Folders)
	}

	now := time.Now().UTC()
	shaA := secfx4Sha("alpha")
	callApp := func(method, target string, body []byte) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, bytes.NewReader(body))
		req.Header.Set("X-Test-App", appPrincipal)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Bdrive-Device", appDev)
		req.Header.Set("X-Bdrive-Device-Name", "bot")
		req.Header.Set("X-Bdrive-Os", "linux/amd64")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Allowed path succeeds.
	okBody, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: appDev, Kind: journal.KindPut, Path: "docs/allowed.md", Blob: shaA, Size: 5},
	}})
	if rec := callApp(http.MethodPost, "/api/p/"+p.ID+"/sync/push", okBody); rec.Code != http.StatusOK {
		t.Fatalf("app allowed push = %d %s, want 200", rec.Code, rec.Body)
	}

	// Restricted locked/ path is rejected via honoredGrants despite empty p.Folders.
	denyBody, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: appDev, Kind: journal.KindPut, Path: "locked/secret.md", Blob: shaA, Size: 5},
	}})
	if rec := callApp(http.MethodPost, "/api/p/"+p.ID+"/sync/push", denyBody); rec.Code != http.StatusForbidden {
		t.Fatalf("app restricted push = %d %s, want 403", rec.Code, rec.Body)
	}

	// Alice pushes to locked/secret.md; app /sync/pull must hide it.
	aliceBody, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 1, Lamport: 3, Time: now.Add(2 * time.Second), Device: "dev-alice", User: "alice@x.io", Kind: journal.KindPut, Path: "locked/secret.md", Blob: shaA, Size: 5},
	}})
	if rec := pushSyncRaw(t, h, p.ID, "dev-alice", aliceBody, c["alice"]); rec.Code != http.StatusOK {
		t.Fatalf("alice locked push = %d %s", rec.Code, rec.Body)
	}
	pullRec := callApp(http.MethodGet, "/api/p/"+p.ID+"/sync/pull?after_seq=0&limit=50", nil)
	if pullRec.Code != http.StatusOK {
		t.Fatalf("app pull = %d %s", pullRec.Code, pullRec.Body)
	}
	var appPull struct {
		Ops []journal.Op `json:"ops"`
	}
	if err := json.Unmarshal(pullRec.Body.Bytes(), &appPull); err != nil {
		t.Fatal(err)
	}
	for _, op := range appPull.Ops {
		if strings.HasPrefix(op.Path, "locked/") {
			t.Fatalf("app /sync/pull leaked hidden path %q", op.Path)
		}
	}

	// Large sync/push (> eventPathLimit distinct paths) emits ev.More=true, empty ev.Files, and <= maxRelayFrame.
	sub, ok := srv.events().subscribe(p.ID, "")
	if !ok {
		t.Fatal("subscribe failed")
	}
	defer srv.events().unsubscribe(p.ID, sub)
	nPaths := eventPathLimit + 5
	bigOps := make([]journal.Op, nPaths)
	for i := range bigOps {
		bigOps[i] = journal.Op{
			Seq:     int64(i + 2),
			Lamport: int64(i + 10),
			Time:    now.Add(time.Duration(i+10) * time.Second),
			Device:  "dev-alice",
			User:    "alice@x.io",
			Kind:    journal.KindPut,
			Path:    fmt.Sprintf("bulk/file-%03d.md", i),
			Blob:    shaA,
			Size:    5,
		}
	}
	bigBody, _ := json.Marshal(syncPushRequest{Ops: bigOps})
	if rec := pushSyncRaw(t, h, p.ID, "dev-alice", bigBody, c["alice"]); rec.Code != http.StatusOK {
		t.Fatalf("large push = %d %s", rec.Code, rec.Body)
	}
	var frame []byte
	select {
	case frame = <-sub.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for change event after large sync/push")
	}
	if len(frame) > maxRelayFrame {
		t.Fatalf("relay frame size = %d > maxRelayFrame (%d)", len(frame), maxRelayFrame)
	}
	var gotEv changeEvent
	if err := json.Unmarshal(frame, &gotEv); err != nil {
		t.Fatal(err)
	}
	if !gotEv.More || len(gotEv.Files) != 0 {
		t.Fatalf("expected truncated frame (More=true, Files=[]), got More=%v len(Files)=%d", gotEv.More, len(gotEv.Files))
	}
}

func TestBoundaryB_LegacyPerms1CompatOverOpStore(t *testing.T) {
	h, srv, c, p, root := permHubAt(t)
	aliceDev := "dev-compat-a"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Compat", "darwin")

	callCompat := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.AddCookie(c["alice"])
		req.Header.Set("X-Bdrive-Device", aliceDev)
		req.Header.Set(remote.PermsCapability, "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	sha1 := shaOf("compat-v1")
	sha2 := shaOf("compat-v2")
	sha3 := shaOf("compat-v3")
	op1 := journal.Op{Seq: 1, Lamport: 1, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "notes/a.md", Blob: sha1, Size: 9}
	line1, err := json.Marshal(op1)
	if err != nil {
		t.Fatal(err)
	}
	line1NL := string(line1) + "\n"

	// 1. Initial POST /store/append with X-Bdrive-Perms: 1 succeeds without writing GCS/file journal objects.
	base := "/api/p/" + p.ID + "/store/"
	if rec := callCompat(http.MethodPost, base+"append?key=journal/"+aliceDev+".jsonl&prev_size=0&prev_sha256=", line1NL); rec.Code != http.StatusOK {
		t.Fatalf("initial compat append = %d %s", rec.Code, rec.Body)
	} else if rec.Header().Get("X-Bdrive-Receipt") == "" {
		t.Fatalf("expected X-Bdrive-Receipt header on compat append, got %v", rec.Header())
	}

	// Verify zero journal files created on underlying storage backend.
	be, err := remote.Open(context.Background(), "file://"+root+"/"+p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if objs, err := be.List(context.Background(), "journal/"); err != nil || len(objs) != 0 {
		t.Fatalf("underlying storage must not hold new journal/ objects under S2, got objs=%+v err=%v", objs, err)
	}

	// 2. List & Exists & Get full + tail 0-byte hit.
	listRec := callCompat(http.MethodGet, base+"list?prefix=journal/", "")
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), `"journal/`+aliceDev+`.jsonl"`) {
		t.Fatalf("compat journal list = %d %s", listRec.Code, listRec.Body)
	}
	existsRec := callCompat(http.MethodGet, base+"exists?key=journal/"+aliceDev+".jsonl", "")
	if existsRec.Code != http.StatusOK || !strings.Contains(existsRec.Body.String(), `"exists":true`) {
		t.Fatalf("compat journal exists = %d %s", existsRec.Code, existsRec.Body)
	}
	get1 := callCompat(http.MethodGet, base+"object?key=journal/"+aliceDev+".jsonl", "")
	if get1.Code != http.StatusOK || get1.Body.String() == "" {
		t.Fatalf("compat journal get = %d %q", get1.Code, get1.Body.String())
	}
	sum1 := fmt.Sprintf("%x", sha256.Sum256(get1.Body.Bytes()))
	off1 := get1.Body.Len()

	// Exact head offset+sha256 -> 0 bytes + X-Bdrive-Tail-Offset header.
	getTail0 := callCompat(http.MethodGet, fmt.Sprintf("%sobject?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", base, aliceDev, off1, sum1), "")
	if getTail0.Code != http.StatusOK || getTail0.Body.Len() != 0 || getTail0.Header().Get("X-Bdrive-Tail-Offset") != fmt.Sprint(off1) {
		t.Fatalf("tail hit got code=%d len=%d hdr=%q", getTail0.Code, getTail0.Body.Len(), getTail0.Header().Get("X-Bdrive-Tail-Offset"))
	}

	// 3. Gapped append (Seq 3 when maxSeq is 1) -> 409 Conflict; sequential append (Seq 2) -> 200 OK.
	op2 := journal.Op{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "notes/b.md", Blob: sha2, Size: 9}
	op3 := journal.Op{Seq: 3, Lamport: 3, Time: now.Add(2 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "notes/c.md", Blob: sha3, Size: 9}
	b2, _ := json.Marshal(op2)
	b3, _ := json.Marshal(op3)

	if rec := callCompat(http.MethodPost, fmt.Sprintf("%sappend?key=journal/%s.jsonl&prev_size=999&prev_sha256=deadbeef", base, aliceDev), string(b3)+"\n"); rec.Code != http.StatusConflict {
		t.Fatalf("gapped compat append = %d %s, want 409", rec.Code, rec.Body)
	}
	if rec := callCompat(http.MethodPost, fmt.Sprintf("%sappend?key=journal/%s.jsonl&prev_size=%d&prev_sha256=%s", base, aliceDev, off1, sum1), string(b2)+"\n"); rec.Code != http.StatusOK {
		t.Fatalf("seq-2 compat append = %d %s", rec.Code, rec.Body)
	}

	// Interior offset+prefix_sha256 streams ONLY op2!
	getInterior := callCompat(http.MethodGet, fmt.Sprintf("%sobject?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", base, aliceDev, off1, sum1), "")
	if getInterior.Code != http.StatusOK || getInterior.Header().Get("X-Bdrive-Tail-Offset") != fmt.Sprint(off1) ||
		strings.Contains(getInterior.Body.String(), "notes/a.md") || !strings.Contains(getInterior.Body.String(), "notes/b.md") {
		t.Fatalf("interior tail stream got code=%d hdr=%q body=%s", getInterior.Code, getInterior.Header().Get("X-Bdrive-Tail-Offset"), getInterior.Body.String())
	}

	// 4. Full PUT append-only check: truncated PUT dropping op2 returns 409 Conflict; full PUT adding op3 succeeds and is visible on /sync/pull.
	if rec := callCompat(http.MethodPut, base+"object?key=journal/"+aliceDev+".jsonl", line1NL); rec.Code != http.StatusConflict {
		t.Fatalf("truncated compat PUT = %d %s, want 409", rec.Code, rec.Body)
	}
	fullBody := line1NL + string(b2) + "\n" + string(b3) + "\n"
	if rec := callCompat(http.MethodPut, base+"object?key=journal/"+aliceDev+".jsonl", fullBody); rec.Code != http.StatusOK {
		t.Fatalf("full compat PUT = %d %s", rec.Code, rec.Body)
	}
	pullRec := callCompat(http.MethodGet, "/api/p/"+p.ID+"/sync/pull?after_seq=0", "")
	if pullRec.Code != http.StatusOK || !strings.Contains(pullRec.Body.String(), "notes/c.md") {
		t.Fatalf("sync/pull missing compat PUT op3: %d %s", pullRec.Code, pullRec.Body)
	}
	_ = srv
}

func TestS2ExistingFileEditAndRoomFileAvoidFullSnapshotLoad(t *testing.T) {
	_, b, p, _ := newRYOWHubPair(t)
	base := "/api/p/" + p.ID

	if rec := b.call(t, "PUT", base+"/upload/content?path=doc.md", []byte("v1\n"), nil); rec.Code != http.StatusOK {
		t.Fatalf("create doc.md: %d %s", rec.Code, rec.Body)
	}

	_, vol, err := b.s.projectVolume(p.ID)
	if err != nil {
		t.Fatal(err)
	}
	vol.mu.Lock()
	vol.snap = nil
	genBefore := vol.gen
	vol.mu.Unlock()

	// Updating an existing path via PUT /upload/content must NOT trigger v.current() full snapshot load.
	if rec := b.call(t, "PUT", base+"/upload/content?path=doc.md", []byte("v2\n"), nil); rec.Code != http.StatusOK {
		t.Fatalf("update doc.md: %d %s", rec.Code, rec.Body)
	}

	vol.mu.Lock()
	snapAfterPut, genAfterPut := vol.snap, vol.gen
	vol.mu.Unlock()
	if snapAfterPut != nil || genAfterPut != genBefore {
		t.Fatalf("existing-file PUT triggered full snapshot load: snap=%v gen %d->%d", snapAfterPut != nil, genBefore, genAfterPut)
	}

	// roomFileInfo and freshRoomFile on S2 OpStore must also resolve directly without loading v.current().
	_, fi, found, err := b.s.roomFileInfo(context.Background(), p.ID+"/doc.md")
	if err != nil || !found || fi.Blob != shaOf("v2\n") {
		t.Fatalf("roomFileInfo got found=%v blob=%q err=%v", found, fi.Blob, err)
	}
	body, sha, _, found, err := b.s.freshRoomFile(context.Background(), p.ID+"/doc.md", "stale-sha-triggers-recheck")
	if err != nil || !found || sha != shaOf("v2\n") || string(body) != "v2\n" {
		t.Fatalf("freshRoomFile got found=%v sha=%q body=%q err=%v", found, sha, body, err)
	}

	vol.mu.Lock()
	snapAfterRoom, genAfterRoom := vol.snap, vol.gen
	vol.mu.Unlock()
	if snapAfterRoom != nil || genAfterRoom != genBefore {
		t.Fatalf("roomFileInfo/freshRoomFile triggered full snapshot load: snap=%v gen %d->%d", snapAfterRoom != nil, genBefore, genAfterRoom)
	}
}

type blockingStreamWriter struct {
	rec       *httptest.ResponseRecorder
	started   chan struct{}
	release   <-chan struct{}
	blockOnce sync.Once
}

func (w *blockingStreamWriter) Header() http.Header  { return w.rec.Header() }
func (w *blockingStreamWriter) WriteHeader(code int) { w.rec.WriteHeader(code) }
func (w *blockingStreamWriter) Write(p []byte) (int, error) {
	w.blockOnce.Do(func() {
		close(w.started)
		<-w.release
	})
	return w.rec.Write(p)
}

func TestLegacyLargeJournalStreamBulkhead(t *testing.T) {
	h, srv, c, p, _ := permHubAt(t)
	bigDev := "dev-big-legacy"
	smallDev := "dev-small-legacy"
	secRegisterDevice(t, h, p.ID, c["alice"], bigDev, "Big Compat", "linux")
	secRegisterDevice(t, h, p.ID, c["alice"], smallDev, "Small Compat", "linux")

	callCompat := func(method, target, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		req.AddCookie(c["alice"])
		req.Header.Set("X-Bdrive-Device", smallDev)
		req.Header.Set(remote.PermsCapability, "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	sha1 := shaOf("big-1")
	sha2 := shaOf("big-2")
	opBig1 := journal.Op{Seq: 1, Lamport: 1, Time: now, Device: bigDev, User: "alice@x.io", Kind: journal.KindPut, Path: "big/1.md", Blob: sha1, Size: 5}
	opBig2 := journal.Op{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: bigDev, User: "alice@x.io", Kind: journal.KindPut, Path: "big/2.md", Blob: sha2, Size: 5}
	b1, _ := json.Marshal(opBig1)
	b2, _ := json.Marshal(opBig2)
	bigTail := string(b1) + "\n" + string(b2) + "\n"

	appendBig := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/store/append?key=journal/"+bigDev+".jsonl&prev_size=0&prev_sha256=", strings.NewReader(bigTail))
	appendBig.AddCookie(c["alice"])
	appendBig.Header.Set("X-Bdrive-Device", bigDev)
	appendBig.Header.Set(remote.PermsCapability, "1")
	appendRec := httptest.NewRecorder()
	h.ServeHTTP(appendRec, appendBig)
	if appendRec.Code != http.StatusOK {
		t.Fatalf("seed bigDev append = %d %s", appendRec.Code, appendRec.Body)
	}

	opSmall := journal.Op{Seq: 1, Lamport: 3, Time: now.Add(2 * time.Second), Device: smallDev, User: "alice@x.io", Kind: journal.KindPut, Path: "small/1.md", Blob: sha1, Size: 5}
	bs, _ := json.Marshal(opSmall)
	if rec := callCompat(http.MethodPost, "/api/p/"+p.ID+"/store/append?key=journal/"+smallDev+".jsonl&prev_size=0&prev_sha256=", string(bs)+"\n"); rec.Code != http.StatusOK {
		t.Fatalf("seed smallDev append = %d %s", rec.Code, rec.Body)
	}

	// Capture exact prefix offset/sha256 for opBig1 so we can issue an incremental tail request (afterSeq > 0)
	// while the bulkhead is saturated. Also bump bigDev total_bytes >= largeLegacyJournalBytes in OpStore.
	prefixHash := fmt.Sprintf("%x", sha256.Sum256(append(b1, '\n')))
	prefixLen := len(b1) + 1
	ops := srv.opStore()
	if _, err := ops.w.Exec(`UPDATE journal_dev_heads SET total_bytes = ? WHERE project = ? AND journal_dev = ?`, largeLegacyJournalBytes+1024, p.ID, bigDev); err != nil {
		t.Fatalf("bump journal_dev_heads total_bytes: %v", err)
	}

	// 1. Stalled HTTP network Write on one >= 8 MiB full stream MUST NOT block a second >= 8 MiB full stream,
	// because the large-page limiter is held strictly around SQL page queries and released before streaming bytes.
	started := make(chan struct{})
	releaseWrite := make(chan struct{})
	w1 := &blockingStreamWriter{rec: httptest.NewRecorder(), started: started, release: releaseWrite}
	req1 := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal/"+bigDev+".jsonl", nil)
	req1.AddCookie(c["alice"])
	req1.Header.Set(remote.PermsCapability, "1")
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		h.ServeHTTP(w1, req1)
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(releaseWrite)
		t.Fatal("first large legacy stream did not start")
	}

	reqWhileWriting := callCompat(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal/"+bigDev+".jsonl", "")
	if reqWhileWriting.Code != http.StatusOK || !strings.Contains(reqWhileWriting.Body.String(), "big/2.md") {
		close(releaseWrite)
		t.Fatalf("second large stream blocked on first HTTP writer = %d %s", reqWhileWriting.Code, reqWhileWriting.Body)
	}
	close(releaseWrite)
	select {
	case <-done1:
	case <-time.After(3 * time.Second):
		t.Fatal("first large stream did not finish after write release")
	}
	if w1.rec.Code != http.StatusOK || !strings.Contains(w1.rec.Body.String(), "big/2.md") {
		t.Fatalf("first large stream = %d %s", w1.rec.Code, w1.rec.Body)
	}

	// 2. While the SQL-page bulkhead is held by an active >= 8 MiB page query:
	//    - Another >= 8 MiB afterSeq==0 request waits and aborts cleanly on context deadline with 503.
	//    - Small (< 8 MiB) journals and incremental tail streams (afterSeq > 0) bypass the bulkhead cleanly.
	releaseSQL, err := ops.acquireLargePage(context.Background())
	if err != nil {
		t.Fatalf("acquireLargePage: %v", err)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	req2 := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal/"+bigDev+".jsonl", nil).WithContext(ctx2)
	req2.AddCookie(c["alice"])
	req2.Header.Set(remote.PermsCapability, "1")
	rec2 := httptest.NewRecorder()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		h.ServeHTTP(rec2, req2)
	}()
	select {
	case <-done2:
	case <-time.After(3 * time.Second):
		releaseSQL()
		t.Fatal("blocked large legacy stream ignored context deadline")
	}
	if rec2.Code != http.StatusServiceUnavailable {
		releaseSQL()
		t.Fatalf("canceled queued large stream code = %d, want 503", rec2.Code)
	}

	smallRec := callCompat(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal/"+smallDev+".jsonl", "")
	if smallRec.Code != http.StatusOK || !strings.Contains(smallRec.Body.String(), "small/1.md") {
		releaseSQL()
		t.Fatalf("small journal while SQL bulkhead held = %d %s", smallRec.Code, smallRec.Body)
	}
	tailRec := callCompat(http.MethodGet, fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", p.ID, bigDev, prefixLen, prefixHash), "")
	if tailRec.Code != http.StatusOK || !strings.Contains(tailRec.Body.String(), "big/2.md") {
		releaseSQL()
		t.Fatalf("incremental tail stream while SQL bulkhead held = %d %s", tailRec.Code, tailRec.Body)
	}

	releaseSQL()
	afterRelease := callCompat(http.MethodGet, "/api/p/"+p.ID+"/store/object?key=journal/"+bigDev+".jsonl", "")
	if afterRelease.Code != http.StatusOK || !strings.Contains(afterRelease.Body.String(), "big/2.md") {
		t.Fatalf("large stream after bulkhead release = %d %s", afterRelease.Code, afterRelease.Body)
	}
}

func TestCommitOpsLargeLegacyReplayAndTruncate(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatalf("OpenOpStore: %v", err)
	}
	defer ops.Close()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	all := make([]journal.Op, 210)
	for i := range all {
		seq := int64(i + 1)
		all[i] = journal.Op{
			Seq:     seq,
			Lamport: seq,
			Time:    now.Add(time.Duration(i) * time.Millisecond),
			Device:  "legacy-dev",
			User:    "alice@x.io",
			Kind:    journal.KindPut,
			Path:    fmt.Sprintf("dir/f-%03d.md", i),
			Blob:    shaOf(fmt.Sprintf("body-%d", i)),
			Size:    10,
		}
	}

	res1, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:             "p1",
		JournalDev:          "legacy-dev",
		Ops:                 all,
		RequireKeepExisting: true,
	})
	if err != nil {
		t.Fatalf("initial CommitOps: %v", err)
	}
	if len(res1.Committed) != 210 || res1.Skipped != 0 {
		t.Fatalf("initial CommitOps committed=%d skipped=%d, want 210/0", len(res1.Committed), res1.Skipped)
	}

	// Idempotent full-journal replay (with an extra in-batch dup) hits read-pool precheck.
	replayWithDup := append(append([]journal.Op(nil), all...), all[5])
	res2, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:             "p1",
		JournalDev:          "legacy-dev",
		Ops:                 replayWithDup,
		RequireKeepExisting: true,
	})
	if err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if len(res2.Committed) != 0 || res2.Skipped != 211 {
		t.Fatalf("idempotent replay committed=%d skipped=%d, want 0/211", len(res2.Committed), res2.Skipped)
	}

	// Appending one more op on top of full replay commits only seq 211.
	op211 := journal.Op{
		Seq: 211, Lamport: 211, Time: now.Add(time.Second), Device: "legacy-dev",
		User: "alice@x.io", Kind: journal.KindPut, Path: "dir/f-210.md", Blob: shaOf("body-210"), Size: 10,
	}
	with211 := append(append([]journal.Op(nil), all...), op211)
	res3, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:             "p1",
		JournalDev:          "legacy-dev",
		Ops:                 with211,
		RequireKeepExisting: true,
	})
	if err != nil {
		t.Fatalf("append replay: %v", err)
	}
	if len(res3.Committed) != 1 || res3.Committed[0].Seq != 211 || res3.Skipped != 210 {
		t.Fatalf("append replay committed=%+v skipped=%d", res3.Committed, res3.Skipped)
	}

	// Redefining an existing committed slot must return errRedefinesOp.
	redef := append([]journal.Op(nil), with211...)
	redef[100].Blob = shaOf("mutated-slot")
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:             "p1",
		JournalDev:          "legacy-dev",
		Ops:                 redef,
		RequireKeepExisting: true,
	}); !errors.Is(err, errRedefinesOp) {
		t.Fatalf("redefine err = %v, want errRedefinesOp", err)
	}

	// Dropping seq 211 under RequireKeepExisting must return errTruncatesOps.
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:             "p1",
		JournalDev:          "legacy-dev",
		Ops:                 all,
		RequireKeepExisting: true,
	}); !errors.Is(err, errTruncatesOps) {
		t.Fatalf("truncate err = %v, want errTruncatesOps", err)
	}
}

func TestDeviceSeqCoverageFromDevHeads(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatalf("OpenOpStore: %v", err)
	}
	defer ops.Close()

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    "p1",
		JournalDev: "dev-a",
		Ops: []journal.Op{
			{Seq: 1, Lamport: 1, Time: now, Device: "dev-a", Kind: journal.KindPut, Path: "a.md", Blob: shaOf("a1"), Size: 2},
			{Seq: 3, Lamport: 3, Time: now.Add(2 * time.Millisecond), Device: "dev-a", Kind: journal.KindPut, Path: "a.md", Blob: shaOf("a3"), Size: 2},
		},
	}); err != nil {
		t.Fatalf("CommitOps dev-a: %v", err)
	}

	// Out-of-order push on dev-b exercises rebuildDevHeadTx (seq 5 before seq 2).
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    "p1",
		JournalDev: "dev-b",
		Ops: []journal.Op{
			{Seq: 5, Lamport: 5, Time: now, Device: "dev-b", Kind: journal.KindPut, Path: "b.md", Blob: shaOf("b5"), Size: 2},
		},
	}); err != nil {
		t.Fatalf("CommitOps dev-b seq5: %v", err)
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    "p1",
		JournalDev: "dev-b",
		Ops: []journal.Op{
			{Seq: 2, Lamport: 2, Time: now.Add(-time.Millisecond), Device: "dev-b", Kind: journal.KindPut, Path: "b2.md", Blob: shaOf("b2"), Size: 2},
		},
	}); err != nil {
		t.Fatalf("CommitOps dev-b seq2: %v", err)
	}

	cov, err := ops.DeviceSeqCoverage(ctx, "p1")
	if err != nil {
		t.Fatalf("DeviceSeqCoverage: %v", err)
	}
	if cov["dev-a"] != 3 || cov["dev-b"] != 5 || len(cov) != 2 {
		t.Fatalf("cov = %+v, want map[dev-a:3 dev-b:5]", cov)
	}

	// BackfillFromBackend must also populate journal_dev_heads for DeviceSeqCoverage.
	be, err := remote.Open(ctx, "file://"+t.TempDir())
	if err != nil {
		t.Fatalf("remote.Open: %v", err)
	}
	jraw, _ := journal.Marshal([]journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: "dev-c", Kind: journal.KindPut, Path: "c1.md", Blob: shaOf("c1"), Size: 2},
		{Seq: 7, Lamport: 7, Time: now.Add(time.Second), Device: "dev-c", Kind: journal.KindPut, Path: "c7.md", Blob: shaOf("c7"), Size: 2},
	})
	if err := be.Put(ctx, "journal/dev-c.jsonl", bytes.NewReader(jraw), int64(len(jraw))); err != nil {
		t.Fatalf("seed backend journal: %v", err)
	}
	if _, err := ops.BackfillFromBackend(ctx, "p2", be); err != nil {
		t.Fatalf("BackfillFromBackend: %v", err)
	}
	cov2, err := ops.DeviceSeqCoverage(ctx, "p2")
	if err != nil {
		t.Fatalf("DeviceSeqCoverage p2: %v", err)
	}
	if cov2["dev-c"] != 7 {
		t.Fatalf("cov2 = %+v, want dev-c=7", cov2)
	}
}

func TestOpLeaseMutualExclusionAndExpiry(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatalf("OpenOpStore: %v", err)
	}
	defer ops.Close()
	ops.SetMaxConns(1, 2)

	ctx := context.Background()
	owner1 := ops.nextLeaseOwner()
	owner2 := ops.nextLeaseOwner()
	got, err := ops.tryAcquireOpLease(ctx, "dirty:p1", owner1, time.Minute)
	if err != nil || !got {
		t.Fatalf("acquire owner1 got=%v err=%v", got, err)
	}
	got, err = ops.tryAcquireOpLease(ctx, "dirty:p1", owner2, time.Minute)
	if err != nil || got {
		t.Fatalf("contending owner2 got=%v err=%v, want false", got, err)
	}
	ops.releaseOpLease("dirty:p1", owner1)
	got, err = ops.tryAcquireOpLease(ctx, "dirty:p1", owner2, 20*time.Millisecond)
	if err != nil || !got {
		t.Fatalf("acquire after release got=%v err=%v", got, err)
	}
	time.Sleep(40 * time.Millisecond)
	owner3 := ops.nextLeaseOwner()
	got, err = ops.tryAcquireOpLease(ctx, "dirty:p1", owner3, time.Minute)
	if err != nil || !got {
		t.Fatalf("acquire expired lease got=%v err=%v", got, err)
	}
	ops.releaseOpLease("dirty:p1", owner3)

	// CommitOps must proceed concurrently even while RunDirtyDataPass holds the lease
	// inside fn(batch), proving no s.w writer connection is held across fn.
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    "p1",
		JournalDev: "d1",
		Ops: []journal.Op{
			{Seq: 1, Lamport: 1, Time: now, Device: "d1", Kind: journal.KindPut, Path: "a.md", Blob: shaOf("a"), Size: 1},
		},
	}); err != nil {
		t.Fatalf("seed dirty CommitOps: %v", err)
	}

	inFn := make(chan struct{})
	releaseFn := make(chan struct{})
	passErr := make(chan error, 1)
	go func() {
		_, err := ops.RunDirtyDataPass(ctx, "p1", 10, func(paths []string) ([]string, error) {
			close(inFn)
			<-releaseFn
			return paths, nil
		})
		passErr <- err
	}()
	select {
	case <-inFn:
	case <-time.After(3 * time.Second):
		close(releaseFn)
		t.Fatal("RunDirtyDataPass did not invoke fn")
	}

	commitDone := make(chan error, 1)
	go func() {
		_, cerr := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    "p1",
			JournalDev: "d1",
			Ops: []journal.Op{
				{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: "d1", Kind: journal.KindPut, Path: "b.md", Blob: shaOf("b"), Size: 1},
			},
		})
		commitDone <- cerr
	}()
	select {
	case cerr := <-commitDone:
		if cerr != nil {
			close(releaseFn)
			t.Fatalf("concurrent CommitOps while RunDirtyDataPass held lease: %v", cerr)
		}
	case <-time.After(3 * time.Second):
		close(releaseFn)
		t.Fatal("concurrent CommitOps deadlocked on writer pool held by RunDirtyDataPass")
	}
	close(releaseFn)
	if perr := <-passErr; perr != nil {
		t.Fatalf("RunDirtyDataPass: %v", perr)
	}
}

func TestDataWrotePathsDoesNotDrainUnrelatedBacklog(t *testing.T) {
	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()

	d := newDataHub(t, x)
	d.enable()

	// Clean project stays complete=true after single-file dataWrotePaths write.
	if rec := d.send("PUT", "/api/p/"+d.p.ID+"/upload/content?path=clean-target.json", `{"k":1}`, "alice", nil, 0); rec.Code != http.StatusOK {
		t.Fatalf("put clean-target.json: %d %s", rec.Code, rec.Body)
	}
	ansClean := d.query("alice", map[string]any{"pattern": "clean-target.json", "count": true})
	if ansClean.Count != 1 || !ansClean.Complete {
		t.Fatalf("clean project after dataWrotePaths: count=%d complete=%v, want 1/true", ansClean.Count, ansClean.Complete)
	}

	// Populate 55 unrelated dirty JSON paths whose blobs are absent so they stay
	// in data_dirty even if background dataApplyAsync runs.
	ops := d.srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore on hub")
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	unrelatedOps := make([]journal.Op, 55)
	for i := range unrelatedOps {
		seq := int64(i + 1)
		unrelatedOps[i] = journal.Op{
			Seq:     seq,
			Lamport: seq,
			Time:    now.Add(time.Duration(i) * time.Millisecond),
			Device:  "bulk-dev",
			User:    "alice@x.io",
			Kind:    journal.KindPut,
			Path:    fmt.Sprintf("unrelated/u-%02d.json", i),
			Blob:    shaOf(fmt.Sprintf("missing-blob-%d", i)),
			Size:    8,
		}
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    d.p.ID,
		JournalDev: "bulk-dev",
		Ops:        unrelatedOps,
	}); err != nil {
		t.Fatalf("CommitOps unrelatedOps: %v", err)
	}
	d.srv.dataBehind(d.p.ID)

	// Upload one real file: must index fast without draining unrelated backlog,
	// satisfy RYOW on target.json, and leave HasDirtyData=true / complete=false.
	if rec := d.send("PUT", "/api/p/"+d.p.ID+"/upload/content?path=target.json", `{"k":2}`, "alice", nil, 0); rec.Code != http.StatusOK {
		t.Fatalf("put target.json: %d %s", rec.Code, rec.Body)
	}
	dirty, err := ops.HasDirtyData(ctx, d.p.ID)
	if err != nil || !dirty {
		t.Fatalf("HasDirtyData after target.json save: dirty=%v err=%v, want true", dirty, err)
	}
	ansTarget := d.query("alice", map[string]any{"pattern": "target.json", "count": true})
	if ansTarget.Count != 1 || ansTarget.Complete {
		t.Fatalf("after target.json save with backlog: count=%d complete=%v, want 1/false", ansTarget.Count, ansTarget.Complete)
	}
}

func TestDataWrotePathsDoesNotResurrectDroppedIndexAcrossInstances(t *testing.T) {
	ctx := context.Background()
	fs, err := remote.Open(ctx, "file://"+t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fs.Close() })
	be := &casBackend{Backend: fs, ver: map[string]int{}}

	dbA, err := OpenProjectDB(filepath.Join(t.TempDir(), "projects.json"))
	if err != nil {
		t.Fatal(err)
	}
	p, _, err := dbA.GetOrCreate("proj", "")
	if err != nil {
		t.Fatal(err)
	}
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ops.Close() })

	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.Close() })

	srvA := &Server{
		Root: be, Projects: dbA, Ops: ops, Data: x,
		Device: Identity{ID: "hub-a", Name: "hub-a", Author: "hub-a@test"},
		Upload: UploadConfig{Enabled: true},
	}
	hA := srvA.Handler()
	t.Cleanup(func() {
		srvA.Close(context.Background())
		srvA.rooms().settle()
	})

	srvB := &Server{
		Root: be, Projects: dbA, Ops: ops, Data: x,
		Device: Identity{ID: "hub-b", Name: "hub-b", Author: "hub-b@test"},
		Upload: UploadConfig{Enabled: true},
	}
	hB := srvB.Handler()
	t.Cleanup(func() {
		srvB.Close(context.Background())
		srvB.rooms().settle()
	})

	// Instance A enables Data and writes an indexed document.
	enableReq := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/data", strings.NewReader(`{"enabled":true}`))
	enableRec := httptest.NewRecorder()
	hA.ServeHTTP(enableRec, enableReq)
	if enableRec.Code != http.StatusOK {
		t.Fatalf("enable data on hub A: %d %s", enableRec.Code, enableRec.Body)
	}
	_, epochA, exists, err := x.passFence(ctx, p.ID)
	if err != nil || !exists {
		t.Fatalf("passFence on hub A: exists=%v err=%v", exists, err)
	}

	putReq := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/upload/content?path=doc.json", strings.NewReader(`{"v":1}`))
	putRec := httptest.NewRecorder()
	hA.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("upload doc.json on hub A: %d %s", putRec.Code, putRec.Body)
	}

	// Simulate hub A having already passed dataOn + read epochA just before hub B
	// disables Data and runs dropProject.
	disableReq := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/data", strings.NewReader(`{"enabled":false}`))
	disableRec := httptest.NewRecorder()
	hB.ServeHTTP(disableRec, disableReq)
	if disableRec.Code != http.StatusOK {
		t.Fatalf("disable data on hub B: %d %s", disableRec.Code, disableRec.Body)
	}

	// Now hub A's in-flight write under stale epochA must refuse with errEpochStale
	// and must not resurrect rows in data_items or data_projects.
	fi, found, err := ops.LiveFile(ctx, p.ID, "doc.json")
	if err != nil || !found {
		t.Fatalf("LiveFile doc.json: found=%v err=%v", found, err)
	}
	staleRow := dataRow{
		path: "doc.json", win: winKey(journal.Op{Lamport: fi.Lamport, Time: fi.Time, Device: fi.DeviceID, Seq: fi.Seq, Kind: journal.KindPut, Path: "doc.json", Blob: fi.Blob, Size: fi.Size, Mode: fi.Mode}),
		sha: fi.Blob, changedAt: fi.Time, doc: []byte(`{"v":1}`),
	}
	if _, werr := x.writeForEpoch(ctx, p.ID, epochA, []dataRow{staleRow}); !errors.Is(werr, errEpochStale) {
		t.Fatalf("writeForEpoch after dropProject = %v, want errEpochStale", werr)
	}

	// Also verify neither dataWrotePaths nor background dataPass recreates an active
	// data_projects/data_items state after dropProject's tombstone, even if Projects
	// still had Data=true locally on hub A.
	_ = dbA.SetData(p.ID, true)
	srvA.dataWrotePaths(ctx, p.ID, "doc.json")
	if err := srvA.dataPass(ctx, p.ID, srvA.dataProjectState(p.ID)); err != nil {
		t.Fatalf("dataPass after dropProject tombstone: %v", err)
	}

	if known, kerr := x.known(ctx, p.ID); kerr != nil || len(known) != 0 {
		t.Fatalf("dropped index resurrected items: len=%d err=%v", len(known), kerr)
	}
	if _, _, stillExists, ferr := x.passFence(ctx, p.ID); ferr != nil || stillExists {
		t.Fatalf("dropped data_projects resurrected as active: exists=%v err=%v", stillExists, ferr)
	}

	// Re-enabling Data advances cleanly past the drop tombstone with a new positive epoch,
	// while stale epochA writes still fail with errEpochStale.
	reEnableReq := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/data", strings.NewReader(`{"enabled":true}`))
	reEnableRec := httptest.NewRecorder()
	hB.ServeHTTP(reEnableRec, reEnableReq)
	if reEnableRec.Code != http.StatusOK {
		t.Fatalf("re-enable data on hub B: %d %s", reEnableRec.Code, reEnableRec.Body)
	}
	_, epochB, existsB, err := x.passFence(ctx, p.ID)
	if err != nil || !existsB || epochB <= epochA {
		t.Fatalf("passFence after re-enable: exists=%v epochB=%d epochA=%d err=%v", existsB, epochB, epochA, err)
	}
	if _, werr := x.writeForEpoch(ctx, p.ID, epochA, []dataRow{staleRow}); !errors.Is(werr, errEpochStale) {
		t.Fatalf("stale write after re-enable = %v, want errEpochStale", werr)
	}
}

func TestClearDirtyDataPathsFencedByEpochAcrossReenable(t *testing.T) {
	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()

	d := newDataHub(t, x)
	d.enable()
	ctx := context.Background()
	ops := d.srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore on hub")
	}

	if rec := d.send("PUT", "/api/p/"+d.p.ID+"/upload/content?path=doc.json", `{"v":1}`, "alice", nil, 0); rec.Code != http.StatusOK {
		t.Fatalf("put doc.json: %d %s", rec.Code, rec.Body)
	}
	_, epochA, existsA, err := x.passFence(ctx, d.p.ID)
	if err != nil || !existsA {
		t.Fatalf("passFence A: exists=%v err=%v", existsA, err)
	}
	_, revBefore, err := ops.ProjectState(ctx, d.p.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Another hub disables and immediately re-enables Data (epochB > epochA,
	// queueing doc.json in data_dirty with gen=0 and epoch=epochB).
	if err := x.dropProject(ctx, d.p.ID); err != nil {
		t.Fatal(err)
	}
	if err := x.start(ctx, d.p.ID); err != nil {
		t.Fatal(err)
	}
	_, epochB, existsB, err := x.passFence(ctx, d.p.ID)
	if err != nil || !existsB || epochB <= epochA {
		t.Fatalf("passFence B: exists=%v epochB=%d epochA=%d err=%v", existsB, epochB, epochA, err)
	}
	if err := ops.MarkAllDataFilesDirty(ctx, d.p.ID, epochB); err != nil {
		t.Fatal(err)
	}

	// Now a stalled epochA writer resumes its ClearDirtyDataPaths: MUST NOT erase
	// the new epochB dirty queue entry even though epochB's row has gen=0 <= revBefore.
	if err := ops.ClearDirtyDataPaths(ctx, d.p.ID, []string{"doc.json"}, map[string]int64{"doc.json": revBefore}, epochA); err != nil {
		t.Fatal(err)
	}
	dirty, err := ops.HasDirtyData(ctx, d.p.ID)
	if err != nil || !dirty {
		t.Fatalf("HasDirtyData after stale epochA clear: dirty=%v err=%v, want true", dirty, err)
	}

	// Running the epochB pass restores doc.json cleanly in data_items.
	if err := d.srv.dataPass(ctx, d.p.ID, d.srv.dataProjectState(d.p.ID)); err != nil {
		t.Fatalf("dataPass epochB: %v", err)
	}
	ans := d.query("alice", map[string]any{"pattern": "doc.json", "count": true})
	if ans.Count != 1 || !ans.Complete {
		t.Fatalf("after epochB pass: count=%d complete=%v, want 1/true", ans.Count, ans.Complete)
	}
}

func TestDataPassDoesNotMarkCompleteWhenDirtyLeaseBusy(t *testing.T) {
	prevRetryDelay := dataLeaseRetryDelay
	dataLeaseRetryDelay = 50 * time.Millisecond
	t.Cleanup(func() { dataLeaseRetryDelay = prevRetryDelay })

	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()

	d := newDataHub(t, x)
	d.enable()
	ctx := context.Background()
	ops := d.srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore on hub")
	}

	// Seed a real file and dirty row while complete=0 under a new epochB.
	if rec := d.send("PUT", "/api/p/"+d.p.ID+"/upload/content?path=pending.json", `{"p":1}`, "alice", nil, 0); rec.Code != http.StatusOK {
		t.Fatalf("put pending.json: %d %s", rec.Code, rec.Body)
	}
	if err := x.dropProject(ctx, d.p.ID); err != nil {
		t.Fatal(err)
	}
	if err := x.start(ctx, d.p.ID); err != nil {
		t.Fatal(err)
	}
	_, epoch, _, err := x.passFence(ctx, d.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.MarkAllDataFilesDirty(ctx, d.p.ID, epoch); err != nil {
		t.Fatal(err)
	}

	// Simulate another hub (e.g., stale epoch worker reading blobs) holding dirty:<project>
	// across dataPass; dataPass must not mark complete=true and must schedule a background retry.
	leaseName := "dirty:" + d.p.ID
	holder := ops.nextLeaseOwner()
	got, err := ops.tryAcquireOpLease(ctx, leaseName, holder, time.Minute)
	if err != nil || !got {
		t.Fatalf("acquire test lease: got=%v err=%v", got, err)
	}
	if err := d.srv.dataPass(ctx, d.p.ID, d.srv.dataProjectState(d.p.ID)); err != nil {
		ops.releaseOpLease(leaseName, holder)
		t.Fatalf("dataPass while lease busy: %v", err)
	}
	ansBusy := d.query("alice", map[string]any{"pattern": "pending.json", "count": true})
	if ansBusy.Complete {
		ops.releaseOpLease(leaseName, holder)
		t.Fatalf("index marked complete=true while dirty queue lease held by another worker")
	}

	// Hold the lease across consecutive background retry attempts (> 300ms + 50ms)
	// before releasing so retryScheduled reset before enqueueDataPass is exercised
	// under continuous lease contention.
	time.Sleep(450 * time.Millisecond)

	// Once released (with no subsequent writes!), the scheduled background retry wakes
	// cleanly, indexes pending.json, and raises complete=true automatically.
	ops.releaseOpLease(leaseName, holder)
	deadline := time.Now().Add(5 * time.Second)
	for {
		ansDone := d.query("alice", map[string]any{"pattern": "pending.json", "count": true})
		if ansDone.Count == 1 && ansDone.Complete {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background retry did not complete after lease release: count=%d complete=%v", ansDone.Count, ansDone.Complete)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestQueueDirtyPathsAtomicity(t *testing.T) {
	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()

	d := newDataHub(t, x)
	d.enable()
	ctx := context.Background()
	ops := d.srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore on hub")
	}

	// Seed 600 markdown/json paths (> 500 batch slice) directly in backend + OpStore,
	// then queue atomically and verify every item is indexed with complete=true.
	const total = 600
	now := time.Now().UTC().Truncate(time.Millisecond)
	seedOps := make([]journal.Op, total)
	for i := 0; i < total; i++ {
		body := fmt.Sprintf(`{"idx":%d}`, i)
		blob := shaOf(body)
		rs := d.srv.projectRemote(d.p.ID)
		if err := rs.Backend.Put(ctx, "blobs/"+blob, strings.NewReader(body), int64(len(body))); err != nil {
			t.Fatalf("Put blob %d: %v", i, err)
		}
		seq := int64(i + 1)
		seedOps[i] = journal.Op{
			Seq: seq, Lamport: seq, Time: now.Add(time.Duration(i) * time.Millisecond),
			Device: "bulk-dev-600", User: "alice@x.io", Kind: journal.KindPut,
			Path: fmt.Sprintf("bulk/item-%03d.json", i), Blob: blob, Size: int64(len(body)),
		}
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: d.p.ID, JournalDev: "bulk-dev-600", Ops: seedOps,
	}); err != nil {
		t.Fatalf("CommitOps 600: %v", err)
	}
	if err := x.dropProject(ctx, d.p.ID); err != nil {
		t.Fatal(err)
	}
	if err := x.start(ctx, d.p.ID); err != nil {
		t.Fatal(err)
	}
	_, epoch, _, err := x.passFence(ctx, d.p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := ops.MarkAllDataFilesDirty(ctx, d.p.ID, epoch); err != nil {
		t.Fatalf("MarkAllDataFilesDirty 600: %v", err)
	}
	if err := d.srv.dataPass(ctx, d.p.ID, d.srv.dataProjectState(d.p.ID)); err != nil {
		t.Fatalf("dataPass 600: %v", err)
	}
	ans := d.query("alice", map[string]any{"pattern": "bulk/*.json", "count": true})
	if ans.Count != total || !ans.Complete {
		t.Fatalf("atomic 600 queue: count=%d complete=%v, want %d/true", ans.Count, ans.Complete, total)
	}
}

func TestLegacyJournalStreamCapsAtCompleteLineBoundary(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	ops := srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore")
	}
	ctx := context.Background()
	const dev = "dev-cap"
	now := time.Now().UTC().Truncate(time.Millisecond)
	commitOps := make([]journal.Op, 5)
	for i := range commitOps {
		body := fmt.Sprintf("body-%d-%s", i, strings.Repeat("x", 40))
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		commitOps[i] = journal.Op{
			Seq: int64(i + 1), Lamport: int64(i + 1), Time: now.Add(time.Duration(i) * time.Second),
			Device: dev, User: "alice@x.io", Kind: journal.KindPut,
			Path: fmt.Sprintf("cap/%d.md", i), Blob: sum, Size: int64(len(body)),
		}
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: p.ID, JournalDev: dev, Ops: commitOps,
	}); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}

	// Capture exact canonical bytes by streaming uncapped first.
	var fullBuf bytes.Buffer
	if err := ops.StreamJournalOps(ctx, p.ID, dev, 0, pathFilter{}, func(line []byte) error {
		fullBuf.Write(line)
		return nil
	}); err != nil {
		t.Fatalf("uncapped StreamJournalOps: %v", err)
	}
	fullBytes := fullBuf.Bytes()
	// Pick a cap that falls mid-line inside the 3rd op.
	firstNL := bytes.IndexByte(fullBytes, '\n')
	secondNL := firstNL + 1 + bytes.IndexByte(fullBytes[firstNL+1:], '\n')
	thirdNL := secondNL + 1 + bytes.IndexByte(fullBytes[secondNL+1:], '\n')
	midThirdLine := (secondNL + 1 + thirdNL) / 2

	prevCap := maxLegacyJournalStreamBytes
	maxLegacyJournalStreamBytes = int64(midThirdLine)
	t.Cleanup(func() { maxLegacyJournalStreamBytes = prevCap })

	h := srv.Handler()
	req := func(url string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, url, nil)
		r.Header.Set(remote.PermsCapability, "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Simulate legacy client presenting the truncated mid-line length+hash -> misses FindJournalTail,
	// gets back complete \n-terminated lines <= cap without X-Bdrive-Tail-Offset.
	truncHash := fmt.Sprintf("%x", sha256.Sum256(fullBytes[:midThirdLine]))
	chunk1 := req(fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", p.ID, dev, midThirdLine, truncHash))
	if chunk1.Code != http.StatusOK {
		t.Fatalf("chunk1 code=%d body=%s", chunk1.Code, chunk1.Body.String())
	}
	if chunk1.Header().Get("X-Bdrive-Tail-Offset") != "" {
		t.Fatalf("expected empty tail header on mid-line miss, got %q", chunk1.Header().Get("X-Bdrive-Tail-Offset"))
	}
	b1 := chunk1.Body.Bytes()
	if int64(len(b1)) > maxLegacyJournalStreamBytes || len(b1) == 0 || b1[len(b1)-1] != '\n' {
		t.Fatalf("chunk1 must end on complete newline <= %d bytes, got len=%d", maxLegacyJournalStreamBytes, len(b1))
	}

	// Subsequent requests with exact complete prefix length+hash match FindJournalTail and stream tails cleanly.
	assembled := append([]byte(nil), b1...)
	for len(assembled) < len(fullBytes) {
		pfxHash := fmt.Sprintf("%x", sha256.Sum256(assembled))
		next := req(fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", p.ID, dev, len(assembled), pfxHash))
		if next.Code != http.StatusOK {
			t.Fatalf("tail chunk code=%d body=%s", next.Code, next.Body.String())
		}
		if got := next.Header().Get("X-Bdrive-Tail-Offset"); got != fmt.Sprint(len(assembled)) {
			t.Fatalf("tail header = %q, want %d", got, len(assembled))
		}
		if next.Body.Len() == 0 {
			t.Fatal("tail stopped making progress")
		}
		assembled = append(assembled, next.Body.Bytes()...)
	}
	if !bytes.Equal(assembled, fullBytes) {
		t.Fatalf("assembled journal mismatch: got %d bytes, want %d", len(assembled), len(fullBytes))
	}

	// Un-offsetted Backend.Get preserves full-object semantics even with a small stream cap.
	maxLegacyJournalStreamBytes = 10
	fullGet := req(fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl", p.ID, dev))
	if fullGet.Code != http.StatusOK || !bytes.Equal(fullGet.Body.Bytes(), fullBytes) {
		t.Fatalf("un-offsetted GET must return full object: code=%d len=%d want=%d", fullGet.Code, fullGet.Body.Len(), len(fullBytes))
	}

	// Tail-negotiated requests still emit at least one complete line when cap < line size.
	single := req(fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", p.ID, dev, midThirdLine, truncHash))
	if single.Code != http.StatusOK || !bytes.Equal(single.Body.Bytes(), fullBytes[:firstNL+1]) {
		t.Fatalf("tiny cap must emit 1 full line: code=%d len=%d want=%d", single.Code, single.Body.Len(), firstNL+1)
	}
}

func TestLegacyJournalStreamFilteredMemberTailProgress(t *testing.T) {
	h, srv, p, cookies := readsHub(t)
	ops := srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore")
	}
	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/folders", map[string]any{"prefix": "secret", "default": "none"}, cookies["alice"]); rec.Code != 200 {
		t.Fatalf("put folders: %d %s", rec.Code, rec.Body)
	}

	ctx := context.Background()
	const dev = "dev-filt"
	now := time.Now().UTC().Truncate(time.Millisecond)
	var commitOps []journal.Op
	for i := 1; i <= 8; i++ {
		path := fmt.Sprintf("public/%d.md", i)
		if i%2 == 0 {
			path = fmt.Sprintf("secret/%d.md", i)
		}
		body := fmt.Sprintf("filtered-%d-%s", i, strings.Repeat("y", 40))
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
		commitOps = append(commitOps, journal.Op{
			Seq: int64(i), Lamport: int64(i), Time: now.Add(time.Duration(i) * time.Second),
			Device: dev, User: "alice@x.io", Kind: journal.KindPut,
			Path: path, Blob: sum, Size: int64(len(body)),
		})
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: p.ID, JournalDev: dev, Ops: commitOps,
	}); err != nil {
		t.Fatalf("CommitOps: %v", err)
	}

	pNow, ok := srv.Projects.Get(p.ID)
	if !ok {
		t.Fatal("project not found after folders update")
	}
	bobFilter := pathFilter{project: pNow, email: "bob@x.io", base: PermWrite, on: true}
	var visBuf bytes.Buffer
	if err := ops.StreamJournalOps(ctx, p.ID, dev, 0, bobFilter, func(line []byte) error {
		visBuf.Write(line)
		return nil
	}); err != nil {
		t.Fatalf("StreamJournalOps filtered: %v", err)
	}
	visBytes := visBuf.Bytes()
	if strings.Contains(string(visBytes), "secret/") {
		t.Fatalf("filtered stream unexpectedly contained secret path: %s", visBytes)
	}
	firstNL := bytes.IndexByte(visBytes, '\n')
	secondNL := firstNL + 1 + bytes.IndexByte(visBytes[firstNL+1:], '\n')
	midSecond := (firstNL + 1 + secondNL) / 2

	prevCap := maxLegacyJournalStreamBytes
	maxLegacyJournalStreamBytes = int64(midSecond)
	t.Cleanup(func() { maxLegacyJournalStreamBytes = prevCap })

	reqBob := func(url string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, url, nil)
		r.AddCookie(cookies["bob"])
		r.Header.Set(remote.PermsCapability, "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// Un-offsetted GET preserves full filtered journal even with cap enabled.
	fullBob := reqBob(fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl", p.ID, dev))
	if fullBob.Code != http.StatusOK || !bytes.Equal(fullBob.Body.Bytes(), visBytes) {
		t.Fatalf("un-offsetted filtered GET mismatch: code=%d len=%d want=%d", fullBob.Code, fullBob.Body.Len(), len(visBytes))
	}

	// Truncated mid-line probe on a folder-restricted member recovers cleanly without looping
	// and subsequent offset+prefix_sha256 requests page forward to the full visible journal.
	truncHash := fmt.Sprintf("%x", sha256.Sum256(visBytes[:midSecond]))
	p1 := reqBob(fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", p.ID, dev, midSecond, truncHash))
	if p1.Code != http.StatusOK || p1.Header().Get("X-Bdrive-Tail-Offset") != "" {
		t.Fatalf("filtered chunk1: code=%d tailHdr=%q", p1.Code, p1.Header().Get("X-Bdrive-Tail-Offset"))
	}
	assembled := append([]byte(nil), p1.Body.Bytes()...)
	if len(assembled) == 0 || len(assembled) > midSecond || assembled[len(assembled)-1] != '\n' {
		t.Fatalf("filtered chunk1 bad line boundary len=%d", len(assembled))
	}
	for len(assembled) < len(visBytes) {
		pfxHash := fmt.Sprintf("%x", sha256.Sum256(assembled))
		next := reqBob(fmt.Sprintf("/api/p/%s/store/object?key=journal/%s.jsonl&offset=%d&prefix_sha256=%s", p.ID, dev, len(assembled), pfxHash))
		if next.Code != http.StatusOK {
			t.Fatalf("filtered tail code=%d body=%s", next.Code, next.Body.String())
		}
		if got := next.Header().Get("X-Bdrive-Tail-Offset"); got != fmt.Sprint(len(assembled)) {
			t.Fatalf("filtered tail header = %q, want %d", got, len(assembled))
		}
		if next.Body.Len() == 0 {
			t.Fatal("filtered tail stopped making progress")
		}
		assembled = append(assembled, next.Body.Bytes()...)
	}
	if !bytes.Equal(assembled, visBytes) {
		t.Fatalf("filtered assembled mismatch: got %d want %d", len(assembled), len(visBytes))
	}
}

func TestS2VolumeInvalidateNonBlockingAndReceiptSnapSeq(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	_, v, err := srv.projectVolume(p.ID)
	if err != nil || v == nil {
		t.Fatalf("expected volume: v=%v err=%v", v, err)
	}
	ops := srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore")
	}

	// Holding v.mu across a slow load must not block v.invalidate() on S2.
	v.mu.Lock()
	done := make(chan struct{})
	go func() {
		v.invalidate()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		v.mu.Unlock()
		t.Fatal("v.invalidate() blocked on v.mu under S2")
	}
	v.mu.Unlock()

	// Commit an op and verify snapshotForReceipts updates v.snapSeq/v.snapRev so
	// subsequent snapshotCoveringFresh hits the cache without reloading.
	ctx := context.Background()
	res, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    p.ID,
		JournalDev: "dev-rc",
		Ops: []journal.Op{{
			Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: "dev-rc",
			User: "alice@x.io", Kind: journal.KindPut, Path: "rc.md",
			Blob: fmt.Sprintf("%x", sha256.Sum256([]byte("rc"))), Size: 2,
		}},
	})
	if err != nil {
		t.Fatalf("CommitOps: %v", err)
	}
	snap1, err := v.snapshotForReceipts(ctx, []journalReceipt{{dev: "dev-rc", seq: 1}})
	if err != nil || snap1 == nil {
		t.Fatalf("snapshotForReceipts: snap=%v err=%v", snap1, err)
	}
	v.mu.Lock()
	gotSeq, gotRev := v.snapSeq, v.snapRev
	v.mu.Unlock()
	if gotSeq != res.Seq || gotRev != res.Rev {
		t.Fatalf("after snapshotForReceipts: (snapSeq, snapRev) = (%d, %d), want (%d, %d)", gotSeq, gotRev, res.Seq, res.Rev)
	}
	snap2, stale, err := v.snapshotCoveringFresh(ctx, 0)
	if err != nil || stale || snap2 != snap1 {
		t.Fatalf("expected cache hit reusing snap1: snap2==snap1:%v stale=%v err=%v", snap2 == snap1, stale, err)
	}
}

func TestS2TreeEarly304AndRebuildLoopUpdatesSnapSeq(t *testing.T) {
	h, srv, p, cookies := readsHub(t)
	ops := srv.opStore()
	if ops == nil {
		t.Fatal("expected OpStore")
	}
	_, v, err := srv.projectVolume(p.ID)
	if err != nil || v == nil {
		t.Fatalf("projectVolume: %v", err)
	}
	// Restrict secret folder so alice (admin) and bob (member) get distinct scopeTags.
	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/folders", map[string]any{"prefix": "secret", "default": "none"}, cookies["alice"]); rec.Code != 200 {
		t.Fatalf("put folders: %d %s", rec.Code, rec.Body)
	}
	if rec := doAs(t, h, http.MethodPut, "/api/p/"+p.ID+"/upload/content?path=secret/hidden.md", "hidden", cookies["alice"]); rec.Code != 200 {
		t.Fatalf("put hidden: %d %s", rec.Code, rec.Body)
	}

	reqTree := func(slim bool, etag string, c *http.Cookie) *httptest.ResponseRecorder {
		u := "/api/p/" + p.ID + "/tree"
		if slim {
			u += "?slim=1"
		}
		r := httptest.NewRequest(http.MethodGet, u, nil)
		r.AddCookie(c)
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}

	// 1. Fetch initial ETags for slim=1 (alice), slim=0 (alice), and slim=1 (bob).
	rSlim := reqTree(true, "", cookies["alice"])
	rFull := reqTree(false, "", cookies["alice"])
	rBob := reqTree(true, "", cookies["bob"])
	if rSlim.Code != 200 || rFull.Code != 200 || rBob.Code != 200 {
		t.Fatalf("initial tree fetches: slim=%d full=%d bob=%d", rSlim.Code, rFull.Code, rBob.Code)
	}
	etagSlim := rSlim.Header().Get("ETag")
	etagFull := rFull.Header().Get("ETag")
	etagBob := rBob.Header().Get("ETag")
	if etagSlim == "" || etagSlim == etagFull || etagSlim == etagBob {
		t.Fatalf("expected distinct ETags for slim/full/scope: slim=%q full=%q bob=%q", etagSlim, etagFull, etagBob)
	}

	// 2. Evict in-memory v.snap to simulate cold pod; matching If-None-Match must return 304
	//    WITHOUT rebuilding v.snap.
	v.mu.Lock()
	v.snap = nil
	v.snapSeq, v.snapRev = 0, 0
	v.mu.Unlock()

	r304 := reqTree(true, etagSlim, cookies["alice"])
	if r304.Code != http.StatusNotModified {
		t.Fatalf("expected early 304, got %d %s", r304.Code, r304.Body)
	}
	v.mu.Lock()
	snapAfter304 := v.snap
	v.mu.Unlock()
	if snapAfter304 != nil {
		t.Fatal("early /tree 304 unexpectedly loaded full project snapshot")
	}
	// Wrong-slim ETag must NOT get 304.
	if rMiss := reqTree(false, etagSlim, cookies["alice"]); rMiss.Code != 200 {
		t.Fatalf("slim ETag on full /tree got %d, want 200", rMiss.Code)
	}

	// 3. rebuildLoop (used when refresh > 0) must update v.snapSeq/v.snapRev so
	//    subsequent snapshotCoveringFresh hits cache with zero extra load.
	v.refresh = time.Hour
	done := make(chan struct{})
	v.refreshThen(func() { close(done) })
	<-done
	seq, rev, err := ops.ProjectState(context.Background(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	v.mu.Lock()
	gotSeq, gotRev := v.snapSeq, v.snapRev
	v.mu.Unlock()
	if gotSeq != seq || gotRev != rev {
		t.Fatalf("after rebuildLoop: (snapSeq, snapRev)=(%d,%d), want (%d,%d)", gotSeq, gotRev, seq, rev)
	}
}

type archiveBurstBackend struct {
	remote.Backend
	mu       sync.Mutex
	putCount atomic.Int64
	putBlock chan struct{}
	inPut    chan struct{}
}

func (b *archiveBurstBackend) PutIf(ctx context.Context, key string, r io.Reader, size int64, expect remote.Version) (remote.Version, error) {
	if strings.HasPrefix(key, "archive/ops/") {
		b.putCount.Add(1)
		if b.inPut != nil {
			select {
			case b.inPut <- struct{}{}:
			default:
			}
		}
		if b.putBlock != nil {
			select {
			case <-b.putBlock:
			case <-ctx.Done():
				return remote.VersionAbsent, ctx.Err()
			}
		}
	}
	if cp, ok := b.Backend.(remote.ConditionalPutter); ok {
		return cp.PutIf(ctx, key, r, size, expect)
	}
	return "1", b.Backend.Put(ctx, key, r, size)
}

func (b *archiveBurstBackend) GetVersioned(ctx context.Context, key string) (io.ReadCloser, remote.Version, error) {
	if vb, ok := b.Backend.(remote.ConditionalPutter); ok {
		return vb.GetVersioned(ctx, key)
	}
	rc, err := b.Backend.Get(ctx, key)
	return rc, "1", err
}

func TestScheduleArchiveDebounceAndClose(t *testing.T) {
	prevDeb, prevMax := archiveDebounce, archiveMaxWait
	archiveDebounce = 60 * time.Millisecond
	archiveMaxWait = 300 * time.Millisecond
	t.Cleanup(func() {
		archiveDebounce = prevDeb
		archiveMaxWait = prevMax
	})

	_, srv, p, _ := readsHub(t)
	rs := srv.projectRemote(p.ID)
	if rs == nil {
		t.Fatal("missing RemoteSource")
	}
	wrap := &archiveBurstBackend{
		Backend:  rs.Backend,
		putBlock: make(chan struct{}),
		inPut:    make(chan struct{}, 4),
	}
	ops := srv.opStore()
	ctx := context.Background()
	t0 := time.Now().UTC().Truncate(time.Millisecond)

	// Burst 3 commits + 3 scheduleArchive calls: must coalesce into 1 ArchiveBatch after debounce.
	for i := 1; i <= 3; i++ {
		if _, err := ops.CommitOps(ctx, CommitOpsRequest{
			Project:    p.ID,
			JournalDev: "devA",
			Ops: []journal.Op{{
				Seq: int64(i), Lamport: int64(i), Time: t0.Add(time.Duration(i) * time.Millisecond),
				Device: "devA", Kind: journal.KindPut, Path: "burst.md", Blob: shaOf("v"), Size: 1,
			}},
		}); err != nil {
			t.Fatal(err)
		}
		srv.scheduleArchive(p.ID, wrap)
		time.Sleep(15 * time.Millisecond)
	}

	// ArchiveBatch starts putting first batch and pauses on putBlock.
	select {
	case <-wrap.inPut:
	case <-time.After(2 * time.Second):
		t.Fatal("debounced archive did not trigger")
	}

	// A 4th commit arrives while running: dirty flag must schedule a trailing pass once the running batch finishes.
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project:    p.ID,
		JournalDev: "devA",
		Ops: []journal.Op{{
			Seq: 4, Lamport: 4, Time: t0.Add(10 * time.Millisecond),
			Device: "devA", Kind: journal.KindPut, Path: "tail.md", Blob: shaOf("v"), Size: 1,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	srv.scheduleArchive(p.ID, wrap)
	close(wrap.putBlock)

	// Both batches finish cleanly (2 archive PUTs, not 4).
	deadline := time.Now().Add(2 * time.Second)
	for wrap.putCount.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if got := wrap.putCount.Load(); got != 2 {
		t.Fatalf("archive puts = %d, want 2 (1 coalesced burst + 1 trailing batch)", got)
	}

	// Scheduling again then immediately closing must stop pending timers promptly without hanging bgWG.
	srv.scheduleArchive(p.ID, wrap)
	startClose := time.Now()
	closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Close(closeCtx); err != nil {
		t.Fatalf("Server.Close: %v", err)
	}
	if elapsed := time.Since(startClose); elapsed > 500*time.Millisecond {
		t.Fatalf("Server.Close took %v waiting on pending archive timer", elapsed)
	}
}

type countBlobGetsBackend struct {
	remote.Backend
	blobGets atomic.Int64
}

func (b *countBlobGetsBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if strings.HasPrefix(key, "blobs/") {
		b.blobGets.Add(1)
	}
	return b.Backend.Get(ctx, key)
}

func TestUploadReusesTmpInDataIndex(t *testing.T) {
	x, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()

	d := newDataHub(t, x)
	d.enable()

	// Wrap project backend to count blob GETs after upload.
	rs := d.srv.projectRemote(d.p.ID)
	if rs == nil {
		t.Fatal("missing RemoteSource")
	}
	counter := &countBlobGetsBackend{Backend: rs.Backend}
	rs.Backend = counter

	body := `{"reuse":true}`
	if rec := d.send("PUT", "/api/p/"+d.p.ID+"/upload/content?path=reused.json", body, "alice", nil, 0); rec.Code != http.StatusOK {
		t.Fatalf("put reused.json: %d %s", rec.Code, rec.Body)
	}
	if gets := counter.blobGets.Load(); gets != 0 {
		t.Fatalf("upload+dataWrotePathWithBody issued %d blob GETs, want 0 (reused spooled tmp)", gets)
	}
	ans := d.query("alice", map[string]any{"pattern": "reused.json"})
	if len(ans.Rows) != 1 || !ans.Complete {
		t.Fatalf("expected indexed row without storage re-read, got rows=%d complete=%v", len(ans.Rows), ans.Complete)
	}
}

type boundedSyncQuota struct {
	UnlimitedQuota
	mu           sync.Mutex
	used         int64
	cap          int64
	holdFirst    bool
	firstEntered chan struct{}
	releaseFirst chan struct{}
}

func (q *boundedSyncQuota) CheckWrite(_ string, addedBytes int64) error {
	q.mu.Lock()
	hold := q.holdFirst
	if hold {
		q.holdFirst = false
	}
	used, capBytes := q.used, q.cap
	q.mu.Unlock()
	if hold {
		close(q.firstEntered)
		<-q.releaseFirst
	}
	q.mu.Lock()
	used = q.used
	q.mu.Unlock()
	if used+addedBytes > capBytes {
		return fmt.Errorf("storage limit reached (%d + %d > %d)", used, addedBytes, capBytes)
	}
	return nil
}

func (q *boundedSyncQuota) RecordUsage(_ string, addedBytes int64) {
	q.mu.Lock()
	q.used += addedBytes
	q.mu.Unlock()
}

func TestSyncPushConcurrentQuotaReservationsCannotOversubscribe(t *testing.T) {
	h, srv, c, p := permHub(t)
	aliceDev := "alice-quota-dev"
	bobDev := "bob-quota-dev"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")
	secRegisterDevice(t, h, p.ID, c["bob"], bobDev, "Bob Box", "linux")

	opA := journal.Op{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: aliceDev,
		User: "alice@x.io", Kind: journal.KindPut, Path: "a.md", Blob: secfx4Sha("a"), Size: 1,
	}
	opB := journal.Op{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: bobDev,
		User: "bob@x.io", Kind: journal.KindPut, Path: "b.md", Blob: secfx4Sha("b"), Size: 1,
	}
	encA, _ := json.Marshal([]journal.Op{opA})
	encB, _ := json.Marshal([]journal.Op{opB})
	oneSize := int64(len(encA))
	if int64(len(encB)) > oneSize {
		oneSize = int64(len(encB))
	}

	// Capacity fits one push, never two concurrent pushes.
	q := &boundedSyncQuota{
		cap:          oneSize + oneSize/2,
		holdFirst:    true,
		firstEntered: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	srv.Quota = q

	rawA, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{opA}})
	rawB, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{opB}})

	codeA := make(chan int, 1)
	go func() {
		rec := pushSyncRaw(t, h, p.ID, aliceDev, rawA, c["alice"])
		codeA <- rec.Code
	}()

	select {
	case <-q.firstEntered:
	case code := <-codeA:
		t.Fatalf("goroutine A finished with %d before entering quota check", code)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for goroutine A to enter quota check")
	}

	codeB := make(chan int, 1)
	go func() {
		rec := pushSyncRaw(t, h, p.ID, bobDev, rawB, c["bob"])
		codeB <- rec.Code
	}()

	// Wait briefly until goroutine B reaches CheckWrite or resMu, then release A.
	time.Sleep(30 * time.Millisecond)
	close(q.releaseFirst)

	c1, c2 := <-codeA, <-codeB
	if !((c1 == http.StatusOK && c2 == http.StatusForbidden) || (c1 == http.StatusForbidden && c2 == http.StatusOK)) {
		t.Fatalf("concurrent push codes = (%d, %d), want one 200 and one 403", c1, c2)
	}
	q.mu.Lock()
	used := q.used
	q.mu.Unlock()
	if used > q.cap {
		t.Fatalf("concurrent quota usage = %d, exceeded cap %d", used, q.cap)
	}
}

type abaCheckQuota struct {
	UnlimitedQuota
	mu         sync.Mutex
	used       int64
	cap        int64
	checkCount atomic.Int32
	bEntered   chan struct{}
	bRelease   chan struct{}
}

func (q *abaCheckQuota) CheckWrite(_ string, addedBytes int64) error {
	n := q.checkCount.Add(1)
	if n == 1 {
		close(q.bEntered)
		<-q.bRelease
	}
	q.mu.Lock()
	used, capBytes := q.used, q.cap
	q.mu.Unlock()
	if used+addedBytes > capBytes {
		return fmt.Errorf("storage limit reached (%d + %d > %d)", used, addedBytes, capBytes)
	}
	return nil
}

func (q *abaCheckQuota) RecordUsage(_ string, addedBytes int64) {
	q.mu.Lock()
	q.used += addedBytes
	q.mu.Unlock()
}

func TestSyncPushReserveGenStopsABARace(t *testing.T) {
	h, srv, c, p := permHub(t)
	aliceDev := "alice-aba-dev"
	bobDev := "bob-aba-dev"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")
	secRegisterDevice(t, h, p.ID, c["bob"], bobDev, "Bob Box", "linux")

	opA := journal.Op{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: aliceDev,
		User: "alice@x.io", Kind: journal.KindPut, Path: "aba-a.md", Blob: secfx4Sha("aa"), Size: 2,
	}
	opB := journal.Op{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: bobDev,
		User: "bob@x.io", Kind: journal.KindPut, Path: "aba-b.md", Blob: secfx4Sha("bb"), Size: 2,
	}
	rawA, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{opA}})
	rawB, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{opB}})
	encA, _ := json.Marshal([]journal.Op{opA})

	q := &abaCheckQuota{
		cap:      int64(len(encA)) + 16,
		bEntered: make(chan struct{}),
		bRelease: make(chan struct{}),
	}
	srv.Quota = q

	// Start B first; it enters CheckWrite while outstanding == 0, then pauses BEFORE reservation.
	codeB := make(chan int, 1)
	go func() {
		rec := pushSyncRaw(t, h, p.ID, bobDev, rawB, c["bob"])
		codeB <- rec.Code
	}()

	select {
	case <-q.bEntered:
	case code := <-codeB:
		t.Fatalf("B finished early with %d", code)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for B CheckWrite")
	}

	// While B is paused after CheckWrite, A completes the full cycle: reserve -> commit -> RecordUsage -> claim.
	recA := pushSyncRaw(t, h, p.ID, aliceDev, rawA, c["alice"])
	if recA.Code != http.StatusOK {
		t.Fatalf("A push failed: %d %s", recA.Code, recA.Body)
	}
	close(q.bRelease)

	// B must detect resGen changed (0 -> reserve -> RecordUsage -> claim), re-check, and return 403.
	if got := <-codeB; got != http.StatusForbidden {
		t.Fatalf("B push after A completed = %d, want 403", got)
	}
	q.mu.Lock()
	used := q.used
	q.mu.Unlock()
	if used > q.cap {
		t.Fatalf("ABA race exceeded quota cap: used=%d > cap=%d", used, q.cap)
	}
}

type syncPushRaceQuota struct {
	UnlimitedQuota
	mu        sync.Mutex
	used      int64
	cap       int64
	bEntered  chan struct{}
	enterOnce sync.Once
	bRelease  chan struct{}
}

func (q *syncPushRaceQuota) CheckWrite(_ string, addedBytes int64) error {
	// Read current usage BEFORE blocking (simulating reading stale billing state
	// just before a concurrent commit+RecordUsage finishes).
	q.mu.Lock()
	used, capBytes := q.used, q.cap
	q.mu.Unlock()

	paused := false
	q.enterOnce.Do(func() {
		paused = true
		close(q.bEntered)
	})
	if paused {
		<-q.bRelease
	}
	if used+addedBytes > capBytes {
		return fmt.Errorf("storage limit reached (%d + %d > %d)", used, addedBytes, capBytes)
	}
	return nil
}

func (q *syncPushRaceQuota) RecordUsage(_ string, addedBytes int64) {
	q.mu.Lock()
	q.used += addedBytes
	q.mu.Unlock()
}

func TestSyncPushConcurrentAndABAQuotaEnforcement(t *testing.T) {
	h, srv, c, p := permHub(t)
	aliceDev := "alice-race-dev"
	bobDev := "bob-race-dev"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")
	secRegisterDevice(t, h, p.ID, c["bob"], bobDev, "Bob Box", "linux")

	opA := journal.Op{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: aliceDev,
		User: "alice@x.io", Kind: journal.KindPut, Path: "race-a.md", Blob: secfx4Sha("11"), Size: 2,
	}
	opB := journal.Op{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: bobDev,
		User: "bob@x.io", Kind: journal.KindPut, Path: "race-b.md", Blob: secfx4Sha("22"), Size: 2,
	}
	rawA, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{opA}})
	rawB, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{opB}})
	encA, _ := json.Marshal([]journal.Op{opA})

	q := &syncPushRaceQuota{
		cap:      int64(len(encA)) + 16,
		bEntered: make(chan struct{}),
		bRelease: make(chan struct{}),
	}
	srv.Quota = q

	// B checks quota while used == 0 (stale check succeeds after unblocking),
	// while A reserves, commits, records usage, and releases in the meantime.
	codeB := make(chan int, 1)
	go func() {
		rec := pushSyncRaw(t, h, p.ID, bobDev, rawB, c["bob"])
		codeB <- rec.Code
	}()

	select {
	case <-q.bEntered:
	case code := <-codeB:
		t.Fatalf("B finished early with %d", code)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for B CheckWrite")
	}

	recA := pushSyncRaw(t, h, p.ID, aliceDev, rawA, c["alice"])
	if recA.Code != http.StatusOK {
		t.Fatalf("A push failed: %d %s", recA.Code, recA.Body)
	}
	close(q.bRelease)

	// Because /sync/push uses reserveIfFits + resGen, B re-evaluates after A's
	// commit+claim rather than honoring its stale nil pre-check, returning 403.
	if got := <-codeB; got != http.StatusForbidden {
		t.Fatalf("concurrent/ABA /sync/push B status = %d, want 403", got)
	}
	q.mu.Lock()
	used := q.used
	q.mu.Unlock()
	if used > q.cap {
		t.Fatalf("/sync/push exceeded quota cap: used=%d > cap=%d", used, q.cap)
	}
}

func TestSyncV2_409FastFailBypassesLockedProjectSeqAndSetsRetryAfter(t *testing.T) {
	srv, p, _ := newHub(t, true, nil)
	h := srv.Handler()
	ops := srv.opStore()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	blob := secfx4Sha("aa")

	// Commit seq 1..10 so journal_dev_heads has max_dev_seq=10.
	var seedLines strings.Builder
	for s := int64(1); s <= 10; s++ {
		line, _ := json.Marshal(journal.Op{
			Seq: s, Lamport: s, Time: now, Device: "dev-stuck",
			Kind: journal.KindPut, Path: fmt.Sprintf("f-%d.md", s), Blob: blob, Size: 2, Mode: 0o644,
		})
		seedLines.Write(line)
		seedLines.WriteByte('\n')
	}
	reqSeed := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/store/object?key=journal%2Fdev-stuck.jsonl", strings.NewReader(seedLines.String()))
	reqSeed.Header.Set("X-Bdrive-Perms", "1")
	reqSeed.Header.Set("X-Bdrive-Device", "dev-stuck")
	recSeed := httptest.NewRecorder()
	h.ServeHTTP(recSeed, reqSeed)
	if recSeed.Code != http.StatusOK {
		t.Fatalf("seed PUT = %d %s", recSeed.Code, recSeed.Body.String())
	}

	// Pin writer pool/transaction on project_seq while stale 5-op PUT arrives.
	holdTx, err := ops.w.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, _, err := ops.lockProjectSeqTx(ctx, holdTx, p.ID); err != nil {
		_ = holdTx.Rollback()
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(400 * time.Millisecond)
		_ = holdTx.Rollback()
		close(released)
	}()

	var staleLines strings.Builder
	for s := int64(1); s <= 5; s++ {
		line, _ := json.Marshal(journal.Op{
			Seq: s, Lamport: s, Time: now, Device: "dev-stuck",
			Kind: journal.KindPut, Path: fmt.Sprintf("f-%d.md", s), Blob: blob, Size: 2, Mode: 0o644,
		})
		staleLines.Write(line)
		staleLines.WriteByte('\n')
	}
	reqStale := httptest.NewRequest(http.MethodPut, "/api/p/"+p.ID+"/store/object?key=journal%2Fdev-stuck.jsonl", strings.NewReader(staleLines.String()))
	reqStale.Header.Set("X-Bdrive-Perms", "1")
	reqStale.Header.Set("X-Bdrive-Device", "dev-stuck")
	recStale := httptest.NewRecorder()
	t0 := time.Now()
	h.ServeHTTP(recStale, reqStale)
	dt := time.Since(t0)
	<-released

	if recStale.Code != http.StatusConflict {
		t.Fatalf("stale PUT = %d %s, want 409", recStale.Code, recStale.Body.String())
	}
	if got := recStale.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	if dt >= 250*time.Millisecond {
		t.Fatalf("stale 409 blocked behind write tx/lock for %v (want <250ms)", dt)
	}
}

func TestOpStore_IncrementalRefoldPreservesHistoryAndRebuildBatch(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	ctx := context.Background()
	const proj = "p-inc-refold"
	now := time.Now().UTC().Truncate(time.Millisecond)
	b1, b2, b3 := secfx4Sha("11"), secfx4Sha("22"), secfx4Sha("33")

	// 1) Fast path: add + same-batch edit on live.md, plus symlink.md fallback.
	res1, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: proj, JournalDev: "d1", MarkBackfil: true,
		Ops: []journal.Op{
			{Seq: 1, Lamport: 1, Time: now, Device: "d1", Kind: journal.KindPut, Path: "live.md", Blob: b1, Size: 2, Mode: 0o644},
			{Seq: 2, Lamport: 2, Time: now.Add(time.Millisecond), Device: "d1", Kind: journal.KindPut, Path: "live.md", Blob: b2, Size: 2, Mode: 0o644},
			{Seq: 3, Lamport: 3, Time: now.Add(2 * time.Millisecond), Device: "d1", Kind: journal.KindPut, Path: "sym.md", Link: "live.md", Mode: 0o777},
		},
	})
	if err != nil {
		t.Fatalf("CommitOps 1: %v", err)
	}
	if res1.Touched["live.md"].Blob != b2 || res1.Touched["sym.md"].Link != "live.md" {
		t.Fatalf("unexpected touched: %+v", res1.Touched)
	}

	// 2) Delete then re-add live.md across fallback path: must preserve pre-delete hist_prev = b2!
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: proj, JournalDev: "d1",
		Ops: []journal.Op{
			{Seq: 4, Lamport: 4, Time: now.Add(3 * time.Millisecond), Device: "d1", Kind: journal.KindDelete, Path: "live.md"},
			{Seq: 5, Lamport: 5, Time: now.Add(4 * time.Millisecond), Device: "d1", Kind: journal.KindPut, Path: "live.md", Blob: b3, Size: 2, Mode: 0o644},
		},
	}); err != nil {
		t.Fatalf("CommitOps 2: %v", err)
	}
	var hk int
	var hp string
	if err := ops.r.QueryRowContext(ctx, ops.q(`SELECT hist_kind, hist_prev FROM journal_ops WHERE project = ? AND journal_dev = ? AND dev_seq = 5`),
		proj, "d1").Scan(&hk, &hp); err != nil {
		t.Fatal(err)
	}
	if hk != int(histKindAdd) || hp != b2 {
		t.Fatalf("re-add after delete got hist_kind=%d hist_prev=%q, want %d/%q", hk, hp, histKindAdd, b2)
	}

	// 3) Out-of-order / non-monotonic seq gap fill triggers batched rebuildDevHeadTx.
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: proj, JournalDev: "d1",
		Ops: []journal.Op{
			{Seq: 7, Lamport: 7, Time: now.Add(6 * time.Millisecond), Device: "d1", Kind: journal.KindPut, Path: "gap.md", Blob: b1, Size: 2, Mode: 0o644},
		},
	}); err != nil {
		t.Fatalf("CommitOps seq 7: %v", err)
	}
	if _, err := ops.CommitOps(ctx, CommitOpsRequest{
		Project: proj, JournalDev: "d1",
		Ops: []journal.Op{
			{Seq: 6, Lamport: 6, Time: now.Add(5 * time.Millisecond), Device: "d1", Kind: journal.KindPut, Path: "gap0.md", Blob: b1, Size: 2, Mode: 0o644},
		},
	}); err != nil {
		t.Fatalf("CommitOps seq 6 gap-fill: %v", err)
	}

	var buf bytes.Buffer
	if err := ops.StreamJournalOps(ctx, proj, "d1", 0, pathFilter{}, func(line []byte) error {
		buf.Write(line)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	prefixSum := sha256.Sum256(raw)
	prefixHex := fmt.Sprintf("%x", prefixSum[:])
	afterSeq, maxSeq, headBytes, headSHA, exists, hit, err := ops.FindJournalTail(ctx, proj, "d1", int64(len(raw)), prefixHex)
	if err != nil || !exists || !hit || afterSeq != 7 || maxSeq != 7 || headBytes != int64(len(raw)) || headSHA != prefixHex {
		t.Fatalf("FindJournalTail after batched rebuild: exists=%v hit=%v afterSeq=%d maxSeq=%d bytes=%d wantBytes=%d sha=%s err=%v",
			exists, hit, afterSeq, maxSeq, headBytes, len(raw), headSHA, err)
	}
}

type slowExistsBackend struct {
	remote.Backend
	existsCalls atomic.Int64
	gate        chan struct{}
}

func (b *slowExistsBackend) Exists(ctx context.Context, key string) (bool, error) {
	b.existsCalls.Add(1)
	if b.gate != nil {
		select {
		case <-b.gate:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
	return b.Backend.Exists(ctx, key)
}

func TestReserve_ReconcileGrantsDeduplicatesConcurrentExists(t *testing.T) {
	var seb *slowExistsBackend
	srv, p, _ := newHub(t, true, func(be remote.Backend) remote.Backend {
		seb = &slowExistsBackend{Backend: be, gate: make(chan struct{})}
		return seb
	})
	q := &secsignQuota{}
	srv.Quota = q
	ctx := context.Background()
	content := strings.Repeat("Q", 4096)
	sha := secfx4Sha(content)
	key := "blobs/" + sha
	if err := seb.Backend.Put(ctx, key, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
	srv.reserve(p.ID, p.Org, key, int64(len(content)), time.Minute)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.reconcileGrants(ctx, p.ID, seb)
		}()
	}
	time.Sleep(40 * time.Millisecond)
	close(seb.gate)
	wg.Wait()

	if calls := seb.existsCalls.Load(); calls != 1 {
		t.Fatalf("Exists called %d times under concurrent reconcileGrants, want 1", calls)
	}
	if _, booked := q.totals(); booked != int64(len(content)) {
		t.Fatalf("booked = %d, want %d", booked, len(content))
	}
}

func TestDataIndex_BatchedWriteRowsDuplicatePathRefusedExactness(t *testing.T) {
	dx, err := OpenDataIndex("sqlite", filepath.Join(t.TempDir(), "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dx.Close()
	ctx := context.Background()
	if err := dx.start(ctx, "p-batch"); err != nil {
		t.Fatal(err)
	}
	_, epoch, ok, err := dx.passFence(ctx, "p-batch")
	if err != nil || !ok {
		t.Fatalf("passFence ok=%v err=%v", ok, err)
	}
	now := time.Now().UTC()
	sha := secfx4Sha("doc")
	rows := make([]dataRow, 0, 115)
	for i := 0; i < 110; i++ {
		rows = append(rows, dataRow{
			path: fmt.Sprintf("notes/d-%03d.json", i), win: []byte{0, 0, 0, 5}, sha: sha,
			changedAt: now, changedBy: "a@b", doc: []byte(`{"n":1}`),
		})
	}
	// Repeat path notes/d-000.json with smaller win -> must be refused cleanly without ON CONFLICT error.
	rows = append(rows, dataRow{
		path: "notes/d-000.json", win: []byte{0, 0, 0, 2}, sha: sha,
		changedAt: now, changedBy: "a@b", doc: []byte(`{"n":0}`),
	})
	refused, err := dx.writeForEpoch(ctx, "p-batch", epoch, rows)
	if err != nil {
		t.Fatalf("writeForEpoch batched: %v", err)
	}
	if refused != 1 {
		t.Fatalf("refused = %d, want 1", refused)
	}
}

func TestTree_304WithReceiptFastPathAndLazyMoves(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	srv, p, _ := newHub(t, true, nil)
	srv.Ops = ops
	h := srv.Handler()

	// Push 1 op via /sync/push and capture receipt + slim tree ETag.
	blob := secfx4Sha("tree304")
	if err := srv.Root.Put(context.Background(), p.ID+"/blobs/"+blob, strings.NewReader("hi"), 2); err != nil {
		t.Fatal(err)
	}
	op := journal.Op{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: "dev-tree",
		Kind: journal.KindPut, Path: "dir/Sub.md", Blob: blob, Size: 2, Mode: 0o644,
	}
	line, _ := json.Marshal(op)
	pushReq := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/sync/push", strings.NewReader(`{"ops":[`+string(line)+`]}`))
	pushReq.Header.Set("Content-Type", "application/json")
	pushReq.Header.Set("X-Bdrive-Device", "dev-tree")
	pushRec := httptest.NewRecorder()
	h.ServeHTTP(pushRec, pushReq)
	if pushRec.Code != http.StatusOK {
		t.Fatalf("push = %d %s", pushRec.Code, pushRec.Body.String())
	}

	req1 := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/tree?slim=1", nil)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("cold tree = %d %s", rec1.Code, rec1.Body.String())
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing tree ETag")
	}

	// Simulate a second pod whose in-memory volume snapshot is stale/cold (nil v.snap),
	// receiving If-None-Match + X-Bdrive-Receipt for dev-tree:1. Must answer 304 without full fold!
	srv2, _, _ := newHub(t, true, nil)
	srv2.Projects = srv.Projects
	srv2.Root = srv.Root
	srv2.Ops = ops
	h2 := srv2.Handler()

	req304 := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/tree?slim=1", nil)
	req304.Header.Set("If-None-Match", etag)
	req304.Header.Set(receiptHeader, "dev-tree:1")
	rec304 := httptest.NewRecorder()
	h2.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("stale-pod tree with covered receipt = %d, want 304", rec304.Code)
	}
	if rec304.Header().Get("ETag") != etag {
		t.Fatalf("304 ETag = %q, want %q", rec304.Header().Get("ETag"), etag)
	}
	srv2.volsMu.Lock()
	vol2 := srv2.vols[p.ID]
	srv2.volsMu.Unlock()
	vol2.mu.Lock()
	snapAfter304 := vol2.snap
	vol2.mu.Unlock()
	if snapAfter304 != nil {
		t.Fatalf("stale-pod 304 fast path loaded snapshot unnecessarily: %+v", snapAfter304)
	}

	// Uncovered future receipt must bypass the 304 fast path and fall back to snapshotForRequest
	// (populating vol2.snap to verify receipt coverage against storage).
	reqFut := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/tree?slim=1", nil)
	reqFut.Header.Set("If-None-Match", etag)
	reqFut.Header.Set(receiptHeader, "dev-tree:99")
	recFut := httptest.NewRecorder()
	h2.ServeHTTP(recFut, reqFut)
	if recFut.Code != http.StatusNotModified {
		t.Fatalf("uncovered future receipt fallback status = %d, want 304 for unchanged seq", recFut.Code)
	}
	vol2.mu.Lock()
	snapAfterFut := vol2.snap
	vol2.mu.Unlock()
	if snapAfterFut == nil {
		t.Fatal("uncovered future receipt stayed on 304 fast path instead of consulting snapshotForRequest")
	}
}

func TestTree_BuildTreeZeroAllocOrderParity(t *testing.T) {
	files := map[string]FileInfo{
		"readme.md":     {Size: 1},
		"README.md":     {Size: 2},
		"b/file.md":     {Size: 3},
		"A/nested/z.md": {Size: 4},
		"A/nested/a.md": {Size: 5},
		"A/top.md":      {Size: 6},
		"a-file.md":     {Size: 7},
		"docs/한글-가.md":  {Size: 8},
		"docs/한글-나.md":  {Size: 9},
		"docs/Ascii.md": {Size: 10},
	}
	slim := buildTree(files, true)
	if slim.Children[0].Name != "A" || !slim.Children[0].Dir || slim.Children[0].Path != "" {
		t.Fatalf("slim dir sorting/path unexpected: %+v", slim.Children[0])
	}
	if slim.Children[1].Name != "b" || slim.Children[2].Name != "docs" {
		t.Fatalf("dir order = %s, %s, want b, docs", slim.Children[1].Name, slim.Children[2].Name)
	}
	full := buildTree(files, false)
	if full.Children[0].Path != "A" || full.Children[0].Children[0].Path != "A/nested" {
		t.Fatalf("full paths missing: %+v", full.Children[0])
	}
}

func TestSyncV2_PullIncludesOwnMaxSeq(t *testing.T) {
	h, _, c, p := permHub(t)
	aliceDev := "alice-maxseq"
	bobDev := "bob-maxseq"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")
	secRegisterDevice(t, h, p.ID, c["bob"], bobDev, "Bob Box", "linux")

	pullWithDev := func(dev string, cookie *http.Cookie, afterSeq int64) map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/p/%s/sync/pull?after_seq=%d&limit=100", p.ID, afterSeq), nil)
		if dev != "" {
			req.Header.Set("X-Bdrive-Device", dev)
		}
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("pull (%s): %d %s", dev, rec.Code, rec.Body)
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode pull JSON: %v", err)
		}
		return out
	}

	// Before any push, own_max_seq is explicitly 0 when device is identified.
	initial := pullWithDev(aliceDev, c["alice"], 0)
	if v, ok := initial["own_max_seq"]; !ok || v != float64(0) {
		t.Fatalf("initial own_max_seq = %v (present=%v), want 0", v, ok)
	}

	// Without X-Bdrive-Device, own_max_seq is omitted.
	noDev := pullWithDev("", c["alice"], 0)
	if _, ok := noDev["own_max_seq"]; ok {
		t.Fatalf("expected own_max_seq omitted without X-Bdrive-Device, got %v", noDev["own_max_seq"])
	}

	// Alice pushes seq 1..3.
	now := time.Now().UTC()
	sha := secfx4Sha("hello")
	body, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "a.md", Blob: sha, Size: 5},
		{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "b.md", Blob: sha, Size: 5},
		{Seq: 3, Lamport: 3, Time: now.Add(2 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "c.md", Blob: sha, Size: 5},
	}})
	if rec := pushSyncRaw(t, h, p.ID, aliceDev, body, c["alice"]); rec.Code != http.StatusOK {
		t.Fatalf("push: %d %s", rec.Code, rec.Body)
	}

	// Pulling past all ops still reports own_max_seq=3 for aliceDev.
	after := pullWithDev(aliceDev, c["alice"], 10)
	if v, ok := after["own_max_seq"]; !ok || v != float64(3) {
		t.Fatalf("after push own_max_seq = %v (present=%v), want 3", v, ok)
	}

	// Bob probing Alice's device ID must not receive Alice's own_max_seq.
	bobProbe := pullWithDev(aliceDev, c["bob"], 0)
	if _, ok := bobProbe["own_max_seq"]; ok {
		t.Fatalf("bob probing alice device got own_max_seq=%v", bobProbe["own_max_seq"])
	}
}

func TestSyncV2_PushRedefinesOpEmitsDiagnosticLog(t *testing.T) {
	h, _, c, p := permHub(t)
	aliceDev := "alice-diag"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")

	now := time.Now().UTC()
	sha1 := secfx4Sha("v1")
	sha2 := secfx4Sha("v2-secret-content")
	body, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 1, Lamport: 1, Time: now, Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret-file.md", Blob: sha1, Size: 2},
		{Seq: 2, Lamport: 2, Time: now.Add(time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret-file.md", Blob: sha1, Size: 2},
	}})
	if rec := pushSyncRaw(t, h, p.ID, aliceDev, body, c["alice"]); rec.Code != http.StatusOK {
		t.Fatalf("initial push: %d %s", rec.Code, rec.Body)
	}

	var logBuf bytes.Buffer
	origOut := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(origOut)

	redefBody, _ := json.Marshal(syncPushRequest{Ops: []journal.Op{
		{Seq: 2, Lamport: 5, Time: now.Add(2 * time.Second), Device: aliceDev, User: "alice@x.io", Kind: journal.KindPut, Path: "secret-file.md", Blob: sha2, Size: 17},
	}})
	req := httptest.NewRequest(http.MethodPost, "/api/p/"+p.ID+"/sync/push", bytes.NewReader(redefBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Bdrive-Device", aliceDev)
	req.Header.Set("X-Bdrive-Device-Name", "Alice Box")
	req.Header.Set("X-Bdrive-Os", "darwin/arm64")
	req.Header.Set(remote.ClientVersionHeader, "0.21.0\nforged")
	req.AddCookie(c["alice"])
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("redefine push = %d %s, want 409", rec.Code, rec.Body)
	}

	logged := logBuf.String()
	for _, want := range []string{
		"sync_push 409 redefines_op:",
		"project=" + p.ID,
		"journal_dev=" + aliceDev,
		`client_ver="0.21.0forged"`,
		"conflict_seq=2",
		"op_count=1",
	} {
		if !strings.Contains(logged, want) {
			t.Fatalf("409 log %q missing %q", logged, want)
		}
	}
	if strings.Contains(logged, "secret-file.md") || strings.Contains(logged, sha2) {
		t.Fatalf("409 log leaked path/blob content: %q", logged)
	}
}

func TestSyncV2_PullFailsClosedWhenJournalHeadErrors(t *testing.T) {
	ops, err := OpenOpStore("sqlite", filepath.Join(t.TempDir(), "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ops.Close()
	h, srv, c, p := permHub(t)
	srv.Ops = ops
	aliceDev := "alice-head-err"
	secRegisterDevice(t, h, p.ID, c["alice"], aliceDev, "Alice Box", "darwin")

	// Initial pull opens and backfills the volume's OpStore cleanly (200 OK).
	req0 := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil)
	req0.Header.Set("X-Bdrive-Device", aliceDev)
	req0.AddCookie(c["alice"])
	rec0 := httptest.NewRecorder()
	h.ServeHTTP(rec0, req0)
	if rec0.Code != http.StatusOK {
		t.Fatalf("initial GET /sync/pull = %d %s, want 200 OK", rec0.Code, rec0.Body)
	}

	// Break journal_dev_heads so PullOps succeeds while JournalHead returns a DB error.
	if _, err := ops.w.Exec(`DROP TABLE journal_dev_heads`); err != nil {
		t.Fatalf("drop journal_dev_heads: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil)
	req.Header.Set("X-Bdrive-Device", aliceDev)
	req.AddCookie(c["alice"])
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("GET /sync/pull with broken journal_dev_heads = %d %s, want 502 Bad Gateway (must not spoof own_max_seq=0)", rec.Code, rec.Body)
	}
}
