package module

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Reuse the configured disposable PostgreSQL integration lane. The same
// registered step cases run on SQLite without a service requirement.
func TestTenantScopedStatementIsolationPostgres(t *testing.T) {
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL requires a disposable PostgreSQL database")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatal("POSTGRES_TEST_URL must be a PostgreSQL URL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	owner, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("cannot open disposable PostgreSQL fixture")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := owner.Close(cleanup); err != nil {
			t.Error("fixture connection close failed")
		}
	}()
	schema := "tenant_scope_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := owner.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal("fixture schema creation failed")
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if _, err := owner.Exec(cleanup, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error("fixture schema cleanup failed")
		}
	}()
	q := parsed.Query()
	q.Set("search_path", schema)
	parsed.RawQuery = q.Encode()
	db, err := openWorkflowSQLDatabase("pgx", parsed.String())
	if err != nil {
		t.Fatal("cannot open configured PostgreSQL pool")
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Error("fixture pool close failed")
		}
	}()
	if _, err = db.ExecContext(ctx, "CREATE TABLE forms (id text PRIMARY KEY, tenant_id text NOT NULL, slug text NOT NULL)"); err != nil {
		t.Fatal("fixture table creation failed")
	}
	if _, err = db.ExecContext(ctx, "INSERT INTO forms VALUES ('f1','org-alpha','contact'),('f2','org-alpha','feedback'),('f3','org-beta','signup')"); err != nil {
		t.Fatal("fixture rows creation failed")
	}
	testTenantScopedStatements(t, db, "pgx", schema)
}
