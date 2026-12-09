package webapp

import (
	"context"
	"net"
	"net/url"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/runbear-io/beardrive/internal/pgdial"
)

// Every Postgres pool the hub opens has to honour a dialer installed with
// pgdial (the Cloud SQL connector, in production). One that did not would
// still dial the DSN's host — and with the connector's DSN, which names no
// reachable host, that pool alone fails, or worse, reaches some other server.
//
// The dialer here stands in for the connector by dialing the real test
// Postgres, while the DSN names a host that cannot resolve and an sslmode the
// test server cannot satisfy: a pool only works if it went through the dialer
// and left TLS to it. Runs with BDRIVE_TEST_POSTGRES (CI's meta-postgres job;
// the name matches its -run pattern).
func TestCloudSQLDialerReachesEveryPostgresPool(t *testing.T) {
	real, err := pgx.ParseConfig(pgRelayDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	addr := net.JoinHostPort(real.Host, strconv.Itoa(int(real.Port)))
	var dials atomic.Int32
	restore, err := pgdial.Install(func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", addr)
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	dsn := (&url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(real.User, real.Password),
		Host:     "cloudsql.invalid:5432",
		Path:     "/" + real.Database,
		RawQuery: "sslmode=require",
	}).String()

	dialed := func(name string, open func() error) {
		t.Helper()
		before := dials.Load()
		if err := open(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if dials.Load() == before {
			t.Fatalf("%s connected without the installed dialer", name)
		}
	}

	dialed("metadata store", func() error {
		s, err := OpenSQLStore("pgx", dsn)
		if err == nil {
			t.Cleanup(func() { s.Close() })
		}
		return err
	})
	dialed("shared data pool", func() error {
		db, err := OpenSharedPostgresDataDB(dsn)
		if err == nil {
			t.Cleanup(func() { db.Close() })
		}
		return err
	})
	var idx *DataIndex
	dialed("data index applier", func() error {
		idx, err = OpenDataIndex("pgx", dsn)
		if err == nil {
			t.Cleanup(func() { idx.Close() })
		}
		return err
	})
	dialed("data index query pool", func() error { return idx.r.Ping() })
	dialed("op store", func() error {
		s, err := OpenOpStore("pgx", dsn)
		if err == nil {
			t.Cleanup(func() { s.Close() })
		}
		return err
	})

	notifyDB, err := pgdial.OpenDB("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { notifyDB.Close() })
	relay, err := NewPostgresRelay(notifyDB, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { relay.Close() })
	dialed("change relay LISTEN", func() error { return relay.start(func(string, []byte) {}) })

	// The relay redials its LISTEN connection for the life of the process; a
	// redial after the dialer is uninstalled must still use it, never the
	// DSN's host.
	restore()
	dialed("change relay redial", func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, err := relay.connect(ctx)
		if err == nil {
			conn.Close(ctx)
		}
		return err
	})
}

// SQLite never goes near the dialer, installed or not.
func TestCloudSQLDialerLeavesSQLiteAlone(t *testing.T) {
	var dials atomic.Int32
	restore, err := pgdial.Install(func(context.Context) (net.Conn, error) {
		dials.Add(1)
		return nil, net.ErrClosed
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restore()
	dir := t.TempDir()
	s, err := OpenSQLStore("sqlite", filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	x, err := OpenDataIndex("sqlite", filepath.Join(dir, "data.db"))
	if err != nil {
		t.Fatal(err)
	}
	x.Close()
	o, err := OpenOpStore("sqlite", filepath.Join(dir, "ops.db"))
	if err != nil {
		t.Fatal(err)
	}
	o.Close()
	if n := dials.Load(); n != 0 {
		t.Fatalf("sqlite opens dialed the postgres dialer %d times", n)
	}
}
