// Package pgdial opens every Postgres connection BearDrive makes, so that one
// switch decides how the process reaches its database.
//
// By default nothing changes: [OpenDB] is sql.Open and [Connector] is
// pgx.Connect, and the DSN's host — a TCP address, or Cloud Run's /cloudsql
// unix socket — is where pgx dials. [UseCloudSQL] instead routes every
// connection through the Cloud SQL Go connector (cloud.google.com/go/cloudsqlconn):
// the connector finds the instance, opens a TLS tunnel to it, and with
// automatic IAM database authentication logs in as the process's own Google
// identity, so neither a Cloud SQL Auth Proxy nor a database password is
// involved. The DSN then supplies only the user, database name and session
// parameters.
//
// The switch is process-wide on purpose, like database/sql's own driver
// registry: a server talks to one database, and its DSN reaches half a dozen
// pools (metadata, data index, op store, auth, billing, the change relay) by
// way of string parameters. A hook every one of them consults keeps those
// signatures — and the default path — exactly as they were.
package pgdial

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	"cloud.google.com/go/cloudsqlconn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// DialFunc opens the raw connection to the database server. It replaces the
// DSN's host entirely: whatever address pgx derived from it is ignored.
type DialFunc func(ctx context.Context) (net.Conn, error)

var (
	mu   sync.RWMutex
	dial DialFunc // nil: pgx dials the DSN's host itself
)

func current() DialFunc {
	mu.RLock()
	defer mu.RUnlock()
	return dial
}

// Install makes d the dialer for every connection opened afterwards, until the
// returned restore func runs. Pools opened before Install keep dialing the way
// they were opened. Installing while another dialer is installed is an error:
// two would mean two databases, or two connectors for one.
func Install(d DialFunc) (restore func(), err error) {
	if d == nil {
		return nil, errors.New("pgdial: nil dialer")
	}
	mu.Lock()
	defer mu.Unlock()
	if dial != nil {
		return nil, errors.New("pgdial: a dialer is already installed")
	}
	dial = d
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			dial = nil
			mu.Unlock()
		})
	}, nil
}

// OpenDB opens a database/sql pool for a Postgres DSN. driverName is the pgx
// stdlib name the caller would have passed to sql.Open ("pgx" or "pgx/v5");
// with no dialer installed this is exactly sql.Open(driverName, dsn).
func OpenDB(driverName, dsn string) (*sql.DB, error) {
	d := current()
	if d == nil {
		return sql.Open(driverName, dsn)
	}
	cfg, err := connConfig(dsn, d)
	if err != nil {
		return nil, err
	}
	return stdlib.OpenDB(*cfg), nil
}

// Connector returns how to open single Postgres connections to dsn (the
// change relay's LISTEN, redialed whenever it drops). It binds the dialer
// installed now, as OpenDB binds it into a pool, so a later redial never falls
// back to the DSN's host. With no dialer installed each call is exactly
// pgx.Connect(ctx, dsn).
func Connector(dsn string) (func(ctx context.Context) (*pgx.Conn, error), error) {
	d := current()
	if d == nil {
		return func(ctx context.Context) (*pgx.Conn, error) { return pgx.Connect(ctx, dsn) }, nil
	}
	cfg, err := connConfig(dsn, d)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (*pgx.Conn, error) { return pgx.ConnectConfig(ctx, cfg) }, nil
}

// connConfig parses dsn for its user, database and session parameters and
// points the connection at d. The connector's tunnel is already TLS, so pgx's
// own TLS is off — sslmode=prefer would otherwise send an SSLRequest down a
// tunnel that does not answer it — and so are the fallbacks sslmode and
// multi-host DSNs produce, which would only redial the same tunnel. The host
// is never resolved: with DialFunc ignoring it, a DNS lookup could only fail.
func connConfig(dsn string, d DialFunc) (*pgx.ConnConfig, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse postgres dsn: %w", err)
	}
	cfg.TLSConfig = nil
	cfg.Fallbacks = nil
	cfg.LookupFunc = func(_ context.Context, host string) ([]string, error) { return []string{host}, nil }
	cfg.DialFunc = func(ctx context.Context, _, _ string) (net.Conn, error) { return d(ctx) }
	return cfg, nil
}

// IP types a Cloud SQL instance can be reached on.
const (
	IPPublic  = "public"
	IPPrivate = "private"
	IPPSC     = "psc"
)

// CloudSQL selects the Cloud SQL Go connector for every Postgres connection.
type CloudSQL struct {
	// Instance is the instance connection name, "project:region:instance".
	Instance string
	// IAMAuthN turns on automatic IAM database authentication: the connector
	// logs in with the process's Google credentials (on Cloud Run, the
	// service account), and the DSN's user is the IAM database user —
	// for a service account its email without ".gserviceaccount.com".
	IAMAuthN bool
	// IPType is the address the connector dials: "public" (the default when
	// empty), "private", or "psc".
	IPType string
}

// Validate reports a configuration the connector cannot use.
func (c CloudSQL) Validate() error {
	if strings.TrimSpace(c.Instance) == "" {
		return errors.New("instance connection name is required (project:region:instance)")
	}
	_, err := c.ipOption()
	return err
}

func (c CloudSQL) ipOption() (cloudsqlconn.DialOption, error) {
	switch strings.ToLower(strings.TrimSpace(c.IPType)) {
	case "", IPPublic:
		return cloudsqlconn.WithPublicIP(), nil
	case IPPrivate:
		return cloudsqlconn.WithPrivateIP(), nil
	case IPPSC:
		return cloudsqlconn.WithPSC(), nil
	default:
		return nil, fmt.Errorf("unknown ip type %q (use public, private, or psc)", c.IPType)
	}
}

// UseCloudSQL creates the process's one Cloud SQL dialer and installs it for
// every Postgres connection opened afterwards. Call it before opening any
// pool, and run the returned close only after every pool is closed: it
// uninstalls the dialer and stops the connector's certificate refresh. extra
// options go after the ones c implies (tests supply credentials with them).
func UseCloudSQL(ctx context.Context, c CloudSQL, extra ...cloudsqlconn.Option) (close func() error, err error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	ip, err := c.ipOption()
	if err != nil {
		return nil, err
	}
	// Lazy refresh fetches the instance certificate when a connection needs
	// it instead of on a background timer, which is what the connector's
	// documentation prescribes where CPU is throttled outside requests
	// (Cloud Run's request-based billing); it costs nothing elsewhere.
	// Built-in metrics are off: they export to Cloud Monitoring, which needs
	// a role the database does not, and Close then waits up to 3s to flush
	// them inside a shutdown Cloud Run bounds at 10s.
	opts := []cloudsqlconn.Option{
		cloudsqlconn.WithLazyRefresh(),
		cloudsqlconn.WithBuiltInMetrics(false),
		cloudsqlconn.WithDefaultDialOptions(ip),
	}
	if c.IAMAuthN {
		opts = append(opts, cloudsqlconn.WithIAMAuthN())
	}
	opts = append(opts, extra...)
	d, err := cloudsqlconn.NewDialer(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("create cloud sql dialer: %w", err)
	}
	instance := strings.TrimSpace(c.Instance)
	restore, err := Install(func(ctx context.Context) (net.Conn, error) {
		return d.Dial(ctx, instance)
	})
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	return func() error {
		restore()
		return d.Close()
	}, nil
}
