package config

import "github.com/spf13/pflag"

// Database holds the PostgreSQL options common to serve and migrate. The
// password is read separately from HYPERFLEET_DB_PASSWORD, never from a flag.
type Database struct {
	Host    string
	Port    uint16
	Name    string
	User    string
	SSLMode string
	CAFile  string
	// DevOptDown permits db-ssl-mode=disable for local development only.
	DevOptDown bool
}

func DefaultDatabase() Database {
	return Database{Port: 5432}
}

func (c *Database) BindFlags(flags *pflag.FlagSet) {
	usage := func(name, help string) string { return help + " (" + flagEnv[name] + ")" }
	flags.StringVar(&c.Host, "db-host", c.Host, usage("db-host", "single PostgreSQL TCP hostname or IP address, required"))
	flags.Uint16Var(&c.Port, "db-port", c.Port, usage("db-port", "PostgreSQL TCP port"))
	flags.StringVar(&c.Name, "db-name", c.Name,
		usage("db-name", "PostgreSQL database name; must be desire_store, required"))
	flags.StringVar(&c.User, "db-username", c.User, usage("db-username", "PostgreSQL login role, required"))
	flags.StringVar(&c.SSLMode, "db-ssl-mode", c.SSLMode,
		usage("db-ssl-mode", "PostgreSQL TLS mode: verify-full; disable only with db-ssl-dev-opt-down, required"))
	flags.StringVar(&c.CAFile, "db-root-cert-file", c.CAFile,
		usage("db-root-cert-file", "PEM CA bundle for PostgreSQL server verification, required with verify-full"))
	flags.BoolVar(&c.DevOptDown, "db-ssl-dev-opt-down", c.DevOptDown,
		usage("db-ssl-dev-opt-down", "local development only (kind's embedded PostgreSQL): permit db-ssl-mode=disable, "+
			"a plaintext connection; never set in production"))
}
