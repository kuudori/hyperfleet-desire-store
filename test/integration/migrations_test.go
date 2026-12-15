//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/openshift-hyperfleet/hyperfleet-applier/pkg/desire"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/database"
	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/store/postgres"
	"github.com/stretchr/testify/require"
)

func TestMigrateAndDatabasePrivileges(t *testing.T) {
	f := postgresFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	t.Setenv(passwordEnv, migrationPassword)
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- database.Migrate(ctx, f.opts) }()
	}
	for range 2 {
		require.NoError(t, <-results)
	}
	owner := f.owner(t)
	ledger := func() string {
		var rows string
		const query = `SELECT string_agg(version || ':' || applied_at, ',' ORDER BY version)
			FROM desire_store.schema_migrations`
		require.NoError(t, owner.QueryRow(ctx, query).Scan(&rows))
		return rows
	}
	before := ledger()
	require.Regexp(t, `^1:[^,]+$`, before)
	var oid uint32
	require.NoError(t, owner.QueryRow(ctx, `SELECT 'desire_store.desires'::regclass::oid`).Scan(&oid))
	pool := f.runtime(t, 2)
	s := postgres.New(pool)
	row, err := s.CreateDeleteDesire(ctx, desire.DeleteDesire{
		Identity: identity(desire.TypeDelete, "preserved"), Owner: adapter,
	})
	require.NoError(t, err)
	f.migrate(t)
	require.Equal(t, before, ledger())
	opts := f.opts
	opts.User = appRole
	t.Setenv(passwordEnv, appPassword)
	require.ErrorContains(t, database.Migrate(ctx, opts), "owns the provisioned desire_store schema")
	for _, stmt := range []string{
		`SELECT version FROM desire_store.schema_migrations`, `CREATE TABLE desire_store.denied (id int)`,
		`CREATE TABLE public.denied (id int)`, `CREATE TEMP TABLE denied (id int)`,
	} {
		_, execErr := pool.Exec(ctx, stmt)
		assertSQLState(t, execErr, "42501")
	}
	var afterOID uint32
	require.NoError(t, owner.QueryRow(ctx, `SELECT 'desire_store.desires'::regclass::oid`).Scan(&afterOID))
	require.Equal(t, oid, afterOID)
	require.Equal(t, before, ledger())
	got, err := s.GetDeleteDesire(ctx, row.Identity)
	require.NoError(t, err)
	require.Equal(t, row, got)
	const apiRoleAndDB = "hyperfleet"
	for _, tc := range []struct {
		role, password, db string
		allowed            bool
	}{
		{appRole, appPassword, apiRoleAndDB, false},
		{migrationRole, migrationPassword, apiRoleAndDB, false},
		{apiRoleAndDB, "integration-api", apiRoleAndDB, true},
		{apiRoleAndDB, "integration-api", "desire_store", false},
	} {
		cfg := pool.Config().ConnConfig
		cfg.User, cfg.Password, cfg.Database = tc.role, tc.password, tc.db
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if tc.allowed {
			require.NoError(t, err)
			require.NoError(t, database.Close(conn))
		} else {
			assertSQLState(t, err, "42501")
		}
	}
}

func TestMigrationRollback(t *testing.T) {
	f := postgresFixture(t)
	ctx := t.Context()
	owner := f.owner(t)
	// The index name collides after the migration creates the desires table.
	// PostgreSQL must roll the new table back together with the failed version.
	_, err := owner.Exec(ctx, `CREATE TABLE desire_store.seed (n int);
		INSERT INTO desire_store.seed VALUES (42);
		CREATE INDEX desires_partition_group_idx ON desire_store.seed (n);`)
	require.NoError(t, err)
	require.ErrorContains(t, database.Migrate(ctx, f.opts), "apply migration")
	var present bool
	require.NoError(t, owner.QueryRow(ctx, `SELECT to_regclass('desire_store.desires') IS NOT NULL`).Scan(&present))
	require.False(t, present)
	var versions []int64
	readLedger := func() []int64 {
		t.Helper()
		const query = `SELECT array(SELECT version FROM desire_store.schema_migrations ORDER BY version)`
		require.NoError(t, owner.QueryRow(ctx, query).Scan(&versions))
		return versions
	}
	require.Empty(t, readLedger())
	_, err = owner.Exec(ctx, `INSERT INTO desire_store.schema_migrations (version) VALUES (0)`)
	require.NoError(t, err)
	require.ErrorContains(t, database.Migrate(ctx, f.opts), "apply migration")
	require.Equal(t, []int64{0}, readLedger())
	var seed int
	require.NoError(t, owner.QueryRow(ctx, `SELECT n FROM desire_store.seed`).Scan(&seed))
	require.Equal(t, 42, seed)
	_, err = owner.Exec(ctx, `DROP INDEX desire_store.desires_partition_group_idx`)
	require.NoError(t, err)
	f.migrate(t)
	f.migrate(t)
	require.Equal(t, []int64{0, 1}, readLedger())
}

func TestRuntimeStartupRequiresWritableMigratedDatabase(t *testing.T) {
	f := postgresFixture(t)
	const diagnostic = "check migrate and runtime grants"
	opts := f.opts
	opts.User = appRole
	t.Setenv(passwordEnv, appPassword)
	pool, err := database.OpenPool(t.Context(), opts, 2)
	require.ErrorContains(t, err, diagnostic)
	require.Nil(t, pool)
	f.migrate(t)
	owner := f.owner(t)
	_, err = owner.Exec(t.Context(), `REVOKE UPDATE ON desire_store.desires FROM desire_store_app`)
	require.NoError(t, err)
	t.Setenv(passwordEnv, appPassword)
	pool, err = database.OpenPool(t.Context(), opts, 2)
	require.ErrorContains(t, err, diagnostic)
	require.Nil(t, pool)
	_, err = owner.Exec(t.Context(), `GRANT UPDATE ON desire_store.desires TO desire_store_app`)
	require.NoError(t, err)

	admin := f.connect(t, "postgres", adminPassword)
	_, err = admin.Exec(t.Context(), `ALTER ROLE desire_store_app SET default_transaction_read_only = on`)
	require.NoError(t, err)
	t.Setenv(passwordEnv, appPassword)
	pool, err = database.OpenPool(t.Context(), opts, 2)
	if pool != nil {
		t.Cleanup(pool.Close)
	}
	require.ErrorContains(t, err, "read-write endpoint")
	require.Nil(t, pool)
	_, err = admin.Exec(t.Context(), `ALTER ROLE desire_store_app RESET default_transaction_read_only`)
	require.NoError(t, err)
	f.runtime(t, 2)
}

func assertSQLState(t *testing.T, err error, state string) {
	t.Helper()
	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, state, pgErr.SQLState())
}

func buildBinary(ctx context.Context, t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "desire-store")
	build := exec.CommandContext(ctx, "go", "build", "-o", bin, "./cmd/hyperfleet-desire-store")
	build.Dir = "../.."
	out, err := build.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return bin
}

func TestCommandsRejectUnverifiedTransport(t *testing.T) {
	f := postgresFixture(t)
	ca, _, _ := certificates(t, f.opts.Host)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	bin := buildBinary(ctx, t)

	const serve = "serve"
	const ephemeralLoopbackAddr = "127.0.0.1:0"
	serveOnlyArgs := []string{
		"--db-max-concurrency=2",
		"--partition-claim=hf_partition",
		"--sweeper-identity=system:serviceaccount:hyperfleet:sweeper",
		"--wristband-issuer=https://issuer.example",
		"--wristband-audience=desire-store",
		// Database transport must fail before serve fetches signing keys.
		"--wristband-jwks-url=http://127.0.0.1:1/jwks",
		"--server-addr=" + ephemeralLoopbackAddr,
		"--health-addr=" + ephemeralLoopbackAddr,
		"--metrics-addr=" + ephemeralLoopbackAddr,
	}
	for _, tc := range []struct {
		name   string
		change func(*config.Database)
		want   string
	}{
		{"weak", func(c *config.Database) { c.SSLMode = "require" }, "verify-full"},
		{"missing CA", func(c *config.Database) { c.CAFile += ".missing" }, "db-root-cert-file"},
		{"untrusted CA", func(c *config.Database) { c.CAFile = ca }, "server certificate verification"},
		{"wrong hostname", func(c *config.Database) {
			switch c.Host {
			case localhost:
				c.Host = "127.0.0.1"
			case "127.0.0.1":
				c.Host = localhost
			default:
				c.Host = ""
			}
		}, "server certificate verification"},
		{"socket", func(c *config.Database) { c.Host = "/var/run/postgresql" }, "single PostgreSQL TCP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := f.opts
			tc.change(&opts)
			if opts.Host == "" {
				t.Skip("hostname mismatch uses two names for the local Docker endpoint")
			}
			for _, command := range []string{"migrate", serve} {
				t.Run(command, func(t *testing.T) {
					role, password := opts.User, migrationPassword
					if command == serve {
						role, password = appRole, appPassword
					}
					args := []string{command, "--db-host", opts.Host, "--db-port", fmt.Sprint(opts.Port), "--db-name", opts.Name,
						"--db-username", role, "--db-ssl-mode", opts.SSLMode, "--db-root-cert-file", opts.CAFile}
					if command == serve {
						args = append(args, serveOnlyArgs...)
					}
					cmd := exec.CommandContext(ctx, bin, args...)
					cmd.Env = append(os.Environ(), passwordEnv+"="+password)
					out, err := cmd.CombinedOutput()
					require.Error(t, err)
					require.Contains(t, string(out), tc.want)
					require.NotContains(t, string(out), password)
				})
			}
		})
	}
}

func TestMigrateWithDevOptDown(t *testing.T) {
	f := postgresFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	bin := buildBinary(ctx, t)

	cmd := exec.CommandContext(ctx, bin, "migrate", "--db-host", f.opts.Host, "--db-port", fmt.Sprint(f.opts.Port),
		"--db-name", f.opts.Name, "--db-username", f.opts.User, "--db-ssl-mode", "disable", "--db-ssl-dev-opt-down")
	cmd.Env = append(os.Environ(), passwordEnv+"="+migrationPassword)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "Desire Store migrations complete")

	var versions int
	require.NoError(t, f.owner(t).QueryRow(ctx, `SELECT count(*) FROM desire_store.schema_migrations WHERE version = 1`).Scan(&versions))
	require.Equal(t, 1, versions, "migrate with the opt-down did not record migration 1")
}
