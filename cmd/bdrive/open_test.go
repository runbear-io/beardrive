package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/runbear-io/beardrive/internal/config"
)

// open hands a file already on disk straight to the (stubbed) OS opener, and
// --no-launch never calls it. Hydrating a hub-only file is covered against a
// real hub in internal/webapp's TestCLILazyE2E.
func TestOpenLaunchesTheInjectedOpener(t *testing.T) {
	folder := grepMount(t)
	vdir, err := config.VolumeDir("wiki")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatal(err)
	}
	grepWrite(t, folder, "docs/a.md", "hello\n")
	t.Chdir(folder)

	var opened []string
	prev := openFile
	openFile = func(p string) error { opened = append(opened, p); return nil }
	defer func() { openFile = prev }()

	run := func(args ...string) {
		t.Helper()
		c := openCmd()
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(args)
		if err := c.Execute(); err != nil {
			t.Fatalf("open %v: %v\n%s", args, err, out.String())
		}
	}
	run("--no-launch", "docs/a.md")
	if len(opened) != 0 {
		t.Fatalf("--no-launch launched %v", opened)
	}
	run("docs/a.md")
	if want := filepath.Join(folder, "docs", "a.md"); !slices.Equal(opened, []string{want}) {
		t.Fatalf("opened %v, want [%s]", opened, want)
	}
}

func TestPinAcceptsAFile(t *testing.T) {
	folder := grepMount(t)
	grepWrite(t, folder, "docs/big.bin", "x")
	t.Chdir(folder)
	c := pinCmd(true)
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetArgs([]string{"docs/big.bin"})
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	proj, _, err := config.LoadProject(folder)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(proj.Lazy.Pinned, []string{"docs/big.bin"}) || !proj.Lazy.IsPinned("docs/big.bin") || proj.Lazy.IsPinned("docs/other.bin") {
		t.Fatalf("pinned = %v", proj.Lazy.Pinned)
	}
}
