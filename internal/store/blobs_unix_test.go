//go:build unix

package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestBlob_VerifyRejectsFIFOAndSymlinkNonBlocking(t *testing.T) {
	volDir := filepath.Join(t.TempDir(), "vol")
	st, err := Open(volDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	work := t.TempDir()
	fifoPath := filepath.Join(work, "pipe.fifo")
	if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	targetPath := filepath.Join(work, "target.txt")
	if err := os.WriteFile(targetPath, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(work, "link.txt")
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Fatal(err)
	}

	assertFastReject := func(name string, fn func() error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- fn() }()
		select {
		case got := <-done:
			if got == nil {
				t.Fatalf("%s unexpectedly succeeded", name)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s blocked for >2s on special file", name)
		}
	}

	assertFastReject("HashFileVerified(FIFO)", func() error {
		_, _, _, _, _, _, err := HashFileVerified(fifoPath, 64)
		return err
	})
	assertFastReject("StageBlobFileVerified(FIFO)", func() error {
		_, _, _, _, _, err := st.StageBlobFileVerified(fifoPath)
		return err
	})
	assertFastReject("HashFileVerified(symlink)", func() error {
		_, _, _, _, _, _, err := HashFileVerified(linkPath, 64)
		return err
	})
	assertFastReject("StageBlobFileVerified(symlink)", func() error {
		_, _, _, _, _, err := st.StageBlobFileVerified(linkPath)
		return err
	})
}
