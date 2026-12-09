package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The database.cloudsql block, through the same decoder serve uses: a
// config without it installs nothing, and one the connector cannot honour is
// refused before any pool opens.
func TestServeConfigCloudSQL(t *testing.T) {
	for _, tc := range []struct {
		name, json, wantErr string
	}{
		{"absent", `{"database":{"driver":"postgres","dsn":"postgres://u:p@h/d"}}`, ""},
		{"sqlite driver", `{"database":{"driver":"sqlite","dsn":"x.db","cloudsql":{"instance":"p:r:i"}}}`,
			`database.cloudsql needs driver postgres, not "sqlite"`},
		{"file driver", `{"database":{"cloudsql":{"instance":"p:r:i"}}}`,
			`database.cloudsql needs driver postgres, not ""`},
		{"no instance", `{"database":{"driver":"postgres","dsn":"user=u dbname=d","cloudsql":{"iam_authn":true}}}`,
			"database.cloudsql: instance connection name is required"},
		{"bad ip type", `{"database":{"driver":"pgx","dsn":"user=u dbname=d","cloudsql":{"instance":"p:r:i","ip_type":"auto"}}}`,
			`database.cloudsql: unknown ip type "auto"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tc.json), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := loadWebConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			closeDialer, err := useCloudSQL(context.Background(), cfg.Database.Driver, cfg.Database.CloudSQL)
			if tc.wantErr == "" {
				if err != nil || closeDialer != nil {
					t.Fatalf("no cloudsql block: close=%v err=%v, want nothing installed", closeDialer != nil, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if closeDialer != nil {
				t.Fatal("a refused config returned a close")
			}
		})
	}

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"database":{"driver":"postgres","cloudsql":{"instance":"p:r:i","iam":true}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadWebConfig(path); err == nil || !strings.Contains(err.Error(), `unknown field "iam"`) {
		t.Fatalf("misspelled cloudsql field: err = %v, want it rejected", err)
	}
}
