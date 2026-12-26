package sqlpool

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type unsentError struct{ error }

func (unsentError) SafeToRetry() bool { return true }
func (e unsentError) Unwrap() error   { return e.error }

func TestCommitOutcomeClassification(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		name    string
		ctx     context.Context
		err     error
		unknown bool
	}{
		{"success", canceled, nil, false},
		{"rollback", t.Context(), pgx.ErrTxCommitRollback, false},
		{"deferred-constraint", t.Context(), &pgconn.PgError{Code: "23503", Severity: "ERROR"}, false},
		{"serialization", t.Context(), &pgconn.PgError{Code: "40001", Severity: "ERROR"}, false},
		{"commit-canceled", canceled, &pgconn.PgError{Code: "57014", Severity: "ERROR"}, true},
		{"explicit-unknown", nil, &pgconn.PgError{Code: "08007", Severity: "ERROR"}, true},
		{"statement-completion-unknown", t.Context(), &pgconn.PgError{Code: "40003", Severity: "ERROR"}, true},
		{"fatal", t.Context(), &pgconn.PgError{Code: "23505", Severity: "FATAL"}, true},
		{"unclassified", t.Context(), &pgconn.PgError{Code: "XX000", Severity: "ERROR"}, true},
		{"unclassified-severity", t.Context(), &pgconn.PgError{Code: "23505"}, true},
		{"live-context-lost-ack", t.Context(), io.EOF, true},
		{"context-alone", canceled, context.Canceled, true},
		{"already-done", t.Context(), sql.ErrTxDone, true},
		{"unsent", canceled, unsentError{io.EOF}, false},
		{"contradictory-unsent", canceled, unsentError{&pgconn.PgError{Code: "08007", Severity: "ERROR"}}, true},
		{"conflicting-backend", t.Context(), errors.Join(&pgconn.PgError{Code: "23505", Severity: "ERROR"}, &pgconn.PgError{Code: "08007", Severity: "ERROR"}), true},
		{"rollback-and-loss", t.Context(), errors.Join(pgx.ErrTxCommitRollback, io.EOF), true},
		{"single-wrapped-rejection", t.Context(), errors.Join(&pgconn.PgError{Code: "23505", Severity: "ERROR"}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := CommitError(tc.ctx, tc.err)
			if !errors.Is(got, tc.err) || errors.Is(got, ErrPostgresCommitOutcomeUnknown) != tc.unknown || errors.Is(got, ErrPostgresStatementOutcomeUnknown) {
				t.Fatalf("bad COMMIT classification: %v", got)
			}
		})
	}
}
