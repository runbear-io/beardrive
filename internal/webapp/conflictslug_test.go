package webapp

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// The hub's parked copies carry the same <who> as the sync engine's and the
// browser's (fixture shared with internal/journal and frontend lib/conflict.ts).
func TestConflictPathSlugFixture(t *testing.T) {
	b, err := os.ReadFile("../journal/testdata/conflict_slugs.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct{ Cases []struct{ Name, Slug string } }
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
	for _, c := range f.Cases {
		if c.Name == "" {
			continue // conflictPath falls back to the email, then "hub"
		}
		got := conflictPath("plan.md", User{Name: c.Name}, at)
		want := "plan.bdrive-conflict-" + c.Slug + "-20261220T010203Z.md"
		if got != want {
			t.Errorf("conflictPath(name %q) = %q, want %q", c.Name, got, want)
		}
		if _, ok := shiftConflictName(got, 1); !ok || !strings.HasPrefix(got, "plan.bdrive-conflict-") {
			t.Errorf("%q is not recognized as a conflict copy", got)
		}
		if orig, _, _, ok := parseConflictPath(got); !ok || orig != "plan.md" {
			t.Errorf("%q does not match the search index's conflict pattern", got)
		}
	}
}
