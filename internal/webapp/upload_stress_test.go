package webapp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/runbear-io/beardrive/internal/journal"
	"github.com/runbear-io/beardrive/internal/remote"
)

/* Concurrent writers to one path, and the invariant that matters: no write
   that the hub ACCEPTED may have been built on a version that was already
   gone.

   The check is a chain. Every 200 reports the sha it produced, and every
   request declares the sha it was based on, so the accepted writes must link
   end to end: base(n) == sha(n-1), all the way back to the file's first
   version. A single break in that chain is a lost update — somebody's text
   overwritten by a writer who never saw it, which is the failure two browsers
   inflicted on each other every few seconds before If-Match existed.

   Run with -race: the whole point is a check-then-write under contention. */
func TestStress_ConcurrentWritersNeverLoseAnUpdate(t *testing.T) {
	const (
		writers = 8
		rounds  = 10
	)
	h := writableDirServer(t, map[string]string{"hot.md": "v0\n"})
	const url = "/api/upload/content?path=hot.md"

	runConcurrentWritersStress(t, h, "/api/file?path=hot.md", url, writers, rounds)
}

func TestStress_RemoteSourceConcurrentWritersNeverLoseAnUpdate(t *testing.T) {
	const (
		writers = 8
		rounds  = 10
	)
	root := t.TempDir()
	be, err := remote.Open(t.Context(), "file://"+root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = be.Close() })
	src := &RemoteSource{Backend: be, Device: Identity{ID: "hub-stress"}}
	s := &Server{
		Source: src, Volume: "remote", Refresh: 0,
		Upload: UploadConfig{Enabled: true},
	}
	h := s.Handler()
	const url = "/api/upload/content?path=hot.md"
	if rec := putContent(t, h, url, "v0\n", ""); rec.Code != http.StatusOK {
		t.Fatalf("seed write = %d: %s", rec.Code, rec.Body.String())
	}

	tail, accepted := runConcurrentWritersStress(t, h, "/api/file?path=hot.md", url, writers, rounds)

	// Also verify the persisted journal itself forms an unbroken Base chain.
	ops, err := journal.ReadFile(filepath.Join(root, "journal", "hub-stress.jsonl"))
	if err != nil {
		t.Fatalf("load remote ops: %v", err)
	}
	sort.Slice(ops, func(i, j int) bool { return journal.Less(ops[i], ops[j]) })
	if len(ops) != accepted+1 {
		t.Fatalf("journal has %d ops, want %d (seed + %d accepted)", len(ops), accepted+1, accepted)
	}
	prevBlob := ops[0].Blob
	for i := 1; i < len(ops); i++ {
		if ops[i].Base != prevBlob {
			t.Fatalf("journal op %d has Base=%s, want %s", i, ops[i].Base, prevBlob)
		}
		prevBlob = ops[i].Blob
	}
	if prevBlob != tail {
		t.Fatalf("journal tip %s != HTTP chain tail %s", prevBlob, tail)
	}
}

func runConcurrentWritersStress(t *testing.T, h http.Handler, getURL, putURL string, writers, rounds int) (string, int) {
	t.Helper()

	// The starting version, so the chain has a root.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", getURL, nil))
	head := strings.Trim(rec.Header().Get("ETag"), `"`)
	if head == "" {
		t.Fatal("no ETag on the file: nothing to base a write on")
	}

	type write struct {
		base, sha string
	}
	var (
		mu       sync.Mutex
		accepted []write
		refused  []string // 409 SHAs; healthy outcome under contention
	)

	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			mu.Lock()
			base := head // everyone starts from the same version, as two tabs do
			mu.Unlock()

			for i := range rounds {
				// Distinct body lengths prevent DirSource's dir-<mtime>-<size>
				// ETag from colliding across writes within the same clock tick.
				body := fmt.Sprintf("w%d r%d %s\n", w, i, strings.Repeat("x", w*rounds+i))
				rec := httptest.NewRecorder()
				r := httptest.NewRequest("PUT", putURL, strings.NewReader(body))
				r.Header.Set("If-Match", base)
				h.ServeHTTP(rec, r)

				switch rec.Code {
				case http.StatusOK:
					var out struct{ SHA string }
					if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.SHA == "" {
						t.Errorf("accepted write reported no sha: %s", rec.Body.String())
						return
					}
					mu.Lock()
					accepted = append(accepted, write{base, out.SHA})
					mu.Unlock()
					base = out.SHA
				case http.StatusConflict:
					// What a client does next: take the version that beat us.
					var out struct{ SHA string }
					if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.SHA == "" {
						t.Errorf("409 carried no sha to recover from: %s", rec.Body.String())
						return
					}
					mu.Lock()
					refused = append(refused, out.SHA)
					mu.Unlock()
					base = out.SHA
				default:
					t.Errorf("unexpected %d: %s", rec.Code, rec.Body.String())
					return
				}
			}
		}(w)
	}
	wg.Wait()
	if t.Failed() {
		return "", 0
	}

	// Contention actually happened — otherwise this proves nothing.
	if len(refused) == 0 {
		t.Fatal("no writer was ever refused: the writers did not overlap, so " +
			"this measured nothing")
	}

	// Verify the chain without assuming goroutines appended in commit order:
	// ServeHTTP releases its per-path lock before returning, so two writers
	// can append to accepted in the opposite order they committed.
	byBase := make(map[string]string, len(accepted))
	known := make(map[string]bool, len(accepted)+1)
	known[head] = true
	for i, w := range accepted {
		if w.base == w.sha {
			t.Fatalf("accepted write %d did not advance version (%s)", i, w.sha)
		}
		if prev, dup := byBase[w.base]; dup {
			t.Fatalf("two accepted writes (%s and %s) were based on %s — "+
				"a write that nobody saw was overwritten", prev, w.sha, w.base)
		}
		byBase[w.base] = w.sha
		known[w.sha] = true
	}
	for _, sha := range refused {
		if !known[sha] {
			t.Fatalf("409 reported unknown version %s", sha)
		}
	}
	cur := head
	walked := 0
	for {
		next, ok := byBase[cur]
		if !ok {
			break
		}
		cur = next
		walked++
		if walked > len(accepted) {
			t.Fatalf("cycle in accepted version chain at %s", cur)
		}
	}
	if walked != len(accepted) {
		t.Fatalf("chain from %s covered %d of %d accepted writes — disconnected write", head, walked, len(accepted))
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", getURL, nil))
	finalETag := strings.Trim(rec.Header().Get("ETag"), `"`)
	if finalETag != cur {
		t.Fatalf("final server ETag %s != chain tail %s", finalETag, cur)
	}
	t.Logf("%d accepted, %d refused, chain intact over %d writers",
		len(accepted), len(refused), writers)
	return cur, len(accepted)
}
