package pgdial

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/cloudsqlconn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"golang.org/x/oauth2"
)

func connect(ctx context.Context, dsn string) (*pgx.Conn, error) {
	c, err := Connector(dsn)
	if err != nil {
		return nil, err
	}
	return c(ctx)
}

// fakePostgres answers one client connection the way a server with trust
// authentication would, enough for pgx to connect and Ping. It reports the
// first message the client sent: a *pgproto3.StartupMessage, or the
// *pgproto3.SSLRequest a client that wants TLS opens with.
func fakePostgres(conn net.Conn, first chan<- pgproto3.FrontendMessage) {
	defer conn.Close()
	be := pgproto3.NewBackend(conn, conn)
	msg, err := be.ReceiveStartupMessage()
	if err != nil {
		first <- nil
		return
	}
	first <- msg
	if _, ok := msg.(*pgproto3.StartupMessage); !ok {
		return // refuse anything else: the client sees a dropped connection
	}
	be.Send(&pgproto3.AuthenticationOk{})
	be.Send(&pgproto3.BackendKeyData{ProcessID: 1, SecretKey: []byte{0, 0, 0, 1}})
	be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if be.Flush() != nil {
		return
	}
	for {
		msg, err := be.Receive()
		if err != nil {
			return
		}
		switch msg.(type) {
		case *pgproto3.Query: // pgx's ping is "-- ping"
			be.Send(&pgproto3.EmptyQueryResponse{})
			be.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			if be.Flush() != nil {
				return
			}
		case *pgproto3.Terminate:
			return
		}
	}
}

// installFake installs a dialer that serves every connection with
// fakePostgres and counts the dials.
func installFake(t *testing.T) (dials *atomic.Int32, first chan pgproto3.FrontendMessage) {
	t.Helper()
	dials = new(atomic.Int32)
	first = make(chan pgproto3.FrontendMessage, 16)
	restore, err := Install(func(context.Context) (net.Conn, error) {
		dials.Add(1)
		client, server := net.Pipe()
		go fakePostgres(server, first)
		return client, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restore)
	return dials, first
}

func startupOf(t *testing.T, first <-chan pgproto3.FrontendMessage) *pgproto3.StartupMessage {
	t.Helper()
	select {
	case msg := <-first:
		sm, ok := msg.(*pgproto3.StartupMessage)
		if !ok {
			t.Fatalf("first message = %T, want a plain StartupMessage (no SSLRequest down the connector's TLS tunnel)", msg)
		}
		return sm
	case <-time.After(5 * time.Second):
		t.Fatal("no connection reached the installed dialer")
		return nil
	}
}

// With a dialer installed, the DSN's host is never dialed or resolved, pgx's
// own TLS is off whatever sslmode says, and the DSN still decides the user and
// database the server is asked for.
func TestInstalledDialerReplacesHostAndTLS(t *testing.T) {
	cases := map[string]string{
		"unresolvable host, sslmode=require": "host=cloudsql.invalid user=bdrive-cloud@beardrive-prod.iam dbname=bdrive sslmode=require",
		"url form, default sslmode=prefer":   "postgres://bdrive-cloud%40beardrive-prod.iam@cloudsql.invalid:5432/bdrive",
		"no host at all":                     "user=bdrive-cloud@beardrive-prod.iam dbname=bdrive sslmode=disable",
		"cloud run unix socket host":         "host=/cloudsql/p:r:i user=bdrive-cloud@beardrive-prod.iam dbname=bdrive sslmode=disable",
		"multi-host, verify-full":            "host=a.invalid,b.invalid user=bdrive-cloud@beardrive-prod.iam dbname=bdrive sslmode=verify-full",
	}
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			dials, first := installFake(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			db, err := OpenDB("pgx", dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := db.PingContext(ctx); err != nil {
				t.Fatalf("ping through the installed dialer: %v", err)
			}
			sm := startupOf(t, first)
			if sm.Parameters["user"] != "bdrive-cloud@beardrive-prod.iam" || sm.Parameters["database"] != "bdrive" {
				t.Fatalf("startup parameters = %v, want the DSN's user and database", sm.Parameters)
			}

			conn, err := connect(ctx, dsn)
			if err != nil {
				t.Fatalf("connect through the installed dialer: %v", err)
			}
			if err := conn.Ping(ctx); err != nil {
				t.Fatal(err)
			}
			conn.Close(ctx)
			startupOf(t, first)

			if n := dials.Load(); n != 2 {
				t.Fatalf("dialer called %d times, want once per connection (2): no fallback redials", n)
			}
		})
	}
}

// PGSSLMODE in the environment must not bring pgx's TLS back either.
func TestInstalledDialerIgnoresSSLModeEnv(t *testing.T) {
	t.Setenv("PGSSLMODE", "require")
	t.Setenv("PGHOST", "env.invalid")
	_, first := installFake(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := connect(ctx, "user=u dbname=d")
	if err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	startupOf(t, first)
}

// Without a dialer, OpenDB and Connect are sql.Open and pgx.Connect: pgx dials
// the DSN's own host.
func TestNoDialerDialsDSNHost(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	first := make(chan pgproto3.FrontendMessage, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go fakePostgres(c, first)
		}
	}()
	dsn := "postgres://u@" + ln.Addr().String() + "/d?sslmode=disable"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	db, err := OpenDB("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("legacy ping: %v", err)
	}
	startupOf(t, first)

	conn, err := connect(ctx, dsn)
	if err != nil {
		t.Fatalf("legacy connect: %v", err)
	}
	conn.Close(ctx)
	startupOf(t, first)

	// And an unknown driver name fails exactly as sql.Open does.
	if _, err := OpenDB("postgres", dsn); err == nil || !strings.Contains(err.Error(), `unknown driver "postgres"`) {
		t.Fatalf("OpenDB(postgres) without a dialer = %v, want sql.Open's unknown-driver error", err)
	}
}

func TestInstallIsExclusiveAndRestorable(t *testing.T) {
	noop := func(context.Context) (net.Conn, error) { return nil, errors.New("unused") }
	restore, err := Install(noop)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Install(noop); err == nil {
		t.Fatal("second Install while one is installed succeeded")
	}
	restore()
	restore() // idempotent
	if current() != nil {
		t.Fatal("restore left the dialer installed")
	}
	again, err := Install(noop)
	if err != nil {
		t.Fatalf("Install after restore: %v", err)
	}
	again()
	if _, err := Install(nil); err == nil {
		t.Fatal("Install(nil) succeeded")
	}
}

// A pool opened while a dialer was installed keeps that dialer: uninstalling
// afterwards must not send its new connections to the DSN's host.
func TestPoolKeepsItsDialer(t *testing.T) {
	var dials atomic.Int32
	first := make(chan pgproto3.FrontendMessage, 4)
	restore, err := Install(func(context.Context) (net.Conn, error) {
		dials.Add(1)
		c, s := net.Pipe()
		go fakePostgres(s, first)
		return c, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDB("pgx", "host=cloudsql.invalid user=u dbname=d")
	restore()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		t.Fatalf("ping after uninstall: %v", err)
	}
	if dials.Load() != 1 {
		t.Fatalf("dials = %d, want 1", dials.Load())
	}
}

func TestCloudSQLValidate(t *testing.T) {
	for _, tc := range []struct {
		c       CloudSQL
		wantErr string
	}{
		{CloudSQL{Instance: "p:r:i"}, ""},
		{CloudSQL{Instance: "p:r:i", IPType: "public", IAMAuthN: true}, ""},
		{CloudSQL{Instance: "p:r:i", IPType: "PRIVATE"}, ""},
		{CloudSQL{Instance: "p:r:i", IPType: "psc"}, ""},
		{CloudSQL{}, "instance connection name is required"},
		{CloudSQL{Instance: "  ", IAMAuthN: true}, "instance connection name is required"},
		{CloudSQL{Instance: "p:r:i", IPType: "auto"}, `unknown ip type "auto" (use public, private, or psc)`},
	} {
		err := tc.c.Validate()
		if tc.wantErr == "" && err != nil {
			t.Errorf("%+v: %v", tc.c, err)
		}
		if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("%+v: err = %v, want %q", tc.c, err, tc.wantErr)
		}
	}
}

// UseCloudSQL creates the connector and installs it; close uninstalls it. The
// token sources stand in for Google credentials, which a test does not have;
// nothing here dials, so no Cloud SQL Admin API call is made.
func TestUseCloudSQLLifecycle(t *testing.T) {
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "test", Expiry: time.Now().Add(time.Hour)})
	ctx := context.Background()

	if _, err := UseCloudSQL(ctx, CloudSQL{IAMAuthN: true}, cloudsqlconn.WithIAMAuthNTokenSources(ts, ts)); err == nil {
		t.Fatal("UseCloudSQL without an instance succeeded")
	}
	if current() != nil {
		t.Fatal("a rejected config installed a dialer")
	}

	closeDialer, err := UseCloudSQL(ctx, CloudSQL{Instance: "p:r:i", IAMAuthN: true, IPType: "private"},
		cloudsqlconn.WithIAMAuthNTokenSources(ts, ts))
	if err != nil {
		t.Fatal(err)
	}
	if current() == nil {
		t.Fatal("UseCloudSQL did not install its dialer")
	}
	if _, err := UseCloudSQL(ctx, CloudSQL{Instance: "p:r:i"}, cloudsqlconn.WithTokenSource(ts)); err == nil {
		t.Fatal("a second UseCloudSQL in the same process succeeded")
	}
	if err := closeDialer(); err != nil {
		t.Fatal(err)
	}
	if current() != nil {
		t.Fatal("close left the dialer installed")
	}
}
