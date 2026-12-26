package module

import (
	"context"
	"database/sql"

	"github.com/GoCodeAlone/workflow/pkg/sqlpool"
	"github.com/jackc/pgx/v5"
)

// ErrPostgresStatementOutcomeUnknown retains the public sentinel identity for
// callers of configured Workflow database operations.
var ErrPostgresStatementOutcomeUnknown = sqlpool.ErrPostgresStatementOutcomeUnknown

const postgresStatementCancelBound = sqlpool.PostgresStatementCancelBound

func openWorkflowSQLDatabase(driver, dsn string) (*sql.DB, error) {
	return sqlpool.Open(sqlpool.Config{Driver: driver, DSN: dsn})
}

func isRegisteredPGXConfig(dsn string) bool { return sqlpool.IsRegisteredPGXConfig(dsn) }
func configurePostgresStatementCancellation(cfg *pgx.ConnConfig) {
	sqlpool.ConfigurePostgresStatementCancellation(cfg)
}
func databaseStatementError(ctx context.Context, db *sql.DB, err error) error {
	return sqlpool.StatementError(ctx, db, err)
}

func isPGXDatabase(db *sql.DB) bool { return sqlpool.IsPGXDatabase(db) }
