package journal

import (
	"encoding/json"
	"os"
	"testing"
)

// conflictSlugCases is the fixture the hub and the browser are pinned to too.
func conflictSlugCases(t *testing.T) []struct{ Name, Slug string } {
	t.Helper()
	b, err := os.ReadFile("testdata/conflict_slugs.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Cases []struct{ Name, Slug string } }
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f.Cases
}

func TestConflictSlugFixture(t *testing.T) {
	for _, c := range conflictSlugCases(t) {
		if got := ConflictSlug(c.Name); got != c.Slug {
			t.Errorf("ConflictSlug(%q) = %q, want %q", c.Name, got, c.Slug)
		}
	}
}
