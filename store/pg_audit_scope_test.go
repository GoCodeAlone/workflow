package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Test the real migration and the real PostgreSQL store in an isolated schema.
// Uses PG_URL or POSTGRES_TEST_URL integration fixture convention.
func TestPGAuditTenantScopeMigrationAndQueries(t *testing.T) {
	schemaDSN, _, _ := openIsolatedPGSchemaDSN(t, "audit_scope")
	ctx := context.Background()

	cfg, err := pgxpool.ParseConfig(schemaDSN)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE TABLE schema_migrations (version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW())")
	files, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	const version = "011_audit_company_scope"
	// Materialize the exact pre-upgrade schema and migration history.
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(f.Name(), ".sql") || f.Name() >= version+".sql" {
			continue
		}
		sql, err := fs.ReadFile(migrationsFS, "migrations/"+f.Name())
		if err != nil {
			t.Fatal(err)
		}
		exec(string(sql))
		exec("INSERT INTO schema_migrations(version) VALUES($1)", strings.TrimSuffix(f.Name(), ".sql"))
	}
	a, b, org, project, wf, user, missing := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec("INSERT INTO users(id,email) VALUES($1,'synthetic@example.invalid')", user)
	exec("INSERT INTO companies(id,name,slug,owner_id) VALUES($1,'A','a',$4),($2,'B','b',$4),($3,'Org','org',$1)", a, b, org, user)
	exec("INSERT INTO projects(id,company_id,name,slug) VALUES($1,$2,'P','p')", project, org)
	exec("INSERT INTO workflows(id,project_id,name,slug,config_yaml,created_by,updated_by) VALUES($1,$2,'W','w','{}',$3,$3)", wf, project, user)
	legacy := []struct {
		action, kind string
		rid          *uuid.UUID
		want         *uuid.UUID
	}{
		{"old-company-a", "company", &a, &a},
		{"old-company-b", "company", &b, &b},
		{"old-org", "organization", &org, &org},
		{"old-project-ambiguous", "project", &project, nil},
		{"old-workflow-ambiguous", "workflow", &wf, nil},
		{"old-unknown", "unknown", &a, nil},
		{"old-missing", "company", &missing, nil},
		{"old-empty", "company", nil, nil},
		{"old-wrong-org-kind", "organization", &a, nil},
	}
	for _, r := range legacy {
		// Leave the historically nullable ip_address/user_agent columns NULL.
		exec("INSERT INTO audit_log(user_id,action,resource_type,resource_id,details) VALUES($1,$2,$3,$4,$5)", user, r.action, r.kind, r.rid, json.RawMessage(`{"company_id":"untrusted"}`))
	}
	migrator := NewMigrator(pool)
	if err := migrator.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := migrator.Migrate(ctx); err != nil {
		t.Fatal("rerun:", err)
	}
	var count int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations WHERE version=$1", version).Scan(&count); err != nil || count != 1 {
		t.Fatalf("migration receipt: count=%d err=%v", count, err)
	}
	var index bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('idx_audit_company_created') IS NOT NULL").Scan(&index); err != nil || !index {
		t.Fatalf("missing scope index: %v", err)
	}
	audit := &PGAuditStore{pool: pool}
	assertScope := func(e *AuditEntry, want *uuid.UUID) {
		t.Helper()
		if (e.CompanyID == nil) != (want == nil) || want != nil && *e.CompanyID != *want {
			t.Errorf("incorrect scope for %s", e.Action)
		}
	}
	all, err := audit.Query(ctx, AuditFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(legacy) {
		t.Fatalf("legacy rows lost: got %d want %d", len(all), len(legacy))
	}
	legacyWant := map[string]*uuid.UUID{}
	for _, r := range legacy {
		legacyWant[r.action] = r.want
	}
	for _, e := range all {
		assertScope(e, legacyWant[e.Action])
	}

	fresh := []struct {
		action, kind string
		rid          *uuid.UUID
		want         *uuid.UUID
	}{
		{"new-company-a", "company", &a, &a},
		{"new-company-b", "company", &b, &b},
		{"new-org", "organization", &org, &org},
		{"new-project", "project", &project, &org},
		{"new-workflow", "workflow", &wf, &org},
		{"new-unknown", "unknown", &a, nil},
		{"new-missing", "workflow", &missing, nil},
		{"new-empty", "company", nil, nil},
		{"new-wrong-org-kind", "organization", &b, nil},
	}
	for _, r := range fresh {
		e := &AuditEntry{CompanyID: &a, UserID: &user, Action: r.action, ResourceType: r.kind, ResourceID: r.rid, Details: json.RawMessage(`{"company_id":"untrusted"}`)}
		if err := audit.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
		assertScope(e, r.want)
	}
	// Current ancestry may change; historical scoped entries must never move.
	exec("UPDATE projects SET company_id=$1 WHERE id=$2", b, project)
	moved := &AuditEntry{Action: "new-after-move", ResourceType: "workflow", ResourceID: &wf}
	if err := audit.Record(ctx, moved); err != nil {
		t.Fatal(err)
	}
	assertScope(moved, &b)
	exec("DELETE FROM projects WHERE id=$1", project)
	gone := &AuditEntry{Action: "new-after-delete", ResourceType: "workflow", ResourceID: &wf}
	if err := audit.Record(ctx, gone); err != nil {
		t.Fatal(err)
	}
	assertScope(gone, nil)
	verifyTenantSlices := func(t *testing.T, s AuditStore) {
		t.Helper()
		for _, tc := range []struct {
			company  uuid.UUID
			expected []string
		}{
			{a, []string{"old-company-a", "new-company-a"}},
			{b, []string{"old-company-b", "new-company-b", "new-after-move"}},
			{org, []string{"old-org", "new-org", "new-project", "new-workflow"}},
		} {
			got, err := s.Query(ctx, AuditFilter{CompanyID: &tc.company})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]bool{}
			for _, action := range tc.expected {
				want[action] = true
			}
			if len(got) != len(want) {
				t.Fatalf("wrong scope row count for %s: got %d want %d", tc.company, len(got), len(want))
			}
			for _, e := range got {
				assertScope(e, &tc.company)
				if !want[e.Action] {
					t.Errorf("unexpected scoped audit action %s", e.Action)
				}
			}
		}
	}
	verifyTenantSlices(t, audit)
	// A writer still using the old INSERT shape during upgrade must remain
	// compatible; its missing scope must not become visible to any tenant.
	exec("INSERT INTO audit_log(action,resource_type,resource_id) VALUES('old-writer-after-upgrade','company',$1)", a)
	oldWriter, err := audit.Query(ctx, AuditFilter{CompanyID: &a, Action: "old-writer-after-upgrade"})
	if err != nil || len(oldWriter) != 0 {
		t.Fatalf("unscoped old writer became visible: rows=%d err=%v", len(oldWriter), err)
	}
	filtered, err := audit.Query(ctx, AuditFilter{CompanyID: &a, ResourceID: &b})
	if err != nil || len(filtered) != 0 {
		t.Fatalf("foreign resource filter crossed scope: rows=%d err=%v", len(filtered), err)
	}
	paged, err := audit.Query(ctx, AuditFilter{CompanyID: &org, Pagination: Pagination{Limit: 1}})
	if err != nil || len(paged) != 1 {
		t.Fatalf("scoped pagination: rows=%d err=%v", len(paged), err)
	}
	assertScope(paged[0], &org)
	exec("DELETE FROM companies WHERE id=$1", org)
	retained, err := audit.Query(ctx, AuditFilter{CompanyID: &org})
	if err != nil || len(retained) != 4 {
		t.Fatalf("deleted tenant audit scope not retained: rows=%d err=%v", len(retained), err)
	}
	all, err = audit.Query(ctx, AuditFilter{})
	if err != nil || len(all) != len(legacy)+len(fresh)+3 {
		t.Fatalf("internal unscoped query lost rows: rows=%d err=%v", len(all), err)
	}

	// Simulate server restart: close the original pool, rerun migrations on a
	// fresh connection, reopen PGStore with a multi-connection pool, and verify
	// all historical, moved, deleted-tenant, and old-writer invariants hold.
	pool.Close()
	migrateIsolatedPGSchema(t, schemaDSN)
	restarted, err := NewPGStore(ctx, PGConfig{URL: schemaDSN, MaxConns: 8})
	if err != nil {
		t.Fatalf("reopen PGStore after restart: %v", err)
	}
	defer restarted.Close()

	verifyTenantSlices(t, restarted.Audit())
	oldWriterAfterRestart, err := restarted.Audit().Query(ctx, AuditFilter{CompanyID: &a, Action: "old-writer-after-upgrade"})
	if err != nil || len(oldWriterAfterRestart) != 0 {
		t.Fatalf("old writer leaked after restart: rows=%d err=%v", len(oldWriterAfterRestart), err)
	}
	allAfterRestart, err := restarted.Audit().Query(ctx, AuditFilter{})
	if err != nil || len(allAfterRestart) != len(legacy)+len(fresh)+3 {
		t.Fatalf("unscoped query after restart: rows=%d err=%v", len(allAfterRestart), err)
	}
}

// Exercise concurrent audit writes alongside live project reassignment on a
// real multi-connection PostgreSQL pool. Each written entry must atomically
// capture either the old or new authoritative owner (never cross-tenant to an
// unrelated company, never corrupted, and never racing).
func TestPGAuditConcurrentWriteDuringAncestryMove(t *testing.T) {
	schemaDSN, _, _ := openIsolatedPGSchemaDSN(t, "audit_move_race")
	migrateIsolatedPGSchema(t, schemaDSN)

	ctx := context.Background()
	pg, err := NewPGStore(ctx, PGConfig{URL: schemaDSN, MaxConns: 8})
	if err != nil {
		t.Fatalf("NewPGStore: %v", err)
	}
	t.Cleanup(pg.Close)

	user, compA, compB, compC, proj, wf := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := pg.Users().Create(ctx, &User{ID: user, Email: "move-" + user.String() + "@example.invalid", Active: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Company{
		{ID: compA, Name: "A", Slug: "a-" + compA.String()[:8], OwnerID: user},
		{ID: compB, Name: "B", Slug: "b-" + compB.String()[:8], OwnerID: user},
		{ID: compC, Name: "C", Slug: "c-" + compC.String()[:8], OwnerID: user},
	} {
		if err := pg.Companies().Create(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := pg.Projects().Create(ctx, &Project{ID: proj, CompanyID: compA, Name: "P", Slug: "p-" + proj.String()[:8]}); err != nil {
		t.Fatal(err)
	}
	if err := pg.Workflows().Create(ctx, &WorkflowRecord{
		ID: wf, ProjectID: proj, Name: "W", Slug: "w-" + wf.String()[:8],
		ConfigYAML: "{}", Status: WorkflowStatusDraft, CreatedBy: user, UpdatedBy: user,
	}); err != nil {
		t.Fatal(err)
	}

	const writers = 16
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, writers+2)

	for i := range writers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			e := &AuditEntry{
				CompanyID:    &compC, // spoofed unrelated tenant must always be ignored
				UserID:       &user,
				Action:       fmt.Sprintf("wf-move-race-%d", idx),
				ResourceType: "workflow",
				ResourceID:   &wf,
			}
			if err := pg.Audit().Record(ctx, e); err != nil {
				errCh <- err
				return
			}
			if e.CompanyID == nil || (*e.CompanyID != compA && *e.CompanyID != compB) {
				errCh <- fmt.Errorf("entry %s derived invalid scope %v (want %s or %s)", e.Action, e.CompanyID, compA, compB)
			}
		}(i)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		if _, err := pg.Pool().Exec(ctx, "UPDATE projects SET company_id=$1 WHERE id=$2", compB, proj); err != nil {
			errCh <- err
		}
	}()

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	// Unrelated company C must never observe any of these entries.
	gotC, err := pg.Audit().Query(ctx, AuditFilter{CompanyID: &compC})
	if err != nil || len(gotC) != 0 {
		t.Fatalf("unrelated tenant C saw %d rows (err=%v)", len(gotC), err)
	}
	gotA, err := pg.Audit().Query(ctx, AuditFilter{CompanyID: &compA})
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := pg.Audit().Query(ctx, AuditFilter{CompanyID: &compB})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotA)+len(gotB) != writers {
		t.Fatalf("total scoped entries across A(%d) and B(%d) = %d, want %d", len(gotA), len(gotB), len(gotA)+len(gotB), writers)
	}
}
