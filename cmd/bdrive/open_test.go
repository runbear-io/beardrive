package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/syncer"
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

// runCmd executes c with args and returns its output.
func runCmd(t *testing.T, c *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	c.SetOut(&out)
	c.SetErr(&out)
	c.SetArgs(args)
	err := c.Execute()
	return out.String(), err
}

// The papercuts: a second --no-launch says the file is there, a folder points
// at pin, and a bare pin lists the pins.
func TestOpenAndPinPapercuts(t *testing.T) {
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

	if out, err := runCmd(t, openCmd(), "--no-launch", "docs/a.md"); err != nil || out != "docs/a.md is already on disk\n" {
		t.Fatalf("open --no-launch of an on-disk file: %q, %v", out, err)
	}
	if _, err := runCmd(t, openCmd(), "--no-launch", "docs"); err == nil || !strings.Contains(err.Error(), "bdrive pin docs") {
		t.Fatalf("open of a folder: %v, want a bdrive pin hint", err)
	}

	if out, err := runCmd(t, pinCmd(true)); err != nil || !strings.Contains(out, "nothing is pinned") {
		t.Fatalf("bare pin with no pins: %q, %v", out, err)
	}
	if _, err := runCmd(t, pinCmd(true), "docs", "docs/a.md"); err != nil {
		t.Fatal(err)
	}
	if out, err := runCmd(t, pinCmd(true)); err != nil || out != "docs\ndocs/a.md\n" {
		t.Fatalf("bare pin: %q, %v", out, err)
	}
	if _, err := runCmd(t, pinCmd(false)); err == nil {
		t.Fatal("bare unpin must still require an argument")
	}
	// A pin that matches nothing (renamed in a way it could not follow, or
	// deleted) says so in the listing.
	if _, err := runCmd(t, pinCmd(true), "gone/x.bin"); err != nil {
		t.Fatal(err)
	}
	if out, _ := runCmd(t, pinCmd(true)); !strings.Contains(out, "gone/x.bin  (matches no file in the project") || strings.Contains(out, "docs/a.md  (") {
		t.Fatalf("bare pin with a dangling pin: %q", out)
	}
	// Unpinning the last pins says so rather than printing "pinned: ".
	if out, err := runCmd(t, pinCmd(false), "docs", "docs/a.md", "gone/x.bin"); err != nil || !strings.HasPrefix(out, "unpinned: docs, docs/a.md, gone/x.bin\npinned: nothing\n") {
		t.Fatalf("unpin all: %q, %v", out, err)
	}
	if _, err := runCmd(t, pinCmd(false), "docs"); err == nil || !strings.Contains(err.Error(), "(pinned: nothing)") {
		t.Fatalf("unpin of nothing pinned: %v", err)
	}
}

// The CLI adds --allow-large to a too-large error, except when it is
// already on: never tell the user to run the command they just ran.
func TestLargeHintNeverRepeatsTheOverride(t *testing.T) {
	err := &syncer.TooLargeError{Path: "media/huge.bin", Size: 200 << 20}
	if got := largeHint(err, false).Error(); !strings.Contains(got, "bdrive open --allow-large media/huge.bin") {
		t.Fatalf("hint missing: %q", got)
	}
	if got := largeHint(err, true).Error(); strings.Contains(got, "--allow-large") {
		t.Fatalf("hint repeats the override already on: %q", got)
	}
}
