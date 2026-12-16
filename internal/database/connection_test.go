package database

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
)

const verifiedTLSMode = "verify-full"

func TestConnectionConfigUsesOnlyExplicitSettings(t *testing.T) {
	opts := dbTestOptions(t)
	opts.Host = "::1"
	opts.User = "runtime db'&+=% user"
	password := "dont log this &+= % password"
	t.Setenv(passwordEnv, password)
	for env, value := range map[string]string{
		"PGHOST": "/tmp", "PGPORT": "6543", "PGDATABASE": "hyperfleet", "PGUSER": "other",
		"PGPASSWORD": "other", "PGPASSFILE": "/missing/pgpass", "PGSSLMODE": "allow",
		"PGSSLROOTCERT": "system", "PGSSLCERT": "/missing/cert", "PGSSLKEY": "/missing/key",
		"PGSSLNEGOTIATION": "direct", "PGOPTIONS": "-c search_path=public",
	} {
		t.Setenv(env, value)
	}
	cfg, err := connectionConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	c := cfg.ConnConfig
	if c.Host != opts.Host || c.Port != opts.Port || c.Database != opts.Name ||
		c.User != opts.User || c.Password != password {
		t.Fatal("driver settings differ from the service's explicit connection settings")
	}
	if c.TLSConfig.ServerName != opts.Host || c.TLSConfig.RootCAs == nil ||
		c.TLSConfig.InsecureSkipVerify || len(c.Fallbacks) != 0 {
		t.Fatal("expected one verified TLS connection")
	}
	if len(c.RuntimeParams) != 1 || c.RuntimeParams["application_name"] != "hyperfleet-desire-store" ||
		c.SSLNegotiation != "postgres" {
		t.Fatal("inherited startup parameters remain in the driver config")
	}
	// The stored DSN must not carry the password even in URL-encoded form:
	// parse it and check the decoded fields, not just the raw substring.
	stored, err := url.Parse(c.ConnString())
	if err != nil {
		t.Fatalf("driver connection string does not parse as a URL: %v", err)
	}
	if stored.User != nil {
		if pass, ok := stored.User.Password(); ok && strings.Contains(pass, password) {
			t.Fatal("password was retained in the driver's connection string user information")
		}
	}
	if strings.Contains(stored.Query().Get("password"), password) {
		t.Fatal("password was retained in the driver's connection string")
	}
}

func TestConnectionConfigRejectsMissingOrUnsafeSettings(t *testing.T) {
	opts := dbTestOptions(t)
	const hostSetting = "db-host"
	for _, tc := range []struct {
		name    string
		modify  func(*config.Database)
		setting string
	}{
		{"missing host", func(c *config.Database) { c.Host = "" }, hostSetting},
		{"unix socket", func(c *config.Database) { c.Host = "/var/run/postgresql" }, hostSetting},
		{"multiple hosts", func(c *config.Database) { c.Host = "db1,db2" }, hostSetting},
		{"zero port", func(c *config.Database) { c.Port = 0 }, "db-port"},
		{"implicit database", func(c *config.Database) { c.Name = "" }, "db-name"},
		{"wrong database", func(c *config.Database) { c.Name = "hyperfleet" }, "db-name"},
		{"missing user", func(c *config.Database) { c.User = " " }, "db-username"},
		{"missing TLS mode", func(c *config.Database) { c.SSLMode = "" }, verifiedTLSMode},
		{"weak TLS mode", func(c *config.Database) { c.SSLMode = "require" }, verifiedTLSMode},
		{"verify-ca TLS mode", func(c *config.Database) { c.SSLMode = "verify-ca" }, verifiedTLSMode},
		{"unsupported TLS mode", func(c *config.Database) { c.SSLMode = "verify_full" }, verifiedTLSMode},
		{"disabled TLS without the opt-down", func(c *config.Database) { c.SSLMode = "disable" }, "db-ssl-dev-opt-down"},
		{"missing CA bundle", func(c *config.Database) { c.CAFile = "" }, "db-root-cert-file"},
		{"unreadable CA bundle", func(c *config.Database) { c.CAFile += ".missing" }, "db-root-cert-file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := opts
			tc.modify(&c)
			_, err := connectionConfig(c)
			if err == nil || !strings.Contains(err.Error(), tc.setting) || strings.Contains(err.Error(), "test-password") {
				t.Fatal("expected an error naming the invalid setting without the password")
			}
		})
	}
	t.Run("missing password", func(t *testing.T) {
		t.Setenv(passwordEnv, "")
		t.Setenv("PGPASSWORD", "not-the-service-password")
		if _, err := connectionConfig(opts); err == nil || !strings.Contains(err.Error(), passwordEnv) {
			t.Fatal("expected an error requiring the service password")
		}
	})
	t.Run("inherited service", func(t *testing.T) {
		t.Setenv("PGSERVICE", "other")
		if _, err := connectionConfig(opts); err == nil || !strings.Contains(err.Error(), "PGSERVICE") {
			t.Fatal("expected an error rejecting PGSERVICE")
		}
	})
}

func TestStartupDoesNotReturnAnUnverifiedPool(t *testing.T) {
	opts := dbTestOptions(t)
	// A canceled startup must fail even with syntactically valid TLS settings.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if pool, err := OpenPool(ctx, opts, 2); err == nil || pool != nil {
		t.Fatal("startup returned a pool without connecting")
	}
}

func TestStartupErrorKeepsSQLSTATEWithoutServerText(t *testing.T) {
	pgErr := &pgconn.PgError{Code: "28P01", Message: `password authentication failed for user "app"`}
	sanitized := startupError(pgErr)
	if !strings.Contains(sanitized.Error(), "28P01") {
		t.Fatal("expected the SQLSTATE in the sanitized startup error")
	}
	if strings.Contains(sanitized.Error(), "password authentication failed") {
		t.Fatal("expected the server-supplied message to be dropped")
	}
}

func TestConnectionConfigDevOptDown(t *testing.T) {
	t.Run("disable reads no CA and builds no TLS config", func(t *testing.T) {
		opts := dbTestOptions(t)
		opts.SSLMode, opts.DevOptDown = "disable", true
		opts.CAFile += ".missing"
		t.Setenv("PGSSLROOTCERT", "/missing/inherited-ca.pem")
		cfg, err := connectionConfig(opts)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ConnConfig.TLSConfig != nil || len(cfg.ConnConfig.Fallbacks) != 0 {
			t.Fatal("expected one plaintext connection without fallbacks")
		}
	})
	t.Run("verify-full ignores the opt-down", func(t *testing.T) {
		opts := dbTestOptions(t)
		opts.DevOptDown = true
		cfg, err := connectionConfig(opts)
		if err != nil {
			t.Fatal(err)
		}
		c := cfg.ConnConfig
		if c.TLSConfig == nil || c.TLSConfig.RootCAs == nil || c.TLSConfig.InsecureSkipVerify ||
			c.TLSConfig.ServerName != opts.Host || len(c.Fallbacks) != 0 {
			t.Fatal("expected one verified TLS connection")
		}
	})
	t.Run("weaker modes stay rejected with the opt-down", func(t *testing.T) {
		for _, mode := range []string{"", "require", "verify-ca", "allow", "prefer"} {
			opts := dbTestOptions(t)
			opts.SSLMode, opts.DevOptDown = mode, true
			if _, err := connectionConfig(opts); err == nil || !strings.Contains(err.Error(), "db-ssl-mode") {
				t.Fatalf("mode %q: expected an error naming db-ssl-mode, got %v", mode, err)
			}
		}
	})
}

func dbTestOptions(t *testing.T) config.Database {
	t.Helper()
	t.Setenv(passwordEnv, "test-password")
	t.Setenv("PGSERVICE", "")
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	caFile := filepath.Join(t.TempDir(), "ca #%&.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(caFile, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	return config.Database{Host: "127.0.0.1", Port: 5432, Name: dbName,
		User: "runtime", SSLMode: verifiedTLSMode, CAFile: caFile}
}
