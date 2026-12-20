package webapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runbear-io/beardrive/internal/remote"
)

// A move is a rename, not a copy: a file far past the old 64 MiB copy cap
// moves with its sha unchanged, and a device syncing afterwards finds it only
// at the new path.
func TestMCPMoveIsARenameNotACopy(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	big := make([]byte, 65<<20)
	for i := range big {
		big[i] = byte(i * 7)
	}
	sum := sha256.Sum256(big)
	want := hex.EncodeToString(sum[:])
	if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/upload/content?path=big.bin", big, f.cookies["alice"]); rec.Code != 200 {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body)
	}

	// A peer device syncing through the hub, the way every real device does.
	auth := f.srv.Auth.(*BuiltinAuth)
	var aliceID string
	auth.mu.Lock()
	for id, u := range auth.users {
		if u.Email == "alice@x.io" {
			aliceID = id
		}
	}
	auth.mu.Unlock()
	tok, err := auth.issueToken(aliceID, "peer")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("BDRIVE_TOKEN", tok)
	t.Setenv("BDRIVE_HOME", t.TempDir())
	be, err := remote.Open(context.Background(), f.ts.URL+"/p/"+f.wiki.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { be.Close() })
	peer := sec13obSyncDevice(t, "peer", be)
	if res, err := peer.Cycle(context.Background()); err != nil {
		t.Fatal(err)
	} else if _, err := os.Stat(filepath.Join(peer.Folder, "big.bin")); err != nil {
		t.Fatalf("peer did not receive the seed: %v (%+v)", err, res)
	}

	cs := f.session(f.connect("alice", f.wiki.ID))
	out := mustCall(t, cs, "move", map[string]any{"from": root + "/big.bin", "to": root + "/archive/big.bin"})
	if !strings.Contains(out, "moved") {
		t.Fatalf("move = %s", out)
	}
	if got := storedSHA(t, f, "archive/big.bin"); got != want {
		t.Fatalf("moved file sha = %s, want %s", short(got), short(want))
	}
	if liveIn(t, f, "big.bin") {
		t.Fatal("source still exists after move")
	}

	for i := 0; i < 2; i++ {
		if _, err := peer.Cycle(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(filepath.Join(peer.Folder, "big.bin")); !os.IsNotExist(err) {
		t.Fatalf("peer still has the old path: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(peer.Folder, "archive", "big.bin"))
	if err != nil {
		t.Fatalf("peer lacks the new path: %v", err)
	}
	if s := sha256.Sum256(got); hex.EncodeToString(s[:]) != want {
		t.Fatal("peer's moved file has different content")
	}
}

// A move is not a loss: an agent reorganizing a folder moves far more than
// the delete window's limit without ever being asked to confirm, and never
// leaves a duplicate behind.
func TestMCPMovesDoNotCountTowardTheDeleteWindow(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	cs := f.session(f.connect("alice", f.wiki.ID))
	const n = 25
	if n <= mcpDeleteLimit {
		t.Fatalf("test must exceed the delete limit (%d)", mcpDeleteLimit)
	}
	for i := 0; i < n; i++ {
		mustCall(t, cs, "write", map[string]any{"path": fmt.Sprintf("%s/in/%d.md", root, i), "content": fmt.Sprint(i)})
	}
	for i := 0; i < n; i++ {
		out, isErr := callTool(t, cs, "move", map[string]any{
			"from": fmt.Sprintf("%s/in/%d.md", root, i), "to": fmt.Sprintf("%s/out/%d.md", root, i),
		})
		if isErr {
			t.Fatalf("move %d refused: %s", i, out)
		}
	}
	for i := 0; i < n; i++ {
		if liveIn(t, f, fmt.Sprintf("in/%d.md", i)) {
			t.Fatalf("in/%d.md left behind as a duplicate", i)
		}
		if !liveIn(t, f, fmt.Sprintf("out/%d.md", i)) {
			t.Fatalf("out/%d.md missing", i)
		}
	}
}

// Moving into a read-only folder writes there, and moving out of one deletes
// there: both are refused, and neither touches either path. A source the
// caller cannot see is "no such file", never a permission error.
func TestMCPMoveHonorsFolderPermissions(t *testing.T) {
	f := newMCPHub(t)
	root := "/" + f.wiki.ID
	for _, p := range []string{"open/a.md", "locked/b.md", "hidden/c.md"} {
		if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/upload/content?path="+p, "x", f.cookies["alice"]); rec.Code != 200 {
			t.Fatalf("seed %s: %d %s", p, rec.Code, rec.Body)
		}
	}
	for prefix, lvl := range map[string]string{"locked/": PermRead, "hidden/": PermNone} {
		if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/folders",
			map[string]any{"prefix": prefix, "default": lvl}, f.cookies["alice"]); rec.Code != 200 {
			t.Fatalf("folder rule %s: %d %s", prefix, rec.Code, rec.Body)
		}
	}
	cs := f.session(f.connect("bob", f.wiki.ID))

	for _, c := range []struct{ from, to string }{
		{"open/a.md", "locked/a.md"}, // into read-only
		{"locked/b.md", "open/b.md"}, // out of read-only
	} {
		if out, isErr := callTool(t, cs, "move", map[string]any{"from": root + "/" + c.from, "to": root + "/" + c.to}); !isErr {
			t.Fatalf("move %s → %s allowed: %s", c.from, c.to, out)
		}
		if !liveIn(t, f, c.from) || liveIn(t, f, c.to) {
			t.Fatalf("refused move %s → %s changed the project", c.from, c.to)
		}
	}

	out, isErr := callTool(t, cs, "move", map[string]any{"from": root + "/hidden/c.md", "to": root + "/open/c.md"})
	msg := strings.ReplaceAll(out, f.wiki.ID, "<project>")
	if !isErr || !strings.Contains(msg, "no such file") || strings.Contains(msg, "403") {
		t.Fatalf("move of a hidden source = %v %s", isErr, out)
	}
	// The endpoint itself answers 404, not 403, for a hidden source.
	if rec := doAs(t, f.h, "POST", "/api/p/"+f.wiki.ID+"/move",
		map[string]string{"from": "hidden/c.md", "to": "open/c.md"}, f.cookies["bob"]); rec.Code != 404 {
		t.Fatalf("hidden source via /move: %d %s", rec.Code, rec.Body)
	}
	if !liveIn(t, f, "hidden/c.md") {
		t.Fatal("hidden file moved")
	}
}

// liveIn reports whether path is a live file in the fixture's project now
// (existsIn asks history, which a moved-away path still has).
func liveIn(t *testing.T, f *mcpFixture, path string) bool {
	t.Helper()
	_, v, err := f.srv.projectVolume(f.wiki.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rs, ok := v.source.(*RemoteSource); ok && rs.ops != nil {
		_, live, err := rs.ops.LiveFile(context.Background(), f.wiki.ID, path)
		if err != nil {
			t.Fatal(err)
		}
		return live
	}
	v.invalidate()
	snap, err := v.snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, ok := snap.files[path]
	return ok
}

// The /move endpoint refuses a file/folder name collision on its own — a
// direct API or desktop caller does not go through the MCP wrapper's check.
func TestMoveEndpointRefusesNameCollisions(t *testing.T) {
	f := newMCPHub(t)
	for _, p := range []string{"a.md", "docs/x.md", "note"} {
		if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/upload/content?path="+p, []byte("x"), f.cookies["alice"]); rec.Code != 200 {
			t.Fatalf("seed %s: %d %s", p, rec.Code, rec.Body)
		}
	}
	for _, to := range []string{"docs", "note/a.md"} {
		rec := doAs(t, f.h, "POST", "/api/p/"+f.wiki.ID+"/move",
			map[string]string{"from": "a.md", "to": to}, f.cookies["alice"])
		if rec.Code != 409 {
			t.Fatalf("move a.md → %s: %d %s, want 409", to, rec.Code, rec.Body)
		}
		if liveIn(t, f, to) || !liveIn(t, f, "a.md") {
			t.Fatalf("refused move a.md → %s changed the project", to)
		}
	}
	if rec := doAs(t, f.h, "POST", "/api/p/"+f.wiki.ID+"/move",
		map[string]string{"from": "a.md", "to": "docs/a.md"}, f.cookies["alice"]); rec.Code != 200 {
		t.Fatalf("plain move: %d %s", rec.Code, rec.Body)
	}
}

// A collision with a path the caller cannot read must not be told apart from
// an ordinary one: bob's refusal is byte-identical whether the path in his way
// is a visible file or a hidden folder/file. Run on every backend the hub
// reads its fold from: the snapshot path and each OpStore.
func TestMoveEndpointCollisionWithHiddenPathIsGeneric(t *testing.T) {
	type hub func(t *testing.T, seed []string) *mcpFixture
	run := func(t *testing.T, mk hub) {
		refuse := func(seed []string) map[string]string {
			f := mk(t, seed)
			for prefix, lvl := range map[string]string{"secret/": PermNone, "x/": PermNone, "x/hidden/": PermWrite} {
				if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/folders",
					map[string]any{"prefix": prefix, "default": lvl}, f.cookies["alice"]); rec.Code != 200 {
					t.Fatalf("folder rule %s: %d %s", prefix, rec.Code, rec.Body)
				}
			}
			out := map[string]string{}
			for _, to := range []string{"secret", "x/hidden/new.md"} {
				rec := doAs(t, f.h, "POST", "/api/p/"+f.wiki.ID+"/move",
					map[string]string{"from": "a.md", "to": to}, f.cookies["bob"])
				if rec.Code != 409 {
					t.Fatalf("move a.md → %s as bob: %d %s, want 409", to, rec.Code, rec.Body)
				}
				out[to] = rec.Body.String()
			}
			if !liveIn(t, f, "a.md") {
				t.Fatal("a refused move removed the source")
			}
			return out
		}
		visible := refuse([]string{"a.md", "secret", "x/hidden/new.md"})
		hidden := refuse([]string{"a.md", "secret/plan.md", "x/hidden"})
		for to, want := range visible {
			if hidden[to] != want {
				t.Errorf("move to %s: hidden collision %q, visible one %q — the text tells them apart", to, hidden[to], want)
			}
		}
	}
	seeded := func(t *testing.T, f *mcpFixture, seed []string) *mcpFixture {
		for _, p := range seed {
			if rec := doAs(t, f.h, "PUT", "/api/p/"+f.wiki.ID+"/upload/content?path="+p, []byte("x"), f.cookies["alice"]); rec.Code != 200 {
				t.Fatalf("seed %s: %d %s", p, rec.Code, rec.Body)
			}
		}
		return f
	}
	t.Run("snapshot", func(t *testing.T) {
		run(t, func(t *testing.T, seed []string) *mcpFixture {
			f := newMCPHub(t)
			_, v, err := f.srv.projectVolume(f.wiki.ID)
			if err != nil {
				t.Fatal(err)
			}
			v.source.(*RemoteSource).ops = nil
			return seeded(t, f, seed)
		})
	})
	forEachOpStoreBackend(t, func(t *testing.T, ops *OpStore, _ string) {
		run(t, func(t *testing.T, seed []string) *mcpFixture {
			f := newMCPHub(t)
			f.srv.Ops = ops
			_, v, err := f.srv.projectVolume(f.wiki.ID)
			if err != nil {
				t.Fatal(err)
			}
			v.source.(*RemoteSource).ops = ops
			return seeded(t, f, seed)
		})
	})
}
