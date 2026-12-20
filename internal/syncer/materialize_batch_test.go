package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/store"
)

// worktreeDevice is a mount whose blob store is empty: every file it holds
// lives only in its worktree, recorded in its state cache — the state the
// Worktree-as-Store reclaim leaves behind.
func worktreeDevice(t *testing.T, files map[string]string) *Session {
	t.Helper()
	t.Setenv("BDRIVE_HOME", t.TempDir())
	s := newDevice(t, "self", nil)
	s.MountID = "m"
	cache := map[string]store.CachedFile{}
	for rel, content := range files {
		write(t, s.Folder, rel, content)
		fi, err := os.Stat(filepath.Join(s.Folder, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		cache[rel] = store.CachedFile{Blob: shaOf(content), Size: fi.Size(), Mode: 0o644, MTimeNS: fi.ModTime().UnixNano()}
	}
	if err := s.Store.SaveCache("m", cache); err != nil {
		t.Fatal(err)
	}
	return s
}

func shaOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// materializeOnce runs one materialize pass over the mount's cache plus want.
func materializeOnce(t *testing.T, s *Session, want map[string]string) {
	t.Helper()
	cache, err := s.Store.LoadCacheReadOnly("m")
	if err != nil {
		t.Fatal(err)
	}
	target := map[string]journal.FileState{}
	for rel, c := range cache {
		target[rel] = journal.FileState{Blob: c.Blob, Size: c.Size, Mode: c.Mode}
	}
	for rel, content := range want {
		target[rel] = journal.FileState{Blob: shaOf(content), Size: int64(len(content)), Mode: 0o644}
	}
	filter, err := loadFilter(s.Folder, nil)
	if err != nil {
		t.Fatal(err)
	}
	ov := newCacheOverlay(cache)
	if _, err := s.materializeOverlay(context.Background(), target, ov, filter); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.ApplyCacheDelta("m", ov.puts, ov.deleteList()); err != nil {
		t.Fatal(err)
	}
}

func wantFile(t *testing.T, s *Session, rel, content string) {
	t.Helper()
	if got := read(t, s.Folder, rel); got != content {
		t.Fatalf("%s = %q, want %q", rel, got, content)
	}
}

func wantAbsent(t *testing.T, s *Session, rel string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(s.Folder, filepath.FromSlash(rel))); !os.IsNotExist(err) {
		t.Fatalf("%s exists (%v), want it left unwritten", rel, err)
	}
}

// Several new paths share content another file of the mount already holds:
// all are written from that worktree copy, and a path whose content no
// worktree holds waits without failing the pass, then lands once its
// content arrives.
func TestMaterializeBatchedWorktreeContent(t *testing.T) {
	s := worktreeDevice(t, map[string]string{"docs/source.md": "shared\n", "other.md": "other\n"})
	materializeOnce(t, s, map[string]string{
		"copy-a.md":    "shared\n",
		"copy-b.md":    "shared\n",
		"nested/c.md":  "other\n",
		"elsewhere.md": "held by no worktree\n",
	})
	wantFile(t, s, "copy-a.md", "shared\n")
	wantFile(t, s, "copy-b.md", "shared\n")
	wantFile(t, s, "nested/c.md", "other\n")
	wantAbsent(t, s, "elsewhere.md")
	wantFile(t, s, "docs/source.md", "shared\n")

	if _, _, err := s.Store.PutBlobBytes([]byte("held by no worktree\n")); err != nil {
		t.Fatal(err)
	}
	materializeOnce(t, s, map[string]string{"elsewhere.md": "held by no worktree\n"})
	wantFile(t, s, "elsewhere.md", "held by no worktree\n")
}

// A single missing path takes the same route without a batch query.
func TestMaterializeSingleDeferredPath(t *testing.T) {
	s := worktreeDevice(t, map[string]string{"source.md": "one\n"})
	materializeOnce(t, s, map[string]string{"copy.md": "one\n"})
	wantFile(t, s, "copy.md", "one\n")
}

// A cache row whose file changed on disk is not a source: its bytes no
// longer hash to the recorded SHA. Every path wanting that content stays
// unwritten, the edited file is left alone, and the paths land on a later
// pass once the content is available.
func TestMaterializeStaleWorktreeSource(t *testing.T) {
	s := worktreeDevice(t, map[string]string{"source.md": "recorded\n"})
	write(t, s.Folder, "source.md", "edited since\n")
	materializeOnce(t, s, map[string]string{"a.md": "recorded\n", "b.md": "recorded\n"})
	wantAbsent(t, s, "a.md")
	wantAbsent(t, s, "b.md")
	wantFile(t, s, "source.md", "edited since\n")
	if s.Store.HasBlob(shaOf("recorded\n")) {
		t.Fatal("edited bytes were stored under the recorded SHA")
	}

	if _, _, err := s.Store.PutBlobBytes([]byte("recorded\n")); err != nil {
		t.Fatal(err)
	}
	materializeOnce(t, s, map[string]string{"a.md": "recorded\n", "b.md": "recorded\n"})
	wantFile(t, s, "a.md", "recorded\n")
	wantFile(t, s, "b.md", "recorded\n")
}

// Paths that are not deferred still find worktree content on the spot: a
// path under a read-only folder, and an untracked file already holding the
// wanted bytes.
func TestMaterializeImmediateWorktreeContent(t *testing.T) {
	s := worktreeDevice(t, map[string]string{"source.md": "team copy\n"})
	s.readOnly = []string{"locked/"}
	write(t, s.Folder, "adopt.md", "team copy\n")
	materializeOnce(t, s, map[string]string{
		"locked/x.md": "team copy\n",
		"adopt.md":    "team copy\n",
		"fresh.md":    "team copy\n",
	})
	wantFile(t, s, "locked/x.md", "team copy\n")
	wantFile(t, s, "adopt.md", "team copy\n")
	wantFile(t, s, "fresh.md", "team copy\n")
	cache, err := s.Store.LoadCacheReadOnly("m")
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"locked/x.md", "adopt.md", "fresh.md"} {
		if cache[rel].Blob != shaOf("team copy\n") {
			t.Fatalf("%s not recorded in the cache: %+v", rel, cache[rel])
		}
	}
}

// A read-only path whose content no worktree holds and no hub can supply is
// left as it is, never replaced with nothing.
func TestMaterializeReadOnlyWithoutSource(t *testing.T) {
	s := worktreeDevice(t, map[string]string{"source.md": "x\n"})
	s.readOnly = []string{"locked/"}
	write(t, s.Folder, "locked/kept.md", "local\n")
	materializeOnce(t, s, map[string]string{"locked/kept.md": "nowhere\n", "locked/new.md": "nowhere\n"})
	wantFile(t, s, "locked/kept.md", "local\n")
	wantAbsent(t, s, "locked/new.md")
}
