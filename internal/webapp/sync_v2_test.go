package webapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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
