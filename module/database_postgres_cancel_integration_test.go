package module

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// The same cancellation handler must distinguish a server's response from
// transport uncertainty. Deliberately fail only a new cancellation dial,
// after the primary session has connected. All work uses a disposable fixture;
// do not release the rightful row owner until the canceled call has returned.
func TestDatabaseStatementCancellationLive(t *testing.T) {
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL requires a disposable PostgreSQL database")
	}
	for _, failCancelTransport := range []bool{false, true} {
		name := "healthy"
		if failCancelTransport {
			name = "transport-fallback"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
			defer cancel()
			parsed, err := url.Parse(dsn)
			if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
				t.Fatal("POSTGRES_TEST_URL must be a PostgreSQL URL")
			}
			observer, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal("cannot connect to disposable PostgreSQL")
			}
			defer observer.Close(context.Background())
			schema := "statement_cancel_" + strings.ReplaceAll(uuid.NewString(), "-", "")
			quoted := pgx.Identifier{schema}.Sanitize()
			if _, err := observer.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
				t.Fatal(err)
			}
			defer func() {
				cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
				defer stop()
				if _, err := observer.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
					t.Error(err)
				}
			}()
			table := quoted + ".records"
			if _, err := observer.Exec(ctx, "CREATE TABLE "+table+" (id integer PRIMARY KEY, state text NOT NULL)"); err != nil {
				t.Fatal(err)
			}
			if _, err := observer.Exec(ctx, "INSERT INTO "+table+" VALUES (1,'pending')"); err != nil {
				t.Fatal(err)
			}
			owner, err := pgx.Connect(ctx, dsn)
			if err != nil {
				t.Fatal("cannot connect owned lock-holder")
			}
			defer owner.Close(context.Background())
			tx, err := owner.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.Background())
			if _, err := tx.Exec(ctx, "UPDATE "+table+" SET state='owner' WHERE id=1"); err != nil {
				t.Fatal(err)
			}
			q := parsed.Query()
			q.Set("search_path", schema)
			q.Set("application_name", schema)
			parsed.RawQuery = q.Encode()
			cfg, err := pgx.ParseConfig(parsed.String())
			if err != nil {
				t.Fatal("cannot configure disposable PostgreSQL")
			}
			configurePostgresStatementCancellation(cfg)
			var denyNewDials atomic.Bool
			dial := cfg.DialFunc
			cfg.DialFunc = func(ctx context.Context, network, address string) (net.Conn, error) {
				if denyNewDials.Load() {
					return nil, errors.New("synthetic cancellation transport unavailable")
				}
				return dial(ctx, network, address)
			}
			raw := stdlib.OpenDB(*cfg)
			raw.SetMaxOpenConns(1)
			db := NewWorkflowDatabase("statement-cancel-test", DatabaseConfig{Driver: "pgx"})
			db.db = raw
			defer db.Close()
			if err := db.Ping(ctx); err != nil {
				t.Fatal("cannot establish primary PostgreSQL session")
			}
			denyNewDials.Store(failCancelTransport)
			wait, stop := context.WithCancel(ctx)
			defer stop()
			done := make(chan error, 1)
			go func() { _, err := db.Execute(wait, "UPDATE records SET state='unexpected' WHERE id=1"); done <- err }()
			waitStarted := time.NewTimer(5 * time.Second)
			defer waitStarted.Stop()
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			for {
				var blocked bool
				err := observer.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND application_name=$1 AND wait_event_type='Lock')", schema).Scan(&blocked)
				if err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case <-tick.C:
				case err := <-done:
					t.Fatalf("statement ended before cancellation: %v", err)
				case <-waitStarted.C:
					t.Fatal("did not witness backend row-lock wait")
				case <-ctx.Done():
					t.Fatal("fixture deadline expired")
				}
			}
			stop()
			finish := time.NewTimer(postgresStatementCancelBound + 3*time.Second)
			defer finish.Stop()
			select {
			case err = <-done:
			case <-finish.C:
				t.Fatal("canceled operation exceeded transport fallback bound")
			}
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrPostgresStatementOutcomeUnknown) != failCancelTransport {
				t.Fatalf("canceled statement classification: %v", err)
			}
			var backend *pgconn.PgError
			if failCancelTransport {
				if errors.As(err, &backend) && backend.Code == "57014" {
					t.Fatal("unavailable transport falsely confirmed cancellation")
				}
			} else {
				if !errors.As(err, &backend) || backend.Code != "57014" {
					t.Fatalf("backend cancellation not confirmed: %v", err)
				}
				var waiting bool
				if err := observer.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND application_name=$1 AND wait_event_type='Lock')", schema).Scan(&waiting); err != nil || waiting {
					t.Fatalf("backend still waiting when caller returned: %v, %v", waiting, err)
				}
			}
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if !failCancelTransport {
				got, err := db.Query(ctx, "SELECT state FROM records WHERE id=1")
				if err != nil || got.Count != 1 || got.Rows[0]["state"] != "pending" {
					t.Fatalf("confirmed canceled mutation changed state: %v, %v", got, err)
				}
			}
			// In the transport-fallback case we intentionally make no claim
			// about the mutation's result; release, close and await the owned
			// backend's departure before dropping the fixture.
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			cleanup, finishCleanup := context.WithTimeout(ctx, 5*time.Second)
			defer finishCleanup()
			for {
				var live bool
				if err := observer.QueryRow(cleanup, "SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND application_name=$1)", schema).Scan(&live); err != nil {
					t.Fatal(err)
				}
				if !live {
					break
				}
				select {
				case <-tick.C:
				case <-cleanup.Done():
					t.Fatal("owned backend did not exit")
				}
			}
		})
	}
}
