package store

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestFindMaterializedBlobVerifiesLaterPages(t *testing.T) {
	s := openTestStore(t)
	active, inactive := t.TempDir(), t.TempDir()
	sha := fmt.Sprintf("%x", sha256.Sum256([]byte("good")))
	cf := CachedFile{Blob: sha, Size: 4}
	for _, root := range []string{active, inactive} {
		if err := os.WriteFile(filepath.Join(root, "valid"), []byte("good"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveCache("inactive", map[string]CachedFile{"valid": cf}); err != nil {
		t.Fatal(err)
	}
	files := map[string]CachedFile{"edited": cf, "link": cf}
	for i := range 128 {
		files[fmt.Sprintf("missing-%d", i)] = cf
	}
	if err := os.WriteFile(filepath.Join(active, "edited"), []byte("evil"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(inactive, "valid"), filepath.Join(active, "link")); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCache("active", files); err != nil {
		t.Fatal(err)
	}
	roots := map[string]string{"active": active}
	if _, err := s.FindMaterializedBlob(roots, sha); !os.IsNotExist(err) {
		t.Fatalf("unexpected source: %v", err)
	}
	if err := s.ApplyCacheDelta("active", map[string]CachedFile{"valid": cf}, nil); err != nil {
		t.Fatal(err)
	}
	f, err := s.FindMaterializedBlob(roots, sha)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if b, err := io.ReadAll(f); err != nil || string(b) != "good" || f.Name() != filepath.Join(active, "valid") {
		t.Fatalf("read %q from %q: %v", b, f.Name(), err)
	}
}

func TestMatchingMaterializedBlobsAcrossBatches(t *testing.T) {
	s := openTestStore(t)
	shas := make([]string, 1001)
	for i := range shas {
		shas[i] = fmt.Sprintf("%064x", i)
	}
	for _, id := range []string{"one", "two"} {
		if err := s.SaveCache(id, map[string]CachedFile{"a": {Blob: shas[0]}, "b": {Blob: shas[1000]}, "c": {Blob: shas[501]}}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.MatchingMaterializedBlobs(append(shas, shas[0], ""))
	if err != nil || len(got) != 3 || !got[shas[0]] || !got[shas[501]] || !got[shas[1000]] {
		t.Fatalf("matches %v: %v", got, err)
	}
}
