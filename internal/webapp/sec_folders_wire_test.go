package webapp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/runbear-io/beardrive/internal/journal"
)

// Phase 3 of docs/folder-permissions-prd.md: a hidden folder never reaches the
// device. Same principal — bob, a full member of the org and the project,
// denied read on "vault/" — now driving the sync wire rather than the browser.

// modern is a device that advertises it can track the scope tag — what every
// current bdrive sends. Tests that omit it are testing the refusal.
var modern = map[string]string{"X-Bdrive-Perms": "1"}

// storeList reads a project's store listing as one account.
func storeList(t *testing.T, h http.Handler, projectID, prefix string, c *http.Cookie) map[string]int64 {
	t.Helper()
	rec := sec12agDo(t, h, "GET", "/api/p/"+projectID+"/store/list?prefix="+prefix, nil, c, modern)
	if rec.Code != 200 {
		t.Fatalf("store/list %s: %d %s", prefix, rec.Code, rec.Body)
	}
	var out struct {
		Objects []struct {
			Key  string `json:"key"`
			Size int64  `json:"size"`
		} `json:"objects"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	sizes := map[string]int64{}
	for _, o := range out.Objects {
		sizes[o.Key] = o.Size
	}
	return sizes
}

// TestSec_Folder_TheSyncWireNeverCarriesAHiddenOp.
//
// A device converges from the ops it is given, so this is the whole
// confidentiality claim: if the op never arrives, the file is never written to
// that machine's disk. Everything else in Phase 3 protects this one property.
func TestSec_Folder_TheSyncWireNeverCarriesAHiddenOp(t *testing.T) {
	h, _, c, p, sha := hiddenHub(t)

	body := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c["bob"], modern)
	if body.Code != 200 {
		t.Fatalf("bob could not pull ops at all: %d %s", body.Code, body.Body)
	}
	if strings.Contains(body.Body.String(), "vault/secret.md") {
		t.Fatalf("the sync wire carried an op for a hidden folder: %s", body.Body)
	}
	if !strings.Contains(body.Body.String(), "notes/open.md") {
		t.Fatalf("filtering removed the ops bob is entitled to: %s", body.Body)
	}
	// Carol is on the folder's list and gets the whole thing.
	carol := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c["carol"], modern)
	if !strings.Contains(carol.Body.String(), "vault/secret.md") {
		t.Fatalf("carol, who is granted the folder, was filtered too: %s", carol.Body)
	}

	// Content addressing must not be the way around the rule.
	blob := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/object?key=blobs/"+sha, nil, c["bob"], modern)
	if blob.Code != http.StatusNotFound {
		t.Errorf("bob fetched a hidden folder's blob by sha: %d %s", blob.Code, blob.Body)
	}
	if got := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/object?key=blobs/"+sha, nil, c["carol"], modern); got.Code != 200 {
		t.Errorf("carol could not fetch a blob she may read: %d %s", got.Code, got.Body)
	}
	// ...and neither must existence probing.
	ex := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/exists?key=blobs/"+sha, nil, c["bob"], modern)
	if strings.Contains(ex.Body.String(), "true") {
		t.Errorf("store/exists confirmed a hidden blob to bob: %s", ex.Body)
	}
}

// Under Boundary B, legacy callers without X-Bdrive-Perms receive 426 Upgrade
// Required on journal /store/* endpoints, while v0.18–v0.19 clients sending
// X-Bdrive-Perms: 1 receive S2 SQL-synthesized filtered journals whose listed size
// matches the filtered GET body byte-for-byte.
func TestSec_Folder_ListedJournalSizeMatchesTheFilteredBody(t *testing.T) {
	h, _, c, p, _ := hiddenHub(t)
	for _, who := range []string{"bob", "carol", "alice"} {
		for _, path := range []string{
			"/api/p/" + p.ID + "/store/list?prefix=journal/",
			"/api/p/" + p.ID + "/store/object?key=journal/dev1.jsonl",
		} {
			rec := sec12agDo(t, h, "GET", path, nil, c[who], nil)
			if rec.Code != http.StatusUpgradeRequired {
				t.Fatalf("%s old client %s = %d %s, want 426", who, path, rec.Code, rec.Body)
			}
		}

		listRec := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/list?prefix=journal/", nil, c[who], modern)
		if listRec.Code != 200 {
			t.Fatalf("%s compat list = %d %s", who, listRec.Code, listRec.Body)
		}
		var listOut struct {
			Objects []struct {
				Key  string `json:"key"`
				Size int64  `json:"size"`
			} `json:"objects"`
		}
		if err := json.Unmarshal(listRec.Body.Bytes(), &listOut); err != nil {
			t.Fatal(err)
		}
		if len(listOut.Objects) == 0 {
			t.Fatalf("%s compat list returned 0 journals", who)
		}
		for _, obj := range listOut.Objects {
			getRec := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/object?key="+obj.Key, nil, c[who], modern)
			if getRec.Code != 200 {
				t.Fatalf("%s compat get %s = %d %s", who, obj.Key, getRec.Code, getRec.Body)
			}
			if int64(getRec.Body.Len()) != obj.Size {
				t.Fatalf("%s %s listed size=%d != body len=%d", who, obj.Key, obj.Size, getRec.Body.Len())
			}
			if who == "bob" && strings.Contains(getRec.Body.String(), "vault/secret.md") {
				t.Fatalf("bob compat journal leaked vault/secret.md: %s", getRec.Body)
			}
			if who != "bob" && obj.Key == "journal/dev1.jsonl" && !strings.Contains(getRec.Body.String(), "vault/secret.md") {
				t.Fatalf("%s compat journal missing vault/secret.md: %s", who, getRec.Body)
			}
		}

		pull := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c[who], modern)
		if pull.Code != 200 {
			t.Fatalf("%s sync/pull = %d %s", who, pull.Code, pull.Body)
		}
		hasSecret := strings.Contains(pull.Body.String(), "vault/secret.md")
		if who == "bob" && hasSecret {
			t.Fatalf("bob /sync/pull leaked vault/secret.md: %s", pull.Body)
		}
		if who != "bob" && !hasSecret {
			t.Fatalf("%s /sync/pull missing vault/secret.md: %s", who, pull.Body)
		}
	}
}

// The blob listing must not enumerate content this account cannot fetch: a
// listing of shas is a listing of how many files are in the folder and, with
// the sha, a key to try elsewhere.
func TestSec_Folder_BlobListingHidesUnreadableContent(t *testing.T) {
	h, _, c, p, sha := hiddenHub(t)
	bobSizes := storeList(t, h, p.ID, "blobs/", c["bob"])
	if _, ok := bobSizes["blobs/"+sha]; ok {
		t.Errorf("the blob listing named a hidden folder's content to bob")
	}
	carolSizes := storeList(t, h, p.ID, "blobs/", c["carol"])
	if _, ok := carolSizes["blobs/"+sha]; !ok {
		t.Errorf("the blob listing hid content carol may read: %v", carolSizes)
	}
}

// The scope tag is what makes a device notice its own view moved and re-pull
// from zero. Without it a revocation leaves every peer journal shorter than the
// copy on disk — and pull skips a journal that did not grow, so that peer's ops
// would never be read again, silently and forever.
//
// It is served by /scope, which loadScope calls before every scan. It is NOT on
// the store listing: that was the first design, nothing ever consumed it, and a
// field with a comment calling it load-bearing is worse than no field.
func TestFolderScopeTagIsPerAccount(t *testing.T) {
	h, _, c, p, _ := hiddenHub(t)
	bobTag := scopeOf(t, h, p.ID, c["bob"])     // denied vault/
	carolTag := scopeOf(t, h, p.ID, c["carol"]) // granted vault/
	if bobTag == "" || carolTag == "" || bobTag == carolTag {
		t.Fatalf("scope tags are not per-account: bob=%q carol=%q", bobTag, carolTag)
	}

	// Granting bob the folder moves HIS tag and leaves carol's alone — a
	// project-wide counter would have re-synced every device on the hub for
	// one person's grant.
	rule := map[string]any{"prefix": "vault", "default": PermNone,
		"perms": map[string]string{"carol@x.io": PermRead, "bob@x.io": PermRead}}
	if rec := doAs(t, h, "PUT", "/api/p/"+p.ID+"/folders", rule, c["alice"]); rec.Code != 200 {
		t.Fatalf("regrant: %d %s", rec.Code, rec.Body)
	}
	if after := scopeOf(t, h, p.ID, c["bob"]); after == bobTag {
		t.Error("bob's scope tag did not move when his own access did")
	}
	if after := scopeOf(t, h, p.ID, c["carol"]); after != carolTag {
		t.Error("carol's tag moved when only bob's access changed — her device would re-sync for nothing")
	}

	// ...and bob can now see the folder's ops via /sync/pull with the updated scope_tag.
	pullRec := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c["bob"], modern)
	if pullRec.Code != 200 {
		t.Fatalf("bob sync/pull after grant: %d %s", pullRec.Code, pullRec.Body)
	}
	var pullOut struct {
		Ops      []journal.Op `json:"ops"`
		ScopeTag string       `json:"scope_tag"`
	}
	if err := json.Unmarshal(pullRec.Body.Bytes(), &pullOut); err != nil {
		t.Fatal(err)
	}
	if wantTag := scopeOf(t, h, p.ID, c["bob"]); pullOut.ScopeTag != wantTag {
		t.Errorf("bob /sync/pull scope_tag = %q, want %q", pullOut.ScopeTag, wantTag)
	}
	foundSecret := false
	for _, op := range pullOut.Ops {
		if op.Path == "vault/secret.md" {
			foundSecret = true
		}
	}
	if !foundSecret {
		t.Errorf("after being granted the folder, bob still cannot see its ops: %s", pullRec.Body)
	}
}

// /scope names denied prefixes, which is a deliberate disclosure: a device
// syncs a real filesystem and has to know which paths it must never journal,
// or a member who creates a colliding local path wedges their whole sync. The
// names leak; the contents do not.
func TestFolderScopeNamesDeniedPrefixes(t *testing.T) {
	h, _, c, p, _ := hiddenHub(t)
	rec := doAs(t, h, "GET", "/api/p/"+p.ID+"/scope", nil, c["bob"])
	if rec.Code != 200 {
		t.Fatalf("scope: %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Deny     []string `json:"deny"`
		ReadOnly []string `json:"readonly"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Deny) != 1 || out.Deny[0] != "vault/" {
		t.Fatalf("deny = %v, want [vault/]", out.Deny)
	}
	// Carol may read it, so it is not denied to her.
	rec = doAs(t, h, "GET", "/api/p/"+p.ID+"/scope", nil, c["carol"])
	json.Unmarshal(rec.Body.Bytes(), &out)
	if len(out.Deny) != 0 {
		t.Fatalf("carol, who is granted the folder, was told it is denied: %v", out.Deny)
	}
}

// Under Lock #3, legacy journal /store/list endpoints return 426 Upgrade Required
// with "brew upgrade beardrive" regardless of X-Bdrive-Perms or caller role, while
// /sync/pull enforces per-account visibility filtering on vault/.
func TestOldClientIsRefusedOnAProjectWithFolderRules(t *testing.T) {
	h, _, c, p, _ := hiddenHub(t)
	// No X-Bdrive-Perms header: an older bdrive gets 426 Upgrade Required on journal/.
	for _, who := range []string{"bob", "alice"} {
		rec := doAs(t, h, "GET", "/api/p/"+p.ID+"/store/list?prefix=journal/", nil, c[who])
		if rec.Code != http.StatusUpgradeRequired {
			t.Fatalf("%s old client store/list journal/ = %d %s, want 426", who, rec.Code, rec.Body)
		}
		if !strings.Contains(rec.Body.String(), "brew upgrade beardrive") {
			t.Errorf("%s 426 refusal missing brew upgrade beardrive: %s", who, rec.Body)
		}
	}
	// Sync v2 /sync/pull works with 200 and hides vault/ from bob.
	bobPull := doAs(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c["bob"])
	if bobPull.Code != 200 || strings.Contains(bobPull.Body.String(), "vault/") {
		t.Fatalf("bob /sync/pull = %d %s", bobPull.Code, bobPull.Body)
	}
}

// The refusal must not reach a project that has no folder rules: every hub in
// the world is running clients without this header today.
func TestOldClientKeepsWorkingWithoutFolderRules(t *testing.T) {
	h, _, c, p := permHub(t)
	for _, url := range []string{
		"/api/p/" + p.ID + "/store/list?prefix=journal/",
		"/api/p/" + p.ID + "/store/exists?key=blobs/" + strings.Repeat("a", 64),
	} {
		if rec := doAs(t, h, "GET", url, nil, c["bob"]); rec.Code == http.StatusForbidden {
			t.Errorf("%s refused a client on a project with no rules: %d %s", url, rec.Code, rec.Body)
		}
	}
}

// TestRevokingAFolderDoesNotBrickTheDevicesJournal.
//
// push sends the WHOLE local journal file every cycle — it is one append-only
// object — so the body repeats every op the device has ever written. Judging
// that history against today's folder rules means a member who had access to a
// folder, wrote there, and then lost it has every later push refused over ops
// the hub itself already holds: their sync is dead for the entire project,
// permanently, with no recovery but editing their journal by hand.
//
// The rule is that only what a push ADDS is judged. Everything the hub already
// stored was authorized when it was written and is already being served
// (filtered) to everyone.
func TestRevokingAFolderDoesNotBrickTheDevicesJournal(t *testing.T) {
	h, _, c, p := permHub(t)
	const dev = "bob-laptop"
	secRegisterDevice(t, h, p.ID, c["bob"], dev, dev, "darwin")

	push := func(ops []journal.Op) *httptest.ResponseRecorder {
		t.Helper()
		body, err := journal.Marshal(ops)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST",
			"/api/p/"+p.ID+"/sync/push", bytes.NewReader(jsonlToSyncPushBody(string(body))))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(c["bob"])
		req.Header.Set("X-Bdrive-Device", dev)
		req.Header.Set("X-Bdrive-Perms", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	op := func(seq int64, path string) journal.Op {
		return journal.Op{
			Seq: seq, Lamport: seq, Time: time.Now().UTC(), Device: dev, User: "bob@x.io",
			Kind: journal.KindPut, Path: path,
			Blob: strings.Repeat(string(rune('a'+seq)), 64), Size: 1,
		}
	}

	// While bob may write it, he journals a file inside what will become a
	// restricted folder — plus ordinary work outside it.
	history := []journal.Op{op(1, "notes/a.md"), op(2, "vault/mine.md")}
	if rec := push(history); rec.Code != 200 {
		t.Fatalf("control: bob's original push failed: %d %s", rec.Code, rec.Body)
	}

	// Alice restricts the folder away from him.
	rule := map[string]any{"prefix": "vault", "default": PermNone}
	if rec := doAs(t, h, "PUT", "/api/p/"+p.ID+"/folders", rule, c["alice"]); rec.Code != 200 {
		t.Fatalf("restrict: %d %s", rec.Code, rec.Body)
	}

	// Bob's next cycle sends the whole journal again — the two old ops plus one
	// new one, entirely outside the restricted folder.
	next := append(append([]journal.Op{}, history...), op(3, "notes/b.md"))
	if rec := push(next); rec.Code != 200 {
		t.Fatalf("a revocation bricked bob's journal: %d %s — every later push is refused "+
			"over ops the hub already holds", rec.Code, rec.Body)
	}

	// The rule still bites on anything NEW inside the folder.
	bad := append(append([]journal.Op{}, next...), op(4, "vault/after.md"))
	if rec := push(bad); rec.Code != http.StatusForbidden {
		t.Fatalf("a new op inside the restricted folder was accepted: %d %s", rec.Code, rec.Body)
	}
}

// TestSec_Folder_ARewrittenSeqCannotSmuggleAHiddenPath.
//
// "Already stored, do not re-judge" has to mean the same OP, not the same
// number. journalKeepsItsOps deliberately refuses truncation but not
// rewriting-in-place, so a device may replace what Seq 1 says — and if the
// folder gate skipped every Seq the hub already holds, re-pointing an old Seq
// at a restricted path would walk straight past it.
//
// This is the hole the first version of the brick fix opened, caught by the
// phase-1 test it broke.
func TestSec_Folder_ARewrittenSeqCannotSmuggleAHiddenPath(t *testing.T) {
	h, _, c, p := folderHub(t) // "locked/" is read-only for bob
	const dev = "bob-rewriter"
	secRegisterDevice(t, h, p.ID, c["bob"], dev, dev, "darwin")

	push := func(ops []journal.Op) *httptest.ResponseRecorder {
		t.Helper()
		body, err := journal.Marshal(ops)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest("POST",
			"/api/p/"+p.ID+"/sync/push", bytes.NewReader(jsonlToSyncPushBody(string(body))))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(c["bob"])
		req.Header.Set("X-Bdrive-Device", dev)
		req.Header.Set("X-Bdrive-Perms", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(seq int64, path string) journal.Op {
		return journal.Op{
			Seq: seq, Lamport: seq, Time: t0.Add(time.Duration(seq) * time.Second), Device: dev, User: "bob@x.io",
			Kind: journal.KindPut, Path: path, Blob: strings.Repeat("f", 64), Size: 1,
		}
	}

	if rec := push([]journal.Op{at(1, "notes/ok.md")}); rec.Code != 200 {
		t.Fatalf("control: the first push failed: %d %s", rec.Code, rec.Body)
	}
	// Same Seq, different path — into the folder bob may only read.
	// In S2 OpStore, redefining a committed seq is strictly rejected with 409 Conflict
	// (before folder scope checks), or 403 Forbidden.
	if rec := push([]journal.Op{at(1, "locked/smuggled.md")}); rec.Code != http.StatusForbidden && rec.Code != http.StatusConflict {
		t.Fatalf("re-pointing Seq 1 at a read-only folder was accepted: %d %s", rec.Code, rec.Body)
	}
	// And re-sending the genuine op is still fine — that is the protocol.
	if rec := push([]journal.Op{at(1, "notes/ok.md"), at(2, "notes/two.md")}); rec.Code != 200 {
		t.Fatalf("re-sending stored history was refused: %d %s", rec.Code, rec.Body)
	}
}

// TestSec_Folder_ManifestIsGatedLikeTheBlobItStandsFor.
//
// Delta sync stores a large file as chunks plus a manifest, and the manifest's
// key is the FILE's sha — the same key space as blobs/. Gating blobs/ and not
// manifests/ was a full disclosure of any hidden file over the chunking
// threshold: the manifest names its chunks and the chunks are the content.
//
// chunks/ is deliberately NOT gated — a chunk's key is its own hash, never an
// Op.Blob, so it is in no visible-sha set and gating it would make every large
// file unfetchable for a filtered account. It is safe because a chunk sha is
// reachable only through a manifest, which is gated, and chunks are kept out
// of the listing.
func TestSec_Folder_ManifestIsGatedLikeTheBlobItStandsFor(t *testing.T) {
	h, _, c, p, sha := hiddenHub(t)
	for _, key := range []string{"blobs/" + sha, "manifests/" + sha} {
		rec := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/object?key="+key, nil, c["bob"], modern)
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s answered a denied member: %d %s", key, rec.Code, rec.Body)
		}
		ex := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/exists?key="+key, nil, c["bob"], modern)
		if strings.Contains(ex.Body.String(), "true") {
			t.Errorf("store/exists confirmed %s to a denied member: %s", key, ex.Body)
		}
	}
	// Carol may read the folder, so the same doors answer for her — a manifest
	// that does not exist yet is a 404 about absence, not about permission,
	// which is why only the blob is asserted to succeed here.
	if rec := sec12agDo(t, h, "GET", "/api/p/"+p.ID+"/store/object?key=blobs/"+sha, nil, c["carol"], modern); rec.Code != 200 {
		t.Errorf("carol was refused content she may read: %d %s", rec.Code, rec.Body)
	}
	// Chunks are listed only when a manifest this account may read names them.
	// These fixtures are all far under the chunking threshold, so nothing here
	// is chunked and the correct answer is an empty list — the assertion that
	// matters is that it does not error, since the path it takes now fetches
	// manifests. chunks_test.go covers real chunked content.
	sizes := storeList(t, h, p.ID, "chunks/", c["bob"])
	if len(sizes) != 0 {
		t.Errorf("chunks were listed for content nothing chunked: %v", sizes)
	}
}

// A project can be full of READ-ONLY folders and hide nothing from anyone.
// Treating that as filtered costs every read a pass over the rules and puts
// every journal through the line filter — and, the part that is a bug rather
// than a cost, refuses that member's older devices under the filtered-journal
// capability check over folders that are not hidden from them.
func TestReadOnlyFoldersAloneDoNotMakeAMemberFiltered(t *testing.T) {
	h, _, c, p := folderHub(t) // "locked/" is read-only for bob, not hidden
	secRegisterDevice(t, h, p.ID, c["alice"], "alice-dev", "Alice", "darwin")
	if r1 := pushJournal(t, h, p.ID, c["alice"], "alice-dev", "alice@x.io", 1, "locked/a.md"); r1.Code != 200 {
		t.Fatalf("seed locked/a.md: %d %s", r1.Code, r1.Body)
	}

	// Read-only folder is visible (not hidden) to bob on /sync/pull.
	if rec := doAs(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c["bob"]); rec.Code != 200 || !strings.Contains(rec.Body.String(), "locked/a.md") {
		t.Fatalf("read-only folder broke or hid locked/a.md on /sync/pull: %d %s", rec.Code, rec.Body)
	}
	// Adding a genuinely hidden folder hides vault/ from /sync/pull and names it in /scope deny.
	hidden := map[string]any{"prefix": "vault", "default": PermNone}
	if rec := doAs(t, h, "PUT", "/api/p/"+p.ID+"/folders", hidden, c["alice"]); rec.Code != 200 {
		t.Fatalf("set hidden rule: %d %s", rec.Code, rec.Body)
	}
	if r2 := pushJournal(t, h, p.ID, c["alice"], "alice-dev", "alice@x.io", 2, "vault/s.md"); r2.Code != 200 {
		t.Fatalf("seed vault/s.md: %d %s", r2.Code, r2.Body)
	}
	if rec := doAs(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c["bob"]); rec.Code != 200 || strings.Contains(rec.Body.String(), "vault/s.md") {
		t.Fatalf("bob /sync/pull leaked or failed with hidden folder: %d %s", rec.Code, rec.Body)
	}
	scopeRec := doAs(t, h, "GET", "/api/p/"+p.ID+"/scope", nil, c["bob"])
	if scopeRec.Code != 200 || !strings.Contains(scopeRec.Body.String(), `"vault/"`) {
		t.Fatalf("bob /scope missing vault/ in deny: %d %s", scopeRec.Code, scopeRec.Body)
	}
}

// An OLD client that edits a read-only folder is in a worse spot than a new
// one, and the refusal should say so. Its journal is append-only, so the
// refused op rides along in every later push and the project stays pull-only
// on that machine until the local edit is removed — where a client that knows
// about /scope simply has the edit reverted and carries on.
//
// Not refused up front: it is only projects with something HIDDEN that break
// the byte-offset contract, and refusing a device over a read-only folder it
// may never touch is the over-refusal an earlier pass removed.
func TestOldClientPushRefusalSaysToUpgrade(t *testing.T) {
	h, _, c, p := folderHub(t) // "locked/" is read-only for bob
	const dev = "bob-old"
	secRegisterDevice(t, h, p.ID, c["bob"], dev, dev, "darwin")

	body, err := journal.Marshal([]journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: dev, User: "bob@x.io",
		Kind: journal.KindPut, Path: "locked/x.md", Blob: strings.Repeat("a", 64), Size: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	send := func(hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST",
			"/api/p/"+p.ID+"/sync/push", bytes.NewReader(jsonlToSyncPushBody(string(body))))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(c["bob"])
		req.Header.Set("X-Bdrive-Device", dev)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	old := send(nil)
	if old.Code != http.StatusForbidden || !strings.Contains(old.Body.String(), "upgrade bdrive") {
		t.Errorf("an old client's refusal does not say to upgrade: %d %s", old.Code, old.Body)
	}
	// A current client is stale or hostile, not out of date — telling it to
	// upgrade would send its user chasing the wrong thing.
	cur := send(modern)
	if cur.Code != http.StatusForbidden {
		t.Fatalf("a current client was not refused: %d %s", cur.Code, cur.Body)
	}
	if strings.Contains(cur.Body.String(), "upgrade") {
		t.Errorf("a current client was told to upgrade: %s", cur.Body)
	}
	if !strings.Contains(cur.Body.String(), "locked/x.md") {
		t.Errorf("the refusal does not name the path: %s", cur.Body)
	}
}

// TestMergingAloneChangesNothingForOldClients is the merge-safety question
// asked as a test: does shipping this break the devices already in the field?
//
// It does not. Every gate is behind "this project has folder rules", so until
// somebody creates one, an old client — no X-Bdrive-Perms header at all — reads
// and WRITES exactly as before. The write half matters most and the other
// old-client tests only cover reads.
func TestMergingAloneChangesNothingForOldClients(t *testing.T) {
	h, _, c, p := permHub(t) // no folder rules anywhere
	const dev = "field-device"
	secRegisterDevice(t, h, p.ID, c["bob"], dev, dev, "darwin")

	// Reads, with no capability header.
	for _, url := range []string{
		"/api/p/" + p.ID + "/sync/pull?after_seq=0",
		"/api/p/" + p.ID + "/store/list?prefix=blobs/",
		"/api/p/" + p.ID + "/store/exists?key=blobs/" + strings.Repeat("a", 64),
		"/api/p/" + p.ID + "/tree",
	} {
		if rec := doAs(t, h, "GET", url, nil, c["bob"]); rec.Code != 200 {
			t.Errorf("%s: %d %s — an old client broke on a hub with no folder rules", url, rec.Code, rec.Body)
		}
	}

	// And the write path, which is the one that would strand a device.
	body, err := journal.Marshal([]journal.Op{{
		Seq: 1, Lamport: 1, Time: time.Now().UTC(), Device: dev, User: "bob@x.io",
		Kind: journal.KindPut, Path: "notes/from-the-field.md",
		Blob: strings.Repeat("b", 64), Size: 1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST",
		"/api/p/"+p.ID+"/sync/push", bytes.NewReader(jsonlToSyncPushBody(string(body))))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(c["bob"])
	req.Header.Set("X-Bdrive-Device", dev)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("an old client could not push to a hub with no folder rules: %d %s", rec.Code, rec.Body)
	}

	// A READ-ONLY folder still does not strand it: nothing is hidden, so the
	// capability check does not fire and it keeps syncing — right up until
	// somebody edits a file inside that folder.
	if r2 := doAs(t, h, "PUT", "/api/p/"+p.ID+"/folders",
		map[string]any{"prefix": "locked", "default": PermRead}, c["alice"]); r2.Code != 200 {
		t.Fatalf("set read-only rule: %d %s", r2.Code, r2.Body)
	}
	if r3 := doAs(t, h, "GET", "/api/p/"+p.ID+"/sync/pull?after_seq=0", nil, c["bob"]); r3.Code != 200 {
		t.Fatalf("a read-only folder stranded a client on /sync/pull: %d %s", r3.Code, r3.Body)
	}
}
