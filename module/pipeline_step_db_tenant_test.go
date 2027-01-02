package module

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// testPartitionKeyProvider wraps a *sql.DB to satisfy PartitionKeyProvider.
type testPartitionKeyProvider struct {
	db                  *sql.DB
	partitionKey        string
	driver              string
	partitionNameFormat string
}

func (p *testPartitionKeyProvider) DB() *sql.DB          { return p.db }
func (p *testPartitionKeyProvider) PartitionKey() string { return p.partitionKey }
func (p *testPartitionKeyProvider) DriverName() string {
	if p.driver == "" {
		return "sqlite"
	}
	return p.driver
}
func (p *testPartitionKeyProvider) PartitionTableName(parentTable, tenantValue string) string {
	format := p.partitionNameFormat
	if format == "" {
		format = "{table}_{tenant}"
	}
	suffix := sanitizePartitionSuffix(tenantValue)
	name := strings.ReplaceAll(format, "{table}", parentTable)
	name = strings.ReplaceAll(name, "{tenant}", suffix)
	return name
}

// mockAppWithPartitionDB creates a MockApplication with a PartitionKeyProvider service.
func mockAppWithPartitionDB(name string, db *sql.DB, partitionKey string) *MockApplication {
	app := NewMockApplication()
	app.Services[name] = &testPartitionKeyProvider{db: db, partitionKey: partitionKey}
	return app
}

// setupTenantTestDB creates an in-memory SQLite database with tenant-scoped test data.
func setupTenantTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	_, err = db.Exec(`
		CREATE TABLE forms (
			id TEXT PRIMARY KEY,
			tenant_id TEXT NOT NULL,
			slug TEXT NOT NULL
		);
		INSERT INTO forms (id, tenant_id, slug) VALUES ('f1', 'org-alpha', 'contact');
		INSERT INTO forms (id, tenant_id, slug) VALUES ('f2', 'org-alpha', 'feedback');
		INSERT INTO forms (id, tenant_id, slug) VALUES ('f3', 'org-beta', 'signup');
	`)
	if err != nil {
		t.Fatalf("setup tenant db: %v", err)
	}
	return db
}

func TestDBQueryStep_TenantKey_AutoFilter(t *testing.T) {
	db := setupTenantTestDB(t)
	app := mockAppWithPartitionDB("part-db", db, "tenant_id")

	factory := NewDBQueryStepFactory()
	step, err := factory("list-forms", map[string]any{
		"database":  "part-db",
		"query":     "SELECT id, slug FROM forms",
		"tenantKey": "steps.auth.tenant_id",
		"mode":      "list",
	}, app)
	if err != nil {
		t.Fatalf("factory error: %v", err)
	}

	pc := NewPipelineContext(nil, nil)
	pc.MergeStepOutput("auth", map[string]any{"tenant_id": "org-alpha"})

	result, err := step.Execute(context.Background(), pc)
	if err != nil {
		t.Fatalf("execute error: %v", err)
	}

	rows, ok := result.Output["rows"].([]map[string]any)
	if !ok {
		t.Fatal("expected rows in output")
	}
	if len(rows) != 2 {
		t.Errorf("expected 2 rows for org-alpha, got %d", len(rows))
	}
}

func TestDBQueryStep_TenantKey_NoPartitionKeyProvider(t *testing.T) {
	db := setupTenantTestDB(t)
	// Use a plain DBProvider (no PartitionKeyProvider)
	app := mockAppWithDB("plain-db", db)

	factory := NewDBQueryStepFactory()
	step, err := factory("list-forms", map[string]any{
		"database":  "plain-db",
		"query":     "SELECT id FROM forms",
		"tenantKey": "steps.auth.tenant_id",
		"mode":      "list",
	}, app)
	if err != nil {
		t.Fatalf("factory error: %v", err)
	}

	pc := NewPipelineContext(nil, nil)
	pc.MergeStepOutput("auth", map[string]any{"tenant_id": "org-alpha"})

	_, err = step.Execute(context.Background(), pc)
	if err == nil {
		t.Fatal("expected error when database does not implement PartitionKeyProvider")
	}
}

func TestDBQueryStep_TenantKey_NilTenantValue(t *testing.T) {
	db := setupTenantTestDB(t)
	app := mockAppWithPartitionDB("part-db", db, "tenant_id")

	factory := NewDBQueryStepFactory()
	step, err := factory("list-forms", map[string]any{
		"database":  "part-db",
		"query":     "SELECT id FROM forms",
		"tenantKey": "steps.auth.tenant_id",
		"mode":      "list",
	}, app)
	if err != nil {
		t.Fatalf("factory error: %v", err)
	}

	// Pipeline context without auth.tenant_id set
	pc := NewPipelineContext(nil, nil)

	_, err = step.Execute(context.Background(), pc)
	if err == nil {
		t.Fatal("expected error when tenant value is nil")
	}
}

func TestDBExecStep_TenantKey_AutoFilter(t *testing.T) {
	db := setupTenantTestDB(t)
	app := mockAppWithPartitionDB("part-db", db, "tenant_id")

	factory := NewDBExecStepFactory()
	step, err := factory("update-form", map[string]any{
		"database":  "part-db",
		"query":     "UPDATE forms SET slug = $1 WHERE id = $2",
		"params":    []any{"new-slug", "f1"},
		"tenantKey": "steps.auth.tenant_id",
	}, app)
	if err != nil {
		t.Fatalf("factory error: %v", err)
	}

	pc := NewPipelineContext(nil, nil)
	pc.MergeStepOutput("auth", map[string]any{"tenant_id": "org-alpha"})

	result, err := step.Execute(context.Background(), pc)
	if err != nil {
		t.Fatalf("execute error: %v", err)
	}

	affected, _ := result.Output["affected_rows"].(int64)
	if affected != 1 {
		t.Errorf("expected 1 affected row, got %d", affected)
	}
}

func TestAppendTenantFilter_WithWhereClause(t *testing.T) {
	query := "SELECT * FROM forms WHERE active = true"
	result, err := tenantScopedSQL(query, "tenant_id", "pgx", 0, true)
	if err != nil {
		t.Fatal(err)
	}
	expected := "SELECT * FROM forms WHERE (active = true) AND forms.tenant_id = $1"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestAppendTenantFilter_WithoutWhereClause(t *testing.T) {
	query := "SELECT * FROM forms"
	result, err := tenantScopedSQL(query, "tenant_id", "pgx", 0, true)
	if err != nil {
		t.Fatal(err)
	}
	expected := "SELECT * FROM forms WHERE forms.tenant_id = $1"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestAppendTenantFilter_TrailingWhitespace(t *testing.T) {
	query := "SELECT * FROM forms ORDER BY created_at  "
	result, err := tenantScopedSQL(query, "tenant_id", "pgx", 0, true)
	if err != nil {
		t.Fatal(err)
	}
	expected := "SELECT * FROM forms WHERE forms.tenant_id = $1 ORDER BY created_at"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestAppendTenantFilter_OrderByWithWhere(t *testing.T) {
	query := "SELECT * FROM forms WHERE active = true ORDER BY created_at DESC"
	result, err := tenantScopedSQL(strings.Replace(query, "active = true", "active = $1", 1), "tenant_id", "pgx", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	expected := "SELECT * FROM forms WHERE (active = $1) AND forms.tenant_id = $2 ORDER BY created_at DESC"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestAppendTenantFilter_LimitOffset(t *testing.T) {
	query := "SELECT * FROM forms WHERE active = true ORDER BY id LIMIT 10 OFFSET 20"
	result, err := tenantScopedSQL(strings.Replace(query, "active = true", "active = $1", 1), "tenant_id", "pgx", 1, true)
	if err != nil {
		t.Fatal(err)
	}
	expected := "SELECT * FROM forms WHERE (active = $1) AND forms.tenant_id = $2 ORDER BY id LIMIT 10 OFFSET 20"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestAppendTenantFilter_GroupByHaving(t *testing.T) {
	query := "SELECT tenant_id, COUNT(*) FROM forms GROUP BY tenant_id HAVING COUNT(*) > 1"
	result, err := tenantScopedSQL(query, "tenant_id", "pgx", 0, true)
	if err != nil {
		t.Fatal(err)
	}
	expected := "SELECT tenant_id, COUNT(*) FROM forms WHERE forms.tenant_id = $1 GROUP BY tenant_id HAVING COUNT(*) > 1"
	if result != expected {
		t.Errorf("expected %q, got %q", expected, result)
	}
}

func TestDBExecStep_TenantKey_RejectsInsert(t *testing.T) {
	db := setupTenantTestDB(t)
	app := mockAppWithPartitionDB("part-db", db, "tenant_id")

	factory := NewDBExecStepFactory()
	step, err := factory("insert-form", map[string]any{
		"database":  "part-db",
		"query":     "INSERT INTO forms (id, tenant_id, slug) VALUES ($1, $2, $3)",
		"params":    []any{"f4", "org-alpha", "new-form"},
		"tenantKey": "steps.auth.tenant_id",
	}, app)
	if err != nil {
		t.Fatalf("factory error: %v", err)
	}

	pc := NewPipelineContext(nil, nil)
	pc.MergeStepOutput("auth", map[string]any{"tenant_id": "org-alpha"})

	_, err = step.Execute(context.Background(), pc)
	if err == nil {
		t.Fatal("expected error when using tenantKey with INSERT")
	}
	if !strings.Contains(err.Error(), "INSERT") {
		t.Errorf("expected error to mention INSERT, got: %v", err)
	}
}

func TestTenantScopedStatementIsolation(t *testing.T) {
	db := setupTenantTestDB(t)
	testTenantScopedStatements(t, db, "sqlite", "main")
}

func testTenantScopedStatements(t *testing.T, db *sql.DB, driver, schema string) {
	t.Helper()
	app := NewMockApplication()
	app.Services["part-db"] = &testPartitionKeyProvider{db: db, partitionKey: "tenant_id", driver: driver}
	pc := NewPipelineContext(nil, nil)
	pc.MergeStepOutput("auth", map[string]any{"tenant_id": "org-alpha"})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	queryFactory, execFactory := NewDBQueryStepFactory(), NewDBExecStepFactory()
	if _, err := db.ExecContext(ctx, "CREATE TABLE unpartitioned (id TEXT PRIMARY KEY, secret TEXT NOT NULL)"); err != nil {
		t.Fatal("fixture relation creation failed")
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO unpartitioned VALUES ('foreign', 'synthetic-only')"); err != nil {
		t.Fatal("fixture row creation failed")
	}

	for _, tc := range []struct {
		name, query string
		params      []any
		want        []string
	}{
		{"or", "SELECT id FROM forms WHERE slug = $1 OR slug = $2 ORDER BY id", []any{"signup", "contact"}, []string{"f1"}},
		{"nested_expression", "SELECT id FROM forms WHERE (slug = $1 OR slug = $2) AND id <> $3 ORDER BY id", []any{"signup", "feedback", "f1"}, []string{"f2"}},
		{"newline_where", "SELECT id FROM forms\nWHERE slug = $1 OR slug = $2\nORDER BY id", []any{"signup", "contact"}, []string{"f1"}},
		{"literal_keyword", "SELECT id FROM forms WHERE slug = ' WHERE fake ORDER BY ' OR slug = $1 ORDER BY id", []any{"contact"}, []string{"f1"}},
		{"out_of_order_repeated_trailing", "SELECT id FROM forms WHERE slug = $2 OR slug = $2 OR slug = $1 ORDER BY id LIMIT CAST(CAST($3 AS TEXT) AS INTEGER)", []any{"signup", "contact", "1"}, []string{"f1"}},
		{"single_table_alias", "SELECT f.id AS id FROM " + schema + ".forms AS f WHERE f.slug = $1 OR f.slug = $2 ORDER BY f.id", []any{"signup", "contact"}, []string{"f1"}},
		{"none", "SELECT id FROM forms ORDER BY id", nil, []string{"f1", "f2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step, err := queryFactory(tc.name, map[string]any{"database": "part-db", "query": tc.query, "params": tc.params, "tenantKey": "steps.auth.tenant_id"}, app)
			if err != nil {
				t.Fatal(err)
			}
			out, err := step.Execute(ctx, pc)
			if err != nil {
				t.Fatal(err)
			}
			rows := out.Output["rows"].([]map[string]any)
			if len(rows) != len(tc.want) {
				t.Fatalf("expected %d tenant rows, got %d", len(tc.want), len(rows))
			}
			for i, id := range tc.want {
				if rows[i]["id"] != id {
					t.Errorf("row %d does not belong to expected tenant", i)
				}
			}
		})
	}

	t.Run("output_alias_is_not_tenant_column", func(t *testing.T) {
		step, err := queryFactory("alias-confusion", map[string]any{"database": "part-db", "query": "SELECT secret, 'org-alpha' AS tenant_id FROM unpartitioned", "tenantKey": "steps.auth.tenant_id"}, app)
		if err != nil {
			t.Fatal(err)
		}
		out, runErr := step.Execute(ctx, pc)
		if out != nil || runErr == nil {
			t.Fatal("SELECT output alias substituted for absent actual tenant column")
		}
	})
	for _, tc := range []struct {
		name, query string
		params      []any
	}{
		{"union", "SELECT id FROM forms WHERE id=$1 UNION SELECT id FROM forms", []any{"f1"}},
		{"nested_select", "SELECT id FROM forms WHERE id IN (SELECT id FROM forms)", nil},
		{"cte", "WITH all_forms AS (SELECT id, tenant_id FROM forms) SELECT id FROM all_forms", nil},
		{"join", "SELECT a.id FROM forms a JOIN forms b ON a.id=b.id", nil},
		{"multi_statement", "SELECT id FROM forms; SELECT id FROM forms", nil},
		{"comment", "SELECT id FROM forms WHERE id=$1 -- trailing", []any{"f1"}},
		{"unknown_parameter", "SELECT id FROM forms WHERE id=$2", []any{"f1"}},
		{"native_positional", "SELECT id FROM forms WHERE id=?", []any{"f1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step, err := queryFactory(tc.name, map[string]any{"database": "part-db", "query": tc.query, "params": tc.params, "tenantKey": "steps.auth.tenant_id"}, app)
			if err != nil && !strings.Contains(err.Error(), "tenant-scoped SQL refused") {
				t.Fatal("unexpected factory refusal")
			}
			if err == nil {
				out, runErr := step.Execute(ctx, pc)
				if runErr == nil || out != nil || !strings.Contains(runErr.Error(), "tenant-scoped SQL refused") {
					t.Fatal("unsupported scoped statement did not return the closed scope refusal")
				}
			}
		})
	}
	t.Run("update_or", func(t *testing.T) {
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), "UPDATE forms SET slug=CASE id WHEN 'f1' THEN 'contact' ELSE 'signup' END WHERE id IN ('f1','f3')"); err != nil {
				t.Error("restore synthetic fixture")
			}
		})
		step, err := execFactory("update", map[string]any{"database": "part-db", "query": "UPDATE " + schema + ".forms AS f SET slug=$1 WHERE f.id=$2 OR f.id=$3 RETURNING id", "params": []any{"updated", "f3", "f1"}, "tenantKey": "steps.auth.tenant_id", "returning": true}, app)
		if err != nil {
			t.Fatal(err)
		}
		out, err := step.Execute(ctx, pc)
		if err != nil {
			t.Fatal(err)
		}
		rows := out.Output["rows"].([]map[string]any)
		if len(rows) != 1 || rows[0]["id"] != "f1" {
			t.Error("cross-tenant UPDATE returned unexpected rows")
		}
		var got string
		if err := db.QueryRowContext(ctx, "SELECT slug FROM forms WHERE id='f3'").Scan(&got); err != nil || got != "signup" {
			t.Fatal("cross-tenant row changed")
		}
	})
	t.Run("tenant_assignment_refused", func(t *testing.T) {
		t.Cleanup(func() {
			if _, err := db.ExecContext(context.Background(), "UPDATE forms SET tenant_id='org-alpha' WHERE id='f1'"); err != nil {
				t.Error("restore synthetic fixture")
			}
		})
		step, err := execFactory("move", map[string]any{"database": "part-db", "query": "UPDATE forms SET tenant_id=$1 WHERE id=$2", "params": []any{"org-beta", "f1"}, "tenantKey": "steps.auth.tenant_id"}, app)
		if err == nil {
			out, runErr := step.Execute(ctx, pc)
			if out != nil || runErr == nil || !strings.Contains(runErr.Error(), "tenant-scoped SQL refused") {
				t.Error("tenant-key mutation did not return closed refusal")
			}
		}
		var got string
		if err := db.QueryRowContext(ctx, "SELECT tenant_id FROM forms WHERE id='f1'").Scan(&got); err != nil || got != "org-alpha" {
			t.Fatal("tenant key changed")
		}
	})
	t.Run("delete_or", func(t *testing.T) {
		step, err := execFactory("delete", map[string]any{"database": "part-db", "query": "DELETE FROM " + schema + ".forms AS f WHERE f.id=$1 OR f.id=$2 RETURNING id", "params": []any{"f3", "f2"}, "tenantKey": "steps.auth.tenant_id", "returning": true}, app)
		if err != nil {
			t.Fatal(err)
		}
		out, err := step.Execute(ctx, pc)
		if err != nil {
			t.Fatal(err)
		}
		rows := out.Output["rows"].([]map[string]any)
		if len(rows) != 1 || rows[0]["id"] != "f2" {
			t.Error("cross-tenant DELETE returned unexpected rows")
		}
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM forms WHERE id='f3'").Scan(&n); err != nil || n != 1 {
			t.Fatal("cross-tenant row removed")
		}
	})
}
