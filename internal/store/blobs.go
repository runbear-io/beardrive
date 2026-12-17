package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var ErrFileChangedDuringRead = errors.New("file changed during read")

// blobSumRe is the only thing BlobPath will resolve. Op.Blob is copied
// verbatim out of a peer's journal, so it is a string someone else chose, not
// a hash: "../secret.txt" made HasBlob answer true for a file outside the
// store and OpenBlob hand its contents to writeFile as that path's content —
// a peer reading any file on every teammate's machine — and a Blob shorter
// than two characters panicked the daemon on sum[:2].
var blobSumRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// BlobPath is the on-disk location of a blob. A key that is not a sha256
// resolves to a name inside the blob dir that PutBlobReader never writes, so
// HasBlob and OpenBlob fail naturally instead of reaching somewhere else.
func (s *Store) BlobPath(sum string) string {
	if !blobSumRe.MatchString(sum) {
		return filepath.Join(s.dir, "blobs", "invalid")
	}
	return filepath.Join(s.dir, "blobs", sum[:2], sum)
}

func (s *Store) HasBlob(sum string) bool {
	if !blobSumRe.MatchString(sum) {
		return false
	}
	_, err := os.Stat(s.BlobPath(sum))
	return err == nil
}

// PutBlobReader streams r into the blob store, returning its sha256 and size.
func (s *Store) PutBlobReader(r io.Reader) (string, int64, error) {
	tmp, err := os.CreateTemp(s.tmpDir(), "blob-*")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), r)
	fadviseDontNeed(tmp, n)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", 0, err
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if s.HasBlob(sum) {
		return sum, n, nil
	}
	if err := os.Chmod(tmp.Name(), 0o400); err != nil {
		return "", 0, err
	}
	dst := s.BlobPath(sum)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", 0, err
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		if s.HasBlob(sum) {
			return sum, n, nil
		}
		return "", 0, err
	}
	return sum, n, nil
}

func (s *Store) PutBlobFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	if fi, serr := f.Stat(); serr == nil {
		defer fadviseDontNeed(f, fi.Size())
	}
	return s.PutBlobReader(f)
}

func (s *Store) PutBlobBytes(b []byte) (string, int64, error) {
	return s.PutBlobReader(strings.NewReader(string(b)))
}

func (s *Store) OpenBlob(sum string) (*os.File, error) {
	return os.Open(s.BlobPath(sum))
}

// HashFileVerified performs a single-pass verified read of srcPath, returning
// its SHA-256, stat identity, and up to maxSample leading bytes (for in-memory
// secret scanning) without writing to .bdrive/blobs/. Calls FADV_DONTNEED
// before closing on files >= 256 KiB.
func HashFileVerified(srcPath string, maxSample int) (sha string, size int64, mtimeNS int64, dev uint64, ino uint64, sample []byte, err error) {
	f, openFi, err := openRegularNoFollow(srcPath)
	if err != nil {
		return "", 0, 0, 0, 0, nil, err
	}
	openDev, openIno, _ := FileIdentity(openFi)
	openSize, openMtime := openFi.Size(), openFi.ModTime().UnixNano()

	h := sha256.New()
	if maxSample > 0 {
		capHint := int(min(openSize, int64(maxSample)))
		if capHint > 0 {
			sample = make([]byte, 0, capHint)
		}
	}
	buf := make([]byte, 64<<10)
	var total int64
	for {
		nr, rerr := f.Read(buf)
		if nr > 0 {
			chunk := buf[:nr]
			total += int64(nr)
			_, _ = h.Write(chunk)
			if maxSample > 0 && len(sample) < maxSample {
				need := min(maxSample-len(sample), len(chunk))
				sample = append(sample, chunk[:need]...)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			fadviseDontNeed(f, total)
			_ = f.Close()
			return "", 0, 0, 0, 0, nil, rerr
		}
	}
	fadviseDontNeed(f, total)
	if cerr := f.Close(); cerr != nil {
		return "", 0, 0, 0, 0, nil, cerr
	}

	postFi, postErr := os.Lstat(srcPath)
	if postErr != nil || !postFi.Mode().IsRegular() || total != openSize || postFi.Size() != openSize || postFi.ModTime().UnixNano() != openMtime {
		return "", 0, 0, 0, 0, nil, ErrFileChangedDuringRead
	}
	postDev, postIno, postOK := FileIdentity(postFi)
	if (openDev != 0 || openIno != 0) && (!postOK || postDev != openDev || postIno != openIno) {
		return "", 0, 0, 0, 0, nil, ErrFileChangedDuringRead
	}
	return hex.EncodeToString(h.Sum(nil)), openSize, openMtime, openDev, openIno, sample, nil
}

// StageBlobFileVerified stages a verified copy/clone of srcPath into
// .bdrive/blobs/<aa>/<sha256>, verifying the staged bytes' hash and checking
// open/post file identity for concurrent edits.
func (s *Store) StageBlobFileVerified(srcPath string) (sha string, size int64, mtimeNS int64, dev uint64, ino uint64, err error) {
	src, openFi, err := openRegularNoFollow(srcPath)
	if err != nil {
		return "", 0, 0, 0, 0, err
	}
	srcClosed := false
	defer func() {
		if !srcClosed {
			_ = src.Close()
		}
	}()
	openDev, openIno, _ := FileIdentity(openFi)
	openSize, openMtime := openFi.Size(), openFi.ModTime().UnixNano()
	blobDir := filepath.Join(s.dir, "blobs")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		return "", 0, 0, 0, 0, err
	}
	tmp, err := os.CreateTemp(blobDir, ".bdrive-tmp-*")
	if err != nil {
		return "", 0, 0, 0, 0, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Close(); err != nil {
		return "", 0, 0, 0, 0, err
	}
	var n int64
	h := sha256.New()
	if cloneErr := tryCloneFile(src, tmpPath); cloneErr == nil {
		_ = src.Close()
		srcClosed = true
		f, openErr := os.Open(tmpPath)
		if openErr != nil {
			return "", 0, 0, 0, 0, openErr
		}
		n, err = io.Copy(h, f)
		fadviseDontNeed(f, n)
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	} else {
		_, _ = src.Seek(0, io.SeekStart)
		dst, createErr := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if createErr != nil {
			return "", 0, 0, 0, 0, createErr
		}
		n, err = io.Copy(io.MultiWriter(dst, h), src)
		fadviseDontNeed(src, n)
		fadviseDontNeed(dst, n)
		if closeErr := dst.Close(); err == nil {
			err = closeErr
		}
		closeSrcErr := src.Close()
		srcClosed = true
		if err == nil {
			err = closeSrcErr
		}
	}
	if err != nil {
		return "", 0, 0, 0, 0, err
	}
	postFi, postErr := os.Lstat(srcPath)
	if postErr != nil || !postFi.Mode().IsRegular() || n != openSize || postFi.Size() != openSize || postFi.ModTime().UnixNano() != openMtime {
		return "", 0, 0, 0, 0, ErrFileChangedDuringRead
	}
	postDev, postIno, postOK := FileIdentity(postFi)
	if (openDev != 0 || openIno != 0) && (!postOK || postDev != openDev || postIno != openIno) {
		return "", 0, 0, 0, 0, ErrFileChangedDuringRead
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if err := os.Chmod(tmpPath, 0o400); err != nil {
		return "", 0, 0, 0, 0, err
	}
	dst := s.BlobPath(sum)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", 0, 0, 0, 0, err
	}
	if _, statErr := os.Stat(dst); statErr == nil {
		return sum, openSize, openMtime, openDev, openIno, nil
	} else if !os.IsNotExist(statErr) {
		return "", 0, 0, 0, 0, statErr
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		if s.HasBlob(sum) {
			return sum, openSize, openMtime, openDev, openIno, nil
		}
		return "", 0, 0, 0, 0, err
	}
	return sum, openSize, openMtime, openDev, openIno, nil
}

// PutBlobFileVerified captures a regular file without caching a mixed or stale read.
func (s *Store) PutBlobFileVerified(srcPath string) (sha string, size int64, mtimeNS int64, dev uint64, ino uint64, err error) {
	return s.StageBlobFileVerified(srcPath)
}

// StageVerifiedWorktreeBlob stages absPath (pinned under mountRoot via
// OpenRegularUnderRoot) into .bdrive/blobs/ only if its content hashes to
// expectedSHA.
func (s *Store) StageVerifiedWorktreeBlob(mountRoot, absPath, expectedSHA string) error {
	if !blobSumRe.MatchString(expectedSHA) {
		return fmt.Errorf("invalid expected blob sha %q", expectedSHA)
	}
	if s.HasBlob(expectedSHA) {
		return nil
	}
	src, fi, err := OpenRegularUnderRoot(mountRoot, absPath)
	if err != nil {
		return err
	}
	blobDir := filepath.Join(s.dir, "blobs")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		_ = src.Close()
		return err
	}
	tmp, err := os.CreateTemp(blobDir, ".bdrive-tmp-*")
	if err != nil {
		_ = src.Close()
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)

	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, h), src)
	fadviseDontNeed(src, fi.Size())
	fadviseDontNeed(tmp, n)
	closeSrcErr := src.Close()
	closeTmpErr := tmp.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeSrcErr != nil {
		return closeSrcErr
	}
	if closeTmpErr != nil {
		return closeTmpErr
	}

	got := hex.EncodeToString(h.Sum(nil))
	if got != expectedSHA {
		return fmt.Errorf("worktree file %s changed (got %s, want %s)", absPath, got, expectedSHA)
	}
	if err := os.Chmod(tmpPath, 0o400); err != nil {
		return err
	}
	dst := s.BlobPath(expectedSHA)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		if s.HasBlob(expectedSHA) {
			return nil
		}
		return err
	}
	return nil
}

// MaterializeBlobToTemp creates a writable working-tree temporary from a blob.
func (s *Store) MaterializeBlobToTemp(sha, dstDir string, mode os.FileMode) (tmpPath string, fi os.FileInfo, err error) {
	if !s.HasBlob(sha) {
		return "", nil, fmt.Errorf("blob %q not found", sha)
	}
	tmp, err := os.CreateTemp(dstDir, ".bdrive-tmp-*")
	if err != nil {
		return "", nil, err
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Close(); err != nil {
		return "", nil, err
	}
	src, openErr := s.OpenBlob(sha)
	if openErr != nil {
		return "", nil, openErr
	}
	if cloneErr := tryCloneFile(src, name); cloneErr != nil {
		_, _ = src.Seek(0, io.SeekStart)
		dst, createErr := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if createErr != nil {
			_ = src.Close()
			return "", nil, createErr
		}
		n, copyErr := io.Copy(dst, src)
		fadviseDontNeed(src, n)
		fadviseDontNeed(dst, n)
		if closeErr := dst.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if closeErr := src.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			return "", nil, copyErr
		}
	} else {
		_ = src.Close()
	}
	if mode == 0 {
		mode = 0o644
	}
	if err := os.Chmod(name, mode); err != nil {
		return "", nil, err
	}
	fi, err = os.Lstat(name)
	return name, fi, err
}

// MaterializeFileVerified creates a writable temp file in dstDir from srcAbs
// (pinned under mountRoot via OpenRegularUnderRoot) and verifies its SHA-256
// matches expectedSHA (even after CoW clonefile).
func (s *Store) MaterializeFileVerified(mountRoot, srcAbs, dstDir, expectedSHA string, mode os.FileMode) (tmpPath string, fi os.FileInfo, err error) {
	if !blobSumRe.MatchString(expectedSHA) {
		return "", nil, fmt.Errorf("invalid expected sha %q", expectedSHA)
	}
	src, srcFi, err := OpenRegularUnderRoot(mountRoot, srcAbs)
	if err != nil {
		return "", nil, err
	}
	srcClosed := false
	defer func() {
		if !srcClosed {
			fadviseDontNeed(src, srcFi.Size())
			_ = src.Close()
		}
	}()

	tmp, err := os.CreateTemp(dstDir, ".bdrive-tmp-*")
	if err != nil {
		return "", nil, err
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Close(); err != nil {
		return "", nil, err
	}

	var gotSHA string
	if cloneErr := tryCloneFile(src, name); cloneErr == nil {
		_ = src.Close()
		srcClosed = true

		cf, openErr := os.Open(name)
		if openErr != nil {
			return "", nil, openErr
		}
		h := sha256.New()
		n, copyErr := io.Copy(h, cf)
		fadviseDontNeed(cf, n)
		closeErr := cf.Close()
		if copyErr != nil {
			return "", nil, copyErr
		}
		if closeErr != nil {
			return "", nil, closeErr
		}
		gotSHA = hex.EncodeToString(h.Sum(nil))
	} else {
		_, _ = src.Seek(0, io.SeekStart)
		dst, createErr := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
		if createErr != nil {
			return "", nil, createErr
		}
		h := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, h), src)
		fadviseDontNeed(src, n)
		fadviseDontNeed(dst, n)
		closeSrcErr := src.Close()
		srcClosed = true
		closeDstErr := dst.Close()
		if copyErr != nil {
			return "", nil, copyErr
		}
		if closeSrcErr != nil {
			return "", nil, closeSrcErr
		}
		if closeDstErr != nil {
			return "", nil, closeDstErr
		}
		gotSHA = hex.EncodeToString(h.Sum(nil))
	}

	if gotSHA != expectedSHA {
		return "", nil, fmt.Errorf("source %s hash mismatch (got %s, want %s)", srcAbs, gotSHA, expectedSHA)
	}
	if mode == 0 {
		mode = 0o644
	}
	if err := os.Chmod(name, mode); err != nil {
		return "", nil, err
	}
	fi, err = os.Lstat(name)
	return name, fi, err
}

// MaterializedBlobSet returns the distinct non-empty blob SHAs currently
// recorded in mount_files across mountIDs (using idx_mount_files_blob / PK).
func (s *Store) MaterializedBlobSet(mountIDs []string) (map[string]bool, error) {
	if len(mountIDs) == 0 {
		return nil, nil
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	var rows *sql.Rows
	var err error
	if len(mountIDs) <= 500 {
		placeholders := strings.Repeat("?,", len(mountIDs))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(mountIDs))
		for i, id := range mountIDs {
			args[i] = id
		}
		rows, err = s.db.r.Query(`SELECT DISTINCT blob FROM mount_files WHERE blob != '' AND mount_id IN (`+placeholders+`)`, args...)
	} else {
		rows, err = s.db.r.Query(`SELECT DISTINCT blob FROM mount_files WHERE blob != ''`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		if sha != "" {
			out[sha] = true
		}
	}
	return out, rows.Err()
}

// FindMaterializedBlob locates a regular worktree file matching expectedSHA via
// idx_ops_blob -> mount_files PK, opens it via OpenRegularUnderRoot, verifies
// its SHA-256, and returns the rewound open file.
func (s *Store) FindMaterializedBlob(mountRoots map[string]string, expectedSHA string) (*os.File, error) {
	if !blobSumRe.MatchString(expectedSHA) || len(mountRoots) == 0 {
		return nil, os.ErrNotExist
	}
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}

	rows, err := s.db.r.Query(`SELECT DISTINCT path FROM ops WHERE blob = ?
		UNION
		SELECT path FROM fold_winners WHERE blob = ?
		UNION
		SELECT DISTINCT path FROM mount_files WHERE blob = ?`, expectedSHA, expectedSHA, expectedSHA)
	if err != nil {
		return nil, err
	}
	var candidatePaths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if cleanRel(p) {
			candidatePaths = append(candidatePaths, p)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(candidatePaths) == 0 {
		return nil, os.ErrNotExist
	}

	mountIDs := make([]string, 0, len(mountRoots))
	for id, root := range mountRoots {
		if id != "" && root != "" {
			mountIDs = append(mountIDs, id)
		}
	}
	sort.Strings(mountIDs)

	stmt, err := s.db.r.Prepare(`SELECT 1 FROM mount_files WHERE mount_id = ? AND path = ? AND blob = ?`)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()

	for _, mountID := range mountIDs {
		root := mountRoots[mountID]
		for _, rel := range candidatePaths {
			var one int
			if err := stmt.QueryRow(mountID, rel, expectedSHA).Scan(&one); err != nil {
				continue
			}
			abs := filepath.Join(root, filepath.FromSlash(rel))
			f, fi, oerr := OpenRegularUnderRoot(root, abs)
			if oerr != nil {
				continue
			}
			h := sha256.New()
			n, cerr := io.Copy(h, f)
			fadviseDontNeed(f, n)
			if cerr == nil && n == fi.Size() && hex.EncodeToString(h.Sum(nil)) == expectedSHA {
				if _, serr := f.Seek(0, io.SeekStart); serr == nil {
					return f, nil
				}
			}
			_ = f.Close()
		}
	}
	return nil, os.ErrNotExist
}

// OpenVersionContent opens expectedSHA from .bdrive/blobs/ if present, falling
// back to verified active worktree content via FindMaterializedBlob.
func (s *Store) OpenVersionContent(mountRoots map[string]string, expectedSHA string) (*os.File, error) {
	if !blobSumRe.MatchString(expectedSHA) {
		return nil, os.ErrNotExist
	}
	if f, err := s.OpenBlob(expectedSHA); err == nil {
		return f, nil
	}
	return s.FindMaterializedBlob(mountRoots, expectedSHA)
}

// MountPolicy describes a mount's blob retention needs for Worktree-as-Store pruning.
type MountPolicy struct {
	MountID       string
	Paused        bool
	LazyEnabled   bool
	LazyThreshold int64
	LazyPinned    []string
	WantsPath     func(rel string, size int64) bool
}

func (p MountPolicy) wants(rel string, size int64) bool {
	if p.Paused {
		return false
	}
	if p.WantsPath != nil {
		return p.WantsPath(rel, size)
	}
	if !p.LazyEnabled {
		return true
	}
	thresh := p.LazyThreshold
	if thresh <= 0 {
		thresh = 64 << 10
	}
	if size <= thresh {
		return true
	}
	for _, pin := range p.LazyPinned {
		pin = strings.Trim(pin, "/")
		if pin == "" || pin == "." || rel == pin || strings.HasPrefix(rel, pin+"/") {
			return true
		}
	}
	return false
}

func (s *Store) effectivePushedSeq(ownDevice string, st SyncState) int64 {
	if st.PushedSeq > 0 {
		return st.PushedSeq
	}
	if st.PushedOps <= 0 || ownDevice == "" {
		return 0
	}
	var seq int64
	err := s.db.r.QueryRow(`SELECT seq FROM ops WHERE device = ? ORDER BY seq ASC, id ASC LIMIT 1 OFFSET ?`, ownDevice, st.PushedOps-1).Scan(&seq)
	if err != nil {
		return 0
	}
	return seq
}

// RemoveUnreferencedBlob immediately deletes a single blob from .bdrive/blobs/
// if it is not referenced by extraKeep, .bdriveignore winners, unpushed own
// ops (or their path history), or any active non-lazy policy-matching mount
// lacking (path, sha) in mount_files.
func (s *Store) RemoveUnreferencedBlob(sha string, policies []MountPolicy, extraKeep map[string]bool, ownDevice string, pushedSeq int64) (bool, int64, error) {
	removed, freed, err := s.RemoveUnreferencedBlobs([]string{sha}, policies, extraKeep, ownDevice, pushedSeq)
	return removed > 0, freed, err
}

// RemoveUnreferencedBlobs is the batch version of RemoveUnreferencedBlob: it
// builds the shared keep set once for shas in a single read transaction before
// removing unreferenced blob files.
func (s *Store) RemoveUnreferencedBlobs(shas []string, policies []MountPolicy, extraKeep map[string]bool, ownDevice string, pushedSeq int64) (int, int64, error) {
	candidates := make([]string, 0, len(shas))
	candidateSet := make(map[string]bool, len(shas))
	for _, sha := range shas {
		if !blobSumRe.MatchString(sha) || extraKeep[sha] || candidateSet[sha] {
			continue
		}
		candidateSet[sha] = true
		candidates = append(candidates, sha)
	}
	if len(candidates) == 0 {
		return 0, 0, nil
	}
	if err := s.EnsureMigrated(); err != nil {
		return 0, 0, err
	}

	keep, lazyGrace, err := s.batchUnreferencedKeepSet(candidates, candidateSet, policies, ownDevice, pushedSeq)
	if err != nil {
		return 0, 0, err
	}

	var removed int
	var freedBytes int64
	for _, sha := range candidates {
		if keep[sha] {
			continue
		}
		bp := s.BlobPath(sha)
		fi, err := os.Stat(bp)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, freedBytes, err
		}
		if lazyGrace[sha] && time.Since(fi.ModTime()) < 2*time.Minute {
			continue
		}
		if err := os.Remove(bp); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return removed, freedBytes, err
		}
		removed++
		freedBytes += fi.Size()
	}
	return removed, freedBytes, nil
}

func (s *Store) batchUnreferencedKeepSet(candidates []string, candidateSet map[string]bool, policies []MountPolicy, ownDevice string, pushedSeq int64) (map[string]bool, map[string]bool, error) {
	tx, err := s.db.r.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = tx.Rollback() }()

	keep := make(map[string]bool)
	lazyGrace := make(map[string]bool)

	meta, err := s.readFoldMeta(tx)
	if err != nil {
		return nil, nil, err
	}
	if meta.HasIgnorePut && meta.LatestIgnorePut.Blob != "" {
		keep[meta.LatestIgnorePut.Blob] = true
	}
	if meta.HasIgnoreWinner && meta.IgnoreWinner.Blob != "" {
		keep[meta.IgnoreWinner.Blob] = true
	}

	if ownDevice == "" {
		_ = tx.QueryRow(`SELECT device FROM sync_state WHERE id = 1`).Scan(&ownDevice)
	}
	if ownDevice == "" {
		rows, err := tx.Query(`SELECT DISTINCT blob, base FROM ops WHERE blob != '' OR base != ''`)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var blob, base string
			if err := rows.Scan(&blob, &base); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			if blob != "" {
				keep[blob] = true
			}
			if base != "" {
				keep[base] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	} else {
		rows, err := tx.Query(`SELECT path, blob, base FROM ops
			WHERE is_remote = 0 AND device = ? AND seq > ?`, ownDevice, pushedSeq)
		if err != nil {
			return nil, nil, err
		}
		var unpushedPaths []string
		seenPath := make(map[string]bool)
		for rows.Next() {
			var p, blob, base string
			if err := rows.Scan(&p, &blob, &base); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			if blob != "" {
				keep[blob] = true
			}
			if base != "" {
				keep[base] = true
			}
			if !seenPath[p] {
				seenPath[p] = true
				unpushedPaths = append(unpushedPaths, p)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()

		const chunkSize = 500
		for start := 0; start < len(unpushedPaths); start += chunkSize {
			end := min(start+chunkSize, len(unpushedPaths))
			chunk := unpushedPaths[start:end]
			placeholders := strings.Repeat("?,", len(chunk))
			placeholders = placeholders[:len(placeholders)-1]
			args := make([]any, len(chunk))
			for i, p := range chunk {
				args[i] = p
			}
			hrows, err := tx.Query(`SELECT DISTINCT blob, base FROM ops WHERE path IN (`+placeholders+`) AND (blob != '' OR base != '')`, args...)
			if err != nil {
				return nil, nil, err
			}
			for hrows.Next() {
				var blob, base string
				if err := hrows.Scan(&blob, &base); err != nil {
					_ = hrows.Close()
					return nil, nil, err
				}
				if blob != "" {
					keep[blob] = true
				}
				if base != "" {
					keep[base] = true
				}
			}
			if err := hrows.Err(); err != nil {
				_ = hrows.Close()
				return nil, nil, err
			}
			_ = hrows.Close()
		}
	}

	remaining := make([]string, 0, len(candidates))
	remainingSet := make(map[string]bool, len(candidates))
	for _, sha := range candidates {
		if !keep[sha] {
			remaining = append(remaining, sha)
			remainingSet[sha] = true
		}
	}
	if len(remaining) == 0 {
		return keep, lazyGrace, nil
	}

	var activePolicies []MountPolicy
	for _, p := range policies {
		if !p.Paused && p.MountID != "" {
			activePolicies = append(activePolicies, p)
		}
	}
	if len(activePolicies) == 0 {
		return keep, lazyGrace, nil
	}

	type winnerRow struct {
		path string
		blob string
		size int64
	}
	var winners []winnerRow
	if len(remaining) <= 500 {
		placeholders := strings.Repeat("?,", len(remaining))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(remaining))
		for i, sha := range remaining {
			args[i] = sha
		}
		rows, err := tx.Query(`SELECT path, blob, size FROM fold_winners WHERE kind = 'put' AND blob IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var w winnerRow
			if err := rows.Scan(&w.path, &w.blob, &w.size); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			winners = append(winners, w)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	} else {
		rows, err := tx.Query(`SELECT path, blob, size FROM fold_winners WHERE kind = 'put' AND blob != ''`)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var w winnerRow
			if err := rows.Scan(&w.path, &w.blob, &w.size); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			if remainingSet[w.blob] {
				winners = append(winners, w)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	}

	if len(winners) == 0 {
		return keep, lazyGrace, nil
	}

	if len(winners) <= 500 {
		stmt, err := tx.Prepare(`SELECT 1 FROM mount_files WHERE mount_id = ? AND path = ? AND blob = ?`)
		if err != nil {
			return nil, nil, err
		}
		defer stmt.Close()
		for _, w := range winners {
			if keep[w.blob] {
				continue
			}
			for _, p := range activePolicies {
				if !p.wants(w.path, w.size) {
					lazyGrace[w.blob] = true
					continue
				}
				var one int
				err := stmt.QueryRow(p.MountID, w.path, w.blob).Scan(&one)
				if err == sql.ErrNoRows {
					keep[w.blob] = true
					break
				}
				if err != nil {
					return nil, nil, err
				}
			}
		}
		return keep, lazyGrace, nil
	}

	type matKey struct {
		path string
		blob string
	}
	mountHas := make([]map[matKey]bool, len(activePolicies))
	for i, p := range activePolicies {
		m := make(map[matKey]bool)
		rows, err := tx.Query(`SELECT path, blob FROM mount_files WHERE mount_id = ? AND blob != ''`, p.MountID)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var rel, blob string
			if err := rows.Scan(&rel, &blob); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			m[matKey{path: rel, blob: blob}] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
		mountHas[i] = m
	}
	for _, w := range winners {
		if keep[w.blob] {
			continue
		}
		for i, p := range activePolicies {
			if !p.wants(w.path, w.size) {
				lazyGrace[w.blob] = true
				continue
			}
			if !mountHas[i][matKey{path: w.path, blob: w.blob}] {
				keep[w.blob] = true
				break
			}
		}
	}
	return keep, lazyGrace, nil
}

// PruneBlobsWithPolicy prunes blobs under Worktree-as-Store rules: blobs already
// materialized in every active policy-matching mount are not retained in
// .bdrive/blobs/, while unpushed own ops (and their path histories), unmaterialized
// active mount needs, extraKeep, .bdriveignore winners, and blobs younger than
// minAge are preserved. When !dryRun && minAge > 0, cleans old legacy-v020.bak/.
func (s *Store) PruneBlobsWithPolicy(ownDevice string, policies []MountPolicy, extraKeep map[string]bool, minAge time.Duration, dryRun bool) (removed int, freedBytes int64, err error) {
	if err := s.EnsureMigrated(); err != nil {
		return 0, 0, err
	}
	keep, err := s.policyBlobKeepSet(ownDevice, policies, extraKeep)
	if err != nil {
		return 0, 0, err
	}
	removed, freedBytes, err = s.walkAndPruneBlobs(keep, minAge, dryRun)
	if err == nil && !dryRun && minAge > 0 {
		_ = s.CleanOldBackup(7 * 24 * time.Hour)
	}
	return removed, freedBytes, err
}

func (s *Store) policyBlobKeepSet(ownDevice string, policies []MountPolicy, extraKeep map[string]bool) (map[string]bool, error) {
	keep := make(map[string]bool, len(extraKeep))
	for blob := range extraKeep {
		if blob != "" {
			keep[blob] = true
		}
	}

	meta, err := s.readFoldMeta(s.db.r)
	if err != nil {
		return nil, err
	}
	if meta.HasIgnorePut && meta.LatestIgnorePut.Blob != "" {
		keep[meta.LatestIgnorePut.Blob] = true
	}
	if meta.HasIgnoreWinner && meta.IgnoreWinner.Blob != "" {
		keep[meta.IgnoreWinner.Blob] = true
	}

	st, err := s.LoadSync()
	if err != nil {
		return nil, err
	}
	if ownDevice == "" && st.Device != "" {
		ownDevice = st.Device
	}
	if err := s.addUnpushedKeepBlobs(keep, ownDevice, st); err != nil {
		return nil, err
	}

	var activePolicies []MountPolicy
	for _, p := range policies {
		if !p.Paused && p.MountID != "" {
			activePolicies = append(activePolicies, p)
		}
	}
	if len(activePolicies) > 0 {
		type matKey struct {
			path string
			blob string
		}
		mountHas := make([]map[matKey]bool, len(activePolicies))
		for i, p := range activePolicies {
			m := make(map[matKey]bool)
			rows, err := s.db.r.Query(`SELECT path, blob FROM mount_files WHERE mount_id = ? AND blob != ''`, p.MountID)
			if err != nil {
				return nil, err
			}
			for rows.Next() {
				var rel, blob string
				if err := rows.Scan(&rel, &blob); err != nil {
					_ = rows.Close()
					return nil, err
				}
				m[matKey{path: rel, blob: blob}] = true
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return nil, err
			}
			_ = rows.Close()
			mountHas[i] = m
		}

		rows, err := s.db.r.Query(`SELECT path, blob, size FROM fold_winners WHERE kind = 'put' AND blob != ''`)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var rel, blob string
			var size int64
			if err := rows.Scan(&rel, &blob, &size); err != nil {
				return nil, err
			}
			if keep[blob] {
				continue
			}
			for i, p := range activePolicies {
				if p.wants(rel, size) && !mountHas[i][matKey{path: rel, blob: blob}] {
					keep[blob] = true
					break
				}
			}
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return keep, nil
}

func (s *Store) addUnpushedKeepBlobs(keep map[string]bool, ownDevice string, st SyncState) error {
	if ownDevice == "" || (st.Lamport == 0 && st.PushedOps == 0 && st.PushedSeq == 0 && !st.SnapshotSeeded) {
		rows, err := s.db.r.Query(`SELECT DISTINCT blob, base FROM ops WHERE blob != '' OR base != ''`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var blob, base string
			if err := rows.Scan(&blob, &base); err != nil {
				return err
			}
			if blob != "" {
				keep[blob] = true
			}
			if base != "" {
				keep[base] = true
			}
		}
		return rows.Err()
	}

	pushedSeq := s.effectivePushedSeq(ownDevice, st)
	unpushed, err := s.OwnUnpushedOps(ownDevice, pushedSeq)
	if err != nil {
		return err
	}
	if len(unpushed) == 0 {
		return nil
	}
	unpushedPaths := make([]string, 0, len(unpushed))
	seenPath := make(map[string]bool, len(unpushed))
	for _, op := range unpushed {
		if op.Blob != "" {
			keep[op.Blob] = true
		}
		if op.Base != "" {
			keep[op.Base] = true
		}
		if op.Path != "" && !seenPath[op.Path] {
			seenPath[op.Path] = true
			unpushedPaths = append(unpushedPaths, op.Path)
		}
	}
	if len(unpushedPaths) > 0 {
		pathOps, err := s.OpsForPaths(unpushedPaths)
		if err != nil {
			return err
		}
		for _, op := range pathOps {
			if op.Blob != "" {
				keep[op.Blob] = true
			}
			if op.Base != "" {
				keep[op.Base] = true
			}
		}
	}
	return nil
}

func (s *Store) walkAndPruneBlobs(keep map[string]bool, minAge time.Duration, dryRun bool) (removed int, freedBytes int64, err error) {
	err = filepath.WalkDir(filepath.Join(s.dir, "blobs"), func(p string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".bdrive-tmp-") {
			return nil
		}
		info, statErr := entry.Info()
		if statErr != nil {
			return statErr
		}
		if minAge > 0 && time.Since(info.ModTime()) < minAge {
			return nil
		}
		if keep[entry.Name()] {
			return nil
		}
		if dryRun {
			removed++
			freedBytes += info.Size()
			return nil
		}
		if removeErr := os.Remove(p); removeErr != nil && !os.IsNotExist(removeErr) {
			return removeErr
		}
		removed++
		freedBytes += info.Size()
		return nil
	})
	return removed, freedBytes, err
}

// PruneLocalBlobs removes blobs not reachable from current state or journal history.
func (s *Store) PruneLocalBlobs(extraKeep map[string]bool, minAge time.Duration) (removed int, freedBytes int64, err error) {
	return s.PruneLocalBlobsForDevice("", extraKeep, minAge)
}

func (s *Store) PruneLocalBlobsForDevice(ownDevice string, extraKeep map[string]bool, minAge time.Duration) (removed int, freedBytes int64, err error) {
	return s.pruneLocalBlobs(ownDevice, extraKeep, minAge, false)
}

func (s *Store) PlanPruneLocalBlobsForDevice(ownDevice string, extraKeep map[string]bool, minAge time.Duration) (removed int, freedBytes int64, err error) {
	return s.pruneLocalBlobs(ownDevice, extraKeep, minAge, true)
}

func (s *Store) pruneLocalBlobs(ownDevice string, extraKeep map[string]bool, minAge time.Duration, dryRun bool) (removed int, freedBytes int64, err error) {
	keep, err := s.blobKeepSet(ownDevice, extraKeep, true)
	if err != nil {
		return 0, 0, err
	}
	return s.walkAndPruneBlobs(keep, minAge, dryRun)
}

// UnevictableBlobs is the prune's keep set minus the current fold: every blob
// recorded in mount_files, the .bdriveignore winners, and every blob and base
// of this device's unpushed ops and of all ops at their paths.
func (s *Store) UnevictableBlobs(ownDevice string, extraKeep map[string]bool) (map[string]bool, error) {
	return s.blobKeepSet(ownDevice, extraKeep, false)
}

func (s *Store) blobKeepSet(ownDevice string, extraKeep map[string]bool, withFold bool) (map[string]bool, error) {
	if err := s.EnsureMigrated(); err != nil {
		return nil, err
	}
	keep := make(map[string]bool, len(extraKeep))
	for blob := range extraKeep {
		keep[blob] = true
	}

	rows, err := s.db.r.Query(`SELECT DISTINCT blob FROM mount_files WHERE blob != ''`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var blob string
		if err := rows.Scan(&blob); err != nil {
			_ = rows.Close()
			return nil, err
		}
		keep[blob] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	meta, err := s.readFoldMeta(s.db.r)
	if err != nil {
		return nil, err
	}
	if withFold {
		wrows, err := s.db.r.Query(`SELECT DISTINCT blob FROM fold_winners WHERE kind = 'put' AND blob != ''`)
		if err != nil {
			return nil, err
		}
		for wrows.Next() {
			var blob string
			if err := wrows.Scan(&blob); err != nil {
				_ = wrows.Close()
				return nil, err
			}
			keep[blob] = true
		}
		if err := wrows.Err(); err != nil {
			_ = wrows.Close()
			return nil, err
		}
		_ = wrows.Close()
	}
	if meta.HasIgnorePut && meta.LatestIgnorePut.Blob != "" {
		keep[meta.LatestIgnorePut.Blob] = true
	}
	if meta.HasIgnoreWinner && meta.IgnoreWinner.Blob != "" {
		keep[meta.IgnoreWinner.Blob] = true
	}

	st, err := s.LoadSync()
	if err != nil {
		return nil, err
	}
	if ownDevice == "" && st.Device != "" {
		ownDevice = st.Device
	}
	if err := s.addUnpushedKeepBlobs(keep, ownDevice, st); err != nil {
		return nil, err
	}
	return keep, nil
}
