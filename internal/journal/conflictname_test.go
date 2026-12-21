package journal

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

type conflictNameFixture struct {
	Build []struct{ Path, Who, Name string }
	Parse []struct{ Name, Original, Who string }
}

func loadConflictNames(t *testing.T) conflictNameFixture {
	t.Helper()
	b, err := os.ReadFile("testdata/conflict_names.json")
	if err != nil {
		t.Fatal(err)
	}
	var f conflictNameFixture
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// #451: a copy keeps its ending last, and both shapes still parse.
func TestConflictNameFixture(t *testing.T) {
	f := loadConflictNames(t)
	at := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
	for _, c := range f.Build {
		got := ConflictName(c.Path, c.Who, at)
		if got != c.Name {
			t.Errorf("ConflictName(%q) = %q, want %q", c.Path, got, c.Name)
		}
		if orig, _, when, ok := ParseConflictName(got); !ok || orig != c.Path || !when.Equal(at) {
			t.Errorf("ParseConflictName(%q) = %q %v %v", got, orig, when, ok)
		}
		if !hasAnyPrefix(got, ConflictPrefixes(c.Path)) {
			t.Errorf("ConflictPrefixes(%q) miss %q", c.Path, got)
		}
		if !hasAnyPrefix(LegacyConflictName(c.Path, c.Who, at), ConflictPrefixes(c.Path)) {
			t.Errorf("ConflictPrefixes(%q) miss the old shape", c.Path)
		}
		next, ok := ShiftConflictName(got, 1)
		if want := ConflictName(c.Path, c.Who, at.Add(time.Second)); !ok || next != want {
			t.Errorf("ShiftConflictName(%q) = %q, want %q", got, next, want)
		}
	}
	for _, c := range f.Parse {
		orig, who, _, ok := ParseConflictName(c.Name)
		if ok != (c.Original != "") || orig != c.Original || who != c.Who {
			t.Errorf("ParseConflictName(%q) = %q %q %v, want %q %q", c.Name, orig, who, ok, c.Original, c.Who)
		}
	}
}

func TestConflictNameStaysUnderNameMax(t *testing.T) {
	long := strings.Repeat("x", 300) + ".md"
	got := ConflictName("d/"+long, strings.Repeat("w", 64), time.Now())
	if base := got[2:]; len(base) > 255 || !strings.HasSuffix(base, ".md") {
		t.Fatalf("base %d bytes: %q", len(base), base)
	}
}

func hasAnyPrefix(s string, ps []string) bool {
	for _, p := range ps {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
