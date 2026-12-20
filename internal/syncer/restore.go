package syncer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/runbear-io/beardrive/internal/config"
	"github.com/runbear-io/beardrive/internal/journal"
)

var errVersionTooLarge = errors.New("version exceeds size limit")

// Restore writes the historical version sha of path back into the working
// folder as an ordinary local edit. The next Cycle journals it like any other
// change — nothing here appends to a journal, and no journal is ever
// rewritten. Restoring is exactly the edit a human could have made by hand,
// which is why the sync engine needs no new write path for it.
//
// It does not take the volume flock: Cycle does, and holding it here would
// deadlock the caller that runs both.
func (s *Session) Restore(ctx context.Context, path, sha string) error {
	proj, _, err := config.LoadProject(s.Folder)
	if err != nil {
		return err
	}
	filter, err := loadFilter(s.Folder, proj.Include)
	if err != nil {
		return fmt.Errorf("load %s: %w", IgnoreFile, err)
	}
	// Without this the scan would silently drop the write and the user would
	// be told "restored" with nothing happening.
	if filter.Skip(path) || neverSync(path) {
		return fmt.Errorf("%s is excluded from syncing here (see %s and this project's scope)", path, IgnoreFile)
	}
	if err := s.fetchBlob(ctx, sha); err != nil {
		return err
	}
	abs := filepath.Join(s.Folder, filepath.FromSlash(path))
	// writeFile is the same atomic .bdrive-tmp-* + rename materialize uses, so
	// a daemon cycle landing mid-write can never journal a partial file.
	return s.writeFile(abs, journal.FileState{Blob: sha, Mode: fileMode(abs)})
}

// fetchBlob makes sure the content is in the local store, pulling it from a
// verified active worktree first and falling back to the remote when this
// device never held that version.
func (s *Session) fetchBlob(ctx context.Context, sha string) error {
	if s.Store.HasBlob(sha) {
		return nil
	}
	if f, err := s.Store.FindMaterializedBlob(s.activeMountRoots(), sha); err == nil {
		got, _, perr := s.Store.PutBlobReader(f)
		_ = f.Close()
		if perr != nil {
			return perr
		}
		if got == sha {
			return nil
		}
	}
	if s.Backend == nil {
		return fmt.Errorf("that version isn't on this device and the hub is unreachable")
	}
	rc, err := s.Backend.Get(ctx, "blobs/"+sha)
	if err != nil {
		return fmt.Errorf("fetch version: %w", err)
	}
	defer rc.Close()
	// PutBlobReader spools to the volume's tmp dir before anything checks the
	// hash, so this read gets the same ceiling pull's two blob reads carry: the
	// hub serves the bytes AND named the sha (it answered the history listing),
	// and must not also choose how much of this disk that costs. pullBound's
	// declared size has no meaning here — no op reaches restore — so the bound
	// is the absolute one, which is what pullBound would clamp to anyway.
	got, _, err := s.Store.PutBlobReader(io.LimitReader(rc, maxPullBytes))
	if err != nil {
		return err
	}
	if got != sha {
		return fmt.Errorf("version %s arrived corrupt (hashed to %s)", sha, got)
	}
	return nil
}

// OpenVersionBytes reads sha from the local blob store, verified active
// worktrees, or the hub (bounded by maxBytes).
func (s *Session) OpenVersionBytes(ctx context.Context, rel, sha string, maxBytes int64) ([]byte, error) {
	if !hexSha(sha) {
		return nil, fmt.Errorf("invalid version hash %q", sha)
	}
	if maxBytes <= 0 {
		maxBytes = maxPullBytes
	}
	readBounded := func(f *os.File) ([]byte, error) {
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(b)) > maxBytes {
			name := rel
			if name == "" {
				name = shortSha(sha)
			}
			return nil, fmt.Errorf("%w: %s exceeds %d byte limit", errVersionTooLarge, name, maxBytes)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != sha {
			return nil, fmt.Errorf("version %s hash mismatch (got %s)", sha, got)
		}
		return b, nil
	}
	if f, err := s.Store.OpenVersionContent(s.activeMountRoots(), sha); err == nil {
		b, rerr := readBounded(f)
		if rerr == nil || errors.Is(rerr, errVersionTooLarge) {
			return b, rerr
		}
	}
	if err := s.fetchBlob(ctx, sha); err != nil {
		return nil, err
	}
	f, err := s.Store.OpenBlob(sha)
	if err != nil {
		return nil, err
	}
	return readBounded(f)
}

// fileMode keeps the file's current permissions when it still exists —
// restoring content is not a reason to reset the mode.
func fileMode(abs string) uint32 {
	if fi, err := os.Lstat(abs); err == nil && fi.Mode().IsRegular() {
		return uint32(fi.Mode().Perm())
	}
	return 0o644
}
