package webapp

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The registries re-read their whole store on every authorization read — a
// correctness floor (rounds 12-14), not a cache. Versioned makes that read
// cheap without making it optional. These two tests are the pair that has to
// hold together: the gate must never hide a change (dbverExternalWriteIsSeen)
// and it must actually skip the work when there is none (BenchmarkRegistryRead
// notices if it stops).

// dbverStores builds one metadata store per machine-local backend, keyed by
// name. Postgres is added separately (dbverPostgres) — it is only reachable
// when a DSN is configured, and seeding thousands of rows over it does not
// belong in a benchmark.
func dbverStores(t testing.TB) map[string]MetaStore {
	t.Helper()
	out := map[string]MetaStore{}
	for _, b := range []struct{ name, driver string }{{"file", ""}, {"sqlite", "sqlite"}} {
		dir := t.TempDir()
		var (
			st  MetaStore
			err error
		)
		if b.driver == "" {
			st, err = OpenFileStore(dir)
		} else {
			st, err = OpenSQLStore(b.driver, filepath.Join(dir, "meta.db"))
		}
		if err != nil {
			t.Fatalf("open %s store: %v", b.name, err)
		}
		t.Cleanup(func() { st.Close() })
		out[b.name] = st
	}
	return out
}

// dbverPostgres adds the Postgres arm when BDRIVE_TEST_POSTGRES is set. This is
// the backend the change token matters most on — a stale token there means nine
// unfiltered SELECTs skipped that should not have been — so the correctness
// test runs against it whenever it can.
func dbverPostgres(t *testing.T, into map[string]MetaStore) {
	t.Helper()
	dsn := os.Getenv("BDRIVE_TEST_POSTGRES")
	if dsn == "" {
		t.Log("BDRIVE_TEST_POSTGRES not set — the change token is UNTESTED against Postgres in this run")
		return
	}
	// Deliberately no DROP. Every backend here shares ONE database with the
	// conformance harness, whose own reset drops a SUBSET of the tables — so a
	// more thorough drop from this test leaves a residue that reset does not
	// expect (schema_meta recording version 1 over a projects table rebuilt
	// without default_level is exactly the half-applied migration the startup
	// guard refuses). This test does not need a clean database: it asserts by
	// project id, and GetOrCreate is create-or-join, so pre-existing rows change
	// nothing.
	st, err := OpenSQLStore("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	into["postgres"] = st
}

// A second hub process writing the same store must still be seen. This is the
// whole risk in gating refresh() on a change token: a token that fails to move
// when the store did would resurrect exactly the revoked grants rounds 12-14
// spent four fixes killing. Two registries over ONE store stand in for two
// processes — the same shape those rounds' tests use.
func TestVersionGateSeesAnotherProcessWrite(t *testing.T) {
	stores := dbverStores(t)
	dbverPostgres(t, stores)
	for name, st := range stores {
		t.Run(name, func(t *testing.T) {
			// Two independent registries over the same repo: separate maps,
			// separate gates, one store — two hub processes.
			a, err := NewProjectDB(st.Projects())
			if err != nil {
				t.Fatal(err)
			}
			b, err := NewProjectDB(st.Projects())
			if err != nil {
				t.Fatal(err)
			}
			// b answers first, so its gate records a token.
			if _, ok := b.Get("p-one"); ok {
				t.Fatal("fixture: project exists before it was created")
			}

			p, _, err := a.GetOrCreate("wiki", "org1")
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := b.Get(p.ID); !ok {
				t.Fatal("the other process's new project is invisible: the change token did not move")
			} else if got.Name != "wiki" {
				t.Fatalf("Get returned %q, want wiki", got.Name)
			}

			// And a MUTATION of an existing row, which is the authorization
			// direction: a grant revoked by one process must not keep serving
			// on the other.
			if err := a.SetPerm(p.ID, "bob@x.io", PermNone); err != nil {
				t.Fatal(err)
			}
			got, ok := b.Get(p.ID)
			if !ok {
				t.Fatal("project vanished")
			}
			if got.Perms["bob@x.io"] != PermNone {
				t.Fatalf("the other process's grant change is invisible: perms=%v", got.Perms)
			}
		})
	}
}

// dbverSeed fills a project registry with n projects in one org.
func dbverSeed(t testing.TB, st MetaStore, n int) *ProjectDB {
	t.Helper()
	db, err := NewProjectDB(st.Projects())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		if _, _, err := db.GetOrCreate(fmt.Sprintf("proj-%05d", i), "org1"); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// BenchmarkAuthorizedRequest is the whole per-request authorization cost: the
// project registry, the org registry and the account store, exactly as the
// proj() choke point walks them. Two things move it — the version gate (each
// registry re-reads only when it moved) and resolving the project ONCE per
// request instead of twice.
func BenchmarkAuthorizedRequest(b *testing.B) {
	for _, n := range []int{100, 1000, 5000} {
		for name, st := range dbverStores(b) {
			db := dbverSeed(b, st, n)
			orgs, err := NewOrgDB(st.Orgs())
			if err != nil {
				b.Fatal(err)
			}
			auth, err := NewBuiltinAuth(st.Accounts(), true, nil)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := orgs.Create("acme", "alice@x.io"); err != nil {
				b.Fatal(err)
			}
			srv := &Server{Projects: db, Dir: LocalDirectory{OrgDB: orgs}, Auth: auth}
			id := db.List()[0].ID
			req := httptest.NewRequest("GET", "/api/p/"+id+"/tree", nil)
			b.Run(fmt.Sprintf("%s/%d", name, n), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					p, ok := srv.Projects.Get(id)
					if !ok {
						b.Fatal("missing project")
					}
					srv.projectPermOf(req, p)
				}
			})
		}
	}
}

// BenchmarkRegistryRead is the number the version gate exists for: one
// authorization read against a registry that has not changed. Unconditionally
// re-reading the store here was 24 ms at 5k projects on the file backend and
// nine unfiltered SELECTs on SQL — held under a hub-wide mutex, so it
// serialized the whole hub. Run it with -benchtime=200x; a regression shows up
// as the numbers scaling with project count again.
func BenchmarkRegistryRead(b *testing.B) {
	for _, n := range []int{100, 1000, 5000} {
		for name, st := range dbverStores(b) {
			db := dbverSeed(b, st, n)
			id := ""
			for _, p := range db.List() {
				id = p.ID
				break
			}
			b.Run(fmt.Sprintf("%s/%d", name, n), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					if _, ok := db.Get(id); !ok {
						b.Fatal("missing project")
					}
				}
			})
		}
	}
}

// Callers that arrive while a version read is in flight must not take its
// answer — it may predate a change they have to see — and must not each run
// their own read either: they share the next one.
func TestCoalescedReadSharesOnlyLaterReads(t *testing.T) {
	var c coalescedRead
	var reads atomic.Int64
	release := make(chan struct{})
	read := func() (string, error) {
		n := reads.Add(1)
		if n == 1 {
			<-release
		}
		return strconv.FormatInt(n, 10), nil
	}

	first := make(chan string)
	go func() {
		tok, _ := c.do(read)
		first <- tok
	}()
	for reads.Load() == 0 {
		runtime.Gosched()
	}

	const late = 50
	var wg sync.WaitGroup
	got := make([]string, late)
	for i := 0; i < late; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			got[i], _ = c.do(read)
		}(i)
	}
	// Every late caller is queued behind the blocked read before it ends.
	for {
		c.mu.Lock()
		queued := c.next != nil
		c.mu.Unlock()
		if queued {
			break
		}
		runtime.Gosched()
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if tok := <-first; tok != "1" {
		t.Fatalf("first caller got %q, want its own read", tok)
	}
	for i, tok := range got {
		if tok != "2" {
			t.Fatalf("late caller %d got %q: it took a read that began before it asked", i, tok)
		}
	}
	if n := reads.Load(); n != 2 {
		t.Fatalf("%d reads for %d callers, want 2", n, late+1)
	}
}

func TestDeviceTouchLastSeenDoesNotBumpDevicesVersion(t *testing.T) {
	st, err := OpenSQLStore("sqlite", filepath.Join(t.TempDir(), "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	reg, err := NewDeviceRegistry(st.Devices())
	if err != nil {
		t.Fatal(err)
	}
	dev := DeviceInfo{ID: "dev-hb-1", Name: "laptop", OS: "darwin", User: "alice@x.io", IP: "10.0.0.1"}
	reg.Observe(dev)

	verBefore, err := st.Devices().(Versioned).Version()
	if err != nil {
		t.Fatal(err)
	}
	// Backdate lastSav > 1m so next Observe triggers TouchLastSeen.
	reg.mu.Lock()
	for k := range reg.lastSav {
		reg.lastSav[k] = time.Now().Add(-2 * time.Minute)
	}
	reg.mu.Unlock()

	reg.Observe(dev)

	verAfter, err := st.Devices().(Versioned).Version()
	if err != nil {
		t.Fatal(err)
	}
	if verAfter != verBefore {
		t.Fatalf("meta_version('devices') changed on heartbeat: %q -> %q", verBefore, verAfter)
	}
}

type blockingShareRepo struct {
	ShareRepo
	onFirstLoad func() []Share
	arm         atomic.Bool
	ver         atomic.Int64
}

func (b *blockingShareRepo) Version() (string, error) {
	return strconv.FormatInt(b.ver.Load(), 10), nil
}

func (b *blockingShareRepo) Load() ([]Share, error) {
	if b.arm.Swap(false) && b.onFirstLoad != nil {
		return b.onFirstLoad(), nil
	}
	return b.ShareRepo.Load()
}

func (b *blockingShareRepo) Delete(token string) error {
	err := b.ShareRepo.Delete(token)
	b.ver.Add(1)
	return err
}

func (b *blockingShareRepo) Put(s Share) error {
	err := b.ShareRepo.Put(s)
	b.ver.Add(1)
	return err
}

type blockingAppRepo struct {
	AppRepo
	onBlockedLoad func() ([]App, []AppKey)
	arm           atomic.Bool
	ver           atomic.Int64
}

func (b *blockingAppRepo) Version() (string, error) {
	return strconv.FormatInt(b.ver.Load(), 10), nil
}

func (b *blockingAppRepo) Load() ([]App, []AppKey, error) {
	if b.arm.Swap(false) && b.onBlockedLoad != nil {
		apps, keys := b.onBlockedLoad()
		return apps, keys, nil
	}
	return b.AppRepo.Load()
}

func (b *blockingAppRepo) DeleteApp(id string) error {
	err := b.AppRepo.DeleteApp(id)
	b.ver.Add(1)
	return err
}

func TestSyncLoadDiscardsStaleSnapshotAfterConcurrentRevoke(t *testing.T) {
	t.Run("local_delete_during_load", func(t *testing.T) {
		st, err := OpenSQLStore("sqlite", filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		repo := &blockingAppRepo{AppRepo: st.Apps()}
		repo.ver.Store(1)
		db, err := NewAppDB(repo)
		if err != nil {
			t.Fatal(err)
		}
		app, err := db.Create("org-1", "my-app", "alice@x.io")
		if err != nil {
			t.Fatal(err)
		}
		tok, _, err := db.Mint(app.ID, "alice@x.io")
		if err != nil {
			t.Fatal(err)
		}
		staleApps, staleKeys, err := st.Apps().Load()
		if err != nil {
			t.Fatal(err)
		}

		loadStarted := make(chan struct{})
		releaseLoad := make(chan struct{})
		repo.onBlockedLoad = func() ([]App, []AppKey) {
			close(loadStarted)
			<-releaseLoad
			return staleApps, staleKeys
		}
		repo.arm.Store(true)
		repo.ver.Add(1) // force next Authenticate to reload via syncLoad

		got := make(chan bool, 1)
		go func() {
			_, _, ok := db.Authenticate(tok)
			got <- ok
		}()

		<-loadStarted
		if err := db.Delete(app.ID); err != nil {
			t.Fatal(err)
		}
		close(releaseLoad)

		if <-got {
			t.Fatal("stale Load() snapshot resurrected locally deleted app")
		}
		if _, _, ok := db.Authenticate(tok); ok {
			t.Fatal("deleted app key still accepted after reload")
		}
	})

	t.Run("remote_revoke_during_load", func(t *testing.T) {
		st, err := OpenSQLStore("sqlite", filepath.Join(t.TempDir(), "meta.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()

		loadStarted := make(chan struct{})
		releaseLoad := make(chan struct{})
		repo := &blockingShareRepo{ShareRepo: st.Shares()}
		repo.ver.Store(1)

		db, err := NewShareDB(repo)
		if err != nil {
			t.Fatal(err)
		}
		sh, err := db.Create("proj-1", "secret.md", "alice@x.io", 0)
		if err != nil {
			t.Fatal(err)
		}
		staleSnap, err := st.Shares().Load()
		if err != nil {
			t.Fatal(err)
		}
		repo.onFirstLoad = func() []Share {
			close(loadStarted)
			<-releaseLoad
			return staleSnap
		}
		repo.arm.Store(true)
		repo.ver.Add(1)

		got := make(chan bool, 1)
		go func() {
			_, ok := db.Get(sh.Token)
			got <- ok
		}()

		<-loadStarted
		// Sibling process deletes directly from repo while blockingShareRepo.Load is in flight.
		if err := repo.Delete(sh.Token); err != nil {
			t.Fatal(err)
		}
		close(releaseLoad)

		if <-got {
			t.Fatal("stale Load() snapshot resurrected remotely revoked share")
		}
		if _, ok := db.Get(sh.Token); ok {
			t.Fatal("revoked share still readable after syncLoad completed")
		}
	})
}

func TestDeviceReleasePreventsStaleObserveResurrection(t *testing.T) {
	for _, kind := range []string{"file", "sqlite"} {
		t.Run(kind, func(t *testing.T) {
			var repo DeviceRepo
			var cleanup func() error
			if kind == "file" {
				repo = newFileDeviceRepo(filepath.Join(t.TempDir(), "devices.json"))
			} else {
				st, err := OpenSQLStore("sqlite", filepath.Join(t.TempDir(), "meta.db"))
				if err != nil {
					t.Fatal(err)
				}
				cleanup = st.Close
				repo = st.Devices()
			}
			if cleanup != nil {
				defer cleanup()
			}

			reg, err := NewDeviceRegistry(repo)
			if err != nil {
				t.Fatal(err)
			}
			dev := DeviceInfo{ID: "dev-rel-1", Name: "laptop", OS: "darwin", User: "alice@x.io", IP: "10.0.0.1"}
			if err := reg.Bind("alice@x.io", dev, nil); err != nil {
				t.Fatal(err)
			}

			for i := 0; i < 20; i++ {
				devUpdate := DeviceInfo{ID: "dev-rel-1", Name: fmt.Sprintf("laptop-%d", i), OS: "darwin", User: "alice@x.io", IP: "10.0.0.2"}
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					reg.Observe(devUpdate)
				}()
				go func() {
					defer wg.Done()
					reg.Release("alice@x.io")
				}()
				wg.Wait()

				// A final Release with no concurrent writer leaves zero rows on disk/SQL.
				reg.Release("alice@x.io")
				rows, err := repo.Load()
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.User == "alice@x.io" {
						t.Fatalf("iter %d: released device row resurrected in %s repo: %+v", i, kind, row)
					}
				}
			}
		})
	}
}
