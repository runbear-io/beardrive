package syncer

import (
	"strings"
	"testing"
)

const leadsBase = "id,name,status\n1,Acme,open\n2,Beta,open\n3,Core,open\n"

// Keyed CSV rows merge by the first column, cell by cell, and the answer is
// the same whichever side is "mine" — two devices merging independently must
// push the same bytes.
func TestMergeCSV(t *testing.T) {
	cases := []struct {
		name, a, b, want string // want "" = conflict
	}{
		{"different cells of one row",
			"id,name,status\n1,Acme Inc,open\n2,Beta,open\n3,Core,open\n",
			"id,name,status\n1,Acme,won\n2,Beta,open\n3,Core,open\n",
			"id,name,status\n1,Acme Inc,won\n2,Beta,open\n3,Core,open\n"},
		{"both append rows",
			leadsBase + "4,Dune,open\n",
			leadsBase + "5,Echo,open\n",
			leadsBase + "4,Dune,open\n5,Echo,open\n"},
		{"edit beside a delete",
			"id,name,status\n1,Acme,won\n2,Beta,open\n3,Core,open\n",
			"id,name,status\n1,Acme,open\n3,Core,open\n",
			"id,name,status\n1,Acme,won\n3,Core,open\n"},
		{"same key added twice, same row",
			leadsBase + "4,Dune,open\n",
			leadsBase + "4,Dune,open\n",
			leadsBase + "4,Dune,open\n"},
		{"same key added twice, different rows",
			leadsBase + "4,Dune,open\n",
			leadsBase + "4,Dune,lost\n",
			""},
		{"same cell two ways",
			"id,name,status\n1,Acme,won\n2,Beta,open\n3,Core,open\n",
			"id,name,status\n1,Acme,lost\n2,Beta,open\n3,Core,open\n",
			""},
		{"deleted on one side, edited on the other",
			"id,name,status\n2,Beta,open\n3,Core,open\n",
			"id,name,status\n1,Acme,won\n2,Beta,open\n3,Core,open\n",
			""},
		{"header changed",
			"id,name,stage\n1,Acme,open\n2,Beta,open\n3,Core,open\n",
			"id,name,status\n1,Acme,won\n2,Beta,open\n3,Core,open\n",
			""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ab, ok1 := mergeCSV([]byte(leadsBase), []byte(c.a), []byte(c.b))
			ba, ok2 := mergeCSV([]byte(leadsBase), []byte(c.b), []byte(c.a))
			if ok1 != ok2 || string(ab) != string(ba) {
				t.Fatalf("order changed the result:\n a,b = %q %v\n b,a = %q %v", ab, ok1, ba, ok2)
			}
			if c.want == "" {
				if ok1 {
					t.Fatalf("want conflict, merged %q", ab)
				}
				return
			}
			if !ok1 || string(ab) != c.want {
				t.Fatalf("merged = %q ok=%v, want %q", ab, ok1, c.want)
			}
		})
	}
}

// Merging a side into a merge that already holds it gives the merge back, so
// the fast-forward check in conflictCopies writes no second op.
func TestMergeCSVOfAMergeIsTheMerge(t *testing.T) {
	a := leadsBase + "4,Dune,open\n"
	b := leadsBase + "5,Echo,open\n"
	m, _ := mergeCSV([]byte(leadsBase), []byte(a), []byte(b))
	for _, side := range []string{a, b} {
		got, ok := mergeCSV([]byte(leadsBase), []byte(side), m)
		if !ok || string(got) != string(m) {
			t.Fatalf("re-merge = %q ok=%v, want %q", got, ok, m)
		}
	}
}

// Two devices appending to one file, and two editing one CSV row, end with
// one file on both and no conflict copy — whichever device pushes first.
func TestConcurrentAppendsAndCSVRowsMergeInBothOrders(t *testing.T) {
	cases := []struct{ path, base, a, b, want string }{
		{"plan.md", "# Plan\n- x\n", "# Plan\n- x\n- from alice\n", "# Plan\n- x\n- from bob\n",
			"# Plan\n- x\n- from alice\n- from bob\n"},
		{"leads.csv", leadsBase,
			"id,name,status\n1,Acme Inc,open\n2,Beta,open\n3,Core,open\n4,Dune,open\n",
			"id,name,status\n1,Acme,won\n2,Beta,open\n3,Core,open\n5,Echo,open\n",
			"id,name,status\n1,Acme Inc,won\n2,Beta,open\n3,Core,open\n4,Dune,open\n5,Echo,open\n"},
	}
	for _, c := range cases {
		for _, bobFirst := range []bool{false, true} {
			name := c.path + "/alice-first"
			if bobFirst {
				name = c.path + "/bob-first"
			}
			t.Run(name, func(t *testing.T) {
				be := sharedRemote(t)
				a := newDevice(t, "alice", be)
				b := newDevice(t, "bob", be)
				write(t, a.Folder, c.path, c.base)
				cycle(t, a)
				cycle(t, b)
				write(t, a.Folder, c.path, c.a)
				write(t, b.Folder, c.path, c.b)
				x, y := a, b
				if bobFirst {
					x, y = b, a
				}
				cycle(t, x)
				cycle(t, y)
				cycle(t, x)
				cycle(t, y)
				for _, d := range []*Session{a, b} {
					if got := read(t, d.Folder, c.path); got != c.want {
						t.Errorf("%s: %q, want %q", d.Device.Name, got, c.want)
					}
					if names := conflictCopiesIn(t, d.Folder); len(names) != 0 {
						t.Errorf("%s: conflict copies %s", d.Device.Name, strings.Join(names, ","))
					}
				}
			})
		}
	}
}

// A merge the LINE merge produced (rows inserted mid-file, quoting kept) is
// returned as-is when a side is merged into it again, so no second op.
func TestMergeCSVFileFastForwardsALineMerge(t *testing.T) {
	base := "id,name\n1,a\n2,b\n3,c\n"
	cases := [][2]string{
		{"id,name\n1,a\n9,z\n2,b\n3,c\n", "id,name\n1,a\n8,y\n2,b\n3,c\n"},
		{"id,name\n1,\"a\"\n2,b\n3,c\n", "id,name\n1,a\n2,B\n3,c\n"},
		{"id,name\n1,a\n2,b\n3,c\n4,d", "id,name\n1,a\n2,b\n3,c\n5,e"},
	}
	for _, c := range cases {
		lm, lok := mergeText([]byte(base), []byte(c[0]), []byte(c[1]))
		m, ok := mergeCSVFile([]byte(base), []byte(c[0]), []byte(c[1]), lm, lok)
		if !ok {
			t.Fatalf("%q + %q did not merge", c[0], c[1])
		}
		for _, side := range c {
			lm2, lok2 := mergeText([]byte(base), []byte(side), m)
			got, ok := mergeCSVFile([]byte(base), []byte(side), m, lm2, lok2)
			if !ok || string(got) != string(m) {
				t.Errorf("re-merge %q into %q = %q ok=%v", side, m, got, ok)
			}
		}
	}
}

// A CSV whose header changed is not keyed: the line merge's answer stands,
// as it did before keyed merging existed.
func TestMergeCSVFileHeaderChangeKeepsLineMerge(t *testing.T) {
	base := "id,name\n1,a\n2,b\n"
	a := "id,name,x\n1,a,\n2,b,\n"
	b := base + "4,d\n"
	lm, lok := mergeText([]byte(base), []byte(a), []byte(b))
	if !lok {
		t.Skip("line merge itself declines this shape")
	}
	got, ok := mergeCSVFile([]byte(base), []byte(a), []byte(b), lm, lok)
	if !ok || string(got) != string(lm) {
		t.Fatalf("got %q ok=%v, want the line merge %q", got, ok, lm)
	}
}
