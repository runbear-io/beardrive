package webapp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/runbear-io/beardrive/internal/remote"
)

// RemoteSource.verify re-hashes a stored blob on every read on a presigning
// hub, because a presigned URL is replayable for its whole TTL
// (TestSec_Blob_AVerifiedBlobIsRecheckedWhenTheStoredObjectChanges). That cost
// every S3/GCS hub 2x egress and a full-object hash before the reader's first
// byte, forever — even though the URL stops being replayable at mint+TTL, and
// neither presign door will mint a new one for a key that exists.
//
// These tests pin both halves of the boundary: the check stops once the object
// is provably immutable, and NOT before.

// sealBackend is a storage backend that can presign (so verify runs at all)
// and counts the reads the hub makes through it.
type sealBackend struct {
	remote.Backend
	mu   sync.Mutex
	gets int
}

func (b *sealBackend) SignPut(context.Context, string, int64, time.Duration) (*remote.SignedPut, error) {
	return &remote.SignedPut{URL: "https://storage.invalid/x"}, nil
}

func (b *sealBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	b.gets++
	b.mu.Unlock()
	return b.Backend.Get(ctx, key)
}

func (b *sealBackend) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gets
}

// sealSource builds a RemoteSource over a counting, signing file:// backend,
// and hands back the directory behind it so a test can age what it stores.
func sealSource(t testing.TB, ttl time.Duration) (*RemoteSource, *sealBackend, string) {
	t.Helper()
	dir := t.TempDir()
	be, err := remote.Open(context.Background(), "file://"+dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { be.Close() })
	c := &sealBackend{Backend: be}
	return &RemoteSource{Backend: c, PresignTTL: ttl}, c, dir
}

// sealAge backdates everything the store holds, so the hub reads the object as
// d old. Since the skew margin is an absolute allowance rather than a multiple
// of the TTL, a short TTL no longer stands in for an old object — the object
// has to actually be old. Walks rather than guessing the key layout.
func sealAge(t testing.TB, dir string, d time.Duration) {
	t.Helper()
	when := time.Now().Add(-d)
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		return os.Chtimes(p, when, when)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// sealPut stores content under its own address and returns the sha.
func sealPut(t testing.TB, be remote.Backend, content string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])
	if err := be.Put(context.Background(), "blobs/"+sha, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatal(err)
	}
	return sha
}

func sealRead(t testing.TB, src *RemoteSource, sha string) string {
	t.Helper()
	rc, err := src.OpenBlob(context.Background(), sha)
	if err != nil {
		t.Fatalf("open blob: %v", err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sealTamper replaces the stored bytes of a blob behind the hub's back — what a
// replayed presigned PUT does — and keeps the object as old as it was.
func sealTamper(t testing.TB, dir, sha, content string, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "blobs", sha), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sealAge(t, dir, age)
}

func sealTryRead(src *RemoteSource, sha string) (string, error) {
	rc, err := src.OpenBlob(context.Background(), sha)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return string(b), err
}

// Past the presign TTL nobody but the hub can write the object any more, so
// the verification is cached: the next read is one storage read and is not
// hashed again (shown by bytes swapped in underneath it being served as they
// are — the swap stands in for the hub's own write, the only one left).
func TestBlobVerificationStopsOnceTheObjectCannotChange(t *testing.T) {
	src, be, dir := sealSource(t, time.Minute)
	sha := sealPut(t, be, "reviewed content")
	age := time.Hour + 10*time.Minute // past the TTL and the skew margin
	sealAge(t, dir, age)

	if got := sealRead(t, src, sha); got != "reviewed content" {
		t.Fatalf("first read returned %q", got)
	}
	first := be.count()

	sealTamper(t, dir, sha, "written after sealing", age)
	if got, err := sealTryRead(src, sha); err != nil || got != "written after sealing" {
		t.Errorf("a sealed blob was hashed again (got %q, %v): "+
			"the verification is not being cached once the object is provably immutable", got, err)
	}
	if n := be.count() - first; n != 1 {
		t.Errorf("a read of a sealed blob cost %d storage reads, want 1 (the stream)", n)
	}
}

// While a presigned URL for the key could still be live, the object is still
// writable by whoever holds it, so every read must re-hash. This is the
// boundary that keeps round 14's finding fixed; the attack itself is asserted
// by TestSec_Blob_AVerifiedBlobIsRecheckedWhenTheStoredObjectChanges.
func TestBlobVerificationRepeatsWhileAPresignedURLCouldBeLive(t *testing.T) {
	for _, c := range []struct {
		name string
		ttl  time.Duration
		age  time.Duration
	}{
		// Inside the TTL: a minted URL is plainly still live.
		{"younger than the TTL", time.Hour, time.Minute},
		// Past the TTL but inside the skew margin. The object's age comes from
		// the STORE's clock and the comparison runs on the HUB's, so "past the
		// TTL" by a few minutes is not proof that the URL is dead — a hub
		// running ahead of storage would seal a blob still open to a replay.
		{"past the TTL, inside the skew margin", time.Minute, 30 * time.Minute},
	} {
		t.Run(c.name, func(t *testing.T) {
			src, be, dir := sealSource(t, c.ttl)
			sha := sealPut(t, be, "fresh content")
			sealAge(t, dir, c.age)

			sealRead(t, src, sha)
			sealTamper(t, dir, sha, "a replayed presigned PUT", c.age)
			if got, err := sealTryRead(src, sha); err == nil && got == "a replayed presigned PUT" {
				t.Errorf("a blob a live presigned URL could still overwrite was served without "+
					"re-hashing (%q): the verification was cached too early", got)
			}
		})
	}
}

// Verifying reads the whole object anyway, so a blob that fits is served from
// those bytes: one storage read, and nothing can change between the check and
// the bytes the reader gets.
func TestVerifiedBlobIsServedFromTheBytesThatWereHashed(t *testing.T) {
	src, be, dir := sealSource(t, time.Hour)
	sha := sealPut(t, be, "fresh content")
	sealAge(t, dir, time.Minute)

	before := be.count()
	if got := sealRead(t, src, sha); got != "fresh content" {
		t.Fatalf("read returned %q", got)
	}
	if n := be.count() - before; n != 1 {
		t.Errorf("verifying and serving a small blob cost %d storage reads, want 1", n)
	}
}

// BenchmarkBlobRead is the before/after for the read cost, in one run: the
// "unsealed" arm IS the old behavior (re-hash on every read), the "sealed" arm
// is the new one. It also reports the storage reads and bytes read per blob
// read, which is what an S3/GCS bill and a reader's time-to-first-byte are
// actually made of — a local file:// stand-in understates the latency and the
// egress but not the operation count.
func BenchmarkBlobRead(b *testing.B) {
	content := strings.Repeat("x", 4<<20) // 4 MiB, a middling document
	for _, c := range []struct {
		name string
		ttl  time.Duration
		age  time.Duration
	}{
		{"unsealed(before)", time.Hour, 0},            // a live URL could still overwrite it
		{"sealed(after)", time.Minute, 2 * time.Hour}, // past the TTL and the margin
	} {
		b.Run(c.name, func(b *testing.B) {
			src, be, dir := sealSource(b, c.ttl)
			sha := sealPut(b, be, content)
			sealAge(b, dir, c.age)
			rc, err := src.OpenBlob(context.Background(), sha) // warm the seal
			if err != nil {
				b.Fatal(err)
			}
			io.Copy(io.Discard, rc)
			rc.Close()
			start := be.count()
			b.SetBytes(int64(len(content)))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rc, err := src.OpenBlob(context.Background(), sha)
				if err != nil {
					b.Fatal(err)
				}
				io.Copy(io.Discard, rc)
				rc.Close()
			}
			b.StopTimer()
			b.ReportMetric(float64(be.count()-start)/float64(b.N), "storage-reads/op")
		})
	}
}

// A blob whose stored bytes do not hash to its key is refused every time, and
// never sealed — a failed verification must not become a cached "checked".
func TestBlobThatFailsVerificationIsNeverSealed(t *testing.T) {
	src, be, dir := sealSource(t, time.Minute)
	sha := sealPut(t, be, "honest")
	// Overwrite with something else under the same key, the way a replayed
	// presigned PUT does.
	if err := be.Put(context.Background(), "blobs/"+sha, strings.NewReader("hostile"), 7); err != nil {
		t.Fatal(err)
	}
	// Old enough to seal, so this proves the hash is checked BEFORE the cache
	// is populated rather than the age doing the refusing.
	sealAge(t, dir, time.Hour+10*time.Minute)
	for i := 0; i < 3; i++ {
		if _, err := src.OpenBlob(context.Background(), sha); err == nil {
			t.Fatalf("read %d served content that does not hash to its key", i)
		}
	}
}

// swapAfterFirstGet serves the stored blob to the first read and different
// bytes to every later one: a replayed presigned PUT landing between the read
// that verifies a blob and a read that would serve it.
type swapAfterFirstGet struct {
	*sealBackend
	later []byte
	n     int
}

func (b *swapAfterFirstGet) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	b.n++
	if b.n > 1 {
		return io.NopCloser(strings.NewReader(string(b.later))), nil
	}
	return b.sealBackend.Get(ctx, key)
}

// A blob too large to keep in memory is still served from the bytes that were
// verified — never from a second read that a replay could have changed.
func TestLargeVerifiedBlobIsServedFromTheVerifiedBytes(t *testing.T) {
	_, be, _ := sealSource(t, time.Hour)
	big := strings.Repeat("reviewed ", (maxVerifiedBody/9)+4096) // past the in-memory cap
	sha := sealPut(t, be, big)
	src := &RemoteSource{Backend: &swapAfterFirstGet{sealBackend: be, later: []byte("hostile")}, PresignTTL: time.Hour}

	got, err := sealTryRead(src, sha)
	if err != nil {
		t.Fatal(err)
	}
	if got != big {
		t.Fatalf("served %d bytes that are not the verified blob (%d bytes)", len(got), len(big))
	}
}

// A read that fails once the response has started must not end as a complete
// 200: the connection is cut, so a short body cannot be taken as the file.
func TestAStreamThatFailsIsNeverACompleteResponse(t *testing.T) {
	serve := func(src io.Reader) (int, string, error) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			copyOrAbort(w, src)
		}))
		defer ts.Close()
		res, err := http.Get(ts.URL)
		if err != nil {
			return 0, "", err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		return res.StatusCode, string(b), err
	}
	body := strings.Repeat("x", 64<<10)
	if code, got, err := serve(strings.NewReader(body)); err != nil || code != 200 || got != body {
		t.Fatalf("a whole read: %d, %d bytes, %v", code, len(got), err)
	}
	broken := io.MultiReader(strings.NewReader(body), iotest.ErrReader(errors.New("storage went away")))
	if _, _, err := serve(broken); err == nil {
		t.Fatal("a read that failed mid-stream arrived as a complete response")
	}
}

// A young blob too large to keep while it is checked is refused, not served
// from a second read a replayed PUT could have changed — and is served once it
// has sealed.
func TestYoungBlobTooLargeToKeepIsRefusedUntilSealed(t *testing.T) {
	_, be, dir := sealSource(t, time.Hour)
	big := strings.Repeat("z", maxSpooledBody+1)
	sha := sealPut(t, be, big)
	src := &RemoteSource{Backend: be, PresignTTL: time.Hour}

	sealAge(t, dir, time.Minute)
	if _, err := sealTryRead(src, sha); !errors.Is(err, errUnverifiable) {
		t.Fatalf("a young blob too large to keep was served (err %v)", err)
	}
	// Aged on disk rather than by the clock, so a hub that has not seen the
	// blob yet: one that has keeps the first age it saw (maybeSeal).
	sealAge(t, dir, 3*time.Hour)
	later := &RemoteSource{Backend: be, PresignTTL: time.Hour}
	if got, err := sealTryRead(later, sha); err != nil || len(got) != len(big) {
		t.Fatalf("a sealed blob was not served: %d bytes, %v", len(got), err)
	}
}

type versionedSealBackend struct {
	*sealBackend
	dir     string
	mu      sync.Mutex
	vgets   int
	stats   int
	nextGen int64
	gens    map[string]remote.Version
}

func (b *versionedSealBackend) curGen(key string) remote.Version {
	b.mu.Lock()
	defer b.mu.Unlock()
	if v, ok := b.gens[key]; ok {
		return v
	}
	b.nextGen++
	v := remote.Version("g-" + strings.Repeat("0", 4) + string(rune('a'+b.nextGen)))
	b.gens[key] = v
	return v
}

func (b *versionedSealBackend) PutVersioned(ctx context.Context, key string, r io.Reader, size int64) (remote.Version, error) {
	if err := b.Backend.Put(ctx, key, r, size); err != nil {
		return remote.VersionAbsent, err
	}
	b.mu.Lock()
	b.nextGen++
	v := remote.Version(time.Now().Format("150405.000000000") + "-" + string(rune('a'+b.nextGen%26)))
	b.gens[key] = v
	b.mu.Unlock()
	return v, nil
}

func (b *versionedSealBackend) GetVersioned(ctx context.Context, key string) (io.ReadCloser, remote.Version, error) {
	b.mu.Lock()
	b.vgets++
	b.mu.Unlock()
	rc, err := b.Backend.Get(ctx, key)
	if err != nil {
		return nil, remote.VersionAbsent, err
	}
	return rc, b.curGen(key), nil
}

func (b *versionedSealBackend) List(ctx context.Context, prefix string) ([]remote.Object, error) {
	b.mu.Lock()
	b.stats++
	b.mu.Unlock()
	return b.Backend.List(ctx, prefix)
}

func TestVerifiedGenHitSealsOnceAgedAndCleansUp(t *testing.T) {
	_, baseBe, dir := sealSource(t, time.Minute)
	vbe := &versionedSealBackend{sealBackend: baseBe, dir: dir, gens: map[string]remote.Version{}}
	src := &RemoteSource{Backend: vbe, PresignTTL: time.Minute}

	sha := sealPut(t, vbe.Backend, "young versioned content")
	// Initially young (not yet eligible to seal).
	if got := sealRead(t, src, sha); got != "young versioned content" {
		t.Fatalf("read #1 = %q", got)
	}
	if _, ok := src.verifiedGen.Load(sha); !ok {
		t.Fatal("expected verifiedGen to be populated after first read")
	}
	if _, sealed := src.sealed.Load(sha); sealed {
		t.Fatal("young blob should not be sealed after first read")
	}

	// Simulate age passing past sealAfter using blobMod without touching storage generation.
	src.blobMod.Store(sha, time.Now().Add(-(src.sealAfter() + time.Minute)))
	// Read #2 hits verifiedGen fast path and must now seal + drop verifiedGen entry.
	if got := sealRead(t, src, sha); got != "young versioned content" {
		t.Fatalf("read #2 = %q", got)
	}
	if _, sealed := src.sealed.Load(sha); !sealed {
		t.Fatal("expected verifiedGen hit past sealAfter to seal the blob")
	}
	if _, ok := src.verifiedGen.Load(sha); ok {
		t.Fatal("expected verifiedGen entry to be deleted after sealing")
	}
	// Read #3 must now use unversioned Backend.Get (sealed fast path).
	vBefore := vbe.vgets
	if got := sealRead(t, src, sha); got != "young versioned content" {
		t.Fatalf("read #3 = %q", got)
	}
	if vbe.vgets != vBefore {
		t.Fatalf("sealed read still called GetVersioned (%d -> %d)", vBefore, vbe.vgets)
	}
}

func TestPutBlobRecordsVerifiedGenWithoutPreSealing(t *testing.T) {
	_, baseBe, dir := sealSource(t, time.Hour)
	vbe := &versionedSealBackend{sealBackend: baseBe, dir: dir, gens: map[string]remote.Version{}}
	src := &RemoteSource{Backend: vbe, PresignTTL: time.Hour}

	content := "hub verified bytes"
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])

	if err := src.putBlob(context.Background(), sha, strings.NewReader(content), int64(len(content))); err != nil {
		t.Fatalf("putBlob: %v", err)
	}
	if _, sealed := src.sealed.Load(sha); sealed {
		t.Fatal("security invariant violated: putBlob must NEVER pre-seal blobs into r.sealed")
	}
	if _, ok := src.verifiedGen.Load(sha); !ok {
		t.Fatal("expected putBlob to record written generation in verifiedGen")
	}
	// Exact generation read succeeds without tampering.
	if got := sealRead(t, src, sha); got != content {
		t.Fatalf("sealRead = %q, want %q", got, content)
	}
	// Simulate a replayed presigned PUT overwriting the blob with hostile bytes & new generation.
	vbe.mu.Lock()
	vbe.gens["blobs/"+sha] = "g-hostile-2"
	vbe.mu.Unlock()
	sealTamper(t, dir, sha, "hostile overwrite!", time.Minute)
	if got, err := sealTryRead(src, sha); err == nil {
		t.Fatalf("served overwritten blob %q despite generation change", got)
	}
}

type statModSealBackend struct {
	*versionedSealBackend
	mu       sync.Mutex
	stats    int
	vmodGets int
	exists   int
	zeroMod  bool
}

func (b *statModSealBackend) Stat(ctx context.Context, key string) (remote.Object, bool, error) {
	b.mu.Lock()
	b.stats++
	b.mu.Unlock()
	return b.Backend.(remote.ObjectStatter).Stat(ctx, key)
}

func (b *statModSealBackend) Exists(ctx context.Context, key string) (bool, error) {
	b.mu.Lock()
	b.exists++
	b.mu.Unlock()
	return b.Backend.Exists(ctx, key)
}

func (b *statModSealBackend) GetVersionedWithMod(ctx context.Context, key string) (io.ReadCloser, remote.Version, time.Time, error) {
	b.mu.Lock()
	b.vmodGets++
	zero := b.zeroMod
	b.mu.Unlock()
	rc, err := b.Backend.Get(ctx, key)
	if err != nil {
		return nil, remote.VersionAbsent, time.Time{}, err
	}
	var mod time.Time
	if !zero {
		if o, ok, serr := b.Backend.(remote.ObjectStatter).Stat(ctx, key); serr == nil && ok {
			mod = o.Modified
		}
	}
	return rc, b.curGen(key), mod, nil
}

func (b *statModSealBackend) counts() (gets, vmodGets, stats, lists, exists int) {
	b.sealBackend.mu.Lock()
	g := b.sealBackend.gets
	b.sealBackend.mu.Unlock()
	b.versionedSealBackend.mu.Lock()
	l := b.versionedSealBackend.stats
	b.versionedSealBackend.mu.Unlock()
	b.mu.Lock()
	s, vg, ex := b.stats, b.vmodGets, b.exists
	b.mu.Unlock()
	return g, vg, s, l, ex
}

type listOnlySealBackend struct {
	remote.Backend
	mu    sync.Mutex
	gets  int
	lists int
}

func (b *listOnlySealBackend) SignPut(context.Context, string, int64, time.Duration) (*remote.SignedPut, error) {
	return &remote.SignedPut{URL: "https://storage.invalid/x"}, nil
}

func (b *listOnlySealBackend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	b.mu.Lock()
	b.gets++
	b.mu.Unlock()
	return b.Backend.Get(ctx, key)
}

func (b *listOnlySealBackend) List(ctx context.Context, prefix string) ([]remote.Object, error) {
	b.mu.Lock()
	b.lists++
	b.mu.Unlock()
	return b.Backend.List(ctx, prefix)
}

func (b *listOnlySealBackend) Exists(ctx context.Context, key string) (bool, error) {
	return b.Backend.Exists(ctx, key)
}

func TestOpenBlobWithVersionedModUsesZeroStatAndZeroList(t *testing.T) {
	ctx := context.Background()
	_, baseBe, dir := sealSource(t, time.Minute)
	vbe := &versionedSealBackend{sealBackend: baseBe, dir: dir, gens: map[string]remote.Version{}}
	smbe := &statModSealBackend{versionedSealBackend: vbe}
	src := &RemoteSource{Backend: smbe, PresignTTL: time.Minute}

	// 1) Young blob: two reads use GetVersionedWithMod with 0 Stat and 0 List calls.
	youngSHA := sealPut(t, baseBe.Backend, "young vmod content")
	sealAge(t, dir, time.Minute)
	if got := sealRead(t, src, youngSHA); got != "young vmod content" {
		t.Fatalf("young read #1 = %q", got)
	}
	if got := sealRead(t, src, youngSHA); got != "young vmod content" {
		t.Fatalf("young read #2 = %q", got)
	}
	gets, vmods, stats, lists, _ := smbe.counts()
	if vmods != 2 || stats != 0 || lists != 0 || gets != 0 {
		t.Fatalf("young reads counts = gets:%d vmod:%d stat:%d list:%d, want 0/2/0/0", gets, vmods, stats, lists)
	}
	if _, sealed := src.sealed.Load(youngSHA); sealed {
		t.Fatal("young blob should not be sealed")
	}

	// 2) Old blob: seals on first read with 0 Stat and 0 List calls; next read hits sealed Get.
	oldSHA := sealPut(t, baseBe.Backend, "old vmod content")
	sealAge(t, dir, 2*time.Hour)
	if got := sealRead(t, src, oldSHA); got != "old vmod content" {
		t.Fatalf("old read #1 = %q", got)
	}
	if _, sealed := src.sealed.Load(oldSHA); !sealed {
		t.Fatal("old blob should seal on first read")
	}
	if got := sealRead(t, src, oldSHA); got != "old vmod content" {
		t.Fatalf("old read #2 = %q", got)
	}
	gets2, vmods2, stats2, lists2, _ := smbe.counts()
	if vmods2-vmods != 1 || stats2 != 0 || lists2 != 0 || gets2-gets != 1 {
		t.Fatalf("old reads delta = gets:%d vmod:%d stat:%d list:%d, want 1/1/0/0",
			gets2-gets, vmods2-vmods, stats2, lists2)
	}

	// 3) putBlob records verifiedGen without blobMod; first OpenBlob seeds blobMod from
	// GetVersionedWithMod and seals when aged with 0 Stat and 0 List calls.
	putContent := "hub put then read"
	sum := sha256.Sum256([]byte(putContent))
	putSHA := hex.EncodeToString(sum[:])
	if err := src.putBlob(ctx, putSHA, strings.NewReader(putContent), int64(len(putContent))); err != nil {
		t.Fatal(err)
	}
	sealAge(t, dir, 2*time.Hour)
	if got := sealRead(t, src, putSHA); got != putContent {
		t.Fatalf("putBlob read = %q", got)
	}
	if _, sealed := src.sealed.Load(putSHA); !sealed {
		t.Fatal("expected putBlob + aged GetVersionedWithMod read to seal")
	}
	gets3, vmods3, stats3, lists3, _ := smbe.counts()
	if vmods3-vmods2 != 1 || stats3 != 0 || lists3 != 0 || gets3-gets2 != 0 {
		t.Fatalf("putBlob read delta = gets:%d vmod:%d stat:%d list:%d, want 0/1/0/0",
			gets3-gets2, vmods3-vmods2, stats3, lists3)
	}

	// 4) Zero LastModified from GetVersionedWithMod falls back to Stat (0 List).
	smbe.mu.Lock()
	smbe.zeroMod = true
	smbe.mu.Unlock()
	zeroModSHA := sealPut(t, baseBe.Backend, "zero mod fallback")
	sealAge(t, dir, 2*time.Hour)
	if got := sealRead(t, src, zeroModSHA); got != "zero mod fallback" {
		t.Fatalf("zero-mod read = %q", got)
	}
	_, vmods4, stats4, lists4, _ := smbe.counts()
	if vmods4-vmods3 != 1 || stats4 != 1 || lists4 != 0 {
		t.Fatalf("zero-mod delta = vmod:%d stat:%d list:%d, want 1/1/0", vmods4-vmods3, stats4, lists4)
	}

	// 5) Corrupt blob with old LastModified fails verification and never seeds blobMod/verifiedGen/sealed.
	smbe.mu.Lock()
	smbe.zeroMod = false
	smbe.mu.Unlock()
	badSHA := strings.Repeat("f", 64)
	if err := baseBe.Backend.Put(ctx, "blobs/"+badSHA, strings.NewReader("tampered"), 8); err != nil {
		t.Fatal(err)
	}
	sealAge(t, dir, 2*time.Hour)
	if _, err := sealTryRead(src, badSHA); err == nil {
		t.Fatal("corrupt blob succeeded")
	}
	if _, ok := src.blobMod.Load(badSHA); ok {
		t.Fatal("corrupt blob populated blobMod")
	}
	if _, ok := src.verifiedGen.Load(badSHA); ok {
		t.Fatal("corrupt blob populated verifiedGen")
	}
	if _, ok := src.sealed.Load(badSHA); ok {
		t.Fatal("corrupt blob populated sealed")
	}
}

func TestBlobSizeAndStoredSizeUseStatNotList(t *testing.T) {
	ctx := context.Background()
	_, baseBe, dir := sealSource(t, time.Minute)
	vbe := &versionedSealBackend{sealBackend: baseBe, dir: dir, gens: map[string]remote.Version{}}
	smbe := &statModSealBackend{versionedSealBackend: vbe}
	src := &RemoteSource{Backend: smbe, PresignTTL: time.Minute}

	// Whole blob: BlobSize uses 1 Stat, 0 List, 0 Get; storedSize uses 1 Stat, 0 List, 0 Get.
	wholeContent := "whole blob payload"
	wholeSHA := sealPut(t, baseBe.Backend, wholeContent)

	sz, ok, err := src.BlobSize(ctx, wholeSHA)
	if err != nil || !ok || sz != int64(len(wholeContent)) {
		t.Fatalf("BlobSize(whole) = (%d, %v, %v)", sz, ok, err)
	}
	g, _, st, li, _ := smbe.counts()
	if st != 1 || li != 0 || g != 0 {
		t.Fatalf("BlobSize(whole) counts = stat:%d list:%d get:%d, want 1/0/0", st, li, g)
	}

	gsz, gcost, probed := src.storedSize(ctx, wholeSHA)
	if gsz != int64(len(wholeContent)) || gcost != int64(len(wholeContent)) || probed != 0 {
		t.Fatalf("storedSize(whole) = (%d, %d, %d)", gsz, gcost, probed)
	}
	g2, _, st2, li2, _ := smbe.counts()
	if st2-st != 1 || li2 != 0 || g2-g != 0 {
		t.Fatalf("storedSize(whole) delta = stat:%d list:%d get:%d, want 1/0/0", st2-st, li2, g2-g)
	}

	// Manifest (no whole blob): BlobSize uses 1 Stat(blob) + 1 Stat(manifest) + 1 Get(manifest), 0 List.
	manSHA := placeChunked(t, dir, "chunk-one|", "chunk-two")
	manLen := int64(len("chunk-one|chunk-two"))
	sz, ok, err = src.BlobSize(ctx, manSHA)
	if err != nil || !ok || sz != manLen {
		t.Fatalf("BlobSize(manifest) = (%d, %v, %v)", sz, ok, err)
	}
	g3, _, st3, li3, _ := smbe.counts()
	if st3-st2 != 2 || g3-g2 != 1 || li3 != 0 {
		t.Fatalf("BlobSize(manifest) delta = stat:%d get:%d list:%d, want 2/1/0 (1+1+1)", st3-st2, g3-g2, li3)
	}

	gsz, gcost, probed = src.storedSize(ctx, manSHA)
	if gsz != manLen || gcost != manLen+2*grepChunkFloor || probed <= 0 {
		t.Fatalf("storedSize(manifest) = (%d, %d, %d)", gsz, gcost, probed)
	}
	g4, _, st4, li4, _ := smbe.counts()
	if st4-st3 != 1 || g4-g3 != 1 || li4 != 0 {
		t.Fatalf("storedSize(manifest) delta = stat:%d get:%d list:%d, want 1/1/0", st4-st3, g4-g3, li4)
	}

	// Missing blob & manifest.
	missSHA := strings.Repeat("a", 64)
	if sz, ok, err := src.BlobSize(ctx, missSHA); err != nil || ok || sz != 0 {
		t.Fatalf("BlobSize(missing) = (%d, %v, %v)", sz, ok, err)
	}
	if gsz, gcost, _ := src.storedSize(ctx, missSHA); gsz != -1 || gcost != -1 {
		t.Fatalf("storedSize(missing) = (%d, %d)", gsz, gcost)
	}
	_, _, _, li5, _ := smbe.counts()
	if li5 != 0 {
		t.Fatalf("expected 0 List calls across all Stat-capable ops, got %d", li5)
	}

	// Minimal backend without ObjectStatter or VersionedModGetter falls back cleanly to List.
	lo := &listOnlySealBackend{Backend: baseBe.Backend}
	fallbackSrc := &RemoteSource{Backend: lo, PresignTTL: time.Minute}
	if sz, ok, err := fallbackSrc.BlobSize(ctx, wholeSHA); err != nil || !ok || sz != int64(len(wholeContent)) {
		t.Fatalf("fallback BlobSize(whole) = (%d, %v, %v)", sz, ok, err)
	}
	if sz, ok, err := fallbackSrc.BlobSize(ctx, manSHA); err != nil || !ok || sz != manLen {
		t.Fatalf("fallback BlobSize(manifest) = (%d, %v, %v)", sz, ok, err)
	}
	if gsz, _, _ := fallbackSrc.storedSize(ctx, wholeSHA); gsz != int64(len(wholeContent)) {
		t.Fatalf("fallback storedSize(whole) = %d", gsz)
	}
	if gsz, _, _ := fallbackSrc.storedSize(ctx, manSHA); gsz != manLen {
		t.Fatalf("fallback storedSize(manifest) = %d", gsz)
	}
	if sz, ok, err := fallbackSrc.BlobSize(ctx, missSHA); err != nil || ok || sz != 0 {
		t.Fatalf("fallback BlobSize(missing) = (%d, %v, %v)", sz, ok, err)
	}
	lo.mu.Lock()
	fallbackLists := lo.lists
	lo.mu.Unlock()
	if fallbackLists == 0 {
		t.Fatal("expected List fallback to be used when ObjectStatter is absent")
	}
}
