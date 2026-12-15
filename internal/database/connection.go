// Package database configures verified connections to the Desire Store database.
package database

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/openshift-hyperfleet/hyperfleet-desire-store/internal/config"
)

const (
	sslVerifyFull  = "verify-full"
	sslDisable     = "disable"
	dbName         = "desire_store"
	passwordEnv    = "HYPERFLEET_DB_PASSWORD" //nolint:gosec // environment variable name
	connectTimeout = 5 * time.Second
	closeTimeout   = 2 * time.Second
)

// Dial opens a dedicated, verified connection for migrations.
func Dial(ctx context.Context, opts config.Database) (*pgx.Conn, error) {
	cfg, err := connectionConfig(opts)
	if err != nil {
		return nil, fmt.Errorf("building the migration connection: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
	if err != nil {
		return nil, startupError(err)
	}
	return conn, nil
}

// Close bounds cleanup independently of the context that used the connection.
func Close(conn *pgx.Conn) error {
	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()
	if err := conn.Close(ctx); err != nil {
		return errors.New("close PostgreSQL connection failed")
	}
	return nil
}

// OpenPool requires read-write connections and verifies the migrated schema and runtime table access.
func OpenPool(ctx context.Context, opts config.Database, maxConns int) (*pgxpool.Pool, error) {
	if maxConns < 2 || maxConns > math.MaxInt32 {
		return nil, errors.New("db-max-concurrency is outside PostgreSQL pool limits")
	}
	cfg, err := connectionConfig(opts)
	if err != nil {
		return nil, fmt.Errorf("building the runtime connection pool: %w", err)
	}
	cfg.ConnConfig.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsReadWrite
	cfg.MaxConns = int32(maxConns)
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, startupError(err)
	}
	if err := checkRuntimeAccess(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("verifying runtime database access: %w", err)
	}
	return pool, nil
}

var errUnverifiedTransport = errors.New("PostgreSQL requires a single verified TLS connection without fallbacks")

var errRuntimeAccess = errors.New("PostgreSQL schema or runtime access is not ready; check migrate and runtime grants")

func checkRuntimeAccess(ctx context.Context, pool *pgxpool.Pool) error {
	const readSchema = `SELECT management_cluster, type, "group", resource, namespace, name, owner, origin_id,
		target_version, generation, version, status, apply_kube_content, read_kube_content
		FROM desire_store.desires LIMIT 0`
	if _, err := pool.Exec(ctx, readSchema); err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
			switch pgErr.SQLState() {
			case "42P01", "42703", "42501", "3F000": // Missing relation, column, permission, or schema.
				return errRuntimeAccess
			}
		}
		return startupError(err)
	}
	const writeGrants = `SELECT pg_catalog.has_table_privilege(current_user, 'desire_store.desires', 'INSERT')
		AND pg_catalog.has_table_privilege(current_user, 'desire_store.desires', 'UPDATE')
		AND pg_catalog.has_table_privilege(current_user, 'desire_store.desires', 'DELETE')`
	var writable bool
	if err := pool.QueryRow(ctx, writeGrants).Scan(&writable); err != nil {
		return startupError(err)
	}
	if !writable {
		return errRuntimeAccess
	}
	return nil
}

func connectionConfig(opts config.Database) (*pgxpool.Config, error) {
	if err := validateConnectionOptions(opts); err != nil {
		return nil, err
	}
	// pgx reads a non-empty sslrootcert even under disable, so the dev opt-down passes none.
	// An absolute path stops pgx from reading a file named "system" as the system CA pool.
	caPath := ""
	if opts.SSLMode == sslVerifyFull {
		var err error
		if caPath, err = filepath.Abs(opts.CAFile); err != nil {
			return nil, errors.New("cannot resolve db-root-cert-file")
		}
	}
	password := os.Getenv(passwordEnv)
	if password == "" {
		return nil, fmt.Errorf("%s is required", passwordEnv)
	}
	// Unlike ordinary libpq options, pgx cannot override an inherited
	// PGSERVICE with an empty string: it would still open a service file.
	if os.Getenv("PGSERVICE") != "" {
		return nil, errors.New("PGSERVICE is not supported; use the Desire Store database settings")
	}
	params := url.Values{
		"host": {opts.Host}, "port": {strconv.Itoa(int(opts.Port))},
		"dbname": {opts.Name}, "user": {opts.User},
		"sslmode": {opts.SSLMode}, "sslrootcert": {caPath}, "sslnegotiation": {"postgres"},
		"sslcert": {""}, "sslkey": {""}, "sslpassword": {""}, "sslsni": {"1"},
		"password": {""}, "passfile": {""},
		"connect_timeout":      {strconv.Itoa(int(connectTimeout / time.Second))},
		"target_session_attrs": {"any"}, "min_protocol_version": {"3.0"}, "max_protocol_version": {"3.0"},
		"channel_binding": {"prefer"}, "require_auth": {""},
	}
	// pgx follows libpq URI rules and reads '+' as a literal plus. Encode
	// spaces as %20. Literal plus signs are already escaped as %2B.
	query := strings.ReplaceAll(params.Encode(), "+", "%20")
	cfg, err := pgxpool.ParseConfig("postgresql://?" + query)
	if err != nil {
		// pgx parse errors may carry the connection string. Return the setting
		// names, not the driver error or the values supplied to it.
		return nil, errors.New("invalid PostgreSQL connection settings; check db-root-cert-file is a readable PEM CA bundle")
	}
	c := cfg.ConnConfig
	if err := verifyParsedConnection(c, opts); err != nil {
		return nil, err
	}
	// Ignore inherited startup parameters (notably PGOPTIONS, which could
	// change the search path). Do not embed the password in pgx's stored DSN.
	c.RuntimeParams = map[string]string{"application_name": "hyperfleet-desire-store"}
	c.Password = password
	return cfg, nil
}

// verifyParsedConnection holds the parsed connection to the service's
// transport requirements: one TCP endpoint with the requested settings,
// verified TLS, and no fallbacks. Only the dev opt-down (db-ssl-mode=disable)
// allows a plaintext connection.
func verifyParsedConnection(c *pgx.ConnConfig, opts config.Database) error {
	if network, _ := pgconn.NetworkAddress(c.Host, c.Port); network != "tcp" ||
		c.Host != opts.Host || c.Port != opts.Port || c.Database != dbName || c.User != opts.User ||
		len(c.Fallbacks) != 0 {
		return errUnverifiedTransport
	}
	if opts.SSLMode == sslDisable {
		if c.TLSConfig != nil {
			return errors.New("PostgreSQL dev opt-down must not configure TLS")
		}
		return nil
	}
	if c.TLSConfig == nil || c.TLSConfig.InsecureSkipVerify ||
		c.TLSConfig.RootCAs == nil || c.TLSConfig.ServerName != opts.Host {
		return errUnverifiedTransport
	}
	return nil
}

func validateConnectionOptions(opts config.Database) error {
	hostname := strings.ToLower(strings.TrimSuffix(opts.Host, "."))
	if net.ParseIP(opts.Host) == nil && len(validation.IsDNS1123Subdomain(hostname)) != 0 {
		return errors.New("db-host must be a single PostgreSQL TCP hostname or IP address")
	}
	if opts.Port == 0 {
		return errors.New("db-port must be positive")
	}
	if opts.Name != dbName {
		return errors.New("db-name must explicitly be desire_store")
	}
	if strings.TrimSpace(opts.User) == "" || strings.ContainsRune(opts.User, 0) {
		return errors.New("db-username must name a PostgreSQL login role")
	}
	switch opts.SSLMode {
	case sslVerifyFull:
		if strings.TrimSpace(opts.CAFile) == "" {
			return errors.New("db-root-cert-file must name a readable PEM CA bundle")
		}
	case sslDisable:
		if !opts.DevOptDown {
			return errors.New("db-ssl-mode=disable is allowed only with db-ssl-dev-opt-down, " +
				"which is for local development; use verify-full")
		}
	case "require", "verify-ca":
		return fmt.Errorf("db-ssl-mode %s is weaker than ADR-0033's floor; use verify-full", opts.SSLMode)
	case "":
		return errors.New("db-ssl-mode is required; use verify-full")
	default:
		return errors.New("db-ssl-mode is not supported; use verify-full")
	}
	return nil
}

func startupError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return errors.New("PostgreSQL startup connection timed out")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("PostgreSQL startup connection canceled")
	}
	if errors.As(err, new(*tls.CertificateVerificationError)) {
		return errors.New("PostgreSQL startup failed server certificate verification; check db-host and db-root-cert-file")
	}
	// A server-supplied error message can echo credentials or other input,
	// but the SQLSTATE separates an authentication failure from a missing
	// database or a refused connection without echoing anything.
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return fmt.Errorf("PostgreSQL startup failed (SQLSTATE %s); check the read-write endpoint, "+
			"TLS settings and login credential", pgErr.SQLState())
	}
	return errors.New("PostgreSQL startup failed; check the read-write endpoint, TLS settings and login credential")
}
