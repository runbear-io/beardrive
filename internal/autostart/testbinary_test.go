package autostart

import (
	"os"
	"path/filepath"
	"testing"
)

// The rest of this package's tests run Install under a temp HOME on purpose.
// A package var initializer runs before every init(), so the re-exec'd
// children in the sec_* tests get it too.
var _ = func() bool { AllowTestBinary = true; return true }()

// A `go test` binary must never register itself at login: its path is gone by
// the next boot. This IS such a binary, so Install must refuse and write
// nothing, whatever OS this runs on.
func TestInstallRefusesATestBinary(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	AllowTestBinary = false
	t.Cleanup(func() { AllowTestBinary = true })

	if _, err := Install(); err == nil {
		t.Fatal("Install registered a go test binary at login")
	}
	var wrote []string
	filepath.WalkDir(home, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			wrote = append(wrote, p)
		}
		return nil
	})
	if len(wrote) > 0 {
		t.Errorf("refused Install still wrote %v", wrote)
	}
}

func TestIsBuildArtifact(t *testing.T) {
	for exe, want := range map[string]bool{
		"/var/folders/x/T/go-build123/b001/bdrive.test":   true,
		"/tmp/go-build99/b001/exe/bdrive":                 true,
		`C:\Users\a\AppData\Local\Temp\x\bdrive.test.exe`: true,
		"/opt/homebrew/bin/bdrive":                        false,
		"/Users/a/go/bin/bdrive":                          false,
		"/tmp/TestX/001/bdrive":                           false,
	} {
		if got := isBuildArtifact(exe); got != want {
			t.Errorf("isBuildArtifact(%q) = %v, want %v", exe, got, want)
		}
	}
}
