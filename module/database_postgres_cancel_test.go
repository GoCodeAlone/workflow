package module

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

type postgresUnsentTestError struct{ error }

func (postgresUnsentTestError) SafeToRetry() bool { return true }

func TestDatabaseStatementCancellationClassification(t *testing.T) {
	db, err := openWorkflowSQLDatabase("pgx", "postgresql://localhost/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sqlite, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	deadline, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	serverCancel := &pgconn.PgError{Code: "57014", Message: "synthetic server cancellation"}
	serverOther := &pgconn.PgError{Code: "23505", Message: "synthetic constraint error"}
	unsent := postgresUnsentTestError{errors.New("synthetic not sent")}
	for _, tc := range []struct {
		name            string
		ctx             context.Context
		db              *sql.DB
		err, contextErr error
		unknown         bool
	}{
		{"success-remains-success", canceled, db, nil, nil, false},
		{"server-cancel", canceled, db, serverCancel, context.Canceled, false},
		{"server-timeout", deadline, db, serverCancel, context.DeadlineExceeded, false},
		{"server-other", canceled, db, serverOther, nil, false},
		{"server-cancel-not-caller", t.Context(), db, serverCancel, nil, false},
		{"transport-lost", canceled, db, io.EOF, context.Canceled, true},
		{"deadline-transport-lost", deadline, db, io.EOF, context.DeadlineExceeded, true},
		{"context-error-alone-uncertain", canceled, db, context.Canceled, context.Canceled, true},
		{"safe-before-send", canceled, db, unsent, context.Canceled, false},
		{"different-driver", canceled, sqlite, io.EOF, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := databaseStatementError(tc.ctx, tc.db, tc.err)
			if !errors.Is(got, tc.err) || errors.Is(got, ErrPostgresStatementOutcomeUnknown) != tc.unknown {
				t.Fatalf("unexpected cancellation classification: %v", got)
			}
			if tc.contextErr != nil && !errors.Is(got, tc.contextErr) {
				t.Fatalf("context error lost: %v", got)
			}
			if tc.contextErr == nil && got != tc.err {
				t.Fatalf("unchanged result was unexpectedly wrapped: %v", got)
			}
			if want, ok := tc.err.(*pgconn.PgError); ok {
				var actual *pgconn.PgError
				if !errors.As(got, &actual) || actual != want {
					t.Fatal("server SQLSTATE lost")
				}
			}
		})
	}
}

// Registered pgx configurations are caller-owned, not ordinary DSN strings.
// Open must stay lazy and honor the exact registered config without dialing
// or silently replacing its custom watcher. The test dialer never connects.
func TestWorkflowDatabase_RegisteredPGXConfigRemainsLazy(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgresql://127.0.0.1/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int32
	refused := errors.New("synthetic connection refusal")
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, refused
	}
	token := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(token) })
	if !isRegisteredPGXConfig(token) {
		t.Fatal("actual stdlib registration token rejected")
	}
	for _, bad := range []string{"registeredConnConfig", "registeredConnConfig-1", "registeredConnConfig+1", "registeredConnConfig01", "registeredConnConfig0extra", "postgresql://registeredConnConfig1/test"} {
		if isRegisteredPGXConfig(bad) {
			t.Fatalf("noncanonical token accepted: %q", bad)
		}
	}
	for _, driver := range []string{"pgx", "pgx/v5"} {
		t.Run(driver, func(t *testing.T) {
			before := dials.Load()
			db, err := openWorkflowSQLDatabase(driver, token)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if dials.Load() != before || !isPGXDatabase(db) {
				t.Fatal("registered config open was not lazy/native")
			}
			if err := db.PingContext(t.Context()); err == nil || dials.Load() <= before {
				t.Fatalf("registered custom dialer not used: %v", err)
			}
		})
	}
}
