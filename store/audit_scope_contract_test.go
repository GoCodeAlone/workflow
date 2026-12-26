package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type auditScopeFixture struct {
	store      AuditStore
	companyA   uuid.UUID
	companyB   uuid.UUID
	orgUnderA  uuid.UUID
	projInOrg  uuid.UUID
	wfInOrg    uuid.UUID
	sharedUser uuid.UUID
	// record writes an entry for the specified resource. For the real PG
	// adapter, scope is derived solely by the database (even if a spoofed
	// CompanyID is passed); for the mock adapter, scope represents the
	// already-derived company ID stored by a compliant backend.
	record func(t *testing.T, entry *AuditEntry, expectedScope *uuid.UUID)
	// restart, when non-nil, closes and reopens the backing store against
	// the same durable state (including re-running startup migrations).
	restart func(t *testing.T) AuditStore
}

func auditScopePGURL(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("PG_URL")
	if dsn == "" {
		dsn = os.Getenv("POSTGRES_TEST_URL")
	}
	if dsn == "" {
		t.Skip("PG_URL or POSTGRES_TEST_URL not set")
	}
	parsed, err := url.Parse(dsn)
	if err != nil || (parsed.Scheme != "postgres" && parsed.Scheme != "postgresql") {
		t.Fatalf("PostgreSQL test URL must use postgres/postgresql scheme")
	}
	return dsn
}

func openIsolatedPGSchemaDSN(t *testing.T, prefix string) (string, string, *pgxpool.Pool) {
	t.Helper()
	baseDSN := auditScopePGURL(t)
	ctx := context.Background()
	base, err := pgxpool.New(ctx, baseDSN)
	if err != nil {
		t.Fatalf("connect to postgres: %v", err)
	}
	if err := base.Ping(ctx); err != nil {
		base.Close()
		t.Fatalf("ping postgres: %v", err)
	}
	t.Cleanup(base.Close)

	schema := prefix + "_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	quoted := pgx.Identifier{schema}.Sanitize()
	if _, err := base.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatalf("create isolated schema: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := base.Exec(cleanupCtx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop isolated schema %s: %v", schema, err)
		}
	})

	parsed, err := url.Parse(baseDSN)
	if err != nil {
		t.Fatalf("parse pg url: %v", err)
	}
	q := parsed.Query()
	q.Set("search_path", schema)
	q.Set("application_name", schema)
	parsed.RawQuery = q.Encode()
	return parsed.String(), schema, base
}

func migrateIsolatedPGSchema(t *testing.T, schemaDSN string) {
	t.Helper()
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(schemaDSN)
	if err != nil {
		t.Fatalf("parse migration pg config: %v", err)
	}
	// Keep this fixture's connection budget at one. Migrator now pins its
	// own advisory-lock session, including all migration work and unlock.
	cfg.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("open migration pool: %v", err)
	}
	defer pool.Close()
	if err := NewMigrator(pool).Migrate(ctx); err != nil {
		t.Fatalf("migrate isolated schema: %v", err)
	}
}

func openMockAuditScopeFixture(t *testing.T) auditScopeFixture {
	t.Helper()
	s := NewMockAuditStore()
	a, b, org, proj, wf, user := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	return auditScopeFixture{
		store:      s,
		companyA:   a,
		companyB:   b,
		orgUnderA:  org,
		projInOrg:  proj,
		wfInOrg:    wf,
		sharedUser: user,
		record: func(t *testing.T, entry *AuditEntry, expectedScope *uuid.UUID) {
			t.Helper()
			if expectedScope != nil {
				cid := *expectedScope
				entry.CompanyID = &cid
			} else {
				entry.CompanyID = nil
			}
			if err := s.Record(context.Background(), entry); err != nil {
				t.Fatalf("mock record %s: %v", entry.Action, err)
			}
		},
	}
}

func openPGAuditScopeFixture(t *testing.T) auditScopeFixture {
	t.Helper()
	schemaDSN, _, _ := openIsolatedPGSchemaDSN(t, "audit_contract")
	migrateIsolatedPGSchema(t, schemaDSN)

	ctx := context.Background()
	pg, err := NewPGStore(ctx, PGConfig{URL: schemaDSN, MaxConns: 8})
	if err != nil {
		t.Fatalf("NewPGStore: %v", err)
	}
	t.Cleanup(pg.Close)

	a, b, org, proj, wf, user := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	if err := pg.Users().Create(ctx, &User{
		ID: user, Email: "shared-" + user.String() + "@example.invalid", Active: true,
	}); err != nil {
		t.Fatalf("create user: %v", err)
	}
	for _, c := range []*Company{
		{ID: a, Name: "Company A", Slug: "comp-a-" + a.String()[:8], OwnerID: user},
		{ID: b, Name: "Company B", Slug: "comp-b-" + b.String()[:8], OwnerID: user},
		{ID: org, Name: "Org Under A", Slug: "org-a-" + org.String()[:8], OwnerID: a},
	} {
		if err := pg.Companies().Create(ctx, c); err != nil {
			t.Fatalf("create company %s: %v", c.Name, err)
		}
	}
	if err := pg.Projects().Create(ctx, &Project{
		ID: proj, CompanyID: org, Name: "Org Project", Slug: "proj-" + proj.String()[:8],
	}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := pg.Workflows().Create(ctx, &WorkflowRecord{
		ID: wf, ProjectID: proj, Name: "Org Workflow", Slug: "wf-" + wf.String()[:8],
		ConfigYAML: "{}", Status: WorkflowStatusDraft, CreatedBy: user, UpdatedBy: user,
	}); err != nil {
		t.Fatalf("create workflow: %v", err)
	}

	activePG := pg
	return auditScopeFixture{
		store:      pg.Audit(),
		companyA:   a,
		companyB:   b,
		orgUnderA:  org,
		projInOrg:  proj,
		wfInOrg:    wf,
		sharedUser: user,
		record: func(t *testing.T, entry *AuditEntry, expectedScope *uuid.UUID) {
			t.Helper()
			// Deliberately pass a spoofed caller CompanyID to verify PG ignores it
			// and derives scope solely from authoritative resource ancestry.
			spoof := b
			if expectedScope != nil && *expectedScope == b {
				spoof = a
			}
			entry.CompanyID = &spoof
			if err := activePG.Audit().Record(context.Background(), entry); err != nil {
				t.Fatalf("pg record %s: %v", entry.Action, err)
			}
			if (entry.CompanyID == nil) != (expectedScope == nil) || (expectedScope != nil && *entry.CompanyID != *expectedScope) {
				t.Fatalf("derived scope for %s = %v, want %v", entry.Action, entry.CompanyID, expectedScope)
			}
		},
		restart: func(t *testing.T) AuditStore {
			t.Helper()
			activePG.Close()
			// Simulate full server restart: rerun startup migrations and open a new pool.
			migrateIsolatedPGSchema(t, schemaDSN)
			reopened, err := NewPGStore(context.Background(), PGConfig{URL: schemaDSN, MaxConns: 8})
			if err != nil {
				t.Fatalf("reopen PGStore after restart: %v", err)
			}
			t.Cleanup(reopened.Close)
			activePG = reopened
			return reopened.Audit()
		},
	}
}

func runAuditStoreScopeContract(t *testing.T, open func(*testing.T) auditScopeFixture) {
	t.Helper()

	seed := func(t *testing.T, f auditScopeFixture) {
		t.Helper()
		rows := []struct {
			entry *AuditEntry
			scope *uuid.UUID
		}{
			{&AuditEntry{UserID: &f.sharedUser, Action: "tenant-a-company", ResourceType: "company", ResourceID: &f.companyA, Details: json.RawMessage(`{"company_id":"spoof-b"}`)}, &f.companyA},
			{&AuditEntry{UserID: &f.sharedUser, Action: "tenant-b-company", ResourceType: "company", ResourceID: &f.companyB, Details: json.RawMessage(`{"company_id":"spoof-a"}`)}, &f.companyB},
			{&AuditEntry{UserID: &f.sharedUser, Action: "tenant-org-self", ResourceType: "organization", ResourceID: &f.orgUnderA}, &f.orgUnderA},
			{&AuditEntry{UserID: &f.sharedUser, Action: "tenant-org-project", ResourceType: "project", ResourceID: &f.projInOrg}, &f.orgUnderA},
			{&AuditEntry{UserID: &f.sharedUser, Action: "tenant-org-workflow", ResourceType: "workflow", ResourceID: &f.wfInOrg}, &f.orgUnderA},
			{&AuditEntry{UserID: &f.sharedUser, Action: "unscoped-unknown", ResourceType: "unknown", ResourceID: &f.companyA, Details: json.RawMessage(`{"company_id":"spoof-a"}`)}, nil},
		}
		for _, r := range rows {
			f.record(t, r.entry, r.scope)
		}
	}

	assertExactActions := func(t *testing.T, got []*AuditEntry, wantCompany uuid.UUID, wantActions ...string) {
		t.Helper()
		want := make(map[string]bool, len(wantActions))
		for _, a := range wantActions {
			want[a] = true
		}
		if len(got) != len(want) {
			gotNames := make([]string, 0, len(got))
			for _, e := range got {
				gotNames = append(gotNames, e.Action)
			}
			t.Fatalf("got %d entries %v, want %d %v", len(got), gotNames, len(want), wantActions)
		}
		for _, e := range got {
			if e.CompanyID == nil || *e.CompanyID != wantCompany {
				t.Errorf("entry %s has company_id=%v, want %s", e.Action, e.CompanyID, wantCompany)
			}
			if !want[e.Action] {
				t.Errorf("unexpected action %s for tenant %s", e.Action, wantCompany)
			}
		}
	}

	verifyBaseline := func(t *testing.T, s AuditStore, f auditScopeFixture) {
		t.Helper()
		ctx := context.Background()

		gotA, err := s.Query(ctx, AuditFilter{CompanyID: &f.companyA})
		if err != nil {
			t.Fatalf("query A: %v", err)
		}
		assertExactActions(t, gotA, f.companyA, "tenant-a-company")

		gotB, err := s.Query(ctx, AuditFilter{CompanyID: &f.companyB})
		if err != nil {
			t.Fatalf("query B: %v", err)
		}
		assertExactActions(t, gotB, f.companyB, "tenant-b-company")

		gotOrg, err := s.Query(ctx, AuditFilter{CompanyID: &f.orgUnderA})
		if err != nil {
			t.Fatalf("query org: %v", err)
		}
		assertExactActions(t, gotOrg, f.orgUnderA, "tenant-org-self", "tenant-org-project", "tenant-org-workflow")

		// Combined filters must never cross tenant scope.
		crossResource, err := s.Query(ctx, AuditFilter{CompanyID: &f.companyA, ResourceID: &f.companyB})
		if err != nil || len(crossResource) != 0 {
			t.Fatalf("cross-tenant resource filter leaked rows=%d err=%v", len(crossResource), err)
		}
		crossAction, err := s.Query(ctx, AuditFilter{CompanyID: &f.companyA, Action: "tenant-b-company"})
		if err != nil || len(crossAction) != 0 {
			t.Fatalf("cross-tenant action filter leaked rows=%d err=%v", len(crossAction), err)
		}
		sharedActorInA, err := s.Query(ctx, AuditFilter{CompanyID: &f.companyA, UserID: &f.sharedUser})
		if err != nil {
			t.Fatalf("query A by shared user: %v", err)
		}
		assertExactActions(t, sharedActorInA, f.companyA, "tenant-a-company")

		wfOnlyInOrg, err := s.Query(ctx, AuditFilter{CompanyID: &f.orgUnderA, ResourceType: "workflow"})
		if err != nil {
			t.Fatalf("query org workflows: %v", err)
		}
		assertExactActions(t, wfOnlyInOrg, f.orgUnderA, "tenant-org-workflow")

		paged, err := s.Query(ctx, AuditFilter{CompanyID: &f.orgUnderA, Pagination: Pagination{Limit: 1}})
		if err != nil || len(paged) != 1 {
			t.Fatalf("paged org query: len=%d err=%v", len(paged), err)
		}
		if paged[0].CompanyID == nil || *paged[0].CompanyID != f.orgUnderA {
			t.Fatalf("paged entry wrong scope: %v", paged[0].CompanyID)
		}

		// Internal callers with nil CompanyID still see all rows.
		all, err := s.Query(ctx, AuditFilter{})
		if err != nil || len(all) != 6 {
			t.Fatalf("internal unscoped query: len=%d err=%v, want 6", len(all), err)
		}
	}

	t.Run("scoped-isolation-and-filters", func(t *testing.T) {
		f := open(t)
		seed(t, f)
		verifyBaseline(t, f.store, f)
	})

	t.Run("caller-mutation-does-not-corrupt-store", func(t *testing.T) {
		f := open(t)
		seed(t, f)
		ctx := context.Background()
		got, err := f.store.Query(ctx, AuditFilter{CompanyID: &f.companyA})
		if err != nil || len(got) != 1 {
			t.Fatalf("query A: len=%d err=%v", len(got), err)
		}
		*got[0].CompanyID = f.companyB

		gotAfter, err := f.store.Query(ctx, AuditFilter{CompanyID: &f.companyA})
		if err != nil {
			t.Fatalf("re-query A: %v", err)
		}
		assertExactActions(t, gotAfter, f.companyA, "tenant-a-company")
	})

	t.Run("concurrent-record-and-scoped-queries", func(t *testing.T) {
		f := open(t)
		seed(t, f)
		ctx := context.Background()

		const perTenant = 8
		var wg sync.WaitGroup
		errCh := make(chan error, perTenant*8)

		writeTenant := func(prefix, resType string, rid *uuid.UUID, scope *uuid.UUID) {
			defer wg.Done()
			for i := range perTenant {
				e := &AuditEntry{
					UserID:       &f.sharedUser,
					Action:       fmt.Sprintf("%s-%d", prefix, i),
					ResourceType: resType,
					ResourceID:   rid,
				}
				if scope != nil {
					cid := *scope
					e.CompanyID = &cid
				}
				if err := f.store.Record(ctx, e); err != nil {
					errCh <- fmt.Errorf("record %s: %w", e.Action, err)
					return
				}
			}
		}

		readTenant := func(company uuid.UUID, allowedPrefix string) {
			defer wg.Done()
			for range perTenant {
				rows, err := f.store.Query(ctx, AuditFilter{CompanyID: &company})
				if err != nil {
					errCh <- fmt.Errorf("query %s: %w", company, err)
					return
				}
				for _, r := range rows {
					if r.CompanyID == nil || *r.CompanyID != company {
						errCh <- fmt.Errorf("tenant %s received wrong scope %v for action %s", company, r.CompanyID, r.Action)
						return
					}
					if !strings.HasPrefix(r.Action, allowedPrefix) && !strings.HasPrefix(r.Action, "tenant-") {
						errCh <- fmt.Errorf("tenant %s received foreign action %s", company, r.Action)
						return
					}
				}
			}
		}

		wg.Add(7)
		go writeTenant("conc-a", "company", &f.companyA, &f.companyA)
		go writeTenant("conc-b", "company", &f.companyB, &f.companyB)
		go writeTenant("conc-org", "workflow", &f.wfInOrg, &f.orgUnderA)
		go writeTenant("conc-unscoped", "unknown", &f.companyA, nil)
		go readTenant(f.companyA, "conc-a")
		go readTenant(f.companyB, "conc-b")
		go readTenant(f.orgUnderA, "conc-org")
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}

		rowsA, err := f.store.Query(ctx, AuditFilter{CompanyID: &f.companyA})
		if err != nil || len(rowsA) != 1+perTenant {
			t.Fatalf("final count A = %d (err=%v), want %d", len(rowsA), err, 1+perTenant)
		}
		rowsB, err := f.store.Query(ctx, AuditFilter{CompanyID: &f.companyB})
		if err != nil || len(rowsB) != 1+perTenant {
			t.Fatalf("final count B = %d (err=%v), want %d", len(rowsB), err, 1+perTenant)
		}
		rowsOrg, err := f.store.Query(ctx, AuditFilter{CompanyID: &f.orgUnderA})
		if err != nil || len(rowsOrg) != 3+perTenant {
			t.Fatalf("final count org = %d (err=%v), want %d", len(rowsOrg), err, 3+perTenant)
		}
	})

	t.Run("restart-preserves-scoped-audit-state", func(t *testing.T) {
		f := open(t)
		if f.restart == nil {
			t.Skip("in-memory mock store does not persist across process restart")
		}
		seed(t, f)
		reopened := f.restart(t)
		verifyBaseline(t, reopened, f)
	})
}

func TestMockAuditStoreScopeContract(t *testing.T) {
	runAuditStoreScopeContract(t, openMockAuditScopeFixture)
}

func TestPGAuditStoreScopeContract(t *testing.T) {
	runAuditStoreScopeContract(t, openPGAuditScopeFixture)
}
