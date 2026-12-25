package module

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
	"github.com/jackc/pgx/v5/stdlib"
)

// ErrPostgresStatementOutcomeUnknown indicates that the caller canceled its
// wait but the PostgreSQL statement's outcome could not be confirmed. A
// caller must reconcile possible side effects before retrying a mutation.
var ErrPostgresStatementOutcomeUnknown = errors.New("postgres statement outcome uncertain after cancellation")

const postgresStatementCancelBound = 5 * time.Second

func openWorkflowSQLDatabase(driver, dsn string) (*sql.DB, error) {
	if driver != "pgx" && driver != "pgx/v5" {
		return sql.Open(driver, dsn)
	}
	// stdlib.RegisterConnConfig creates an opaque registeredConnConfigN
	// token, not a DSN. It retains caller-owned driver configuration.
	if isRegisteredPGXConfig(dsn) {
		return sql.Open(driver, dsn)
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	configurePostgresStatementCancellation(cfg)
	return stdlib.OpenDB(*cfg), nil
}

func isRegisteredPGXConfig(dsn string) bool {
	suffix, ok := strings.CutPrefix(dsn, "registeredConnConfig")
	if !ok {
		return false
	}
	// pgx v5.10.0 generates this token using fmt.Sprintf("registeredConnConfig%d", sequence),
	// where sequence is a nonnegative int. Reject noncanonical lookalikes.
	n, err := strconv.Atoi(suffix)
	return err == nil && n >= 0 && strconv.Itoa(n) == suffix
}

func configurePostgresStatementCancellation(cfg *pgx.ConnConfig) {
	// The default pgx watcher interrupts the primary socket immediately and
	// cleans up asynchronously. An autocommit statement may still execute
	// before the server receives its cancellation. Request cancellation
	// immediately, while allowing the primary connection to receive the
	// backend response. Bound the wait when the transport cannot respond.
	cfg.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{
			Conn:               conn,
			CancelRequestDelay: 0,
			DeadlineDelay:      postgresStatementCancelBound,
		}
	}
}

// Preserve both context cancellation and the server's authoritative SQLSTATE.
// Cancellation of observation is not confirmation that a mutation was
// canceled. If the transport was lost, make uncertainty distinguishable to
// programmatic and declarative callers instead of silently promising rollback.
func databaseStatementError(ctx context.Context, db *sql.DB, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	if !isPGXDatabase(db) {
		return err
	}
	var backend *pgconn.PgError
	if errors.As(err, &backend) {
		if backend.Code == "57014" {
			return errors.Join(ctx.Err(), err)
		}
		// A different backend error is not evidence of caller cancellation.
		return err
	}
	if pgconn.SafeToRetry(err) {
		// pgx identified a failure before sending the statement. This does
		// not authorize any automatic retry here.
		return errors.Join(ctx.Err(), err)
	}
	return errors.Join(ErrPostgresStatementOutcomeUnknown, ctx.Err(), err)
}

func isPGXDatabase(db *sql.DB) bool {
	_, ok := db.Driver().(*stdlib.Driver)
	return ok
}
