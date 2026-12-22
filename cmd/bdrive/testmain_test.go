package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/runbear-io/beardrive/internal/autostart"
)

// TestMain points HOME, XDG_CONFIG_HOME and BDRIVE_HOME at a throwaway dir for
// the whole package. Commands here run in-process, and init, resume and
// desktop onboarding write the login item and agent hooks under HOME: one test
// that forgot its own t.Setenv("HOME") rewrote a developer's real
// ~/Library/LaunchAgents plist to point at a go-build temp binary, so sync did
// not come back after the next reboot. Tests that set their own HOME still do.
//
// A helper child re-exec'd from this binary inherits its parent's (already
// isolated, possibly per-test) env, so it must not get a fresh one.
func TestMain(m *testing.M) {
	if os.Getenv("BDRIVE_TEST_HOME_ISOLATED") != "" {
		os.Exit(m.Run())
	}
	home, err := os.MkdirTemp("", "bdrive-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("BDRIVE_TEST_HOME_ISOLATED", "1")
	os.Setenv("HOME", home)
	os.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	os.Setenv("BDRIVE_HOME", filepath.Join(home, ".bdrive"))
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// allowAutostart lets one test, which has already pointed HOME at a temp dir,
// run autostart.Install from this test binary (refused by default).
func allowAutostart(t *testing.T) {
	autostart.AllowTestBinary = true
	t.Cleanup(func() { autostart.AllowTestBinary = false })
}
