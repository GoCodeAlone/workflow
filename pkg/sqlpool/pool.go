// Package sqlpool owns Workflow's shared database/sql pool construction.
// It creates one lazy caller-owned pool; it is not a singleton or retry layer.
package sqlpool

import (
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// TLSConfig applies an explicit secure PostgreSQL URL overlay. Empty and
// "disable" preserve the legacy DSN-owned TLS setting, rather than forcing
// sslmode=disable. Use an explicit DSN for that mode.
type TLSConfig struct{ Mode, CAFile string }

// Config describes a caller-owned database/sql connection pool. Zero limits
// retain database/sql defaults; callers requiring a bound must set MaxOpenConns
// explicitly. No connection is dialed by Open.
type Config struct {
	Driver, DSN                string
	MaxOpenConns, MaxIdleConns int
	ConnMaxLifetime            time.Duration
	TLS                        TLSConfig
}

// ErrInvalidConfig identifies configuration rejected before opening a pool.
var ErrInvalidConfig = errors.New("invalid SQL pool configuration")

// ConfigError deliberately does not retain an underlying raw parse error or
// configuration. Driver parse errors can include DSNs or private file paths.
type ConfigError struct{ Field, Reason string }

func (e *ConfigError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrInvalidConfig, e.Field, e.Reason)
}
func (e *ConfigError) Unwrap() error     { return ErrInvalidConfig }
func invalid(field, reason string) error { return &ConfigError{Field: field, Reason: reason} }
func pgxDriver(driver string) bool       { return driver == "pgx" || driver == "pgx/v5" }
func explicitTLS(mode string) bool {
	return mode == "require" || mode == "verify-ca" || mode == "verify-full"
}

// Validate checks supplied configuration and the effective PGX TLS policy
// without opening a connection. An empty DSN remains valid for an unconfigured
// module, provided that all supplied options are valid.
func Validate(config Config) error {
	_, _, err := prepare(config)
	return err
}

// Open constructs a lazy database/sql pool. The caller retains Close ownership.
func Open(config Config) (*sql.DB, error) {
	dsn, pgCfg, err := prepare(config)
	if err != nil {
		return nil, err
	}
	if config.Driver == "" {
		return nil, invalid("driver", "required to open a database")
	}
	// Direct Go callers may intentionally use PGX's environment-only DSN.
	// Keep the existing watcher for that path, while module Start stays lazy/no-op.
	if pgCfg == nil && pgxDriver(config.Driver) && !IsRegisteredPGXConfig(dsn) {
		pgCfg, err = pgx.ParseConfig(dsn)
		if err != nil {
			return nil, invalid("dsn", "PostgreSQL configuration could not be parsed")
		}
	}
	var db *sql.DB
	if pgCfg != nil {
		ConfigurePostgresStatementCancellation(pgCfg)
		db = stdlib.OpenDB(*pgCfg)
	} else {
		db, err = sql.Open(config.Driver, dsn)
		if err != nil {
			return nil, invalid("driver", "database open failed")
		}
	}
	if config.MaxOpenConns > 0 {
		db.SetMaxOpenConns(config.MaxOpenConns)
	}
	if config.MaxIdleConns > 0 {
		db.SetMaxIdleConns(config.MaxIdleConns)
	}
	if config.ConnMaxLifetime > 0 {
		db.SetConnMaxLifetime(config.ConnMaxLifetime)
	}
	return db, nil
}

func prepare(config Config) (string, *pgx.ConnConfig, error) {
	if config.MaxOpenConns < 0 {
		return "", nil, invalid("maxOpenConns", "must be nonnegative")
	}
	if config.MaxIdleConns < 0 {
		return "", nil, invalid("maxIdleConns", "must be nonnegative")
	}
	if config.ConnMaxLifetime < 0 {
		return "", nil, invalid("connMaxLifetime", "must be nonnegative")
	}
	switch config.TLS.Mode {
	case "", "disable", "require", "verify-ca", "verify-full":
	default:
		return "", nil, invalid("tls.mode", "unsupported TLS mode")
	}
	secure := explicitTLS(config.TLS.Mode)
	if config.TLS.CAFile != "" && !secure {
		return "", nil, invalid("tls.ca_file", "requires explicit secure TLS mode")
	}
	if secure && !pgxDriver(config.Driver) {
		return "", nil, invalid("tls.mode", "explicit TLS overlay requires pgx; configure TLS in the DSN for other drivers")
	}
	if config.DSN == "" {
		if secure {
			return "", nil, invalid("dsn", "explicit TLS overlay requires a PostgreSQL URL")
		}
		return config.DSN, nil, nil
	}
	if config.Driver == "" {
		return "", nil, invalid("driver", "required for configured DSN")
	}
	if !pgxDriver(config.Driver) {
		return config.DSN, nil, nil
	}
	if IsRegisteredPGXConfig(config.DSN) {
		if secure {
			return "", nil, invalid("tls.mode", "registered PGX configuration owns its TLS policy")
		}
		return config.DSN, nil, nil
	}
	dsn := config.DSN
	var err error
	if secure {
		dsn, err = overlayTLS(dsn, config.TLS)
		if err != nil {
			return "", nil, err
		}
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return "", nil, invalid("dsn", "PostgreSQL configuration could not be parsed")
	}
	if secure {
		if err := validateEffectiveTLS(cfg, config.TLS.Mode); err != nil {
			return "", nil, err
		}
	}
	return dsn, cfg, nil
}

func overlayTLS(dsn string, config TLSConfig) (string, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Opaque != "" {
		return "", invalid("dsn", "explicit TLS overlay requires a valid PostgreSQL URL")
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", invalid("dsn", "invalid PostgreSQL URL query")
	}
	for key, values := range q {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "ssl") && (key != lower || len(values) != 1) {
			return "", invalid("dsn", "ambiguous TLS query parameter")
		}
	}
	if values, ok := q["sslmode"]; ok && values[0] != config.Mode {
		return "", invalid("tls.mode", "conflicts with DSN TLS mode")
	}
	if config.CAFile != "" {
		if values, ok := q["sslrootcert"]; ok && values[0] != config.CAFile {
			return "", invalid("tls.ca_file", "conflicts with DSN CA")
		}
		q.Set("sslrootcert", config.CAFile)
	}
	q.Set("sslmode", config.Mode)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func validEndpointTLS(host string, port uint16, cfg *tls.Config, mode string) bool {
	network, _ := pgconn.NetworkAddress(host, port)
	if network == "unix" || cfg == nil {
		return false
	}
	// pgx implements verify-ca with explicit peer certificate verification,
	// including hostname verification when it uses the system roots.
	// verify-full must verify hostname; stronger driver behavior is accepted
	// for verify-ca.
	full := !cfg.InsecureSkipVerify && cfg.ServerName == host && host != ""
	switch mode {
	case "require":
		return true
	case "verify-ca":
		return full || (cfg.InsecureSkipVerify && cfg.VerifyPeerCertificate != nil)
	case "verify-full":
		return full
	default:
		return false
	}
}

func validateEffectiveTLS(cfg *pgx.ConnConfig, mode string) error {
	if !validEndpointTLS(cfg.Host, cfg.Port, cfg.TLSConfig, mode) {
		return invalid("tls.mode", "effective primary endpoint does not satisfy requested TLS")
	}
	for _, fallback := range cfg.Fallbacks {
		if fallback == nil || !validEndpointTLS(fallback.Host, fallback.Port, fallback.TLSConfig, mode) {
			return invalid("tls.mode", "effective fallback endpoint does not satisfy requested TLS")
		}
	}
	return nil
}
