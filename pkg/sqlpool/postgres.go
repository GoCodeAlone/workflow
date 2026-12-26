package sqlpool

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

// ErrPostgresStatementOutcomeUnknown indicates canceled observation without an
// authoritative outcome. Reconcile possible side effects before mutation retry.
var ErrPostgresStatementOutcomeUnknown = errors.New("postgres statement outcome uncertain after cancellation")

// PostgresStatementCancelBound is the maximum primary-socket cancellation wait.
const PostgresStatementCancelBound = 5 * time.Second

// IsRegisteredPGXConfig identifies an opaque pgx registered token.
func IsRegisteredPGXConfig(dsn string) bool {
	suffix, ok := strings.CutPrefix(dsn, "registeredConnConfig")
	if !ok {
		return false
	}
	// pgx v5.10.0 generates this token using fmt.Sprintf("registeredConnConfig%d", sequence),
	// where sequence is a nonnegative int. Reject noncanonical lookalikes.
	n, err := strconv.Atoi(suffix)
	return err == nil && n >= 0 && strconv.Itoa(n) == suffix
}

// ConfigurePostgresStatementCancellation configures the bounded PGX watcher.
// Registered configurations are caller-owned; call before registering if desired.
func ConfigurePostgresStatementCancellation(cfg *pgx.ConnConfig) {
	// The default pgx watcher interrupts the primary socket immediately and
	// cleans up asynchronously. An autocommit statement may still execute
	// before the server receives its cancellation. Request cancellation
	// immediately, while allowing the primary connection to receive the
	// backend response. Bound the wait when the transport cannot respond.
	cfg.BuildContextWatcherHandler = func(conn *pgconn.PgConn) ctxwatch.Handler {
		return &pgconn.CancelRequestContextWatcherHandler{
			Conn:               conn,
			CancelRequestDelay: 0,
			DeadlineDelay:      PostgresStatementCancelBound,
		}
	}
}

// StatementError preserves both context cancellation and the server's authoritative SQLSTATE.
// Cancellation of observation is not confirmation that a mutation was
// canceled. If the transport was lost, make uncertainty distinguishable to
// programmatic and declarative callers instead of silently promising rollback.
func StatementError(ctx context.Context, db *sql.DB, err error) error {
	if err == nil || ctx == nil || ctx.Err() == nil {
		return err
	}
	if !IsPGXDatabase(db) {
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

// IsPGXDatabase reports whether db uses the PGX stdlib driver.
func IsPGXDatabase(db *sql.DB) bool {
	if db == nil {
		return false
	}
	_, ok := db.Driver().(*stdlib.Driver)
	return ok
}

// ErrPostgresCommitOutcomeUnknown indicates the first PostgreSQL COMMIT outcome
// cannot be proven. Reconcile durable identifiers before retrying any mutation.
var ErrPostgresCommitOutcomeUnknown = errors.New("postgres commit outcome uncertain")

// CommitError classifies a first pgx PostgreSQL COMMIT result, separately from
// statement cancellation. It preserves original cause and, for uncertain or
// proven-unsent operations, any caller context error. It never retries.
func CommitError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	// A first COMMIT normally returns a single causal chain. Composite
	// results may contain contradictory acknowledgement and loss evidence.
	if multipleCauses(err) {
		return errors.Join(ErrPostgresCommitOutcomeUnknown, contextError(ctx), err)
	}
	var backend *pgconn.PgError
	if errors.As(err, &backend) {
		// A closed allowlist of authoritative rejections. In particular canceled
		// COMMIT, explicitly unknown SQLSTATEs and fatal/session-loss are uncertain.
		severity := backend.SeverityUnlocalized
		if severity == "" {
			severity = backend.Severity
		}
		if severity == "ERROR" && (backend.Severity == "" || backend.Severity == "ERROR") {
			switch backend.Code {
			case "23502", "23503", "23505", "23514", "23P01", "40001", "40P01":
				return err
			}
		}
		return errors.Join(ErrPostgresCommitOutcomeUnknown, contextError(ctx), err)
	}
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return err
	}
	if pgconn.SafeToRetry(err) {
		return errors.Join(contextError(ctx), err)
	}
	return errors.Join(ErrPostgresCommitOutcomeUnknown, contextError(ctx), err)
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

// multipleCauses rejects a joined or unusually deep chain conservatively;
// errors.As below should never select one authoritative-looking leaf while
// ignoring an independently reported loss of the same COMMIT response.
func multipleCauses(err error) bool {
	for range 64 {
		if err == nil {
			return false
		}
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			causes := joined.Unwrap()
			if len(causes) > 1 {
				return true
			}
			if len(causes) == 0 {
				return false
			}
			err = causes[0]
		} else {
			err = errors.Unwrap(err)
		}
	}
	return true
}
