package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runbear-io/beardrive/internal/secrets"
)

func TestSecretsRoundtripAndIsolation(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	want := map[string][]secrets.Finding{"deploy.md": {{Rule: "aws_access_key_id", Line: 12}}}
	if err := s.SaveSecrets("m1", want); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadSecrets("m1")
	if err != nil || len(got["deploy.md"]) != 1 || got["deploy.md"][0].Line != 12 {
		t.Fatalf("roundtrip = %+v, %v", got, err)
	}
	if other, err := s.LoadSecrets("m2"); err != nil || len(other) != 0 {
		t.Fatalf("mounts must be isolated: %+v %v", other, err)
	}
	// A mount id with a separator is rejected.
	if _, err := s.LoadSecrets("../evil"); err == nil {
		t.Fatal("LoadSecrets accepted a mount id with a separator")
	}
}

// Legacy secrets-m1.json drops foreign keys on migration, and DB files remain
// 0600 inside a 0700 db/ directory.
func TestLoadSecretsDropsForeignKeys(t *testing.T) {
	dir := t.TempDir()
	const raw = `{
	  "notes.md":        [{"rule":"private_key","line":1}],
	  "../../secret.md": [{"rule":"private_key","line":1}],
	  "/etc/shadow":     [{"rule":"private_key","line":1}],
	  "empty.md":        []
	}`
	if err := os.WriteFile(filepath.Join(dir, "secrets-m1.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	got, err := s.LoadSecrets("m1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got["notes.md"]) != 1 {
		t.Fatalf("LoadSecrets = %+v, want only notes.md", got)
	}

	// Saving secrets enforces 0600 on volume.db* inside 0700 db/.
	if err := s.SaveSecrets("m1", map[string][]secrets.Finding{"notes.md": {{Rule: "private_key", Line: 1}}}); err != nil {
		t.Fatal(err)
	}
	dbDir := filepath.Join(s.Dir(), "db")
	dirInfo, err := os.Stat(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("db dir mode = %04o, want 0700", dirInfo.Mode().Perm())
	}
	entries, err := os.ReadDir(dbDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "volume.db") {
			continue
		}
		fi, err := os.Stat(filepath.Join(dbDir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %04o, want 0600", e.Name(), fi.Mode().Perm())
		}
	}
}
